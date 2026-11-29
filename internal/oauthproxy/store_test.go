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
	if got.Public() {
		t.Error("a client_secret_basic client reported itself public")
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
	// A public client has no secret, so no secret may ever satisfy it.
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
		"https://a.example/cbx",
		"https://a.example/",
		"https://evil.example/cb",
		"https://a.example/cb?x=1",
		"",
	} {
		if c.AllowsRedirect(bad) {
			t.Errorf("AllowsRedirect(%q) = true, want false", bad)
		}
	}
}

func TestPendingSingleUseAndExpiry(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	p := Pending{
		State: "st-1", ClientID: "phc_1", RedirectURI: "https://a.example/cb",
		ClientState: "cs", Challenge: "ch", Scope: "openid", Verifier: "vf",
	}
	if err := d.PutPending(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, err := d.TakePending(ctx, "st-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ClientID != p.ClientID || got.Verifier != p.Verifier || got.Challenge != p.Challenge || got.ClientState != p.ClientState {
		t.Errorf("pending read back as %+v", got)
	}
	// Taken once, gone.
	if _, err := d.TakePending(ctx, "st-1"); !errors.Is(err, ErrNoState) {
		t.Errorf("replay err = %v, want ErrNoState", err)
	}

	// One that sits past its life is refused.
	if err := d.PutPending(ctx, Pending{State: "st-2", ClientID: "phc_1"}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(pendingTTL + time.Second)
	if _, err := d.TakePending(ctx, "st-2"); !errors.Is(err, ErrNoState) {
		t.Errorf("expired err = %v, want ErrNoState", err)
	}
}

func TestCodeSingleUseAndExpiry(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	body := []byte(`{"access_token":"at"}`)
	code, err := d.PutCode(ctx, Code{ClientID: "phc_1", RedirectURI: "https://a.example/cb", Challenge: "ch", Token: body})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.TakeCode(ctx, code)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Token) != string(body) || got.ClientID != "phc_1" || got.Challenge != "ch" {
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

func TestPruneDropsExpiredRows(t *testing.T) {
	d, now := newDB(t)
	ctx := context.Background()
	if err := d.PutPending(ctx, Pending{State: "st-1", ClientID: "phc_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PutCode(ctx, Code{ClientID: "phc_1", Token: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(pendingTTL + time.Hour)
	// Any write prunes, so this one clears both tables.
	if err := d.PutPending(ctx, Pending{State: "st-2", ClientID: "phc_1"}); err != nil {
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
	// otherwise log every client out.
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
