package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspermayone/phial/internal/auth"
	"github.com/jaspermayone/phial/internal/oauthproxy"
	"github.com/jaspermayone/phial/internal/rank"
	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

const tok = "0123456789abcdef0123456789abcdef"

func server(t *testing.T, mode string) (*httptest.Server, *tenant.Manager) {
	t.Helper()
	m, err := tenant.New(t.TempDir(), rank.Default(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	a := auth.New(tok, false)
	if mode == "none" {
		a = auth.New("", false)
	}
	a.Primary = "jsp"
	h, err := New(Options{Manager: m, Auth: a, Mode: mode, Primary: "jsp", UILogin: "token"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, m
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestHealthzIsOpen(t *testing.T) {
	srv, _ := server(t, "token")
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("healthz = %d", resp.StatusCode)
	}
}

func TestMCPNeedsTokenAndWorksWithIt(t *testing.T) {
	srv, m := server(t, "token")
	resp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}

	ctx := context.Background()
	v, _ := m.View("jsp")
	if _, _, err := v.Remember(ctx, store.RememberInput{Subject: "profile", Text: "Name: Jasper"}); err != nil {
		t.Fatal(err)
	}
	tr := &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}, MaxRetries: -1}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "recall", Arguments: map[string]any{"query": "jasper"}})
	if err != nil {
		t.Fatal(err)
	}
	if txt := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(txt, "Name: Jasper") {
		t.Fatalf("recall over HTTP: %s", txt)
	}

	bad := &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{"wrong"}}, MaxRetries: -1}
	if _, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, bad, nil); err == nil {
		t.Fatal("wrong token connected")
	}
}

func TestClientAPI(t *testing.T) {
	srv, m := server(t, "token")
	c := &http.Client{Transport: bearer{tok}}
	post := func(path string, body any) (int, map[string]any) {
		b, _ := json.Marshal(body)
		resp, err := c.Post(srv.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	status, out := post("/api/ingest", IngestRequest{Sessions: []store.Session{
		{ID: "claude-code:1", Source: "claude-code", Repo: "github.com/a/b", Turns: []store.Turn{{Role: "user", Text: "we deploy to alastor"}}},
	}})
	if status != 200 || out["new"].(float64) != 1 {
		t.Fatalf("ingest: %d %v", status, out)
	}
	status, out = post("/api/remember", store.RememberInput{Subject: "areas/b", Text: "main.go holds serve", Loci: []store.Locus{{Repo: "github.com/a/b", File: "main.go", Symbol: "serve"}}})
	if status != 200 {
		t.Fatalf("remember: %d %v", status, out)
	}
	id := out["phial"].(map[string]any)["id"].(string)
	resp, _ := c.Get(srv.URL + "/api/loci?repo=git@github.com:a/b.git")
	var loci struct {
		Phials []store.Result `json:"phials"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&loci)
	if len(loci.Phials) != 1 || loci.Phials[0].ID != id {
		t.Fatalf("loci = %+v", loci)
	}
	status, out = post("/api/verify", map[string]any{"results": []map[string]string{{"id": id, "state": "stale", "note": "serve is gone"}}})
	if status != 200 || out["updated"].(float64) != 1 {
		t.Fatalf("verify: %d %v", status, out)
	}
	v, _ := m.View("jsp")
	p, _ := v.Get(context.Background(), id)
	if p.VerifyState != "stale" {
		t.Fatalf("verify state = %q", p.VerifyState)
	}
	resp, _ = c.Get(srv.URL + "/api/whoami")
	var who map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&who)
	if who["identity"] != "jsp" || who["pending_sessions"].(float64) != 1 {
		t.Fatalf("whoami = %v", who)
	}
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func TestUILoginAndActions(t *testing.T) {
	srv, m := server(t, "token")
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}

	resp, err := c.Get(srv.URL + "/s/profile")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Request.URL.Path != "/login" || resp.Request.URL.Query().Get("next") != "/s/profile" {
		t.Fatalf("not redirected to login: %s", resp.Request.URL)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("CSP = %q", csp)
	}
	resp, _ = c.PostForm(srv.URL+"/remember", url.Values{"subject": {"profile"}, "text": {"x"}})
	if resp.StatusCode != 401 {
		t.Fatalf("anonymous post: %d", resp.StatusCode)
	}
	resp, _ = c.PostForm(srv.URL+"/login", url.Values{"token": {"wrong"}})
	if resp.StatusCode != 401 {
		t.Fatalf("wrong token login: %d", resp.StatusCode)
	}
	resp, _ = c.PostForm(srv.URL+"/login", url.Values{"token": {tok}, "next": {"https://evil.example/"}})
	if resp.StatusCode != 200 || resp.Request.URL.Host != strings.TrimPrefix(srv.URL, "http://") || resp.Request.URL.Path != "/" {
		t.Fatalf("login: %d at %s", resp.StatusCode, resp.Request.URL)
	}
	body, _ := io.ReadAll(resp.Body)
	mt := csrfRe.FindSubmatch(body)
	if mt == nil {
		t.Fatal("no CSRF token on the home page")
	}
	csrf := string(mt[1])

	resp, _ = c.PostForm(srv.URL+"/remember", url.Values{"subject": {"areas/phial"}, "text": {"Uses Go"}})
	if resp.StatusCode != 403 {
		t.Fatalf("post without CSRF: %d", resp.StatusCode)
	}
	resp, _ = c.PostForm(srv.URL+"/remember", url.Values{"csrf": {csrf}, "subject": {"areas/phial"}, "text": {"Uses Go <b>and</b> SQLite"}, "kind": {"decision"}, "paths": {"stack"}})
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Request.URL.Path, "/p/ph_") {
		t.Fatalf("remember: %d at %s", resp.StatusCode, resp.Request.URL)
	}
	page, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(page), "Uses Go &lt;b&gt;and&lt;/b&gt; SQLite") {
		t.Fatal("phial text was not escaped")
	}
	id := strings.TrimPrefix(resp.Request.URL.Path, "/p/")

	resp, _ = c.PostForm(srv.URL+"/p/"+id+"/supersede", url.Values{"csrf": {csrf}, "text": {"Uses Go and SQLite with FTS5"}, "why": {"fts added"}})
	if resp.StatusCode != 200 {
		t.Fatalf("supersede: %d", resp.StatusCode)
	}
	newID := strings.TrimPrefix(resp.Request.URL.Path, "/p/")
	page, _ = io.ReadAll(resp.Body)
	if !strings.Contains(string(page), "<ins>with FTS5</ins>") || !strings.Contains(string(page), "fts added") {
		t.Fatalf("change diff not shown on the phial page")
	}
	resp, _ = c.PostForm(srv.URL+"/p/"+newID+"/retract", url.Values{"csrf": {csrf}, "reason": {"testing"}})
	if resp.StatusCode != 200 {
		t.Fatalf("retract: %d", resp.StatusCode)
	}
	v, _ := m.View("jsp")
	p, err := v.Get(context.Background(), newID)
	if err != nil || p.Status != store.StatusRetracted || p.CreatedBy != "jsp" {
		t.Fatalf("after retract: %+v %v", p, err)
	}
	for _, path := range []string{"/", "/s/areas/phial?status=all", "/search?q=sqlite&status=all", "/low", "/activity", "/proposals", "/remember", "/p/" + id} {
		resp, err := c.Get(srv.URL + path)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s: %v %d", path, err, resp.StatusCode)
		}
	}
	if resp, _ := c.Get(srv.URL + "/p/ph_000000000000000000000000"); resp.StatusCode != 404 {
		t.Fatalf("missing phial: %d", resp.StatusCode)
	}
	resp, _ = c.PostForm(srv.URL+"/logout", url.Values{"csrf": {csrf}})
	if resp.Request.URL.Path != "/login" {
		t.Fatalf("logout landed on %s", resp.Request.URL)
	}
}

func TestNoAuthServesLoopbackHostsOnly(t *testing.T) {
	m, err := tenant.New(t.TempDir(), rank.Default(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	a := auth.New("", false)
	a.Primary = "jsp"
	h, err := New(Options{Manager: m, Auth: a, Mode: "none", Primary: "jsp", UILogin: "token"})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]int{"127.0.0.1:7480": 200, "localhost:7480": 200, "[::1]:7480": 200, "rebind.evil.example:7480": 403} {
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("Host %s: %d, want %d", host, w.Code, want)
		}
	}
}

// TestProxyDiscoveryChain walks the discovery a hosted MCP client walks: a
// 401 from /mcp, the protected-resource document it points at, then the
// authorization server metadata, then registration. Executor stopped at the
// last step, because the upstream advertises no registration endpoint, so
// this test pins the whole chain rather than one document.
func TestProxyDiscoveryChain(t *testing.T) {
	m, err := tenant.New(t.TempDir(), rank.Default(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	// A stand-in upstream, shaped like Authentik: metadata under the
	// issuer's own path, and no registration endpoint anywhere.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"http://` + r.Host + `/o/lard/","authorization_endpoint":"http://` + r.Host + `/o/authorize","token_endpoint":"http://` + r.Host + `/o/token","introspection_endpoint":"http://` + r.Host + `/o/introspect"}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(up.Close)

	a := auth.New(tok, false)
	a.Primary = "jsp"
	oa := &auth.OAuth{
		Issuer: up.URL + "/o/lard", IntrospectionURL: up.URL + "/o/introspect",
		ClientID: "phial-upstream", ClientSecret: "s", Allowed: m.Allowed, HTTP: up.Client(),
	}
	// Stand up the proxy the way serve() does.
	pdb, err := oauthproxy.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pdb.Close() })

	var srv *httptest.Server
	proxy := &oauthproxy.Proxy{
		DB: pdb, HTTP: up.Client(),
		Resolve: func(ctx context.Context) (oauthproxy.Upstream, error) {
			e, err := oa.Endpoints(ctx)
			if err != nil {
				return oauthproxy.Upstream{}, err
			}
			return oauthproxy.Upstream{Authorization: e.Authorization, Token: e.Token, ClientID: "phial-upstream", ClientSecret: "s"}, nil
		},
	}
	h, err := New(Options{Manager: m, Auth: a, OAuth: oa, Mode: "oauth", Primary: "jsp", UILogin: "token", Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}
	srv = httptest.NewServer(h)
	t.Cleanup(srv.Close)
	// PublicURL is only known once the test server has a port.
	oa.PublicURL, oa.ProxyIssuer, proxy.PublicURL = srv.URL, srv.URL, srv.URL

	// 1. An unauthenticated MCP call must point at the resource metadata.
	resp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/mcp = %d, want 401", resp.StatusCode)
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	wantMeta := srv.URL + auth.PathProtectedResource + "/mcp"
	if !strings.Contains(challenge, wantMeta) {
		t.Fatalf("WWW-Authenticate = %q, want it to name %q", challenge, wantMeta)
	}

	// 2. The resource metadata must name phial as the authorization server.
	var prm struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	getJSON(t, wantMeta, &prm)
	if len(prm.Servers) != 1 || prm.Servers[0] != srv.URL {
		t.Fatalf("authorization_servers = %v, want %q", prm.Servers, srv.URL)
	}

	// 3. The authorization server metadata must be served by phial, at the
	// path derived from that issuer, and must carry a registration endpoint.
	var asm struct {
		Issuer       string   `json:"issuer"`
		Registration string   `json:"registration_endpoint"`
		Device       string   `json:"device_authorization_endpoint"`
		PKCE         []string `json:"code_challenge_methods_supported"`
	}
	getJSON(t, prm.Servers[0]+auth.PathAuthServer, &asm)
	if asm.Issuer != srv.URL {
		t.Errorf("issuer = %q, want %q", asm.Issuer, srv.URL)
	}
	if asm.Registration != srv.URL+oauthproxy.PathRegister {
		t.Fatalf("registration_endpoint = %q, want %q", asm.Registration, srv.URL+oauthproxy.PathRegister)
	}
	if len(asm.PKCE) != 1 || asm.PKCE[0] != "S256" {
		t.Errorf("code_challenge_methods_supported = %v, want [S256]", asm.PKCE)
	}
	// phial-client's login reads this same document and then needs the
	// device grant. Without it, discovery "succeeds" and the login fails
	// with "the authorization server does not offer the device grant", so a
	// fresh machine could not sign in at all.
	if asm.Device != srv.URL+oauthproxy.PathDevice {
		t.Fatalf("device_authorization_endpoint = %q, want %q", asm.Device, srv.URL+oauthproxy.PathDevice)
	}

	// 4. Registration must actually work, which is where Executor stopped.
	reg, err := http.Post(asm.Registration, "application/json",
		strings.NewReader(`{"redirect_uris":["https://client.example/cb"],"client_name":"executor"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Body.Close()
	if reg.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(reg.Body)
		t.Fatalf("register = %d, body %s", reg.StatusCode, body)
	}
	var client struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
	}
	if err := json.NewDecoder(reg.Body).Decode(&client); err != nil {
		t.Fatal(err)
	}
	if client.ID == "" || client.Secret == "" {
		t.Fatal("registration returned no usable credentials")
	}
}

func getJSON(t *testing.T, url string, into any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s = %d, body %s", url, resp.StatusCode, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
}

// TestProxyKeepsPastedClientIdsWorking covers the compatibility half: with
// the proxy on, a client configured with a pasted upstream client id now
// reaches phial's /oauth/authorize instead of the upstream's. phial seeds
// those ids as first-party, so they keep working instead of getting "this
// client is not registered".
func TestProxyKeepsPastedClientIdsWorking(t *testing.T) {
	m, err := tenant.New(t.TempDir(), rank.Default(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"http://` + r.Host + `/o/lard/","authorization_endpoint":"http://` + r.Host + `/o/authorize","token_endpoint":"http://` + r.Host + `/o/token","device_authorization_endpoint":"http://` + r.Host + `/o/device"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(up.Close)

	a := auth.New(tok, false)
	a.Primary = "jsp"
	oa := &auth.OAuth{
		Issuer: up.URL + "/o/lard", IntrospectionURL: up.URL + "/o/introspect",
		ClientID: "lard", ClientSecret: "s", Allowed: m.Allowed, HTTP: up.Client(),
	}
	pdb, err := oauthproxy.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pdb.Close() })
	// serve() seeds auth.client_id plus auth.accepted_audiences.
	if err := pdb.SeedFirstParty(context.Background(), []string{"lard", "phial-clients"}); err != nil {
		t.Fatal(err)
	}
	proxy := &oauthproxy.Proxy{
		DB: pdb, HTTP: up.Client(), Permit: m.Allowed,
		Subject: func(context.Context, string) (string, error) { return "jsp", nil },
		Resolve: func(ctx context.Context) (oauthproxy.Upstream, error) {
			e, err := oa.Endpoints(ctx)
			if err != nil {
				return oauthproxy.Upstream{}, err
			}
			return oauthproxy.Upstream{Authorization: e.Authorization, Token: e.Token, Device: e.Device, ClientID: "lard"}, nil
		},
	}
	h, err := New(Options{Manager: m, Auth: a, OAuth: oa, Mode: "oauth", Primary: "jsp", UILogin: "token", Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	oa.PublicURL, oa.ProxyIssuer, proxy.PublicURL = srv.URL, srv.URL, srv.URL

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// A pasted id with a loopback redirect it never registered is accepted
	// and sent to the consent page, not refused.
	q := url.Values{
		"response_type": {"code"}, "client_id": {"phial-clients"},
		"redirect_uri": {"http://127.0.0.1:51789/callback"}, "state": {"s"},
		"code_challenge":        {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"},
		"code_challenge_method": {"S256"},
	}
	resp, err := noFollow.Get(srv.URL + oauthproxy.PathAuthorize + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("authorize for a pasted client id = %d, body %s", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, oauthproxy.PathConsent) {
		t.Errorf("authorize sent the browser to %q, want the consent page", loc)
	}

	// An unknown id still gets a plain refusal.
	q.Set("client_id", "never-configured")
	resp2, err := noFollow.Get(srv.URL + oauthproxy.PathAuthorize + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Errorf("authorize for an unknown client = %d, want 400", resp2.StatusCode)
	}
}

// TestConsentPageGuards walks the consent step through the real web layer:
// the session requirement, the CSRF check, and the fact that a GET has no
// side effects. Round 2 of the council review found that a GET used to
// approve a remembered client outright, which a bare image tag could fire,
// so these are regression tests, not happy-path checks.
func TestConsentPageGuards(t *testing.T) {
	m, err := tenant.New(t.TempDir(), rank.Default(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"http://` + r.Host + `/o/l/","authorization_endpoint":"http://` + r.Host + `/o/authorize","token_endpoint":"http://` + r.Host + `/o/token"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(up.Close)

	a := auth.New(tok, false)
	a.Primary = "jsp"
	oa := &auth.OAuth{Issuer: up.URL + "/o/l", ClientID: "lard", ClientSecret: "s", Allowed: m.Allowed, HTTP: up.Client()}
	pdb, err := oauthproxy.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pdb.Close() })
	proxy := &oauthproxy.Proxy{
		DB: pdb, HTTP: up.Client(), Permit: m.Allowed,
		// Set the way serve() does, so this exercises the real
		// client-authentication path rather than leaving it unset.
		ConfidentialID: "lard", ConfidentialSecret: "s",
		Subject: func(context.Context, string) (string, error) { return "jsp", nil },
		Resolve: func(ctx context.Context) (oauthproxy.Upstream, error) {
			e, err := oa.Endpoints(ctx)
			if err != nil {
				return oauthproxy.Upstream{}, err
			}
			return oauthproxy.Upstream{Authorization: e.Authorization, Token: e.Token, ClientID: "lard"}, nil
		},
	}
	h, err := New(Options{Manager: m, Auth: a, OAuth: oa, Mode: "oauth", Primary: "jsp", UILogin: "token", Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	oa.PublicURL, oa.ProxyIssuer, proxy.PublicURL = srv.URL, srv.URL, srv.URL

	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Register a client the way a hosted MCP client would.
	reg, err := c.Post(srv.URL+oauthproxy.PathRegister, "application/json",
		strings.NewReader(`{"redirect_uris":["https://client.example/cb"],"client_name":"Some App"}`))
	if err != nil {
		t.Fatal(err)
	}
	var client struct {
		ID string `json:"client_id"`
	}
	_ = json.NewDecoder(reg.Body).Decode(&client)
	reg.Body.Close()
	if client.ID == "" {
		t.Fatal("registration returned no client_id")
	}

	// Authorize lands on the consent page and pins the browser cookie.
	q := url.Values{
		"response_type": {"code"}, "client_id": {client.ID},
		"redirect_uri": {"https://client.example/cb"}, "state": {"s"},
		"code_challenge":        {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"},
		"code_challenge_method": {"S256"},
	}
	resp, err := c.Get(srv.URL + oauthproxy.PathAuthorize + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, oauthproxy.PathConsent) {
		t.Fatalf("authorize -> %q, want the consent page", loc)
	}
	rq := strings.TrimPrefix(loc, oauthproxy.PathConsent+"?rq=")

	// 1. The consent page needs a session.
	resp, _ = c.Get(srv.URL + loc)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
		t.Fatalf("consent with no session = %d -> %q, want a redirect to /login", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 2. A POST with no session and no CSRF cannot approve.
	resp, _ = c.PostForm(srv.URL+oauthproxy.PathConsent, url.Values{"rq": {rq}, "decision": {"approve"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous approve = %d, want 401", resp.StatusCode)
	}

	// Sign in.
	resp, _ = c.PostForm(srv.URL+"/login", url.Values{"token": {tok}})
	resp.Body.Close()

	// 3. The page renders and names the app. A GET must not approve.
	resp, _ = c.Get(srv.URL + loc)
	body, _ := io.ReadAll(resp.Body)
	pagePolicy := resp.Header.Get("Content-Security-Policy")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("consent page = %d, body %s", resp.StatusCode, body)
	}
	for _, want := range []string{"Some App", "client.example/cb", "registered itself"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("consent page does not mention %q", want)
		}
	}
	if l := resp.Header.Get("Location"); l != "" {
		t.Fatalf("the consent GET redirected to %q, so it had a side effect", l)
	}
	// Loading it again still works, which proves the GET consumed nothing.
	resp, _ = c.Get(srv.URL + loc)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second consent GET = %d, want the request still waiting", resp.StatusCode)
	}

	// 4. A POST without the CSRF token is refused.
	resp, _ = c.PostForm(srv.URL+oauthproxy.PathConsent, url.Values{"rq": {rq}, "decision": {"approve"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("approve without CSRF = %d, want 403", resp.StatusCode)
	}

	// 5. With the CSRF token it approves, and stays on phial's own origin so
	// the page's form-action can never cancel the navigation.
	mt := csrfRe.FindSubmatch(body)
	if mt == nil {
		t.Fatal("no CSRF token on the consent page")
	}
	resp, _ = c.PostForm(srv.URL+oauthproxy.PathConsent,
		url.Values{"csrf": {string(mt[1])}, "rq": {rq}, "decision": {"approve"}})
	resp.Body.Close()
	next := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(next, up.URL) {
		t.Fatalf("approve = %d -> %q, want the provider", resp.StatusCode, next)
	}

	// 6. form-action is enforced from the policy of the document holding the
	// form, and this form answers off-origin: Approve to the provider, Deny
	// to the client. So the consent page itself must not carry the
	// directive. A widened header on the redirect, which an earlier version
	// set, is never installed as a policy and Firefox cancelled both
	// buttons.
	if strings.Contains(pagePolicy, "form-action") {
		t.Errorf("consent page CSP = %q, want no form-action so the form can answer off-origin", pagePolicy)
	}
	if !strings.Contains(pagePolicy, "base-uri 'none'") {
		t.Errorf("consent page CSP = %q, want base-uri none kept", pagePolicy)
	}
	// Every other page keeps it.
	home, _ := c.Get(srv.URL + "/")
	home.Body.Close()
	if p := home.Header.Get("Content-Security-Policy"); !strings.Contains(p, "form-action 'self'") {
		t.Errorf("home CSP = %q, want form-action self", p)
	}
}
