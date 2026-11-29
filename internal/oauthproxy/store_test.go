package oauthproxy

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newDB(t *testing.T) (*DB, *time.Time) {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	now := time.Unix(1764000000, 0).UTC()
	d.Now = func() time.Time { return now }
	return d, &now
}

func TestClientRoundTrip(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	in := &Client{
		ID:           "phc_1",
		Name:         "a client",
		RedirectURIs: []string{"https://a.example/cb", "https://a.example/cb2"},
		AuthMethod:   AuthBasic,
		Scope:        "openid profile",
	}
	if err := d.CreateClient(ctx, in, "the-secret"); err != nil {
		t.Fatal(err)
	}
	got, err := d.Client(ctx, "phc_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != in.Name || got.AuthMethod != in.AuthMethod || got.Scope != in.Scope {
		t.Errorf("client read back as %+v", got)
	}
	if len(got.RedirectURIs) != 2 || got.RedirectURIs[1] != "https://a.example/cb2" {
		t.Errorf("redirect URIs = %v", got.RedirectURIs)
	}
	if !got.CheckSecret("the-secret") {
		t.Error("the stored secret does not verify")
	}
	if got.CheckSecret("the-secre") || got.CheckSecret("") {
		t.Error("a wrong secret verified")
	}
	if got.Public() || got.FirstParty {
		t.Errorf("client flags wrong: public=%v firstParty=%v", got.Public(), got.FirstParty)
	}
}

func TestUnknownClient(t *testing.T) {
	d, _ := newDB(t)
	if _, err := d.Client(context.Background(), "phc_nope"); !errors.Is(err, ErrNoClient) {
		t.Errorf("err = %v, want ErrNoClient", err)
	}
}

func TestSecretIsHashedAtRest(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	secret := "a-very-secret-value"
	if err := d.CreateClient(ctx, &Client{ID: "phc_1", RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthBasic}, secret); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := d.db.QueryRow(`SELECT secret_hash FROM clients WHERE client_id = 'phc_1'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, secret) || stored == secret {
		t.Fatal("the client secret is stored in the clear")
	}
	if stored != hashSecret(secret) {
		t.Errorf("secret_hash = %q, want the sha256 of the secret", stored)
	}
}

func TestPublicClientKeepsNoSecret(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	if err := d.CreateClient(ctx, &Client{ID: "phc_pub", RedirectURIs: []string{"http://127.0.0.1:1/cb"}, AuthMethod: AuthNone}, ""); err != nil {
		t.Fatal(err)
	}
	c, err := d.Client(ctx, "phc_pub")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Public() {
		t.Error("a client registered with none did not report itself public")
	}
	if c.CheckSecret("") || c.CheckSecret("anything") {
		t.Error("a public client accepted a secret")
	}
}

func TestAllowsRedirectIsExact(t *testing.T) {
	c := &Client{RedirectURIs: []string{"https://a.example/cb"}}
	if !c.AllowsRedirect("https://a.example/cb") {
		t.Error("the registered URI was refused")
	}
	// A prefix or suffix match would let a client that registered one path
	// collect a code at another.
	for _, bad := range []string{
		"https://a.example/cb/../evil",
		"https://a.example/cb2",
		"https://a.example/",
		"https://evil.example/cb",
		"https://a.example/cb?x=1",
		"http://127.0.0.1:9/cb",
		"",
	} {
		if c.AllowsRedirect(bad) {
			t.Errorf("AllowsRedirect(%q) = true, want false", bad)
		}
	}
}

// TestFirstPartyAllowsLoopbackOnly checks the one widening the proxy makes:
// the operator's own clients pick a loopback port at run time, so they may
// use one they never registered. Nothing else is widened.
func TestFirstPartyAllowsLoopbackOnly(t *testing.T) {
	c := &Client{FirstParty: true, RedirectURIs: nil}
	for _, ok := range []string{"http://127.0.0.1:51789/cb", "http://localhost:1/cb", "http://[::1]:2/cb"} {
		if !c.AllowsRedirect(ok) {
			t.Errorf("AllowsRedirect(%q) = false, want true for a first-party client", ok)
		}
	}
	for _, bad := range []string{"https://attacker.example/cb", "http://attacker.example/cb", "https://127.0.0.1/cb", ""} {
		if c.AllowsRedirect(bad) {
			t.Errorf("AllowsRedirect(%q) = true, want false even for a first-party client", bad)
		}
	}
}

func TestSeedFirstPartyIsIdempotent(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	for range 3 {
		if err := d.SeedFirstParty(ctx, []string{"lard", "phial-clients", ""}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"lard", "phial-clients"} {
		c, err := d.Client(ctx, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !c.FirstParty {
			t.Errorf("%s is not marked first-party", id)
		}
	}
	// They are the operator's, so they do not count against the cap.
	n, err := d.CountClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("CountClients = %d, want first-party clients excluded", n)
	}
}

// ---- the two phases of one authorization ----

func TestRequestNeedsApprovalBeforeItCanComplete(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	id, err := d.PutRequest(ctx, Pending{
		ClientID: "phc_1", RedirectURI: "https://a.example/cb",
		ClientState: "cs", Challenge: "ch", Scope: "openid", Verifier: "vf",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Readable for the consent page, repeatedly, without being consumed.
	for range 2 {
		req, err := d.Request(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if req.ClientID != "phc_1" || req.Verifier != "vf" || req.Challenge != "ch" {
			t.Errorf("request read back as %+v", req)
		}
	}
	// Approval mints the upstream state and records who approved.
	state, err := d.Approve(ctx, id, "jsp", "browserhash")
	if err != nil {
		t.Fatal(err)
	}
	if state == "" {
		t.Fatal("approve returned no state")
	}
	// It is no longer a request, so it cannot be approved a second time.
	if _, err := d.Request(ctx, id); !errors.Is(err, ErrNoRequest) {
		t.Errorf("approved request err = %v, want ErrNoRequest", err)
	}
	if _, err := d.Approve(ctx, id, "jsp", "browserhash"); !errors.Is(err, ErrNoRequest) {
		t.Errorf("second approve err = %v, want ErrNoRequest", err)
	}
	// And now it completes once.
	p, err := d.TakePending(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "jsp" || p.Browser != "browserhash" {
		t.Errorf("pending = %+v, want the approving subject and browser", p)
	}
	if _, err := d.TakePending(ctx, state); !errors.Is(err, ErrNoState) {
		t.Errorf("replay err = %v, want ErrNoState", err)
	}
	_ = now
}

func TestUnapprovedRequestIsNotTakeable(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	if _, err := d.PutRequest(ctx, Pending{ClientID: "phc_1"}); err != nil {
		t.Fatal(err)
	}
	// An empty state must never match a row whose state is still NULL.
	if _, err := d.TakePending(ctx, ""); !errors.Is(err, ErrNoState) {
		t.Errorf("err = %v, want ErrNoState", err)
	}
}

func TestRequestAndPendingExpire(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()

	id, err := d.PutRequest(ctx, Pending{ClientID: "phc_1"})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(requestTTL + time.Second)
	if _, err := d.Request(ctx, id); !errors.Is(err, ErrNoRequest) {
		t.Errorf("expired request err = %v, want ErrNoRequest", err)
	}
	if _, err := d.Approve(ctx, id, "jsp", "b"); !errors.Is(err, ErrNoRequest) {
		t.Errorf("approving an expired request err = %v, want ErrNoRequest", err)
	}

	id2, err := d.PutRequest(ctx, Pending{ClientID: "phc_1"})
	if err != nil {
		t.Fatal(err)
	}
	state, err := d.Approve(ctx, id2, "jsp", "b")
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(pendingTTL + time.Second)
	if _, err := d.TakePending(ctx, state); !errors.Is(err, ErrNoState) {
		t.Errorf("expired pending err = %v, want ErrNoState", err)
	}
}

func TestDeleteRequest(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	id, err := d.PutRequest(ctx, Pending{ClientID: "phc_1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteRequest(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Request(ctx, id); !errors.Is(err, ErrNoRequest) {
		t.Errorf("err = %v, want ErrNoRequest", err)
	}
}

func TestApprovals(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	ok, err := d.Approved(ctx, "jsp", "phc_1")
	if err != nil || ok {
		t.Fatalf("Approved before any approval = %v, %v", ok, err)
	}
	if err := d.RecordApproval(ctx, "jsp", "phc_1"); err != nil {
		t.Fatal(err)
	}
	// Recording twice must not fail.
	if err := d.RecordApproval(ctx, "jsp", "phc_1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Approved(ctx, "jsp", "phc_1"); err != nil || !ok {
		t.Fatalf("Approved = %v, %v, want true", ok, err)
	}
	// One user's approval is not another's.
	if ok, err := d.Approved(ctx, "someone-else", "phc_1"); err != nil || ok {
		t.Fatalf("another subject's approval leaked: %v, %v", ok, err)
	}
}

// ---- codes ----

func TestCodeSingleUseAndExpiry(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	body := []byte(`{"access_token":"at"}`)
	code, err := d.PutCode(ctx, Code{ClientID: "phc_1", RedirectURI: "https://a.example/cb", Challenge: "ch", Subject: "jsp", Token: body})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.TakeCode(ctx, code)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Token) != string(body) || got.ClientID != "phc_1" || got.Challenge != "ch" || got.Subject != "jsp" {
		t.Errorf("code read back as %+v", got)
	}
	if _, err := d.TakeCode(ctx, code); !errors.Is(err, ErrNoCode) {
		t.Errorf("replay err = %v, want ErrNoCode", err)
	}

	code2, err := d.PutCode(ctx, Code{ClientID: "phc_1", Token: body})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(codeTTL + time.Second)
	if _, err := d.TakeCode(ctx, code2); !errors.Is(err, ErrNoCode) {
		t.Errorf("expired err = %v, want ErrNoCode", err)
	}
}

func TestCodeIsHashedAtRest(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	code, err := d.PutCode(ctx, Code{ClientID: "phc_1", Token: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := d.db.QueryRow(`SELECT code_hash FROM codes LIMIT 1`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == code {
		t.Fatal("the code is stored in the clear, so a database read would yield a usable code")
	}
	if stored != hashSecret(code) {
		t.Errorf("code_hash = %q, want the sha256 of the code", stored)
	}
}

// ---- refresh bindings ----

func TestRefreshBinding(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	if owner, err := d.RefreshOwner(ctx, "never-bound"); err != nil || owner != "" {
		t.Fatalf("RefreshOwner on an unbound token = %q, %v", owner, err)
	}
	if err := d.BindRefresh(ctx, "rt-1", "phc_a"); err != nil {
		t.Fatal(err)
	}
	if owner, err := d.RefreshOwner(ctx, "rt-1"); err != nil || owner != "phc_a" {
		t.Fatalf("RefreshOwner = %q, %v, want phc_a", owner, err)
	}
	// The token itself is not stored, only its hash.
	var stored string
	if err := d.db.QueryRow(`SELECT token_hash FROM refresh_bindings LIMIT 1`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "rt-1" {
		t.Fatal("the refresh token is stored in the clear")
	}
	// Rebinding moves it; dropping forgets it.
	if err := d.BindRefresh(ctx, "rt-1", "phc_b"); err != nil {
		t.Fatal(err)
	}
	if owner, _ := d.RefreshOwner(ctx, "rt-1"); owner != "phc_b" {
		t.Errorf("after rebinding, owner = %q, want phc_b", owner)
	}
	d.DropRefresh(ctx, "rt-1")
	if owner, _ := d.RefreshOwner(ctx, "rt-1"); owner != "" {
		t.Errorf("after dropping, owner = %q, want empty", owner)
	}
	// An empty token binds nothing, so it cannot become a wildcard owner.
	if err := d.BindRefresh(ctx, "", "phc_a"); err != nil {
		t.Fatal(err)
	}
	if owner, _ := d.RefreshOwner(ctx, ""); owner != "" {
		t.Errorf("an empty refresh token has owner %q, want none", owner)
	}
}

// ---- housekeeping ----

func TestPruneDropsExpiredRows(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	if _, err := d.PutRequest(ctx, Pending{ClientID: "phc_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PutCode(ctx, Code{ClientID: "phc_1", Token: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(requestTTL + time.Hour)
	// Any write prunes, so this one clears both tables.
	if _, err := d.PutRequest(ctx, Pending{ClientID: "phc_1"}); err != nil {
		t.Fatal(err)
	}
	var pending, codes int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM pending`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM codes`).Scan(&codes); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Errorf("pending rows = %d, want only the fresh one", pending)
	}
	if codes != 0 {
		t.Errorf("code rows = %d, want 0", codes)
	}
}

func TestEvictIdleClients(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	mk := func(id string) {
		if err := d.CreateClient(ctx, &Client{ID: id, RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthNone}, ""); err != nil {
			t.Fatal(err)
		}
	}
	mk("phc_idle")
	mk("phc_used")
	if err := d.SeedFirstParty(ctx, []string{"lard"}); err != nil {
		t.Fatal(err)
	}
	// One of them actually signed someone in.
	d.touchClient(ctx, "phc_used")

	*now = now.Add(idleClientTTL + time.Hour)
	dropped, err := d.EvictIdleClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 1 {
		t.Errorf("dropped = %d, want 1", dropped)
	}
	if _, err := d.Client(ctx, "phc_idle"); !errors.Is(err, ErrNoClient) {
		t.Error("the idle client survived")
	}
	if _, err := d.Client(ctx, "phc_used"); err != nil {
		t.Error("a client that had been used was evicted")
	}
	if _, err := d.Client(ctx, "lard"); err != nil {
		t.Error("a first-party client was evicted")
	}
}

func TestEvictOldestClientSkipsFirstParty(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	if err := d.SeedFirstParty(ctx, []string{"lard"}); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateClient(ctx, &Client{ID: "phc_1", RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthNone}, ""); err != nil {
		t.Fatal(err)
	}
	id, err := d.EvictOldestClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id != "phc_1" {
		t.Errorf("evicted %q, want phc_1 and never a first-party client", id)
	}
	// With nothing left to evict it reports so rather than failing.
	if id, err := d.EvictOldestClient(ctx); err != nil || id != "" {
		t.Fatalf("EvictOldestClient on an empty table = %q, %v", id, err)
	}
}

func TestCountClients(t *testing.T) {
	d, _ := newDB(t)
	ctx := context.Background()
	for _, id := range []string{"phc_1", "phc_2", "phc_3"} {
		if err := d.CreateClient(ctx, &Client{ID: id, RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthNone}, ""); err != nil {
			t.Fatal(err)
		}
	}
	n, err := d.CountClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("CountClients = %d, want 3", n)
	}
}

func TestReopenKeepsClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oauth.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := d.CreateClient(ctx, &Client{ID: "phc_1", RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthBasic}, "s"); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordApproval(ctx, "jsp", "phc_1"); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	// Opening an existing database must not wipe it: a restart would
	// otherwise log every client out and ask for consent again.
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	c, err := again.Client(ctx, "phc_1")
	if err != nil {
		t.Fatal(err)
	}
	if !c.CheckSecret("s") {
		t.Error("the client did not survive a reopen")
	}
	if ok, _ := again.Approved(ctx, "jsp", "phc_1"); !ok {
		t.Error("the approval did not survive a reopen")
	}
}
