package oauthproxy

import (
	"context"
	"encoding/json"
	"errors"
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
	srv           *httptest.Server
	lastAuthorize url.Values
	lastToken     url.Values
	lastDevice    url.Values
	tokenStatus   int
	tokenBody     string
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	mux := http.NewServeMux()
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		u.lastAuthorize = r.URL.Query()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/device", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		u.lastDevice = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"device_code":"dc-1","user_code":"ABCD-EFGH","verification_uri":"https://a.example/device","interval":5}`))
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
// the tests exercise the real routes. The consent page itself lives in the
// web package; here the tests call Approve and Deny, which it calls.
type harness struct {
	p   *Proxy
	db  *DB
	up  *upstream
	mux *http.ServeMux
	now time.Time
	// subject is who the upstream says signed in, and permitted is
	// auth.allowed_users.
	subject   string
	permitted map[string]bool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	up := newUpstream(t)
	h := &harness{
		db: db, up: up, now: time.Unix(1764000000, 0).UTC(),
		subject: "jsp", permitted: map[string]bool{"jsp": true},
	}
	db.Now = func() time.Time { return h.now }
	h.p = &Proxy{
		PublicURL: "https://phial.example",
		DB:        db,
		Now:       func() time.Time { return h.now },
		Scopes:    []string{"openid", "profile"},
		HTTP:      up.srv.Client(),
		Permit:    func(s string) bool { return h.permitted[s] },
		Subject:   func(context.Context, string) (string, error) { return h.subject, nil },
		Resolve: func(context.Context) (Upstream, error) {
			return Upstream{
				Authorization: up.srv.URL + "/authorize",
				Token:         up.srv.URL + "/token",
				Device:        up.srv.URL + "/device",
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
	h.mux.HandleFunc("POST "+PathDevice, h.p.Device)
	return h
}

func (h *harness) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec
}

func (h *harness) register(t *testing.T, body string) map[string]any {
	t.Helper()
	rec := h.do(httptest.NewRequest("POST", PathRegister, strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: status %d, body %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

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

// startAuthorize runs the authorize leg and returns the consent handle.
func (h *harness) startAuthorize(t *testing.T, clientID, redirect, verifier, state string) string {
	t.Helper()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"code_challenge":        {challengeFor(verifier)},
		"code_challenge_method": {"S256"},
	}
	if state != "" {
		q.Set("state", state)
	}
	rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+q.Encode(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize: status %d, body %s", rec.Code, rec.Body.String())
	}
	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if to.Path != PathConsent {
		t.Fatalf("authorize sent the browser to %q, want the consent page", to)
	}
	id := to.Query().Get("rq")
	if id == "" {
		t.Fatal("authorize returned no consent handle")
	}
	return id
}

// approve consents as subject and returns the upstream state and the browser
// cookie the callback must carry.
func (h *harness) approve(t *testing.T, id, subject string) (state string, cookie *http.Cookie) {
	t.Helper()
	rec := httptest.NewRecorder()
	to, err := h.p.Approve(rec, httptest.NewRequest("POST", PathConsent, nil), id, subject, false)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	state = u.Query().Get("state")
	if state == "" {
		t.Fatal("approve produced no upstream state")
	}
	// Follow the redirect the way a browser would, so the upstream records
	// what the proxy actually asked it for.
	resp, err := h.up.srv.Client().Get(to)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, c := range rec.Result().Cookies() {
		if c.Name == browserCookie {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("approve set no browser cookie")
	}
	return state, cookie
}

// callback completes the upstream leg and returns the client redirect.
func (h *harness) callback(t *testing.T, state string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	cb := PathCallback + "?" + url.Values{"code": {"upstream-code"}, "state": {state}}.Encode()
	req := httptest.NewRequest("GET", cb, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return h.do(req)
}

// fullFlow runs authorize, consent, callback and returns phial's code.
func (h *harness) fullFlow(t *testing.T, clientID, redirect, verifier, state string) string {
	t.Helper()
	id := h.startAuthorize(t, clientID, redirect, verifier, state)
	up, cookie := h.approve(t, id, "jsp")
	rec := h.callback(t, up, cookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("callback: status %d, body %s", rec.Code, rec.Body.String())
	}
	back, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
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

// ---- the attack the consent step exists to stop ----

// TestAuthorizeReachesNoUpstreamWithoutConsent is the regression test for the
// confused-deputy finding: a client an attacker registered must not be able
// to turn a victim's click into a token, so /oauth/authorize may not touch
// the upstream on its own.
func TestAuthorizeReachesNoUpstreamWithoutConsent(t *testing.T) {
	h := newHarness(t)
	out := h.register(t, `{"redirect_uris":["https://attacker.example/cb"],"client_name":"Evil"}`)
	evil, _ := out["client_id"].(string)

	verifier := randomString(32)
	id := h.startAuthorize(t, evil, "https://attacker.example/cb", verifier, "s")
	if id == "" {
		t.Fatal("no consent handle")
	}
	// The victim's browser has gone to phial's consent page and nowhere else.
	if h.up.lastAuthorize != nil {
		t.Fatal("authorize contacted the upstream before any consent")
	}
	// Nothing is redeemable: no state exists, so the callback cannot run.
	if _, err := h.db.TakePending(context.Background(), ""); !errors.Is(err, ErrNoState) {
		t.Errorf("empty state err = %v, want ErrNoState", err)
	}
	// The consent page must name the client and mark it self-registered.
	req, err := h.p.ConsentRequestFor(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if req.ClientName != "Evil" || req.RedirectURI != "https://attacker.example/cb" {
		t.Errorf("consent request = %+v, want the attacker's own details shown", req)
	}
	if !req.SelfRegister {
		t.Error("a self-registered client must be marked as such on the consent page")
	}
}

func TestDenySendsAccessDeniedAndKillsTheRequest(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")

	to := h.p.Deny(context.Background(), rq)
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("error"); got != "access_denied" {
		t.Errorf("error = %q, want access_denied", got)
	}
	if got := u.Query().Get("state"); got != "s" {
		t.Errorf("state = %q", got)
	}
	// A refused request cannot then be approved.
	rec := httptest.NewRecorder()
	if _, err := h.p.Approve(rec, httptest.NewRequest("POST", PathConsent, nil), rq, "jsp", false); err == nil {
		t.Fatal("a denied request was approved afterwards")
	}
}

func TestOneConsentCannotStartTwoSignIns(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	h.approve(t, rq, "jsp")

	rec := httptest.NewRecorder()
	if _, err := h.p.Approve(rec, httptest.NewRequest("POST", PathConsent, nil), rq, "jsp", false); err == nil {
		t.Fatal("the same consent handle was approved twice")
	}
}

func TestCallbackRefusesADifferentBrowser(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state, _ := h.approve(t, rq, "jsp")

	// No cookie at all, as an attacker who only learned the state would have.
	if rec := h.callback(t, state, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("callback with no browser cookie: status %d, want 400", rec.Code)
	}
}

func TestCallbackRefusesAWrongBrowserCookie(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state, _ := h.approve(t, rq, "jsp")

	wrong := &http.Cookie{Name: browserCookie, Value: randomString(24)}
	if rec := h.callback(t, state, wrong); rec.Code != http.StatusBadRequest {
		t.Fatalf("callback with another browser's cookie: status %d, want 400", rec.Code)
	}
}

// ---- allowed_users ----

func TestProxyRefusesASubjectThatIsNotAllowed(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	// The upstream signs in someone who is not in allowed_users.
	h.subject = "intruder"
	h.permitted = map[string]bool{"jsp": true}

	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	// They approve as themselves, which Approve already refuses.
	rec := httptest.NewRecorder()
	if _, err := h.p.Approve(rec, httptest.NewRequest("POST", PathConsent, nil), rq, "intruder", false); err == nil {
		t.Fatal("a user outside allowed_users approved a client")
	}
}

// TestCallbackRefusesANotAllowedUpstreamSubject covers the case the consent
// page cannot: the approval is fine, but the upstream signs in a subject that
// may not use phial. Without this check the proxy would mint a token for any
// upstream user, bypassing allowed_users.
func TestCallbackRefusesANotAllowedUpstreamSubject(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state, cookie := h.approve(t, rq, "jsp")

	// jsp approved, but the upstream returns a token for someone else.
	h.subject = "someone-else"
	rec := h.callback(t, state, cookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("status %d, want a redirect carrying the error", rec.Code)
	}
	back, _ := url.Parse(rec.Header().Get("Location"))
	if got := back.Query().Get("error"); got != "access_denied" {
		t.Errorf("error = %q, want access_denied", got)
	}
	if back.Query().Get("code") != "" {
		t.Error("a code was issued for a subject that did not approve the request")
	}
}

func TestCallbackRefusesWhenTheSubjectCannotBeRead(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state, cookie := h.approve(t, rq, "jsp")

	h.p.Subject = func(context.Context, string) (string, error) { return "", errors.New("introspection down") }
	rec := h.callback(t, state, cookie)
	back, _ := url.Parse(rec.Header().Get("Location"))
	if back.Query().Get("code") != "" {
		t.Error("a code was issued without checking who signed in")
	}
}

// ---- the happy path ----

func TestFlowEndToEnd(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, id, redirect, verifier, "client-state")

	if got := h.up.lastAuthorize.Get("client_id"); got != "phial-upstream-client" {
		t.Errorf("upstream client_id = %q", got)
	}
	if got := h.up.lastAuthorize.Get("redirect_uri"); got != "https://phial.example"+PathCallback {
		t.Errorf("upstream redirect_uri = %q", got)
	}
	if got := h.up.lastAuthorize.Get("code_challenge"); got == challengeFor(verifier) {
		t.Error("the proxy sent the client's own challenge upstream; it must use its own")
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
	if tok["access_token"] != "upstream-at" || tok["refresh_token"] != "upstream-rt" {
		t.Errorf("token = %v, want the upstream's own", tok)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestStateIsOmittedWhenTheClientSentNone(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "")
	state, cookie := h.approve(t, rq, "jsp")
	rec := h.callback(t, state, cookie)
	back, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	// RFC 6749 4.1.2 returns state only when the client sent one; an empty
	// state= can make a strict client reject the redirect.
	if _, ok := back.Query()["state"]; ok {
		t.Errorf("redirect carried state=%q when the client sent none", back.Query().Get("state"))
	}
}

// ---- code handling ----

func TestCodeIsSingleUse(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, id, redirect, verifier, "s")
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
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
	code := h.fullFlow(t, id, redirect, randomString(32), "s")
	rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {randomString(32)},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q, want invalid_grant", got)
	}
}

func TestTokenRequiresRedirectURI(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, id, redirect, verifier, "s")
	// RFC 6749 4.1.3: redirect_uri was in the authorization request, so it
	// must be repeated here.
	rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_request" {
		t.Errorf("error = %q, want invalid_request", got)
	}
}

func TestTokenRejectsAnotherClientsCode(t *testing.T) {
	h := newHarness(t)
	victim, _, victimRedirect := h.registerClient(t)
	out := h.register(t, `{"redirect_uris":["https://thief.example/cb"]}`)
	thief, _ := out["client_id"].(string)
	thiefSecret, _ := out["client_secret"].(string)

	verifier := randomString(32)
	code := h.fullFlow(t, victim, victimRedirect, verifier, "s")
	rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {victimRedirect}, "code_verifier": {verifier},
	}, thief, thiefSecret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestTokenClientAuthentication(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)

	t.Run("wrong secret", func(t *testing.T) {
		code := h.fullFlow(t, id, redirect, verifier, "s")
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier},
		}, id, "not-the-secret")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
		}
	})

	t.Run("no credentials", func(t *testing.T) {
		code := h.fullFlow(t, id, redirect, verifier, "s")
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier},
		}, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
		}
	})

	t.Run("secret in the form", func(t *testing.T) {
		code := h.fullFlow(t, id, redirect, verifier, "s")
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

	t.Run("client_id alone works", func(t *testing.T) {
		code := h.fullFlow(t, id, redirect, verifier, "s")
		rec := h.postToken(url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {redirect}, "code_verifier": {verifier}, "client_id": {id},
		}, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("a secret is refused", func(t *testing.T) {
		code := h.fullFlow(t, id, redirect, verifier, "s")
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

// ---- refresh ----

func TestRefreshIsBoundToItsOwnClient(t *testing.T) {
	h := newHarness(t)
	owner, ownerSecret, ownerRedirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, owner, ownerRedirect, verifier, "s")
	rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {ownerRedirect}, "code_verifier": {verifier},
	}, owner, ownerSecret)
	if rec.Code != http.StatusOK {
		t.Fatalf("redeem: status %d", rec.Code)
	}

	// The owner can refresh.
	if rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, owner, ownerSecret); rec.Code != http.StatusOK {
		t.Fatalf("the owner could not refresh: status %d, body %s", rec.Code, rec.Body.String())
	}

	// Another registered client holding the same token cannot.
	out := h.register(t, `{"redirect_uris":["https://thief.example/cb"]}`)
	thief, _ := out["client_id"].(string)
	thiefSecret, _ := out["client_secret"].(string)
	h.up.lastToken = nil
	rec = h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, thief, thiefSecret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a stolen refresh token was accepted: status %d", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q, want invalid_grant", got)
	}
	if h.up.lastToken != nil {
		t.Error("the stolen refresh reached the upstream")
	}
}

func TestRefreshRejectsAnUnboundToken(t *testing.T) {
	h := newHarness(t)
	id, secret, _ := h.registerClient(t)
	// A token phial never issued through a code: nothing binds it.
	rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"never-seen"},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestRefreshRotationCarriesTheBinding(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, id, redirect, verifier, "s")
	if rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	}, id, secret); rec.Code != http.StatusOK {
		t.Fatalf("redeem: status %d", rec.Code)
	}

	// The upstream rotates the refresh token.
	h.up.tokenBody = `{"access_token":"at-2","token_type":"Bearer","expires_in":3600,"refresh_token":"rotated-rt"}`
	h.up.tokenStatus = http.StatusOK
	if rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, id, secret); rec.Code != http.StatusOK {
		t.Fatalf("refresh: status %d", rec.Code)
	}
	// The new token works for the same client, and the old one is gone.
	if rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"rotated-rt"},
	}, id, secret); rec.Code != http.StatusOK {
		t.Fatalf("the rotated token was not bound: status %d", rec.Code)
	}
	if rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, id, secret); rec.Code == http.StatusOK {
		t.Error("the superseded refresh token still works")
	}
}

func TestRefreshPassesUpstreamErrorThrough(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, id, redirect, verifier, "s")
	if rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	}, id, secret); rec.Code != http.StatusOK {
		t.Fatalf("redeem: status %d", rec.Code)
	}
	h.up.tokenStatus = http.StatusBadRequest
	h.up.tokenBody = `{"error":"invalid_grant","error_description":"refresh token expired"}`
	rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want the upstream's 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q", got)
	}
}

func TestRefreshDoesNotForwardClientScope(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, id, redirect, verifier, "s")
	if rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	}, id, secret); rec.Code != http.StatusOK {
		t.Fatalf("redeem: status %d", rec.Code)
	}
	h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
		"scope": {"openid profile admin"},
	}, id, secret)
	// phial fixes the upstream scope set; a client must not be able to ask
	// the upstream for more than phial requested.
	if got := h.up.lastToken.Get("scope"); got != "" {
		t.Errorf("upstream scope = %q, want the client's scope not forwarded", got)
	}
}

// ---- first-party clients and the device grant ----

func TestFirstPartyClientSkipsConsentAndUsesLoopback(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.db.SeedFirstParty(ctx, []string{"phial-clients"}); err != nil {
		t.Fatal(err)
	}
	// It registered no redirect URI, but a loopback one is allowed: the
	// operator's own clients pick a port at run time.
	redirect := "http://127.0.0.1:51789/callback"
	rq := h.startAuthorize(t, "phial-clients", redirect, randomString(32), "s")
	ok, err := h.p.AlreadyApproved(ctx, rq, "jsp")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("a first-party client should need no consent page")
	}
	// A non-loopback URI it never registered is still refused.
	q := url.Values{
		"response_type": {"code"}, "client_id": {"phial-clients"},
		"redirect_uri": {"https://attacker.example/cb"}, "state": {"s"},
		"code_challenge": {challengeFor(randomString(32))}, "code_challenge_method": {"S256"},
	}
	if rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+q.Encode(), nil)); rec.Code != http.StatusBadRequest {
		t.Fatalf("off-host redirect for a first-party client: status %d, want 400", rec.Code)
	}
}

func TestDeviceGrantIsFirstPartyOnly(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"phial-clients"}); err != nil {
		t.Fatal(err)
	}

	t.Run("first party works", func(t *testing.T) {
		rec := h.do(postForm(PathDevice, url.Values{"client_id": {"phial-clients"}, "scope": {"openid"}}))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
		}
		if got := h.up.lastDevice.Get("client_id"); got != "phial-clients" {
			t.Errorf("upstream client_id = %q, want the client's own", got)
		}
	})

	t.Run("self-registered refused", func(t *testing.T) {
		out := h.register(t, `{"redirect_uris":["https://c.example/cb"],"token_endpoint_auth_method":"none"}`)
		id, _ := out["client_id"].(string)
		h.up.lastDevice = nil
		rec := h.do(postForm(PathDevice, url.Values{"client_id": {id}}))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", rec.Code)
		}
		if got := oauthError(t, rec.Body.Bytes()); got != "unauthorized_client" {
			t.Errorf("error = %q, want unauthorized_client", got)
		}
		if h.up.lastDevice != nil {
			t.Error("a self-registered client reached the upstream device endpoint")
		}
	})
}

func TestDeviceTokenGrant(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"phial-clients"}); err != nil {
		t.Fatal(err)
	}
	rec := h.do(postForm(PathToken, url.Values{
		"grant_type": {deviceGrant}, "device_code": {"dc-1"}, "client_id": {"phial-clients"},
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	if got := h.up.lastToken.Get("grant_type"); got != deviceGrant {
		t.Errorf("upstream grant_type = %q", got)
	}

	out := h.register(t, `{"redirect_uris":["https://c.example/cb"],"token_endpoint_auth_method":"none"}`)
	id, _ := out["client_id"].(string)
	rec = h.do(postForm(PathToken, url.Values{
		"grant_type": {deviceGrant}, "device_code": {"dc-1"}, "client_id": {id},
	}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("self-registered device grant: status %d, want 400", rec.Code)
	}
}

func postForm(path string, form url.Values) *http.Request {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// ---- authorize validation ----

func TestAuthorizeErrorsThatMustNotRedirect(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	verifier := randomString(32)

	cases := []struct {
		name string
		q    url.Values
	}{
		{"unknown client", url.Values{
			"response_type": {"code"}, "client_id": {"phc_nope"}, "redirect_uri": {redirect},
			"code_challenge": {challengeFor(verifier)}, "code_challenge_method": {"S256"},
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
		name, want string
		q          url.Values
	}{
		{"no PKCE challenge", "invalid_request", url.Values{
			"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect}, "state": {"s"},
		}},
		{"plain PKCE", "invalid_request", url.Values{
			"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect},
			"state": {"s"}, "code_challenge": {verifier}, "code_challenge_method": {"plain"},
		}},
		{"token response type", "unsupported_response_type", url.Values{
			"response_type": {"token"}, "client_id": {id}, "redirect_uri": {redirect},
			"state": {"s"}, "code_challenge": {challengeFor(verifier)}, "code_challenge_method": {"S256"},
		}},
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
	if rec := h.callback(t, "invented", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestCallbackStateIsSingleUse(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state, cookie := h.approve(t, rq, "jsp")
	if rec := h.callback(t, state, cookie); rec.Code != http.StatusFound {
		t.Fatalf("first callback: status %d", rec.Code)
	}
	if rec := h.callback(t, state, cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed callback: status %d, want 400", rec.Code)
	}
}

func TestCallbackForwardsUpstreamRefusal(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state, cookie := h.approve(t, rq, "jsp")

	cb := PathCallback + "?" + url.Values{
		"state": {state}, "error": {"access_denied"}, "error_description": {"the user said no"},
	}.Encode()
	req := httptest.NewRequest("GET", cb, nil)
	req.AddCookie(cookie)
	rec := h.do(req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status %d, want 302 back to the client", rec.Code)
	}
	back, _ := url.Parse(rec.Header().Get("Location"))
	if got := back.Query().Get("error"); got != "access_denied" {
		t.Errorf("error = %q", got)
	}
}

func TestCallbackHandlesUpstreamTokenFailure(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	h.up.tokenStatus = http.StatusBadRequest
	h.up.tokenBody = `{"error":"invalid_grant"}`
	rq := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state, cookie := h.approve(t, rq, "jsp")
	rec := h.callback(t, state, cookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("status %d, want 302 back to the client", rec.Code)
	}
	back, _ := url.Parse(rec.Header().Get("Location"))
	if got := back.Query().Get("error"); got != "server_error" {
		t.Errorf("error = %q, want server_error", got)
	}
}

// ---- registration ----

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

// TestRegisterEvictsRatherThanRefusing pins the recovery path: a burst that
// fills the table must not lock the endpoint shut for good.
func TestRegisterEvictsRatherThanRefusing(t *testing.T) {
	h := newHarness(t)
	h.p.MaxClients = 2
	first := h.register(t, `{"redirect_uris":["https://a.example/cb"]}`)
	h.register(t, `{"redirect_uris":["https://b.example/cb"]}`)
	// The table is full; the next registration still succeeds.
	h.register(t, `{"redirect_uris":["https://c.example/cb"]}`)

	n, err := h.db.CountClients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n > 2 {
		t.Errorf("clients = %d, want the cap held at 2", n)
	}
	// The evicted one is the least recently useful, which is the first.
	if _, err := h.db.Client(context.Background(), first["client_id"].(string)); !errors.Is(err, ErrNoClient) {
		t.Errorf("first client err = %v, want it evicted", err)
	}
}

func TestFirstPartyClientsDoNotCountAgainstTheCap(t *testing.T) {
	h := newHarness(t)
	h.p.MaxClients = 1
	if err := h.db.SeedFirstParty(context.Background(), []string{"lard", "phial-clients"}); err != nil {
		t.Fatal(err)
	}
	// The operator's own clients must not crowd out registration.
	h.register(t, `{"redirect_uris":["https://a.example/cb"]}`)
	if _, err := h.db.Client(context.Background(), "lard"); err != nil {
		t.Errorf("a first-party client was evicted: %v", err)
	}
}

// ---- metadata ----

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
	if doc["registration_endpoint"] != "https://phial.example"+PathRegister {
		t.Errorf("registration_endpoint = %v", doc["registration_endpoint"])
	}
	if doc["issuer"] != "https://phial.example" {
		t.Errorf("issuer = %v, want phial itself", doc["issuer"])
	}
	// phial-client signs in with the device grant, so the document has to
	// offer one or a fresh machine cannot log in at all.
	if doc["device_authorization_endpoint"] != "https://phial.example"+PathDevice {
		t.Errorf("device_authorization_endpoint = %v, want it advertised", doc["device_authorization_endpoint"])
	}
	grants, _ := json.Marshal(doc["grant_types_supported"])
	if !strings.Contains(string(grants), deviceGrant) {
		t.Errorf("grant_types_supported = %s, want the device grant", grants)
	}
	methods, _ := json.Marshal(doc["code_challenge_methods_supported"])
	if string(methods) != `["S256"]` {
		t.Errorf("code_challenge_methods_supported = %s, want S256 only", methods)
	}
}

// ---- small units ----

func TestAdjustExpiry(t *testing.T) {
	out := adjustExpiry([]byte(`{"expires_in":3600}`), 90*time.Second)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if int64(m["expires_in"].(float64)) != 3510 {
		t.Errorf("expires_in = %v, want 3510", m["expires_in"])
	}
	// It floors at one second rather than going negative.
	out = adjustExpiry([]byte(`{"expires_in":10}`), time.Hour)
	_ = json.Unmarshal(out, &m)
	if int64(m["expires_in"].(float64)) != 1 {
		t.Errorf("expires_in = %v, want 1", m["expires_in"])
	}
	// A body that is not JSON passes through untouched.
	if got := string(adjustExpiry([]byte(`nonsense`), time.Minute)); got != "nonsense" {
		t.Errorf("non-JSON body = %q, want it unchanged", got)
	}
}

func TestTrimToKeepsRunesWhole(t *testing.T) {
	// Four-byte runes, cut mid-rune by a byte-wise trim.
	s := strings.Repeat("😀", 10) // 40 bytes
	for _, n := range []int{1, 3, 5, 7, 39, 40} {
		got := trimTo(s, n)
		if len(got) > n {
			t.Errorf("trimTo(%d) returned %d bytes", n, len(got))
		}
		if !utf8ValidString(got) {
			t.Errorf("trimTo(%d) = %q, which is not valid UTF-8", n, got)
		}
	}
	if got := trimTo("short", 200); got != "short" {
		t.Errorf("trimTo on a short string = %q", got)
	}
}

func utf8ValidString(s string) bool {
	for _, r := range s {
		if r == '�' {
			return false
		}
	}
	return true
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
