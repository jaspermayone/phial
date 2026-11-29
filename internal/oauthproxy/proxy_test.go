package oauthproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// upstream is a stand-in for Authentik: it hands out one code and trades it
// for one token.
type upstream struct {
	srv *httptest.Server
	// lastAuthorize is the query the proxy sent to the authorization
	// endpoint.
	lastAuthorize url.Values
	// lastToken is the form the proxy posted to the token endpoint.
	lastToken url.Values
	// tokenStatus and tokenBody override the happy-path response.
	tokenStatus int
	tokenBody   string
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	mux := http.NewServeMux()
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		u.lastAuthorize = r.URL.Query()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		u.lastToken = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		if u.tokenStatus != 0 {
			w.WriteHeader(u.tokenStatus)
			_, _ = w.Write([]byte(u.tokenBody))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"upstream-at","token_type":"Bearer","expires_in":3600,"refresh_token":"upstream-rt","scope":"openid profile"}`))
	})
	u.srv = httptest.NewServer(mux)
	t.Cleanup(u.srv.Close)
	return u
}

// harness is a proxy wired to a fake upstream, served through its own mux so
// the tests exercise the real routes.
type harness struct {
	p   *Proxy
	db  *DB
	up  *upstream
	mux *http.ServeMux
	now time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	up := newUpstream(t)
	h := &harness{db: db, up: up, now: time.Unix(1764000000, 0).UTC()}
	db.Now = func() time.Time { return h.now }
	h.p = &Proxy{
		PublicURL: "https://phial.example",
		DB:        db,
		Now:       func() time.Time { return h.now },
		Scopes:    []string{"openid", "profile"},
		HTTP:      up.srv.Client(),
		Resolve: func(context.Context) (Upstream, error) {
			return Upstream{
				Authorization: up.srv.URL + "/authorize",
				Token:         up.srv.URL + "/token",
				ClientID:      "phial-upstream-client",
				ClientSecret:  "phial-upstream-secret",
				Scopes:        []string{"openid", "profile", "offline_access"},
			}, nil
		},
	}
	h.mux = http.NewServeMux()
	h.mux.HandleFunc("POST "+PathRegister, h.p.Register)
	h.mux.HandleFunc("GET "+PathAuthorize, h.p.Authorize)
	h.mux.HandleFunc("GET "+PathCallback, h.p.Callback)
	h.mux.HandleFunc("POST "+PathToken, h.p.Token)
	return h
}

func (h *harness) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec
}

func (h *harness) register(t *testing.T, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest("POST", PathRegister, strings.NewReader(body))
	rec := h.do(req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: status %d, body %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// registerClient registers a confidential client with one redirect URI.
func (h *harness) registerClient(t *testing.T) (id, secret, redirect string) {
	t.Helper()
	redirect = "https://client.example/cb"
	out := h.register(t, `{"redirect_uris":["`+redirect+`"],"client_name":"test client"}`)
	id, _ = out["client_id"].(string)
	secret, _ = out["client_secret"].(string)
	if id == "" || secret == "" {
		t.Fatalf("register returned no credentials: %v", out)
	}
	return id, secret, redirect
}

// authorize runs the authorization leg and returns phial's code.
func (h *harness) authorize(t *testing.T, clientID, redirect, verifier, state string) string {
	t.Helper()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"state":                 {state},
		"code_challenge":        {challengeFor(verifier)},
		"code_challenge_method": {"S256"},
	}
	rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+q.Encode(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize: status %d, body %s", rec.Code, rec.Body.String())
	}
	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	upState := to.Query().Get("state")
	if upState == "" {
		t.Fatal("authorize: no state went to the upstream")
	}
	// Follow the redirect the way a browser would, so the upstream records
	// what the proxy actually asked it for.
	resp, err := h.up.srv.Client().Get(to.String())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// The upstream would now send the user back here.
	cb := PathCallback + "?" + url.Values{"code": {"upstream-code"}, "state": {upState}}.Encode()
	rec = h.do(httptest.NewRequest("GET", cb, nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("callback: status %d, body %s", rec.Code, rec.Body.String())
	}
	back, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if got := back.Query().Get("state"); got != state {
		t.Errorf("callback returned state %q, want %q", got, state)
	}
	code := back.Query().Get("code")
	if code == "" {
		t.Fatalf("callback returned no code: %s", back)
	}
	return code
}

func (h *harness) postToken(form url.Values, basicID, basicSecret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", PathToken, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basicID != "" {
		req.SetBasicAuth(basicID, basicSecret)
	}
	return h.do(req)
}

func TestFlowEndToEnd(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.authorize(t, id, redirect, verifier, "client-state")

	// The proxy must have used its own PKCE verifier upstream, not the
	// client's challenge.
	if got := h.up.lastAuthorize.Get("client_id"); got != "phial-upstream-client" {
		t.Errorf("upstream client_id = %q", got)
	}
	if got := h.up.lastAuthorize.Get("redirect_uri"); got != "https://phial.example"+PathCallback {
		t.Errorf("upstream redirect_uri = %q", got)
	}
	if got := h.up.lastAuthorize.Get("code_challenge"); got == challengeFor(verifier) {
		t.Error("the proxy sent the client's own challenge upstream; it must use its own")
	}
	if got := h.up.lastAuthorize.Get("scope"); got != "openid profile offline_access" {
		t.Errorf("upstream scope = %q", got)
	}

	rec := h.postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
	}, id, secret)
	if rec.Code != http.StatusOK {
		t.Fatalf("token: status %d, body %s", rec.Code, rec.Body.String())
	}
	var tok map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &tok); err != nil {
		t.Fatal(err)
	}
	if tok["access_token"] != "upstream-at" {
		t.Errorf("access_token = %v, want the upstream's own token", tok["access_token"])
	}
	if tok["refresh_token"] != "upstream-rt" {
		t.Errorf("refresh_token = %v", tok["refresh_token"])
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	// The upstream exchange must carry phial's credentials and verifier.
	if got := h.up.lastToken.Get("client_secret"); got != "phial-upstream-secret" {
		t.Errorf("upstream client_secret = %q", got)
	}
	if h.up.lastToken.Get("code_verifier") == "" {
		t.Error("the proxy sent no code_verifier upstream")
	}
}

func TestCodeIsSingleUse(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.authorize(t, id, redirect, verifier, "s")
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
	}
	if rec := h.postToken(form, id, secret); rec.Code != http.StatusOK {
		t.Fatalf("first redemption: status %d", rec.Code)
	}
	rec := h.postToken(form, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("second redemption: status %d, want 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q, want invalid_grant", got)
	}
}

func TestTokenRejectsWrongVerifier(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	code := h.authorize(t, id, redirect, randomString(32), "s")
	rec := h.postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirect},
		"code_verifier": {randomString(32)}, // not the one that was committed to
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q, want invalid_grant", got)
	}
}

func TestTokenRequiresVerifier(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	code := h.authorize(t, id, redirect, randomString(32), "s")
	rec := h.postToken(url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {redirect},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestTokenRejectsAnotherClientsCode(t *testing.T) {
	h := newHarness(t)
	victim, _, victimRedirect := h.registerClient(t)
	out := h.register(t, `{"redirect_uris":["https://thief.example/cb"]}`)
	thief, _ := out["client_id"].(string)
	thiefSecret, _ := out["client_secret"].(string)

	verifier := randomString(32)
	code := h.authorize(t, victim, victimRedirect, verifier, "s")
	rec := h.postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
	}, thief, thiefSecret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q, want invalid_grant", got)
	}
}

func TestTokenRejectsMismatchedRedirect(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.authorize(t, id, redirect, verifier, "s")
	rec := h.postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"https://client.example/other"},
		"code_verifier": {verifier},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestTokenClientAuthentication(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)

	t.Run("wrong secret", func(t *testing.T) {
		code := h.authorize(t, id, redirect, verifier, "s")
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier},
		}, id, "not-the-secret")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
		}
		if got := oauthError(t, rec.Body.Bytes()); got != "invalid_client" {
			t.Errorf("error = %q, want invalid_client", got)
		}
	})

	t.Run("no credentials", func(t *testing.T) {
		code := h.authorize(t, id, redirect, verifier, "s")
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier},
		}, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
		}
	})

	t.Run("secret in the form", func(t *testing.T) {
		code := h.authorize(t, id, redirect, verifier, "s")
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier},
			"client_id": {id}, "client_secret": {secret},
		}, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
		}
	})
}

func TestPublicClient(t *testing.T) {
	h := newHarness(t)
	redirect := "http://127.0.0.1:9999/cb"
	out := h.register(t, `{"redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`)
	id, _ := out["client_id"].(string)
	if _, ok := out["client_secret"]; ok {
		t.Error("a public client must get no secret")
	}
	verifier := randomString(32)
	code := h.authorize(t, id, redirect, verifier, "s")

	t.Run("client_id alone works", func(t *testing.T) {
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier}, "client_id": {id},
		}, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("a secret is refused", func(t *testing.T) {
		code := h.authorize(t, id, redirect, verifier, "s")
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier},
			"client_id": {id}, "client_secret": {"invented"},
		}, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
		}
	})
}

func TestRefreshProxiesUpstream(t *testing.T) {
	h := newHarness(t)
	id, secret, _ := h.registerClient(t)
	rec := h.postToken(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"upstream-rt"},
	}, id, secret)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	if got := h.up.lastToken.Get("grant_type"); got != "refresh_token" {
		t.Errorf("upstream grant_type = %q", got)
	}
	if got := h.up.lastToken.Get("refresh_token"); got != "upstream-rt" {
		t.Errorf("upstream refresh_token = %q", got)
	}
	if got := h.up.lastToken.Get("client_secret"); got != "phial-upstream-secret" {
		t.Errorf("the refresh did not carry phial's own credentials: %q", got)
	}
}

func TestRefreshPassesUpstreamErrorThrough(t *testing.T) {
	h := newHarness(t)
	id, secret, _ := h.registerClient(t)
	h.up.tokenStatus = http.StatusBadRequest
	h.up.tokenBody = `{"error":"invalid_grant","error_description":"refresh token expired"}`
	rec := h.postToken(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"stale"},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want the upstream's 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q, want the upstream's invalid_grant", got)
	}
}

func TestRefreshNeedsClientAuthentication(t *testing.T) {
	h := newHarness(t)
	rec := h.postToken(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"upstream-rt"},
	}, "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
	if h.up.lastToken != nil {
		t.Error("an unauthenticated refresh reached the upstream")
	}
}

func TestUnsupportedGrant(t *testing.T) {
	h := newHarness(t)
	id, secret, _ := h.registerClient(t)
	rec := h.postToken(url.Values{"grant_type": {"client_credentials"}}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "unsupported_grant_type" {
		t.Errorf("error = %q", got)
	}
}

func TestAuthorizeErrorsThatMustNotRedirect(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	verifier := randomString(32)

	cases := []struct {
		name string
		q    url.Values
	}{
		{"unknown client", url.Values{
			"response_type": {"code"}, "client_id": {"phc_nope"},
			"redirect_uri": {redirect}, "code_challenge": {challengeFor(verifier)},
			"code_challenge_method": {"S256"},
		}},
		{"unregistered redirect_uri", url.Values{
			"response_type": {"code"}, "client_id": {id},
			"redirect_uri":   {"https://attacker.example/steal"},
			"code_challenge": {challengeFor(verifier)}, "code_challenge_method": {"S256"},
		}},
		{"no client_id", url.Values{"response_type": {"code"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+c.q.Encode(), nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 (an unverified target must not be redirected to)", rec.Code)
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("the response redirected to %q; it must not", loc)
			}
		})
	}
}

func TestAuthorizeErrorsThatRedirect(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	verifier := randomString(32)

	cases := []struct {
		name string
		q    url.Values
		want string
	}{
		{"no PKCE challenge", url.Values{
			"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect},
			"state": {"s"},
		}, "invalid_request"},
		{"plain PKCE", url.Values{
			"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect},
			"state": {"s"}, "code_challenge": {verifier}, "code_challenge_method": {"plain"},
		}, "invalid_request"},
		{"token response type", url.Values{
			"response_type": {"token"}, "client_id": {id}, "redirect_uri": {redirect},
			"state": {"s"}, "code_challenge": {challengeFor(verifier)}, "code_challenge_method": {"S256"},
		}, "unsupported_response_type"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+c.q.Encode(), nil))
			if rec.Code != http.StatusFound {
				t.Fatalf("status %d, want 302", rec.Code)
			}
			to, err := url.Parse(rec.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(to.String(), redirect) {
				t.Fatalf("redirected to %q, want the client's own URI", to)
			}
			if got := to.Query().Get("error"); got != c.want {
				t.Errorf("error = %q, want %q", got, c.want)
			}
			if got := to.Query().Get("state"); got != "s" {
				t.Errorf("state = %q, want it returned untouched", got)
			}
		})
	}
}

func TestCallbackRejectsUnknownState(t *testing.T) {
	h := newHarness(t)
	rec := h.do(httptest.NewRequest("GET", PathCallback+"?code=x&state=invented", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestCallbackStateIsSingleUse(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	q := url.Values{
		"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect},
		"state": {"s"}, "code_challenge": {challengeFor(randomString(32))},
		"code_challenge_method": {"S256"},
	}
	rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+q.Encode(), nil))
	to, _ := url.Parse(rec.Header().Get("Location"))
	upState := to.Query().Get("state")

	cb := PathCallback + "?" + url.Values{"code": {"c"}, "state": {upState}}.Encode()
	if rec := h.do(httptest.NewRequest("GET", cb, nil)); rec.Code != http.StatusFound {
		t.Fatalf("first callback: status %d", rec.Code)
	}
	if rec := h.do(httptest.NewRequest("GET", cb, nil)); rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed callback: status %d, want 400", rec.Code)
	}
}

func TestCallbackForwardsUpstreamRefusal(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	q := url.Values{
		"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect},
		"state": {"s"}, "code_challenge": {challengeFor(randomString(32))},
		"code_challenge_method": {"S256"},
	}
	rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+q.Encode(), nil))
	to, _ := url.Parse(rec.Header().Get("Location"))
	cb := PathCallback + "?" + url.Values{
		"state": {to.Query().Get("state")},
		"error": {"access_denied"}, "error_description": {"the user said no"},
	}.Encode()
	rec = h.do(httptest.NewRequest("GET", cb, nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status %d, want 302 back to the client", rec.Code)
	}
	back, _ := url.Parse(rec.Header().Get("Location"))
	if got := back.Query().Get("error"); got != "access_denied" {
		t.Errorf("error = %q", got)
	}
	if got := back.Query().Get("state"); got != "s" {
		t.Errorf("state = %q", got)
	}
}

func TestCallbackHandlesUpstreamTokenFailure(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	h.up.tokenStatus = http.StatusBadRequest
	h.up.tokenBody = `{"error":"invalid_grant"}`
	q := url.Values{
		"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect},
		"state": {"s"}, "code_challenge": {challengeFor(randomString(32))},
		"code_challenge_method": {"S256"},
	}
	rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+q.Encode(), nil))
	to, _ := url.Parse(rec.Header().Get("Location"))
	cb := PathCallback + "?" + url.Values{"code": {"c"}, "state": {to.Query().Get("state")}}.Encode()
	rec = h.do(httptest.NewRequest("GET", cb, nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status %d, want 302 back to the client", rec.Code)
	}
	back, _ := url.Parse(rec.Header().Get("Location"))
	if got := back.Query().Get("error"); got != "server_error" {
		t.Errorf("error = %q, want server_error", got)
	}
}

func TestRegisterValidation(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name, body, wantErr string
	}{
		{"no redirect_uris", `{}`, "invalid_redirect_uri"},
		{"empty redirect_uris", `{"redirect_uris":[]}`, "invalid_redirect_uri"},
		{"http off loopback", `{"redirect_uris":["http://attacker.example/cb"]}`, "invalid_redirect_uri"},
		{"relative", `{"redirect_uris":["/cb"]}`, "invalid_redirect_uri"},
		{"custom scheme", `{"redirect_uris":["myapp://cb"]}`, "invalid_redirect_uri"},
		{"fragment", `{"redirect_uris":["https://c.example/cb#x"]}`, "invalid_redirect_uri"},
		{"bad auth method", `{"redirect_uris":["https://c.example/cb"],"token_endpoint_auth_method":"private_key_jwt"}`, "invalid_client_metadata"},
		{"bad grant", `{"redirect_uris":["https://c.example/cb"],"grant_types":["implicit"]}`, "invalid_client_metadata"},
		{"bad response type", `{"redirect_uris":["https://c.example/cb"],"response_types":["token"]}`, "invalid_client_metadata"},
		{"not json", `nope`, "invalid_client_metadata"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := h.do(httptest.NewRequest("POST", PathRegister, strings.NewReader(c.body)))
			if rec.Code == http.StatusCreated {
				t.Fatalf("registration was accepted: %s", rec.Body.String())
			}
			if got := oauthError(t, rec.Body.Bytes()); got != c.wantErr {
				t.Errorf("error = %q, want %q", got, c.wantErr)
			}
		})
	}
}

func TestRegisterAcceptsLoopbackHTTP(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:1234/cb", "http://localhost:1234/cb", "http://[::1]:1234/cb"} {
		if err := checkRedirectURI(u); err != nil {
			t.Errorf("checkRedirectURI(%q) = %v, want nil", u, err)
		}
	}
}

func TestRegisterCapsClients(t *testing.T) {
	h := newHarness(t)
	h.p.MaxClients = 1
	h.register(t, `{"redirect_uris":["https://a.example/cb"]}`)
	rec := h.do(httptest.NewRequest("POST", PathRegister, strings.NewReader(`{"redirect_uris":["https://b.example/cb"]}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 once the table is full", rec.Code)
	}
}

func TestMetadata(t *testing.T) {
	h := newHarness(t)
	rec := httptest.NewRecorder()
	h.p.Metadata(rec, httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	// The registration endpoint is the whole point: without it a hosted
	// client cannot sign in at all.
	if doc["registration_endpoint"] != "https://phial.example"+PathRegister {
		t.Errorf("registration_endpoint = %v", doc["registration_endpoint"])
	}
	// RFC 8414: the issuer has to be the server that serves this document,
	// or a strict client rejects it.
	if doc["issuer"] != "https://phial.example" {
		t.Errorf("issuer = %v, want phial itself", doc["issuer"])
	}
	if doc["authorization_endpoint"] != "https://phial.example"+PathAuthorize {
		t.Errorf("authorization_endpoint = %v", doc["authorization_endpoint"])
	}
	if doc["token_endpoint"] != "https://phial.example"+PathToken {
		t.Errorf("token_endpoint = %v", doc["token_endpoint"])
	}
	methods, _ := json.Marshal(doc["code_challenge_methods_supported"])
	if string(methods) != `["S256"]` {
		t.Errorf("code_challenge_methods_supported = %s, want S256 only", methods)
	}
}

func TestAdjustExpiry(t *testing.T) {
	cases := []struct {
		name string
		in   string
		age  time.Duration
		want string
	}{
		{"subtracts the wait", `{"access_token":"a","expires_in":3600}`, 30 * time.Second, `3570`},
		{"floors at one second", `{"expires_in":10}`, time.Hour, `1`},
		{"no expires_in", `{"access_token":"a"}`, time.Minute, ``},
		{"not json", `nonsense`, time.Minute, ``},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := adjustExpiry([]byte(c.in), c.age)
			var m map[string]any
			if err := json.Unmarshal(out, &m); err != nil {
				if c.name == "not json" {
					if string(out) != c.in {
						t.Errorf("a body that is not JSON must pass through unchanged, got %s", out)
					}
					return
				}
				t.Fatal(err)
			}
			v, ok := m["expires_in"]
			if c.want == "" {
				if ok {
					t.Errorf("expires_in = %v, want it absent", v)
				}
				return
			}
			if fmt.Sprint(int64(v.(float64))) != strings.TrimSpace(c.want) {
				t.Errorf("expires_in = %v, want %s", v, c.want)
			}
		})
	}
	// The subtraction itself, at a size that is visible.
	out := adjustExpiry([]byte(`{"expires_in":3600}`), 90*time.Second)
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	if int64(m["expires_in"].(float64)) != 3510 {
		t.Errorf("expires_in = %v, want 3510", m["expires_in"])
	}
}

func TestErrorOfHidesTheBody(t *testing.T) {
	got := errorOf([]byte(`{"error":"invalid_grant","error_description":"no","access_token":"secret-token"}`))
	if strings.Contains(got, "secret-token") {
		t.Errorf("errorOf leaked the token: %q", got)
	}
	if got != "invalid_grant no" {
		t.Errorf("errorOf = %q", got)
	}
}

func oauthError(t *testing.T, body []byte) string {
	t.Helper()
	var m struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("response is not an OAuth error: %s", body)
	}
	return m.Error
}
