package oauthproxy

import (
	"context"
	"database/sql"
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
		Browser: "browserhash",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Readable for the consent page, repeatedly, without being consumed.
	for range 2 {
		req, err := d.Request(ctx, id, "browserhash")
		if err != nil {
			t.Fatal(err)
		}
		if req.ClientID != "phc_1" || req.Verifier != "vf" || req.Challenge != "ch" {
			t.Errorf("request read back as %+v", req)
		}
	}
	// Approval mints the upstream state and records who approved.
	state := "st-minted"
	if err := d.Approve(ctx, id, "jsp", "browserhash", state); err != nil {
		t.Fatal(err)
	}
	// It is no longer a request, so it cannot be approved a second time.
	if _, err := d.Request(ctx, id, "browserhash"); !errors.Is(err, ErrNoRequest) {
		t.Errorf("approved request err = %v, want ErrNoRequest", err)
	}
	if err := d.Approve(ctx, id, "jsp", "browserhash", "st-again"); !errors.Is(err, ErrNoRequest) {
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
	if _, err := d.PutRequest(ctx, Pending{ClientID: "phc_1", Browser: "browserhash"}); err != nil {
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

	id, err := d.PutRequest(ctx, Pending{ClientID: "phc_1", Browser: "browserhash"})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(requestTTL + time.Second)
	if _, err := d.Request(ctx, id, "browserhash"); !errors.Is(err, ErrNoRequest) {
		t.Errorf("expired request err = %v, want ErrNoRequest", err)
	}
	if err := d.Approve(ctx, id, "jsp", "browserhash", "st-x"); !errors.Is(err, ErrNoRequest) {
		t.Errorf("approving an expired request err = %v, want ErrNoRequest", err)
	}

	id2, err := d.PutRequest(ctx, Pending{ClientID: "phc_1", Browser: "browserhash"})
	if err != nil {
		t.Fatal(err)
	}
	state := "st-2"
	if err := d.Approve(ctx, id2, "jsp", "browserhash", state); err != nil {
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
	id, err := d.PutRequest(ctx, Pending{ClientID: "phc_1", Browser: "browserhash"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteRequest(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Request(ctx, id, "browserhash"); !errors.Is(err, ErrNoRequest) {
		t.Errorf("err = %v, want ErrNoRequest", err)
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
	if owner, _, err := d.RefreshOwner(ctx, "never-bound"); err != nil || owner != "" {
		t.Fatalf("RefreshOwner on an unbound token = %q, %v", owner, err)
	}
	if err := d.BindRefresh(ctx, "rt-1", "phc_a", "lard"); err != nil {
		t.Fatal(err)
	}
	if owner, up, err := d.RefreshOwner(ctx, "rt-1"); err != nil || owner != "phc_a" || up != "lard" {
		t.Fatalf("RefreshOwner = %q/%q, %v, want phc_a/lard", owner, up, err)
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
	if err := d.BindRefresh(ctx, "rt-1", "phc_b", "lard"); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := d.RefreshOwner(ctx, "rt-1"); owner != "phc_b" {
		t.Errorf("after rebinding, owner = %q, want phc_b", owner)
	}
	d.DropRefresh(ctx, "rt-1")
	if owner, _, _ := d.RefreshOwner(ctx, "rt-1"); owner != "" {
		t.Errorf("after dropping, owner = %q, want empty", owner)
	}
	// An empty token binds nothing, so it cannot become a wildcard owner.
	if err := d.BindRefresh(ctx, "", "phc_a", "lard"); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := d.RefreshOwner(ctx, ""); owner != "" {
		t.Errorf("an empty refresh token has owner %q, want none", owner)
	}
}

// ---- housekeeping ----

func TestPruneDropsExpiredRows(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	if _, err := d.PutRequest(ctx, Pending{ClientID: "phc_1", Browser: "browserhash"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PutCode(ctx, Code{ClientID: "phc_1", Token: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(requestTTL + time.Hour)
	// Any write prunes, so this one clears both tables.
	if _, err := d.PutRequest(ctx, Pending{ClientID: "phc_1", Browser: "browserhash"}); err != nil {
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
	d, now := newDB(t)
	ctx := context.Background()
	if err := d.SeedFirstParty(ctx, []string{"lard"}); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateClient(ctx, &Client{ID: "phc_1", RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthNone}, ""); err != nil {
		t.Fatal(err)
	}
	// Past the age floor, or nothing is evictable at all.
	*now = now.Add(requestTTL + time.Minute)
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
}

// TestMigrateRebuildsAnOlderFile is the regression test both Sonnet and Opus
// asked for by name. migrate() is where the round 3 high lived: a file
// written before the version table existed read as "brand new", kept its old
// columns, and was stamped current, so every approval failed on a missing
// column for good. Nothing covered it.
func TestMigrateRebuildsAnOlderFile(t *testing.T) {
	ctx := context.Background()

	// The round 2 schema, as it actually shipped on this branch: no
	// schema_version, no upstream column, and an approvals table.
	const oldSchema = `
CREATE TABLE clients (
  client_id TEXT PRIMARY KEY, secret_hash TEXT NOT NULL DEFAULT '',
  name TEXT NOT NULL DEFAULT '', redirect_uris TEXT NOT NULL,
  auth_method TEXT NOT NULL, scope TEXT NOT NULL DEFAULT '',
  first_party INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL,
  used_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE pending (
  id TEXT PRIMARY KEY, state TEXT UNIQUE, client_id TEXT NOT NULL,
  redirect_uri TEXT NOT NULL, client_state TEXT NOT NULL,
  challenge TEXT NOT NULL, scope TEXT NOT NULL, verifier TEXT NOT NULL,
  subject TEXT NOT NULL DEFAULT '', browser TEXT NOT NULL DEFAULT '',
  expires_at INTEGER NOT NULL
);
CREATE TABLE codes (
  code_hash TEXT PRIMARY KEY, client_id TEXT NOT NULL,
  redirect_uri TEXT NOT NULL, challenge TEXT NOT NULL,
  subject TEXT NOT NULL DEFAULT '', token TEXT NOT NULL,
  issued_at INTEGER NOT NULL, expires_at INTEGER NOT NULL
);
CREATE TABLE refresh_bindings (
  token_hash TEXT PRIMARY KEY, client_id TEXT NOT NULL, bound_at INTEGER NOT NULL
);
CREATE TABLE approvals (
  subject TEXT NOT NULL, client_id TEXT NOT NULL, granted_at INTEGER NOT NULL,
  PRIMARY KEY (subject, client_id)
);
INSERT INTO clients (client_id, redirect_uris, auth_method, created_at)
  VALUES ('phc_old', '["https://a.example/cb"]', 'none', 1);
`

	write := func(t *testing.T, extra string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "oauth.db")
		raw, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(oldSchema + extra); err != nil {
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		return path
	}

	for _, c := range []struct{ name, extra string }{
		// No version table at all: the state that caused the high.
		{"unversioned", ""},
		// Stamped by the broken build, which claimed to be current while
		// missing columns. have(2) != schemaVersion(3) catches it.
		{"stamped at an older version", `CREATE TABLE schema_version (version INTEGER NOT NULL);
			INSERT INTO schema_version (version) VALUES (2);`},
		// A version table with no row is as unknown as none at all.
		{"versioned but empty", `CREATE TABLE schema_version (version INTEGER NOT NULL);`},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, err := Open(write(t, c.extra))
			if err != nil {
				t.Fatalf("Open on an older file: %v", err)
			}
			defer d.Close()

			// Rebuilt, so the old row is gone rather than carried forward
			// with the wrong columns.
			if _, err := d.Client(ctx, "phc_old"); !errors.Is(err, ErrNoClient) {
				t.Errorf("the old client survived the rebuild: %v", err)
			}
			// The columns the round 3 code needs now exist, which is what
			// actually broke: every approval failed here.
			id, err := d.PutRequest(ctx, Pending{ClientID: "phc_1", Browser: "b"})
			if err != nil {
				t.Fatalf("PutRequest after the rebuild: %v", err)
			}
			if err := d.Approve(ctx, id, "jsp", "b", "st-1"); err != nil {
				t.Fatalf("Approve after the rebuild: %v", err)
			}
			if err := d.BindRefresh(ctx, "rt", "phc_1", "lard"); err != nil {
				t.Fatalf("BindRefresh after the rebuild: %v", err)
			}
			if _, err := d.PutCode(ctx, Code{ClientID: "phc_1", UpstreamID: "lard", Token: []byte(`{}`)}); err != nil {
				t.Fatalf("PutCode after the rebuild: %v", err)
			}
			// The dead table from the old schema is gone.
			var approvals int
			_ = d.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'approvals'`).Scan(&approvals)
			if approvals != 0 {
				t.Error("the approvals table survived the rebuild")
			}
		})
	}

	t.Run("a current file is left alone", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "oauth.db")
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.CreateClient(ctx, &Client{ID: "phc_keep", RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthNone}, ""); err != nil {
			t.Fatal(err)
		}
		d.Close()

		again, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer again.Close()
		if _, err := again.Client(ctx, "phc_keep"); err != nil {
			t.Errorf("a current file was rebuilt and lost its clients: %v", err)
		}
	})
}

// TestEvictionSparesAYoungClient isolates the age floor rather than relying
// on the ORDER BY, which an approved client passes anyway.
func TestEvictionSparesAYoungClient(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	if err := d.CreateClient(ctx, &Client{ID: "phc_young", RedirectURIs: []string{"https://a.example/cb"}, AuthMethod: AuthNone}, ""); err != nil {
		t.Fatal(err)
	}
	// Never approved, so nothing but its age protects it.
	if id, err := d.EvictOldestClient(ctx); err != nil {
		t.Fatal(err)
	} else if id != "" {
		t.Fatalf("evicted %q; a client younger than one request lifetime must be spared", id)
	}
	// Past the floor it becomes evictable.
	*now = now.Add(requestTTL + time.Minute)
	if id, err := d.EvictOldestClient(ctx); err != nil {
		t.Fatal(err)
	} else if id != "phc_young" {
		t.Fatalf("evicted %q, want phc_young once it is old enough", id)
	}
}
