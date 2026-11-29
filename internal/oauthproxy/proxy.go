package oauthproxy

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Paths the proxy serves, under phial's public URL. PathCallback is the only
// one the upstream provider needs to know: register
// <public_url>/oauth/callback as the redirect URI of phial's own client, and
// every proxied client reaches the upstream through it.
const (
	PathRegister  = "/oauth/register"
	PathAuthorize = "/oauth/authorize"
	PathCallback  = "/oauth/callback"
	PathToken     = "/oauth/token"
	PathDevice    = "/oauth/device"
	// PathConsent is served by the web UI, not here: it needs a signed-in
	// session, a CSRF token and phial's own templates.
	PathConsent = "/oauth/consent"
)

// deviceGrant is RFC 8628's grant type.
const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"

// defaultMaxClients caps self-registered clients. Registration is open, as
// RFC 7591 intends, so the table needs a ceiling; reaching it evicts the
// least recently used client rather than refusing the new one for good.
const defaultMaxClients = 10000

// browserCookie pins an authorization to the browser that started it.
//
// Over https the name carries the __Host- prefix, which keeps a sibling host
// under the same registrable domain from overwriting the pin: that would be a
// sign-in denial of service. The prefix requires the Secure attribute, so a
// plain-http public_url (local development) uses the bare name instead, or the
// browser would drop the cookie and no sign-in could finish at all.
const (
	browserCookie       = "phial_oauth_browser"
	browserCookieSecure = "__Host-phial_oauth_browser"
)

func (p *Proxy) cookieName() string {
	if p.Secure {
		return browserCookieSecure
	}
	return browserCookie
}

// Upstream is the provider phial proxies to.
type Upstream struct {
	Authorization string
	Token         string
	Device        string
	ClientID      string
	ClientSecret  string
	// Scopes are asked of the upstream whatever the client asked phial for.
	// phial's bearer check needs the same scopes on every token, so a client
	// does not get to narrow them.
	Scopes []string
}

// Proxy serves the registration, authorization, token and device endpoints.
type Proxy struct {
	// PublicURL is phial's external URL. It is the issuer in the metadata and
	// the base of every endpoint the metadata advertises.
	PublicURL string
	DB        *DB
	// Resolve returns the upstream's endpoints. It is a function because they
	// come from discovery on first use, not from startup config.
	Resolve func(context.Context) (Upstream, error)
	// Subject reads the subject out of an upstream access token. The proxy
	// needs it to check that the user who approved the request is the user
	// the upstream signed in, and that the subject may use phial at all.
	Subject func(ctx context.Context, accessToken string) (string, error)
	// Permit reports whether a subject may use phial (auth.allowed_users).
	// nil means anyone the upstream vouches for.
	Permit func(subject string) bool
	// ConfidentialID and ConfidentialSecret are auth.client_id and its
	// secret: phial's own upstream client. They are held here rather than
	// read from Resolve so that authenticating a client needs no network
	// call. When discovery failed, the old code fell through to treating
	// that client as public and accepted it with no secret at all.
	ConfidentialID     string
	ConfidentialSecret string
	HTTP               *http.Client
	// Now is the clock. Tests replace it.
	Now func() time.Time
	// MaxClients caps self-registered clients. Zero means defaultMaxClients.
	MaxClients int
	// Scopes is what the metadata offers clients.
	Scopes []string
	// Secure marks the browser cookie Secure. It follows public_url.
	Secure bool
}

func (p *Proxy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now().UTC()
}

func (p *Proxy) client() *http.Client {
	if p.HTTP != nil {
		return p.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (p *Proxy) base() string { return strings.TrimRight(p.PublicURL, "/") }

// Metadata serves phial's own RFC 8414 authorization server metadata.
//
// The issuer is phial, not the upstream, because this document describes the
// endpoints phial serves. That is what makes the registration endpoint
// reachable: a client reads the resource's metadata, finds phial as its
// authorization server, reads this document, and registers itself.
func (p *Proxy) Metadata(w http.ResponseWriter, r *http.Request) {
	scopes := p.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile"}
	}
	doc := map[string]any{
		"issuer":                 p.base(),
		"authorization_endpoint": p.base() + PathAuthorize,
		"token_endpoint":         p.base() + PathToken,
		"registration_endpoint":  p.base() + PathRegister,
		// phial-client signs in with the device grant, so the proxy has to
		// offer it or a fresh machine cannot log in at all once phial is the
		// authorization server a client discovers.
		"device_authorization_endpoint":         p.base() + PathDevice,
		"scopes_supported":                      scopes,
		"response_types_supported":              []string{"code"},
		"response_modes_supported":              []string{"query"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token", deviceGrant},
		"token_endpoint_auth_methods_supported": []string{AuthBasic, AuthPost, AuthNone},
		// PKCE is required, not merely supported: the proxy refuses an
		// authorization request without an S256 challenge.
		"code_challenge_methods_supported": []string{"S256"},
		"service_documentation":            "https://github.com/jaspermayone/phial",
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_ = json.NewEncoder(w).Encode(doc)
}

// ---- registration (RFC 7591) ----

type registrationRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// maxRedirectURIs bounds one registration. A client needs one or two, and
// maxRedirectURILen bounds each: registration is unauthenticated, so without
// a length cap a flood could write a large row for every one of the ten
// thousand clients the table allows.
const (
	maxRedirectURIs   = 8
	maxRedirectURILen = 512
)

// Register handles POST /oauth/register: it stores a client and returns
// credentials for it.
//
// Registration is open and grants nothing on its own. A registered client
// reaches the upstream only after the user approves it by name, for the one
// redirect URI in front of them, on every sign-in.
func (p *Proxy) Register(w http.ResponseWriter, r *http.Request) {
	var req registrationRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata", "the body is not JSON: "+err.Error())
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris is required")
		return
	}
	if len(req.RedirectURIs) > maxRedirectURIs {
		writeError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("at most %d redirect_uris", maxRedirectURIs))
		return
	}
	for _, u := range req.RedirectURIs {
		if len(u) > maxRedirectURILen {
			writeError(w, http.StatusBadRequest, "invalid_redirect_uri",
				fmt.Sprintf("a redirect_uri may be at most %d bytes", maxRedirectURILen))
			return
		}
		if err := checkRedirectURI(u); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	method := req.TokenEndpointAuthMethod
	if method == "" {
		method = AuthBasic
	}
	switch method {
	case AuthBasic, AuthPost, AuthNone:
	default:
		writeError(w, http.StatusBadRequest, "invalid_client_metadata",
			"token_endpoint_auth_method must be one of "+AuthBasic+", "+AuthPost+", "+AuthNone)
		return
	}
	for _, g := range req.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			writeError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported grant type "+g)
			return
		}
	}
	for _, t := range req.ResponseTypes {
		if t != "code" {
			writeError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported response type "+t)
			return
		}
	}

	if err := p.makeRoom(r.Context()); err != nil {
		if errors.Is(err, errFull) {
			slog.Warn("oauthproxy: registration refused, the client table is full")
			writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable",
				"too many registered clients are in use; try again later")
			return
		}
		slog.Error("oauthproxy: making room for a client failed", "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "the client could not be stored")
		return
	}

	c := &Client{
		ID:           "phc_" + randomString(18),
		Name:         trimTo(req.ClientName, 200),
		RedirectURIs: req.RedirectURIs,
		AuthMethod:   method,
		Scope:        req.Scope,
	}
	secret := ""
	if method != AuthNone {
		secret = randomString(32)
	}
	if err := p.DB.CreateClient(r.Context(), c, secret); err != nil {
		slog.Error("oauthproxy: storing a client failed", "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "the client could not be stored")
		return
	}
	slog.Info("oauthproxy: client registered", "client", c.ID, "name", c.Name, "method", method, "redirect_uris", len(c.RedirectURIs))

	// RFC 7591 section 3.2.1: the response states what the client was
	// actually granted, so echo what it asked for rather than the full set.
	granted := req.GrantTypes
	if len(granted) == 0 {
		granted = []string{"authorization_code", "refresh_token"}
	}
	out := map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        c.Created.Unix(),
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                granted,
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": c.AuthMethod,
	}
	if c.Name != "" {
		out["client_name"] = c.Name
	}
	if c.Scope != "" {
		out["scope"] = c.Scope
	}
	if secret != "" {
		out["client_secret"] = secret
		// 0 means the secret does not expire, per RFC 7591.
		out["client_secret_expires_at"] = 0
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}

// makeRoom keeps the clients table under its cap. It first drops clients
// that registered and never reached an approval, and only then evicts the
// least recently used, so a burst of registrations cannot lock the endpoint
// shut for good.
func (p *Proxy) makeRoom(ctx context.Context) error {
	max := p.MaxClients
	if max == 0 {
		max = defaultMaxClients
	}
	n, err := p.DB.CountClients(ctx)
	if err != nil {
		return err
	}
	if n < max {
		return nil
	}
	if dropped, err := p.DB.EvictIdleClients(ctx); err != nil {
		return err
	} else if dropped > 0 {
		slog.Info("oauthproxy: dropped idle client registrations", "count", dropped)
	}
	for {
		n, err = p.DB.CountClients(ctx)
		if err != nil {
			return err
		}
		if n < max {
			return nil
		}
		id, err := p.DB.EvictOldestClient(ctx)
		if err != nil {
			return err
		}
		if id == "" {
			// Nothing is safe to evict, so the cap holds and the
			// registration is refused. Returning nil here let the table
			// grow without bound: every client with a sign-in in flight is
			// spared, and starting one needs no authentication.
			return errFull
		}
		slog.Warn("oauthproxy: evicted the least recently used client to make room", "client", id)
	}
}

// errFull means the clients table is at its cap and nothing may be evicted.
var errFull = errors.New("the client table is full and nothing can be evicted")

// checkRedirectURI holds a registration to redirect targets that cannot be
// read by a third party: https anywhere, or http on loopback for a client
// that runs on the user's own machine.
func checkRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("redirect_uri %q cannot be parsed", raw)
	}
	if !u.IsAbs() || u.Host == "" {
		return fmt.Errorf("redirect_uri %q must be absolute", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("redirect_uri %q must have no fragment", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackURI(raw) {
			return nil
		}
		return fmt.Errorf("redirect_uri %q may only use http on loopback", raw)
	default:
		return fmt.Errorf("redirect_uri %q must use https, or http on loopback", raw)
	}
}

func isLoopbackURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	switch u.Hostname() {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// trimTo cuts s to at most n bytes without splitting a rune, so a long
// client_name in any script stays valid UTF-8.
func trimTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ---- authorization ----

// ConsentRequest is what the consent page shows the user.
type ConsentRequest struct {
	ID          string
	ClientID    string
	ClientName  string
	RedirectURI string
	// SelfRegister marks a client that registered itself, which the page
	// warns about. A first-party client is one the operator configured.
	SelfRegister bool
	Scope        string
	Registered   time.Time
}

// Authorize handles GET /oauth/authorize. It checks the client and its
// redirect URI, pins the request to this browser, and sends the browser to
// phial's consent page. Nothing reaches the upstream until the user
// approves, and a request made in one browser cannot be approved in another.
func (p *Proxy) Authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	if clientID == "" {
		badRequest(w, "client_id is missing.")
		return
	}
	c, err := p.DB.Client(r.Context(), clientID)
	if errors.Is(err, ErrNoClient) {
		// An unknown client's redirect_uri cannot be trusted, so this error
		// is shown here and never redirected. RFC 6749 section 4.1.2.1.
		badRequest(w, "This client is not registered. Register at "+p.base()+PathRegister+" first.")
		return
	}
	if err != nil {
		slog.Error("oauthproxy: reading a client failed", "error", err)
		badRequest(w, "The client could not be read.")
		return
	}

	redirectURI := q.Get("redirect_uri")
	if redirectURI == "" && len(c.RedirectURIs) == 1 {
		redirectURI = c.RedirectURIs[0]
	}
	if !c.AllowsRedirect(redirectURI) {
		// Same reason: an unregistered redirect_uri is not a safe place to
		// send an error.
		badRequest(w, "redirect_uri is not registered for this client.")
		return
	}

	state := q.Get("state")
	// From here the client is known and its redirect URI is allowed, so
	// errors go back to the client the way the spec wants.
	if rt := q.Get("response_type"); rt != "code" {
		p.redirectError(w, r, redirectURI, state, "unsupported_response_type", "only response_type=code is supported")
		return
	}
	challenge := q.Get("code_challenge")
	if challenge == "" {
		p.redirectError(w, r, redirectURI, state, "invalid_request", "code_challenge is required")
		return
	}
	if m := q.Get("code_challenge_method"); m != "S256" {
		p.redirectError(w, r, redirectURI, state, "invalid_request", "code_challenge_method must be S256")
		return
	}

	// Pin the request to this browser now, not at approval. A handle created
	// anywhere else then cannot be approved here, which is what stops a
	// local process from opening a consent URL it built itself.
	browser := p.setBrowserCookie(w, r)
	id, err := p.DB.PutRequest(r.Context(), Pending{
		ClientID:    c.ID,
		RedirectURI: redirectURI,
		ClientState: state,
		Challenge:   challenge,
		Scope:       q.Get("scope"),
		Browser:     browser,
		// phial runs its own PKCE exchange with the upstream, separate from
		// the client's. The client's challenge is kept for /oauth/token.
		Verifier: randomString(32),
	})
	if err != nil {
		slog.Error("oauthproxy: storing an authorization request failed", "error", err)
		p.redirectError(w, r, redirectURI, state, "server_error", "the request could not be stored")
		return
	}
	http.Redirect(w, r, PathConsent+"?rq="+url.QueryEscape(id), http.StatusFound)
}

// ConsentRequestFor reads a waiting request for the consent page, for the
// browser that started it.
func (p *Proxy) ConsentRequestFor(w http.ResponseWriter, r *http.Request, id string) (ConsentRequest, error) {
	req, err := p.DB.Request(r.Context(), id, p.browserOf(r))
	if err != nil {
		return ConsentRequest{}, err
	}
	c, err := p.DB.Client(r.Context(), req.ClientID)
	if err != nil {
		return ConsentRequest{}, err
	}
	name := c.Name
	if name == "" {
		name = c.ID
	}
	return ConsentRequest{
		ID: req.ID, ClientID: c.ID, ClientName: name, RedirectURI: req.RedirectURI,
		SelfRegister: !c.FirstParty, Scope: req.Scope, Registered: c.Created,
	}, nil
}

// Approve records the user's consent and returns the upstream URL to send
// the browser to.
//
// The caller has to widen its Content-Security-Policy form-action to this
// URL's origin before answering the form with it. An earlier version went
// through a same-origin hop on phial instead, which Firefox would have
// blocked anyway (it re-checks form-action across every redirect of a form
// navigation) and which needed a second write that could strand the request.
func (p *Proxy) Approve(w http.ResponseWriter, r *http.Request, id, subject string) (string, error) {
	if subject == "" {
		return "", errors.New("no signed-in subject to approve as")
	}
	if p.Permit != nil && !p.Permit(subject) {
		return "", errors.New("this user is not allowed on this server")
	}
	browser := p.browserOf(r)
	req, err := p.DB.Request(r.Context(), id, browser)
	if err != nil {
		return "", err
	}
	up, err := p.Resolve(r.Context())
	if err != nil {
		return "", err
	}
	if up.Authorization == "" {
		return "", errors.New("the upstream provider has no authorization endpoint")
	}
	scopes := up.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "offline_access"}
	}
	// Approve mints the upstream state, and the URL carries it, so the row
	// is written in two steps: approve, then record where to go. The browser
	// is sent to a phial URL either way, so a half-finished pair cannot send
	// anyone off-site.
	state := randomString(24)
	if err := p.DB.Approve(r.Context(), id, subject, browser, state); err != nil {
		return "", err
	}
	upstreamURL := up.Authorization + "?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {up.ClientID},
		"redirect_uri":          {p.base() + PathCallback},
		"scope":                 {strings.Join(scopes, " ")},
		"state":                 {state},
		"code_challenge":        {challengeFor(req.Verifier)},
		"code_challenge_method": {"S256"},
	}.Encode()
	slog.Info("oauthproxy: authorization approved", "client", req.ClientID, "subject", subject)
	return upstreamURL, nil
}

// Deny drops the request and returns the client's redirect URI carrying
// access_denied, or "" when there is nowhere safe to send the user.
func (p *Proxy) Deny(w http.ResponseWriter, r *http.Request, id string) string {
	req, err := p.DB.Request(r.Context(), id, p.browserOf(r))
	if err != nil {
		return ""
	}
	_ = p.DB.DeleteRequest(r.Context(), id)
	q := url.Values{"error": {"access_denied"}, "error_description": {"the user refused this client"}}
	if req.ClientState != "" {
		q.Set("state", req.ClientState)
	}
	to, err := addQuery(req.RedirectURI, q)
	if err != nil {
		return ""
	}
	return to
}

// setBrowserCookie gives the browser a value later steps can check. It
// reuses an existing cookie and always refreshes its lifetime, so a second
// sign-in in the same browser cannot outlive it.
func (p *Proxy) setBrowserCookie(w http.ResponseWriter, r *http.Request) string {
	v := ""
	if c, err := r.Cookie(p.cookieName()); err == nil && len(c.Value) >= 16 {
		v = c.Value
	} else {
		v = randomString(24)
	}
	http.SetCookie(w, &http.Cookie{
		Name: p.cookieName(), Value: v, Path: "/",
		MaxAge: int((requestTTL + pendingTTL).Seconds()),
		// Lax, not Strict: the upstream redirects back to /oauth/callback as
		// a top-level navigation from another site, and Strict would drop
		// the cookie there.
		HttpOnly: true, Secure: p.Secure, SameSite: http.SameSiteLaxMode,
	})
	return hashSecret(v)
}

func (p *Proxy) browserOf(r *http.Request) string {
	c, err := r.Cookie(p.cookieName())
	if err != nil || len(c.Value) < 16 {
		return ""
	}
	return hashSecret(c.Value)
}

// Callback handles GET /oauth/callback: the upstream's redirect. It trades
// the upstream code for a token, checks that the signed-in subject is the
// one who approved and may use phial, parks the token behind one of phial's
// own codes, and sends the user back to the client.
func (p *Proxy) Callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pend, err := p.DB.TakePending(r.Context(), q.Get("state"))
	if err != nil {
		// With no pending record there is no verified redirect URI, so this
		// cannot be reported to the client.
		badRequest(w, "This sign-in is unknown or has expired. Start again.")
		return
	}
	// The browser that finishes must be the one that started and approved.
	if subtle.ConstantTimeCompare([]byte(p.browserOf(r)), []byte(pend.Browser)) != 1 {
		slog.Warn("oauthproxy: callback from a different browser than the approval", "client", pend.ClientID)
		badRequest(w, "This sign-in was started in a different browser. Start again.")
		return
	}
	if e := q.Get("error"); e != "" {
		slog.Info("oauthproxy: upstream refused the sign-in", "error", e, "client", pend.ClientID)
		p.redirectError(w, r, pend.RedirectURI, pend.ClientState, e, q.Get("error_description"))
		return
	}
	code := q.Get("code")
	if code == "" {
		p.redirectError(w, r, pend.RedirectURI, pend.ClientState, "server_error", "the upstream returned no code")
		return
	}

	up, err := p.Resolve(r.Context())
	if err != nil {
		slog.Error("oauthproxy: upstream discovery failed", "error", err)
		p.redirectError(w, r, pend.RedirectURI, pend.ClientState, "temporarily_unavailable", "the upstream provider could not be reached")
		return
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.base() + PathCallback},
		"client_id":     {up.ClientID},
		"code_verifier": {pend.Verifier},
	}
	if up.ClientSecret != "" {
		form.Set("client_secret", up.ClientSecret)
	}
	body, status, err := p.postForm(r.Context(), up.Token, form)
	if err != nil {
		slog.Error("oauthproxy: upstream token exchange failed", "error", err)
		p.redirectError(w, r, pend.RedirectURI, pend.ClientState, "temporarily_unavailable", "the upstream token endpoint could not be reached")
		return
	}
	tok := parseToken(body)
	if status != http.StatusOK || tok.Access == "" {
		slog.Error("oauthproxy: upstream refused the token exchange", "status", status, "detail", errorOf(body))
		p.redirectError(w, r, pend.RedirectURI, pend.ClientState, "server_error", "the upstream refused the token exchange")
		return
	}

	// The user who signed in upstream must be the user who approved this
	// client, and must be allowed on this server. Without this check the
	// proxy would hand a token to any upstream user who registered a client,
	// bypassing auth.allowed_users.
	if subject, err := p.checkSubject(r.Context(), tok.Access, pend.Subject); err != nil {
		slog.Warn("oauthproxy: refusing a sign-in", "error", err, "client", pend.ClientID, "approved_by", pend.Subject, "signed_in", subject)
		p.redirectError(w, r, pend.RedirectURI, pend.ClientState, "access_denied", err.Error())
		return
	}

	issued, err := p.DB.PutCode(r.Context(), Code{
		ClientID:    pend.ClientID,
		UpstreamID:  up.ClientID,
		RedirectURI: pend.RedirectURI,
		Challenge:   pend.Challenge,
		Subject:     pend.Subject,
		Token:       body,
	})
	if err != nil {
		slog.Error("oauthproxy: storing a code failed", "error", err)
		p.redirectError(w, r, pend.RedirectURI, pend.ClientState, "server_error", "the code could not be stored")
		return
	}
	extra := url.Values{"code": {issued}}
	// RFC 6749 section 4.1.2 returns state only when the client sent one.
	if pend.ClientState != "" {
		extra.Set("state", pend.ClientState)
	}
	to, err := addQuery(pend.RedirectURI, extra)
	if err != nil {
		badRequest(w, "The client's redirect_uri cannot be built.")
		return
	}
	http.Redirect(w, r, to, http.StatusFound)
}

// checkSubject reads the token's subject and holds it to the approval and to
// auth.allowed_users. approvedBy may be empty on a path with no consent
// step, in which case only allowed_users applies.
func (p *Proxy) checkSubject(ctx context.Context, accessToken, approvedBy string) (string, error) {
	if p.Subject == nil {
		return "", errors.New("the server cannot check who signed in")
	}
	subject, err := p.Subject(ctx, accessToken)
	if err != nil || subject == "" {
		return subject, errors.New("the new token could not be checked")
	}
	if approvedBy != "" && subject != approvedBy {
		return subject, errors.New("a different user signed in than the one who approved this client")
	}
	if p.Permit != nil && !p.Permit(subject) {
		return subject, errors.New("this user is not allowed on this server")
	}
	return subject, nil
}

// ---- the device grant ----

// Device handles POST /oauth/device by proxying RFC 8628's device
// authorization request upstream.
//
// Only a first-party client may use it. A device flow has no redirect URI
// and its approval happens at the upstream, where every proxied client looks
// like phial's own, so there is no point at which phial could name a
// self-registered client to the user. Refusing them keeps the consent
// guarantee intact.
//
// For a configured public id this endpoint is an unauthenticated relay to the
// provider's device endpoint: the id is not a secret, and phial holds no
// credential for it. The provider's own screen, where the user types the
// code, is the only gate, exactly as it was before the proxy existed. phial
// adds what it can: the scope is phial's, not the caller's, and the token
// still has to pass allowed_users at /oauth/token.
func (p *Proxy) Device(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the form could not be read")
		return
	}
	c, code, desc := p.authClient(r)
	if c == nil {
		writeError(w, http.StatusUnauthorized, code, desc)
		return
	}
	if !c.FirstParty {
		writeError(w, http.StatusBadRequest, "unauthorized_client",
			"the device grant is only for the server's own clients; use the authorization code flow")
		return
	}
	up, err := p.Resolve(r.Context())
	if err != nil || up.Device == "" {
		slog.Warn("oauthproxy: no upstream device endpoint", "error", err)
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the upstream provider offers no device grant")
		return
	}
	p.forward(w, r, up.Device, p.firstPartyForm(r, c, up, url.Values{}))
}

// firstPartyForm carries a first-party client's own upstream identity, with
// its credential, so the token comes back with its own audience exactly as
// it did before the proxy existed.
//
// The caller's scope is never forwarded. phial fixes the upstream scope set,
// and this form is built from a request that carries no credential for a
// configured public id, so a caller could otherwise ask the provider for
// scopes phial never requested.
func (p *Proxy) firstPartyForm(r *http.Request, c *Client, up Upstream, form url.Values) url.Values {
	form.Set("client_id", c.ID)
	if s := r.PostFormValue("client_secret"); s != "" {
		form.Set("client_secret", s)
	} else if _, basicSecret, ok := r.BasicAuth(); ok && basicSecret != "" {
		form.Set("client_secret", basicSecret)
	} else if c.ID == up.ClientID && up.ClientSecret != "" {
		form.Set("client_secret", up.ClientSecret)
	}
	if len(up.Scopes) > 0 {
		form.Set("scope", strings.Join(up.Scopes, " "))
	}
	return form
}

// ---- the token endpoint ----

// Token handles POST /oauth/token.
func (p *Proxy) Token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the form could not be read")
		return
	}
	c, code, desc := p.authClient(r)
	if c == nil {
		if code == "server_error" {
			writeError(w, http.StatusInternalServerError, code, desc)
			return
		}
		// RFC 6749 section 5.2: a failed client authentication that arrived
		// in the Authorization header gets 401 with a challenge.
		if _, _, ok := r.BasicAuth(); ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="phial"`)
		}
		writeError(w, http.StatusUnauthorized, code, desc)
		return
	}
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		p.grantCode(w, r, c)
	case "refresh_token":
		p.grantRefresh(w, r, c)
	case deviceGrant:
		p.grantDevice(w, r, c)
	default:
		writeError(w, http.StatusBadRequest, "unsupported_grant_type",
			"only authorization_code, refresh_token and the device grant are supported")
	}
}

// authClient authenticates the client on a token or device request.
//
// RFC 6749 section 2.3.1 form-encodes each half of a Basic credential before
// base64. phial issues ids and secrets in base64url, which form-encoding
// leaves untouched, so the header is read as sent.
func (p *Proxy) authClient(r *http.Request) (*Client, string, string) {
	id, secret, haveBasic := r.BasicAuth()
	if !haveBasic {
		id = r.PostFormValue("client_id")
		secret = r.PostFormValue("client_secret")
	}
	if id == "" {
		return nil, "invalid_client", "client_id is missing"
	}
	c, err := p.DB.Client(r.Context(), id)
	if errors.Is(err, ErrNoClient) {
		return nil, "invalid_client", "this client is not registered"
	}
	if err != nil {
		slog.Error("oauthproxy: reading a client failed", "error", err)
		return nil, "server_error", "the client could not be read"
	}
	if c.FirstParty {
		// phial's own upstream client is confidential and phial holds its
		// secret, so it is checked here, from config and with no network
		// call. Letting it through unauthenticated would make this endpoint
		// mint that client's tokens for anyone who knows its id, and the id
		// is not a secret: it is logged at startup and documented.
		if p.ConfidentialID == "" {
			// Misconfiguration, not a public client: without an id to
			// compare against, every first-party client would
			// authenticate with nothing.
			slog.Error("oauthproxy: ConfidentialID is unset, so no first-party client can be authenticated")
			return nil, "server_error", "the server is misconfigured"
		}
		if c.ID == p.ConfidentialID {
			if p.ConfidentialSecret == "" {
				// Configured as a public client upstream: PKCE holds instead.
				return c, "", ""
			}
			if subtle.ConstantTimeCompare([]byte(secret), []byte(p.ConfidentialSecret)) != 1 {
				return nil, "invalid_client", "the client secret is wrong"
			}
			return c, "", ""
		}
		// Any other configured id is a public client: it proves itself with
		// PKCE on the code flow, and upstream on the device flow.
		return c, "", ""
	}
	if c.Public() {
		// A public client proves itself with PKCE, not a secret. One that
		// sends a secret is misconfigured, and accepting it would blur which
		// check actually held.
		if secret != "" {
			return nil, "invalid_client", "this client is registered with token_endpoint_auth_method=none and must send no secret"
		}
		return c, "", ""
	}
	if !c.CheckSecret(secret) {
		return nil, "invalid_client", "the client secret is wrong"
	}
	return c, "", ""
}

func (p *Proxy) grantCode(w http.ResponseWriter, r *http.Request, c *Client) {
	code := r.PostFormValue("code")
	if code == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "code is missing")
		return
	}
	stored, err := p.DB.TakeCode(r.Context(), code)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_grant", "the code is unknown, used or expired")
		return
	}
	if stored.ClientID != c.ID {
		slog.Warn("oauthproxy: a client presented another client's code", "client", c.ID, "code_client", stored.ClientID)
		writeError(w, http.StatusBadRequest, "invalid_grant", "the code was not issued to this client")
		return
	}
	// RFC 6749 section 4.1.3: redirect_uri was in the authorization request,
	// which the proxy always records, so it must be repeated and match.
	got := r.PostFormValue("redirect_uri")
	if got == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "redirect_uri is required")
		return
	}
	if got != stored.RedirectURI {
		writeError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	}
	verifier := r.PostFormValue("code_verifier")
	if verifier == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "code_verifier is missing")
		return
	}
	if subtle.ConstantTimeCompare([]byte(challengeFor(verifier)), []byte(stored.Challenge)) != 1 {
		writeError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match code_challenge")
		return
	}
	body := adjustExpiry(stored.Token, p.now().Sub(stored.Issued))
	// A token whose refresh half cannot be bound is not handed out: the
	// client would discard its old token for one the server cannot track,
	// and every later refresh would be refused.
	if err := p.bindRefresh(r.Context(), body, c.ID, stored.UpstreamID); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "the refresh token could not be recorded; sign in again")
		return
	}
	writeToken(w, body)
}

// bindRefresh ties a refresh token in a token response to its client.
func (p *Proxy) bindRefresh(ctx context.Context, body []byte, clientID, upstreamID string) error {
	rt := parseToken(body).Refresh
	if rt == "" {
		return nil
	}
	if err := p.DB.BindRefresh(ctx, rt, clientID, upstreamID); err != nil {
		slog.Error("oauthproxy: binding a refresh token failed", "error", err, "client", clientID)
		return err
	}
	return nil
}

func (p *Proxy) grantRefresh(w http.ResponseWriter, r *http.Request, c *Client) {
	token := r.PostFormValue("refresh_token")
	if token == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "refresh_token is missing")
		return
	}
	// A refresh token is only spendable by the client it was issued to. The
	// upstream cannot tell these clients apart, because they all arrive as
	// phial's own, so phial has to keep the binding itself.
	owner, upstreamID, err := p.DB.RefreshOwner(r.Context(), token)
	if err != nil {
		slog.Error("oauthproxy: reading a refresh binding failed", "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "the refresh token could not be checked")
		return
	}
	if owner != c.ID {
		slog.Warn("oauthproxy: refresh token presented by another client", "client", c.ID, "owner", owner)
		writeError(w, http.StatusBadRequest, "invalid_grant", "this refresh token was not issued to this client")
		return
	}
	up, err := p.Resolve(r.Context())
	if err != nil {
		slog.Error("oauthproxy: upstream discovery failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the upstream provider could not be reached")
		return
	}
	// The scope the client asks for is not forwarded: phial fixes the
	// upstream scope set, and passing a client's scope on would let it ask
	// the upstream for more than phial requested.
	//
	// The refresh goes out under the upstream client the token was issued
	// under, which was recorded when it was bound. Inferring it from
	// FirstParty was wrong: the code flow always exchanges as
	// auth.client_id, even for a first-party downstream client, so a
	// first-party public client's refresh went out under its own id with no
	// secret and the upstream refused it.
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}}
	switch {
	case upstreamID == "" || upstreamID == up.ClientID:
		form.Set("client_id", up.ClientID)
		if up.ClientSecret != "" {
			form.Set("client_secret", up.ClientSecret)
		}
	default:
		// A device-grant token, issued under the client's own upstream id.
		form.Set("client_id", upstreamID)
		if s := r.PostFormValue("client_secret"); s != "" {
			form.Set("client_secret", s)
		} else if _, basic, ok := r.BasicAuth(); ok && basic != "" {
			form.Set("client_secret", basic)
		}
	}
	body, status, err := p.postForm(r.Context(), up.Token, form)
	if err != nil {
		slog.Error("oauthproxy: upstream refresh failed", "error", err, "client", c.ID)
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the upstream token endpoint could not be reached")
		return
	}
	if status != http.StatusOK {
		slog.Info("oauthproxy: upstream refused a refresh", "status", status, "client", c.ID, "detail", errorOf(body))
		// Pass the upstream's own error through: a client needs to tell
		// "refresh token expired, sign in again" from a server fault.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	// Carry the binding over when the upstream rotates the token. The old
	// binding is dropped only once the new one is stored, so a failed write
	// cannot leave the client with a token it can never refresh.
	if next := parseToken(body).Refresh; next != "" && next != token {
		if err := p.DB.BindRefresh(r.Context(), next, c.ID, upstreamID); err != nil {
			// The old binding stays, but the client must not receive a
			// rotated token the server cannot track: it would drop the one
			// that still works and be unable to refresh again.
			slog.Error("oauthproxy: re-binding a rotated refresh token failed", "error", err, "client", c.ID)
			writeError(w, http.StatusInternalServerError, "server_error", "the rotated refresh token could not be recorded; sign in again")
			return
		}
		p.DB.DropRefresh(r.Context(), token)
	}
	writeToken(w, body)
}

// grantDevice forwards the device grant upstream for a first-party client,
// then holds the result to auth.allowed_users the same way the code flow
// does. Without that check this path would mint a token for any upstream
// user who knows a configured client id.
func (p *Proxy) grantDevice(w http.ResponseWriter, r *http.Request, c *Client) {
	if !c.FirstParty {
		writeError(w, http.StatusBadRequest, "unauthorized_client",
			"the device grant is only for the server's own clients")
		return
	}
	code := r.PostFormValue("device_code")
	if code == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "device_code is missing")
		return
	}
	up, err := p.Resolve(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the upstream provider could not be reached")
		return
	}
	form := p.firstPartyForm(r, c, up, url.Values{
		"grant_type":  {deviceGrant},
		"device_code": {code},
	})
	form.Del("scope")
	body, status, err := p.postForm(r.Context(), up.Token, form)
	if err != nil {
		slog.Error("oauthproxy: upstream device grant failed", "error", err, "client", c.ID)
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the upstream token endpoint could not be reached")
		return
	}
	// A poll that is still waiting is not a token: pass it straight back
	// with its own status and error code (authorization_pending, slow_down).
	tok := parseToken(body)
	if status != http.StatusOK || tok.Access == "" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	if subject, err := p.checkSubject(r.Context(), tok.Access, ""); err != nil {
		slog.Warn("oauthproxy: refusing a device sign-in", "error", err, "client", c.ID, "signed_in", subject)
		writeError(w, http.StatusForbidden, "access_denied", err.Error())
		return
	}
	if err := p.bindRefresh(r.Context(), body, c.ID, c.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "the refresh token could not be recorded; sign in again")
		return
	}
	writeToken(w, body)
}

// forward posts form upstream and copies the reply back verbatim, status and
// all. The device authorization request has its own fields and error codes,
// which a client has to see unchanged.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, endpoint string, form url.Values) {
	body, status, err := p.postForm(r.Context(), endpoint, form)
	if err != nil {
		slog.Error("oauthproxy: forwarding upstream failed", "error", err, "endpoint", endpoint)
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the upstream provider could not be reached")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// ---- helpers ----

func (p *Proxy) postForm(ctx context.Context, endpoint string, form url.Values) ([]byte, int, error) {
	if endpoint == "" {
		return nil, 0, errors.New("the upstream has no endpoint for this request")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// challengeFor is the S256 PKCE transform: base64url, no padding.
func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type tokenFields struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

func parseToken(body []byte) tokenFields {
	var t tokenFields
	_ = json.Unmarshal(body, &t)
	return t
}

// errorOf pulls the OAuth error out of a failed upstream response, for logs.
// It never returns the body itself, which may hold a token.
func errorOf(body []byte) string {
	var m struct {
		Error string `json:"error"`
		Desc  string `json:"error_description"`
	}
	if json.Unmarshal(body, &m) != nil {
		return "unparseable response"
	}
	return strings.TrimSpace(m.Error + " " + m.Desc)
}

// adjustExpiry subtracts the time a token sat behind a code from its
// expires_in, so the client is not told a lifetime that already started.
// Every other field is passed through untouched.
func adjustExpiry(body []byte, age time.Duration) []byte {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	raw, ok := m["expires_in"].(float64)
	if !ok {
		return body
	}
	left := int64(raw) - int64(age.Seconds())
	if left < 1 {
		left = 1
	}
	m["expires_in"] = left
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

func writeToken(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}

// badRequest reports an error that must not be redirected, because the
// client or its redirect URI could not be verified.
func badRequest(w http.ResponseWriter, msg string) {
	http.Error(w, "phial: "+msg, http.StatusBadRequest)
}

func (p *Proxy) redirectError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	q := url.Values{"error": {code}}
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	to, err := addQuery(redirectURI, q)
	if err != nil {
		badRequest(w, "The client's redirect_uri cannot be built.")
		return
	}
	http.Redirect(w, r, to, http.StatusFound)
}

// addQuery appends parameters to a URL, keeping any it already carries.
func addQuery(raw string, extra url.Values) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, vs := range extra {
		for _, v := range vs {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}
