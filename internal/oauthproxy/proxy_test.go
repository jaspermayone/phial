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

// upstream is a stand-in for Authentik.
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
		_, _ = w.Write([]byte(`{"device_code":"dc-1","user_code":"ABCD","verification_uri":"https://a.example/d","interval":5}`))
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

type harness struct {
	p         *Proxy
	db        *DB
	up        *upstream
	mux       *http.ServeMux
	now       time.Time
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
		// phial's own upstream client and its secret, from config rather
		// than from discovery: authenticating a client must not depend on a
		// network call that can fail open.
		ConfidentialID:     "lard",
		ConfidentialSecret: "lard-secret",
		Resolve: func(context.Context) (Upstream, error) {
			return Upstream{
				Authorization: up.srv.URL + "/authorize",
				Token:         up.srv.URL + "/token",
				Device:        up.srv.URL + "/device",
				ClientID:      "lard",
				ClientSecret:  "lard-secret",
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

func (h *harness) do(req *http.Request, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec
}

func cookieFrom(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == browserCookie {
			return c
		}
	}
	return nil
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

// startAuthorize runs the authorize leg and returns the consent handle plus
// the browser cookie the request is now pinned to.
func (h *harness) startAuthorize(t *testing.T, clientID, redirect, verifier, state string) (string, *http.Cookie) {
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
	ck := cookieFrom(rec)
	if ck == nil {
		t.Fatal("authorize set no browser cookie, so the request is not pinned")
	}
	return id, ck
}

// approve consents and follows the local continue hop to the upstream.
func (h *harness) approve(t *testing.T, id, subject string, ck *http.Cookie) string {
	t.Helper()
	req := httptest.NewRequest("POST", PathConsent, nil)
	if ck != nil {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	upURL, err := h.p.Approve(rec, req, id, subject)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	u, err := url.Parse(upURL)
	if err != nil {
		t.Fatal(err)
	}
	state := u.Query().Get("state")
	if state == "" {
		t.Fatal("no upstream state")
	}
	resp, err := h.up.srv.Client().Get(upURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return state
}

func (h *harness) callback(t *testing.T, state string, ck *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	cb := PathCallback + "?" + url.Values{"code": {"upstream-code"}, "state": {state}}.Encode()
	return h.do(httptest.NewRequest("GET", cb, nil), ck)
}

func (h *harness) fullFlow(t *testing.T, clientID, redirect, verifier, state string) string {
	t.Helper()
	id, ck := h.startAuthorize(t, clientID, redirect, verifier, state)
	up := h.approve(t, id, "jsp", ck)
	rec := h.callback(t, up, ck)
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

// ---- the attacks the consent step exists to stop ----

// TestAuthorizeReachesNoUpstreamWithoutConsent is the regression test for the
// original confused-deputy finding.
func TestAuthorizeReachesNoUpstreamWithoutConsent(t *testing.T) {
	h := newHarness(t)
	out := h.register(t, `{"redirect_uris":["https://attacker.example/cb"],"client_name":"Evil"}`)
	evil, _ := out["client_id"].(string)

	id, ck := h.startAuthorize(t, evil, "https://attacker.example/cb", randomString(32), "s")
	if h.up.lastAuthorize != nil {
		t.Fatal("authorize contacted the upstream before any consent")
	}
	req := httptest.NewRequest("GET", PathConsent, nil)
	req.AddCookie(ck)
	cr, err := h.p.ConsentRequestFor(httptest.NewRecorder(), req, id)
	if err != nil {
		t.Fatal(err)
	}
	if cr.ClientName != "Evil" || cr.RedirectURI != "https://attacker.example/cb" || !cr.SelfRegister {
		t.Errorf("consent request = %+v, want the attacker's own details and the warning", cr)
	}
}

// TestRequestIsPinnedToTheBrowserThatStartedIt is the regression test for the
// round 2 finding: the pin used to be applied at approval, which proved only
// that the approving browser finished. A handle created elsewhere could then
// be approved in the user's browser, which is how a local process could mint
// tokens with no consent page.
func TestRequestIsPinnedToTheBrowserThatStartedIt(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	// The attacker creates the request and keeps its cookie.
	handle, attackerCookie := h.startAuthorize(t, id, redirect, randomString(32), "s")

	// The victim's browser has a different cookie, or none at all.
	victim := &http.Cookie{Name: browserCookie, Value: randomString(24)}
	for _, ck := range []*http.Cookie{nil, victim} {
		req := httptest.NewRequest("GET", PathConsent, nil)
		if ck != nil {
			req.AddCookie(ck)
		}
		if _, err := h.p.ConsentRequestFor(httptest.NewRecorder(), req, handle); !errors.Is(err, ErrNotYours) {
			t.Errorf("ConsentRequestFor with another browser = %v, want ErrNotYours", err)
		}
		prec := httptest.NewRecorder()
		preq := httptest.NewRequest("POST", PathConsent, nil)
		if ck != nil {
			preq.AddCookie(ck)
		}
		if _, err := h.p.Approve(prec, preq, handle, "jsp"); err == nil {
			t.Fatal("a request started in another browser was approved")
		}
	}
	// The browser that started it still works, so the pin is not just broken.
	if _, err := h.p.Approve(httptest.NewRecorder(), withCookie(httptest.NewRequest("POST", PathConsent, nil), attackerCookie), handle, "jsp"); err != nil {
		t.Fatalf("the originating browser could not approve: %v", err)
	}
}

func withCookie(r *http.Request, c *http.Cookie) *http.Request {
	if c != nil {
		r.AddCookie(c)
	}
	return r
}

// TestNoClientSkipsConsent pins the rule that replaced the exemptions: there
// is no remembered approval and no first-party shortcut, so every sign-in
// goes through the page.
func TestNoClientSkipsConsent(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"lard", "phial-clients"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"lard", "phial-clients"} {
		rq, ck := h.startAuthorize(t, id, "http://127.0.0.1:51789/cb", randomString(32), "s")
		if h.up.lastAuthorize != nil {
			t.Fatalf("%s reached the upstream with no consent", id)
		}
		// The page is rendered for it, warning or not.
		cr, err := h.p.ConsentRequestFor(httptest.NewRecorder(), withCookie(httptest.NewRequest("GET", PathConsent, nil), ck), rq)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if cr.SelfRegister {
			t.Errorf("%s is configured, so it should carry no self-registered warning", id)
		}
		h.up.lastAuthorize = nil
	}
}

func TestDenyKillsTheRequest(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")

	to := h.p.Deny(httptest.NewRecorder(), withCookie(httptest.NewRequest("POST", PathConsent, nil), ck), rq)
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("error"); got != "access_denied" {
		t.Errorf("error = %q, want access_denied", got)
	}
	if _, err := h.p.Approve(httptest.NewRecorder(), withCookie(httptest.NewRequest("POST", PathConsent, nil), ck), rq, "jsp"); err == nil {
		t.Fatal("a denied request was approved afterwards")
	}
}

func TestOneConsentCannotStartTwoSignIns(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	h.approve(t, rq, "jsp", ck)
	if _, err := h.p.Approve(httptest.NewRecorder(), withCookie(httptest.NewRequest("POST", PathConsent, nil), ck), rq, "jsp"); err == nil {
		t.Fatal("the same consent handle was approved twice")
	}
}

func TestCallbackRefusesADifferentBrowser(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state := h.approve(t, rq, "jsp", ck)

	for _, bad := range []*http.Cookie{nil, {Name: browserCookie, Value: randomString(24)}} {
		if rec := h.callback(t, state, bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("callback with a wrong browser: status %d, want 400", rec.Code)
		}
	}
}

// ---- allowed_users ----

func TestApproveRefusesASubjectThatIsNotAllowed(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	if _, err := h.p.Approve(httptest.NewRecorder(), withCookie(httptest.NewRequest("POST", PathConsent, nil), ck), rq, "intruder"); err == nil {
		t.Fatal("a user outside allowed_users approved a client")
	}
}

func TestCallbackRefusesANotAllowedUpstreamSubject(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state := h.approve(t, rq, "jsp", ck)

	h.subject = "someone-else" // the upstream signs in another user
	rec := h.callback(t, state, ck)
	back, _ := url.Parse(rec.Header().Get("Location"))
	if got := back.Query().Get("error"); got != "access_denied" {
		t.Errorf("error = %q, want access_denied", got)
	}
	if back.Query().Get("code") != "" {
		t.Error("a code was issued for a subject that did not approve the request")
	}
}

// ---- first-party clients authenticate ----

// TestFirstPartyUpstreamClientNeedsItsSecret is the regression test for the
// round 2 finding that a first-party id skipped client authentication
// altogether. The id is not a secret: it is logged and documented.
func TestFirstPartyUpstreamClientNeedsItsSecret(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.db.SeedFirstParty(ctx, []string{"lard"}); err != nil {
		t.Fatal(err)
	}
	redirect := "http://127.0.0.1:51789/cb"
	verifier := randomString(32)
	code := h.fullFlow(t, "lard", redirect, verifier, "s")

	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	}
	// No secret, and a wrong secret, are both refused.
	if rec := h.postToken(form, "lard", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no secret: status %d, want 401", rec.Code)
	}
	if rec := h.postToken(form, "lard", "guessed"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret: status %d, want 401", rec.Code)
	}
	if rec := h.postToken(form, "lard", "lard-secret"); rec.Code != http.StatusOK {
		t.Fatalf("the real secret was refused: status %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestFirstPartyPublicClientUsesPKCE(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"phial-clients"}); err != nil {
		t.Fatal(err)
	}
	redirect := "http://127.0.0.1:51790/cb"
	verifier := randomString(32)
	code := h.fullFlow(t, "phial-clients", redirect, verifier, "s")
	rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier}, "client_id": {"phial-clients"},
	}, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestFirstPartyRedirectStillLoopbackOnly(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"lard"}); err != nil {
		t.Fatal(err)
	}
	q := url.Values{
		"response_type": {"code"}, "client_id": {"lard"},
		"redirect_uri": {"https://attacker.example/cb"}, "state": {"s"},
		"code_challenge": {challengeFor(randomString(32))}, "code_challenge_method": {"S256"},
	}
	if rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+q.Encode(), nil)); rec.Code != http.StatusBadRequest {
		t.Fatalf("off-host redirect for a first-party client: status %d, want 400", rec.Code)
	}
}

// ---- the device grant ----

func TestDeviceGrantIsFirstPartyOnly(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"phial-clients"}); err != nil {
		t.Fatal(err)
	}
	if rec := h.do(postForm(PathDevice, url.Values{"client_id": {"phial-clients"}, "scope": {"openid"}})); rec.Code != http.StatusOK {
		t.Fatalf("first party: status %d, body %s", rec.Code, rec.Body.String())
	}
	if got := h.up.lastDevice.Get("client_id"); got != "phial-clients" {
		t.Errorf("upstream client_id = %q, want the client's own", got)
	}

	out := h.register(t, `{"redirect_uris":["https://c.example/cb"],"token_endpoint_auth_method":"none"}`)
	id, _ := out["client_id"].(string)
	h.up.lastDevice = nil
	rec := h.do(postForm(PathDevice, url.Values{"client_id": {id}}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("self-registered: status %d, want 400", rec.Code)
	}
	if h.up.lastDevice != nil {
		t.Error("a self-registered client reached the upstream device endpoint")
	}
}

// TestDeviceGrantEnforcesAllowedUsers is the regression test for the round 2
// finding that the device path ran no allowed_users check, so any upstream
// user who knew a configured client id could mint a refreshable token.
func TestDeviceGrantEnforcesAllowedUsers(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"phial-clients"}); err != nil {
		t.Fatal(err)
	}
	h.subject = "intruder"
	rec := h.do(postForm(PathToken, url.Values{
		"grant_type": {deviceGrant}, "device_code": {"dc-1"}, "client_id": {"phial-clients"},
	}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403 for a user outside allowed_users", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "upstream-at") {
		t.Fatal("the device grant returned a token to a user who is not allowed")
	}
}

func TestDeviceGrantBindsItsRefreshToken(t *testing.T) {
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
	// Without the binding, the next refresh would be refused as unbound,
	// so a device login worked once and never refreshed.
	rec = h.do(postForm(PathToken, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"}, "client_id": {"phial-clients"},
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh after a device login: status %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestDeviceGrantPassesPollingErrorsThrough(t *testing.T) {
	h := newHarness(t)
	if err := h.db.SeedFirstParty(context.Background(), []string{"phial-clients"}); err != nil {
		t.Fatal(err)
	}
	h.up.tokenStatus = http.StatusBadRequest
	h.up.tokenBody = `{"error":"authorization_pending"}`
	rec := h.do(postForm(PathToken, url.Values{
		"grant_type": {deviceGrant}, "device_code": {"dc-1"}, "client_id": {"phial-clients"},
	}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want the upstream's own 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "authorization_pending" {
		t.Errorf("error = %q, want authorization_pending so the client keeps polling", got)
	}
}

func postForm(path string, form url.Values) *http.Request {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// ---- the happy path and code handling ----

func TestFlowEndToEnd(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, id, redirect, verifier, "client-state")

	if got := h.up.lastAuthorize.Get("client_id"); got != "lard" {
		t.Errorf("upstream client_id = %q", got)
	}
	if got := h.up.lastAuthorize.Get("code_challenge"); got == challengeFor(verifier) {
		t.Error("the proxy sent the client's own challenge upstream")
	}
	rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	}, id, secret)
	if rec.Code != http.StatusOK {
		t.Fatalf("token: status %d, body %s", rec.Code, rec.Body.String())
	}
	var tok map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &tok)
	if tok["access_token"] != "upstream-at" || tok["refresh_token"] != "upstream-rt" {
		t.Errorf("token = %v, want the upstream's own", tok)
	}
}

func TestStateIsOmittedWhenTheClientSentNone(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "")
	state := h.approve(t, rq, "jsp", ck)
	rec := h.callback(t, state, ck)
	back, _ := url.Parse(rec.Header().Get("Location"))
	if _, ok := back.Query()["state"]; ok {
		t.Errorf("redirect carried state=%q when the client sent none", back.Query().Get("state"))
	}
}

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
	if rec := h.postToken(form, id, secret); rec.Code != http.StatusBadRequest {
		t.Fatalf("second redemption: status %d, want 400", rec.Code)
	}
}

func TestTokenRejectsWrongVerifierAndMissingRedirect(t *testing.T) {
	h := newHarness(t)
	id, secret, redirect := h.registerClient(t)
	verifier := randomString(32)

	code := h.fullFlow(t, id, redirect, verifier, "s")
	if rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {randomString(32)},
	}, id, secret); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong verifier: status %d, want 400", rec.Code)
	}

	code = h.fullFlow(t, id, redirect, verifier, "s")
	if rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
	}, id, secret); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing redirect_uri: status %d, want 400", rec.Code)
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
	if rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {victimRedirect}, "code_verifier": {verifier},
	}, thief, thiefSecret); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

// ---- refresh ----

func TestRefreshIsBoundToItsOwnClient(t *testing.T) {
	h := newHarness(t)
	owner, ownerSecret, ownerRedirect := h.registerClient(t)
	verifier := randomString(32)
	code := h.fullFlow(t, owner, ownerRedirect, verifier, "s")
	if rec := h.postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {ownerRedirect}, "code_verifier": {verifier},
	}, owner, ownerSecret); rec.Code != http.StatusOK {
		t.Fatalf("redeem: status %d", rec.Code)
	}
	if rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, owner, ownerSecret); rec.Code != http.StatusOK {
		t.Fatalf("the owner could not refresh: status %d", rec.Code)
	}

	out := h.register(t, `{"redirect_uris":["https://thief.example/cb"]}`)
	thief, _ := out["client_id"].(string)
	thiefSecret, _ := out["client_secret"].(string)
	h.up.lastToken = nil
	rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, thief, thiefSecret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a stolen refresh token was accepted: status %d", rec.Code)
	}
	if h.up.lastToken != nil {
		t.Error("the stolen refresh reached the upstream")
	}
}

// TestRefreshFailsClosedWhenItCannotRecordTheBinding is the regression test
// for the round 2 finding that a failed rebind still dropped the old binding.
// The rule now is that no token is handed out that the server cannot track:
// the client would discard the one that still works and be unable to refresh
// again. The earlier version of this test asserted nothing at all, which the
// council caught.
func TestRefreshFailsClosedWhenItCannotRecordTheBinding(t *testing.T) {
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
	// With the store unavailable every binding write fails.
	h.db.Close()
	rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, id, secret)
	if rec.Code == http.StatusOK {
		t.Fatalf("status 200: a token was returned that the server cannot track")
	}
	if strings.Contains(rec.Body.String(), "access_token") {
		t.Error("the response carried a token despite the failure")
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
	h.up.tokenBody = `{"access_token":"at-2","token_type":"Bearer","expires_in":3600,"refresh_token":"rotated-rt"}`
	h.up.tokenStatus = http.StatusOK
	if rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"upstream-rt"},
	}, id, secret); rec.Code != http.StatusOK {
		t.Fatalf("refresh: status %d", rec.Code)
	}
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
	if got := h.up.lastToken.Get("scope"); got != "" {
		t.Errorf("upstream scope = %q, want the client's scope not forwarded", got)
	}
}

// ---- registration ----

func TestRegisterValidation(t *testing.T) {
	h := newHarness(t)
	cases := []struct{ name, body, wantErr string }{
		{"no redirect_uris", `{}`, "invalid_redirect_uri"},
		{"http off loopback", `{"redirect_uris":["http://attacker.example/cb"]}`, "invalid_redirect_uri"},
		{"relative", `{"redirect_uris":["/cb"]}`, "invalid_redirect_uri"},
		{"custom scheme", `{"redirect_uris":["myapp://cb"]}`, "invalid_redirect_uri"},
		{"fragment", `{"redirect_uris":["https://c.example/cb#x"]}`, "invalid_redirect_uri"},
		{"bad auth method", `{"redirect_uris":["https://c.example/cb"],"token_endpoint_auth_method":"private_key_jwt"}`, "invalid_client_metadata"},
		{"bad grant", `{"redirect_uris":["https://c.example/cb"],"grant_types":["implicit"]}`, "invalid_client_metadata"},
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

func TestRegisterEvictsRatherThanRefusing(t *testing.T) {
	h := newHarness(t)
	h.p.MaxClients = 2
	first := h.register(t, `{"redirect_uris":["https://a.example/cb"]}`)
	h.register(t, `{"redirect_uris":["https://b.example/cb"]}`)
	// Nothing young is evictable, so age the table past one request lifetime.
	h.now = h.now.Add(requestTTL + time.Minute)
	h.register(t, `{"redirect_uris":["https://c.example/cb"]}`)

	n, err := h.db.CountClients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n > 2 {
		t.Errorf("clients = %d, want the cap held", n)
	}
	if _, err := h.db.Client(context.Background(), first["client_id"].(string)); !errors.Is(err, ErrNoClient) {
		t.Errorf("first client err = %v, want it evicted", err)
	}
}

// TestEvictionSparesAClientMidFlow is the regression test for the round 2
// finding that a registration flood evicted real users' clients out from
// under their own sign-in.
func TestEvictionSparesAClientMidFlow(t *testing.T) {
	h := newHarness(t)
	h.p.MaxClients = 3
	// Two clients old enough to be evictable.
	h.register(t, `{"redirect_uris":["https://old1.example/cb"]}`)
	h.register(t, `{"redirect_uris":["https://old2.example/cb"]}`)
	h.now = h.now.Add(requestTTL + time.Minute)

	// The victim registers and is mid sign-in: approved, waiting on the
	// provider. The clock does not move again, or its own approval would
	// expire and the test would prove nothing.
	victim, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, victim, redirect, randomString(32), "s")
	h.approve(t, rq, "jsp", ck)

	// A registration that has to make room must take one of the old ones.
	h.register(t, `{"redirect_uris":["https://spam.example/cb"]}`)
	if _, err := h.db.Client(context.Background(), victim); err != nil {
		t.Fatalf("a client with a sign-in in flight was evicted: %v", err)
	}
}

// ---- metadata ----

func TestMetadata(t *testing.T) {
	h := newHarness(t)
	rec := httptest.NewRecorder()
	h.p.Metadata(rec, httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil))
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"issuer":                        "https://phial.example",
		"registration_endpoint":         "https://phial.example" + PathRegister,
		"authorization_endpoint":        "https://phial.example" + PathAuthorize,
		"token_endpoint":                "https://phial.example" + PathToken,
		"device_authorization_endpoint": "https://phial.example" + PathDevice,
	} {
		if doc[k] != want {
			t.Errorf("%s = %v, want %v", k, doc[k], want)
		}
	}
	methods, _ := json.Marshal(doc["code_challenge_methods_supported"])
	if string(methods) != `["S256"]` {
		t.Errorf("code_challenge_methods_supported = %s, want S256 only", methods)
	}
}

// ---- small units ----

func TestAdjustExpiry(t *testing.T) {
	var m map[string]any
	_ = json.Unmarshal(adjustExpiry([]byte(`{"expires_in":3600}`), 90*time.Second), &m)
	if int64(m["expires_in"].(float64)) != 3510 {
		t.Errorf("expires_in = %v, want 3510", m["expires_in"])
	}
	_ = json.Unmarshal(adjustExpiry([]byte(`{"expires_in":10}`), time.Hour), &m)
	if int64(m["expires_in"].(float64)) != 1 {
		t.Errorf("expires_in = %v, want 1", m["expires_in"])
	}
	if got := string(adjustExpiry([]byte(`nonsense`), time.Minute)); got != "nonsense" {
		t.Errorf("non-JSON body = %q, want it unchanged", got)
	}
}

func TestTrimToKeepsRunesWhole(t *testing.T) {
	s := strings.Repeat("😀", 10)
	for _, n := range []int{0, 1, 3, 5, 39, 40} {
		got := trimTo(s, n)
		if len(got) > n {
			t.Errorf("trimTo(%d) returned %d bytes", n, len(got))
		}
		for _, r := range got {
			if r == '�' {
				t.Errorf("trimTo(%d) = %q, which is not valid UTF-8", n, got)
			}
		}
	}
	if got := trimTo("short", 200); got != "short" {
		t.Errorf("trimTo on a short string = %q", got)
	}
}

func TestErrorOfHidesTheBody(t *testing.T) {
	got := errorOf([]byte(`{"error":"invalid_grant","error_description":"no","access_token":"secret-token"}`))
	if strings.Contains(got, "secret-token") {
		t.Errorf("errorOf leaked the token: %q", got)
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

// ---- restored guard tests ----
//
// Round 3 rewrote this file and dropped the twelve tests below. The council
// review caught it: these cover paths that rounds 1 and 2 had already broken,
// so losing them removed the only thing that would catch a regression. They
// are back, adapted to the two-phase consent API.

func TestRegisterAcceptsLoopbackHTTP(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:1234/cb", "http://localhost:1234/cb", "http://[::1]:1234/cb"} {
		if err := checkRedirectURI(u); err != nil {
			t.Errorf("checkRedirectURI(%q) = %v, want nil", u, err)
		}
	}
}

func TestRegisterValidationRemainingCases(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct{ name, body, wantErr string }{
		{"empty redirect_uris", `{"redirect_uris":[]}`, "invalid_redirect_uri"},
		{"bad response type", `{"redirect_uris":["https://c.example/cb"],"response_types":["token"]}`, "invalid_client_metadata"},
		{"too many redirect_uris", `{"redirect_uris":["https://a/1","https://a/2","https://a/3","https://a/4","https://a/5","https://a/6","https://a/7","https://a/8","https://a/9"]}`, "invalid_redirect_uri"},
	} {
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

// TestAuthorizeErrorsThatMustNotRedirect guards the open-redirect rule: until
// the client and its redirect URI are both verified, an error is shown here
// and never sent to the address in the request.
func TestAuthorizeErrorsThatMustNotRedirect(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	verifier := randomString(32)

	for _, c := range []struct {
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
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := h.do(httptest.NewRequest("GET", PathAuthorize+"?"+c.q.Encode(), nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400", rec.Code)
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("redirected to %q; an unverified target must not be used", loc)
			}
		})
	}
}

func TestAuthorizeErrorsThatRedirect(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	verifier := randomString(32)

	for _, c := range []struct {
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
	} {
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
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state := h.approve(t, rq, "jsp", ck)
	if rec := h.callback(t, state, ck); rec.Code != http.StatusFound {
		t.Fatalf("first callback: status %d", rec.Code)
	}
	if rec := h.callback(t, state, ck); rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed callback: status %d, want 400", rec.Code)
	}
}

func TestCallbackForwardsUpstreamRefusal(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state := h.approve(t, rq, "jsp", ck)

	cb := PathCallback + "?" + url.Values{
		"state": {state}, "error": {"access_denied"}, "error_description": {"the user said no"},
	}.Encode()
	rec := h.do(httptest.NewRequest("GET", cb, nil), ck)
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
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state := h.approve(t, rq, "jsp", ck)
	rec := h.callback(t, state, ck)
	if rec.Code != http.StatusFound {
		t.Fatalf("status %d, want 302 back to the client", rec.Code)
	}
	back, _ := url.Parse(rec.Header().Get("Location"))
	if got := back.Query().Get("error"); got != "server_error" {
		t.Errorf("error = %q, want server_error", got)
	}
	if back.Query().Get("code") != "" {
		t.Error("a code was issued after the upstream refused the exchange")
	}
}

// TestCallbackRefusesWhenTheSubjectCannotBeRead keeps the fail-closed rule:
// if introspection cannot say who signed in, no code is minted.
func TestCallbackRefusesWhenTheSubjectCannotBeRead(t *testing.T) {
	h := newHarness(t)
	id, _, redirect := h.registerClient(t)
	rq, ck := h.startAuthorize(t, id, redirect, randomString(32), "s")
	state := h.approve(t, rq, "jsp", ck)

	h.p.Subject = func(context.Context, string) (string, error) { return "", errors.New("introspection down") }
	rec := h.callback(t, state, ck)
	back, _ := url.Parse(rec.Header().Get("Location"))
	if back.Query().Get("code") != "" {
		t.Error("a code was issued without checking who signed in")
	}
	if got := back.Query().Get("error"); got != "access_denied" {
		t.Errorf("error = %q, want access_denied", got)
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
		if got := oauthError(t, rec.Body.Bytes()); got != "invalid_client" {
			t.Errorf("error = %q, want invalid_client", got)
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

	t.Run("unknown client", func(t *testing.T) {
		rec := h.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"x"}}, "phc_nope", "s")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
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

// TestRefreshRejectsAnUnboundToken is the guard for the refresh oracle: a
// token phial never issued through a code or a device grant has no owner, so
// nobody may spend it here.
func TestRefreshRejectsAnUnboundToken(t *testing.T) {
	h := newHarness(t)
	id, secret, _ := h.registerClient(t)
	h.up.lastToken = nil
	rec := h.postToken(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"never-seen"},
	}, id, secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q, want invalid_grant", got)
	}
	if h.up.lastToken != nil {
		t.Error("an unbound refresh token reached the upstream")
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
	// The client has to tell "sign in again" from a server fault, so the
	// upstream's own status and code are passed through.
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want the upstream's 400", rec.Code)
	}
	if got := oauthError(t, rec.Body.Bytes()); got != "invalid_grant" {
		t.Errorf("error = %q", got)
	}
}
