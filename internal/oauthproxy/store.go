// Package oauthproxy makes phial its own OAuth 2.1 authorization server for
// MCP clients, in front of an upstream provider that cannot register a
// client at runtime.
//
// Authentik, phial's provider, has no dynamic client registration (RFC
// 7591), and a hosted MCP client has no step where a person can paste a
// client id. Such a client cannot sign in at all: it reads the authorization
// server metadata, finds no registration_endpoint, and stops there. The
// proxy closes that gap. It registers each client itself, and runs the
// authorization code flow against the upstream with phial's own single
// registered client and one fixed redirect URI, so the upstream never needs
// to know that more than one client exists.
//
// Taking the flow over means taking the authorization decision over with it.
// To the upstream every proxied sign-in is the same already-trusted client,
// so the upstream has nothing new to ask the user about. phial therefore has
// to ask: a self-registered client reaches the upstream only after the user
// approves it by name on phial's own consent page, and the subject that
// approved it must be the subject the upstream then returns. Without that
// step, anyone could register a client, send the user one link, and collect
// the user's tokens at their own redirect URI.
//
// The proxy mints no access tokens. /oauth/token returns the upstream's own
// token response, so phial's bearer check and its introspection call are
// unchanged.
package oauthproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Errors callers check for.
var (
	ErrNoClient  = errors.New("unknown client")
	ErrNoCode    = errors.New("unknown or expired code")
	ErrNoState   = errors.New("unknown or expired authorization")
	ErrNoRequest = errors.New("unknown or expired authorization request")
)

// Token endpoint authentication methods the proxy supports. A client that
// keeps no secret (every MCP client that runs on a user's machine) registers
// as "none" and is held to PKCE instead.
const (
	AuthBasic = "client_secret_basic"
	AuthPost  = "client_secret_post"
	AuthNone  = "none"

	// requestTTL is how long an unapproved request waits on the consent
	// page. It covers a sign-in to phial first, with a password and MFA.
	requestTTL = 20 * time.Minute
	// pendingTTL is how long an approved request waits for the upstream.
	pendingTTL = 15 * time.Minute
	// codeTTL is one redirect hop, then straight to /oauth/token.
	codeTTL = 2 * time.Minute
	// idleClientTTL drops a self-registered client that never completed an
	// authorization. Without it the open registration endpoint fills the
	// table once and refuses every later registration for good.
	idleClientTTL = 30 * 24 * time.Hour
)

// schema is created in full on open. This database holds no durable user
// data: clients can be registered again, and codes live for two minutes, so
// it needs none of the versioned migrations that a tenant's store has.
const schema = `
CREATE TABLE IF NOT EXISTS clients (
  client_id     TEXT PRIMARY KEY,
  secret_hash   TEXT NOT NULL DEFAULT '',
  name          TEXT NOT NULL DEFAULT '',
  redirect_uris TEXT NOT NULL,
  auth_method   TEXT NOT NULL,
  scope         TEXT NOT NULL DEFAULT '',
  first_party   INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  used_at       INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS pending (
  id           TEXT PRIMARY KEY,
  state        TEXT UNIQUE,
  client_id    TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  client_state TEXT NOT NULL,
  challenge    TEXT NOT NULL,
  scope        TEXT NOT NULL,
  verifier     TEXT NOT NULL,
  subject      TEXT NOT NULL DEFAULT '',
  browser      TEXT NOT NULL DEFAULT '',
  expires_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS approvals (
  subject    TEXT NOT NULL,
  client_id  TEXT NOT NULL,
  granted_at INTEGER NOT NULL,
  PRIMARY KEY (subject, client_id)
);
CREATE TABLE IF NOT EXISTS codes (
  code_hash    TEXT PRIMARY KEY,
  client_id    TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  challenge    TEXT NOT NULL,
  subject      TEXT NOT NULL DEFAULT '',
  token        TEXT NOT NULL,
  issued_at    INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS refresh_bindings (
  token_hash TEXT PRIMARY KEY,
  client_id  TEXT NOT NULL,
  bound_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS pending_expiry ON pending (expires_at);
CREATE INDEX IF NOT EXISTS codes_expiry ON codes (expires_at);
CREATE INDEX IF NOT EXISTS clients_idle ON clients (first_party, used_at, created_at);
`

// DB is the proxy's own SQLite database. It is separate from a tenant's
// store because a registered client belongs to the server, not to a user.
type DB struct {
	db *sql.DB
	// Now is the clock. Tests replace it.
	Now func() time.Time
}

// Open opens (or creates) the database at path.
func Open(path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=secure_delete(1)&_txlock=immediate"
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One writer at a time is the SQLite model, and it keeps the proxy's own
	// goroutines off SQLITE_BUSY.
	sdb.SetMaxOpenConns(1)
	d := &DB{db: sdb, Now: func() time.Time { return time.Now().UTC() }}
	if _, err := sdb.Exec(schema); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("oauthproxy schema: %w", err)
	}
	return d, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

// Client is a client registered with the proxy.
type Client struct {
	ID           string
	Name         string
	RedirectURIs []string
	AuthMethod   string
	Scope        string
	// FirstParty marks a client the operator configured, not one that
	// registered itself: the upstream client ids in auth.client_id and
	// auth.accepted_audiences. They skip the consent page, may use loopback
	// redirect URIs they did not register, and may use the device grant,
	// because the operator already vouched for them.
	FirstParty bool
	Created    time.Time

	secretHash string
}

// Public reports whether the client keeps no secret and is held to PKCE.
func (c *Client) Public() bool { return c.AuthMethod == AuthNone }

// CheckSecret compares a presented secret in constant time. A public client
// accepts no secret at all, so a secret sent for one is always wrong.
func (c *Client) CheckSecret(secret string) bool {
	if c.secretHash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hashSecret(secret)), []byte(c.secretHash)) == 1
}

// AllowsRedirect reports whether uri may receive this client's codes. The
// comparison is exact: a prefix or wildcard match would let an attacker who
// registers one path collect a code at another.
//
// A first-party client also gets any loopback URI, because the operator's
// own clients (Claude Code, phial-client) pick a port at run time and have
// no way to register it first.
func (c *Client) AllowsRedirect(uri string) bool {
	for _, u := range c.RedirectURIs {
		if u == uri {
			return true
		}
	}
	return c.FirstParty && uri != "" && isLoopbackURI(uri)
}

// CreateClient stores a new client. secret is kept only as a hash, so a read
// of this database yields no usable credential.
func (d *DB) CreateClient(ctx context.Context, c *Client, secret string) error {
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	hash := ""
	if secret != "" {
		hash = hashSecret(secret)
	}
	now := d.Now()
	first := 0
	if c.FirstParty {
		first = 1
	}
	_, err = d.db.ExecContext(ctx,
		`INSERT INTO clients (client_id, secret_hash, name, redirect_uris, auth_method, scope, first_party, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, hash, c.Name, string(uris), c.AuthMethod, c.Scope, first, now.Unix())
	if err != nil {
		return err
	}
	c.Created = now
	c.secretHash = hash
	return nil
}

// SeedFirstParty records the operator's own upstream client ids as
// first-party clients, so that a client configured with a pasted id keeps
// working once the proxy starts answering /oauth/authorize for it. It is
// idempotent: an id already present is left as it is.
func (d *DB) SeedFirstParty(ctx context.Context, ids []string) error {
	now := d.Now().Unix()
	for _, id := range ids {
		if id == "" {
			continue
		}
		// A first-party client authenticates with whatever the upstream
		// expects, so the proxy holds it to no secret of its own and relies
		// on the upstream to reject a wrong one.
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO clients (client_id, secret_hash, name, redirect_uris, auth_method, scope, first_party, created_at)
			 VALUES (?, '', ?, '[]', ?, '', 1, ?)
			 ON CONFLICT (client_id) DO UPDATE SET first_party = 1`,
			id, id, AuthNone, now)
		if err != nil {
			return fmt.Errorf("seed first-party client %q: %w", id, err)
		}
	}
	return nil
}

// Client returns a registered client, or ErrNoClient.
func (d *DB) Client(ctx context.Context, id string) (*Client, error) {
	var c Client
	var uris string
	var created int64
	var first int
	err := d.db.QueryRowContext(ctx,
		`SELECT client_id, secret_hash, name, redirect_uris, auth_method, scope, first_party, created_at
		 FROM clients WHERE client_id = ?`, id).
		Scan(&c.ID, &c.secretHash, &c.Name, &uris, &c.AuthMethod, &c.Scope, &first, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoClient
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return nil, err
	}
	c.FirstParty = first == 1
	c.Created = time.Unix(created, 0).UTC()
	return &c, nil
}

// touchClient records that a client reached the upstream, which keeps it
// clear of the idle sweep.
func (d *DB) touchClient(ctx context.Context, id string) {
	_, _ = d.db.ExecContext(ctx, `UPDATE clients SET used_at = ? WHERE client_id = ?`, d.Now().Unix(), id)
}

// CountClients reports how many self-registered clients there are.
// First-party clients do not count: the operator put them there.
func (d *DB) CountClients(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients WHERE first_party = 0`).Scan(&n)
	return n, err
}

// EvictIdleClients drops self-registered clients that never completed an
// authorization and are older than idleClientTTL, and reports how many went.
func (d *DB) EvictIdleClients(ctx context.Context) (int64, error) {
	cutoff := d.Now().Add(-idleClientTTL).Unix()
	res, err := d.db.ExecContext(ctx,
		`DELETE FROM clients WHERE first_party = 0 AND used_at = 0 AND created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EvictOldestClient drops the least recently useful self-registered client,
// so a full table refuses no one for good.
func (d *DB) EvictOldestClient(ctx context.Context) (string, error) {
	var id string
	err := d.db.QueryRowContext(ctx,
		`DELETE FROM clients WHERE client_id = (
		   SELECT client_id FROM clients WHERE first_party = 0
		   ORDER BY used_at ASC, created_at ASC LIMIT 1
		 ) RETURNING client_id`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Pending is one authorization, in one of two phases. /oauth/authorize
// creates it with no State and no Subject: a request waiting for the user to
// approve it. Approve fills both in and it becomes an authorization in
// flight toward the upstream.
type Pending struct {
	ID          string // the consent handle, in the browser's URL
	State       string // the upstream state, set at approval
	ClientID    string
	RedirectURI string // the client's, already checked against its registration
	ClientState string // the client's own state, returned to it untouched
	Challenge   string // the client's PKCE S256 challenge
	Scope       string
	Verifier    string // phial's PKCE verifier toward the upstream
	Subject     string // who approved it, set at approval
	Browser     string // hash of the approving browser's cookie
	Expires     time.Time
}

// PutRequest stores an authorization that is waiting for consent and returns
// its handle.
func (d *DB) PutRequest(ctx context.Context, p Pending) (string, error) {
	d.prune(ctx)
	id := randomString(24)
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO pending (id, state, client_id, redirect_uri, client_state, challenge, scope, verifier, expires_at)
		 VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?)`,
		id, p.ClientID, p.RedirectURI, p.ClientState, p.Challenge, p.Scope, p.Verifier,
		d.Now().Add(requestTTL).Unix())
	if err != nil {
		return "", err
	}
	return id, nil
}

// Request reads an unapproved request by its handle without consuming it, so
// the consent page can be reloaded.
func (d *DB) Request(ctx context.Context, id string) (Pending, error) {
	var p Pending
	var state sql.NullString
	var exp int64
	err := d.db.QueryRowContext(ctx,
		`SELECT id, state, client_id, redirect_uri, client_state, challenge, scope, verifier, expires_at
		 FROM pending WHERE id = ?`, id).
		Scan(&p.ID, &state, &p.ClientID, &p.RedirectURI, &p.ClientState, &p.Challenge, &p.Scope, &p.Verifier, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Pending{}, ErrNoRequest
	}
	if err != nil {
		return Pending{}, err
	}
	p.State = state.String
	p.Expires = time.Unix(exp, 0).UTC()
	if d.Now().After(p.Expires) {
		return Pending{}, ErrNoRequest
	}
	// An approved request is no longer a request: re-approving it would mint
	// a second upstream state for one consent.
	if p.State != "" {
		return Pending{}, ErrNoRequest
	}
	return p, nil
}

// Approve marks a request approved by subject from one browser, and returns
// the upstream state to carry. It fails if the request is gone, expired or
// already approved, so one consent cannot start two sign-ins.
func (d *DB) Approve(ctx context.Context, id, subject, browser string) (string, error) {
	state := randomString(24)
	res, err := d.db.ExecContext(ctx,
		`UPDATE pending SET state = ?, subject = ?, browser = ?, expires_at = ?
		 WHERE id = ? AND state IS NULL AND expires_at >= ?`,
		state, subject, browser, d.Now().Add(pendingTTL).Unix(), id, d.Now().Unix())
	if err != nil {
		return "", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrNoRequest
	}
	return state, nil
}

// DeleteRequest drops a request the user refused.
func (d *DB) DeleteRequest(ctx context.Context, id string) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM pending WHERE id = ? AND state IS NULL`, id)
	return err
}

// TakePending consumes the approved authorization for state. It is removed
// whether or not the upstream succeeded, so a state cannot be replayed.
func (d *DB) TakePending(ctx context.Context, state string) (Pending, error) {
	if state == "" {
		return Pending{}, ErrNoState
	}
	var p Pending
	var exp int64
	err := d.db.QueryRowContext(ctx,
		`DELETE FROM pending WHERE state = ?
		 RETURNING id, state, client_id, redirect_uri, client_state, challenge, scope, verifier, subject, browser, expires_at`, state).
		Scan(&p.ID, &p.State, &p.ClientID, &p.RedirectURI, &p.ClientState, &p.Challenge, &p.Scope,
			&p.Verifier, &p.Subject, &p.Browser, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Pending{}, ErrNoState
	}
	if err != nil {
		return Pending{}, err
	}
	p.Expires = time.Unix(exp, 0).UTC()
	if d.Now().After(p.Expires) {
		return Pending{}, ErrNoState
	}
	d.touchClient(ctx, p.ClientID)
	return p, nil
}

// RecordApproval remembers that subject approved clientID, so the consent
// page is shown once per client and not on every sign-in.
func (d *DB) RecordApproval(ctx context.Context, subject, clientID string) error {
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO approvals (subject, client_id, granted_at) VALUES (?, ?, ?)
		 ON CONFLICT (subject, client_id) DO UPDATE SET granted_at = excluded.granted_at`,
		subject, clientID, d.Now().Unix())
	return err
}

// Approved reports whether subject already approved clientID.
func (d *DB) Approved(ctx context.Context, subject, clientID string) (bool, error) {
	var one int
	err := d.db.QueryRowContext(ctx,
		`SELECT 1 FROM approvals WHERE subject = ? AND client_id = ?`, subject, clientID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Code is one of phial's authorization codes, holding the upstream token
// response until the client collects it.
type Code struct {
	ClientID    string
	RedirectURI string
	Challenge   string
	Subject     string
	Token       []byte // the upstream token response, verbatim JSON
	Issued      time.Time
}

// PutCode stores the upstream token response against a new code and returns
// the code. Only its hash is stored, so the database never holds a usable
// code. The token response itself is held in the clear for the two minutes
// until the client redeems it: the client has to receive it, so it cannot be
// hashed. The row is deleted on first use.
func (d *DB) PutCode(ctx context.Context, c Code) (string, error) {
	d.prune(ctx)
	code := randomString(32)
	now := d.Now()
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO codes (code_hash, client_id, redirect_uri, challenge, subject, token, issued_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		hashSecret(code), c.ClientID, c.RedirectURI, c.Challenge, c.Subject, string(c.Token),
		now.Unix(), now.Add(codeTTL).Unix())
	if err != nil {
		return "", err
	}
	return code, nil
}

// TakeCode consumes a code. A code is single use: it is deleted on the first
// redemption, so a replay finds nothing even inside its two-minute life.
func (d *DB) TakeCode(ctx context.Context, code string) (Code, error) {
	var c Code
	var token string
	var issued, exp int64
	err := d.db.QueryRowContext(ctx,
		`DELETE FROM codes WHERE code_hash = ?
		 RETURNING client_id, redirect_uri, challenge, subject, token, issued_at, expires_at`, hashSecret(code)).
		Scan(&c.ClientID, &c.RedirectURI, &c.Challenge, &c.Subject, &token, &issued, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Code{}, ErrNoCode
	}
	if err != nil {
		return Code{}, err
	}
	c.Token = []byte(token)
	c.Issued = time.Unix(issued, 0).UTC()
	if d.Now().After(time.Unix(exp, 0).UTC()) {
		return Code{}, ErrNoCode
	}
	return c, nil
}

// BindRefresh ties a refresh token to the client that received it, by hash.
// Without this any client could present a refresh token it found and get a
// live access token for its owner, because the upstream only checks the
// token and phial's own credentials.
func (d *DB) BindRefresh(ctx context.Context, token, clientID string) error {
	if token == "" {
		return nil
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO refresh_bindings (token_hash, client_id, bound_at) VALUES (?, ?, ?)
		 ON CONFLICT (token_hash) DO UPDATE SET client_id = excluded.client_id, bound_at = excluded.bound_at`,
		hashSecret(token), clientID, d.Now().Unix())
	return err
}

// RefreshOwner returns the client a refresh token belongs to, or "" when the
// token was never bound here.
func (d *DB) RefreshOwner(ctx context.Context, token string) (string, error) {
	var id string
	err := d.db.QueryRowContext(ctx,
		`SELECT client_id FROM refresh_bindings WHERE token_hash = ?`, hashSecret(token)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// DropRefresh forgets a binding, for a token the upstream has rotated away.
func (d *DB) DropRefresh(ctx context.Context, token string) {
	if token == "" {
		return
	}
	_, _ = d.db.ExecContext(ctx, `DELETE FROM refresh_bindings WHERE token_hash = ?`, hashSecret(token))
}

// prune drops expired rows. It runs on each write, which is often enough:
// these tables only grow while sign-ins are in flight.
func (d *DB) prune(ctx context.Context) {
	now := d.Now().Unix()
	_, _ = d.db.ExecContext(ctx, `DELETE FROM pending WHERE expires_at < ?`, now)
	_, _ = d.db.ExecContext(ctx, `DELETE FROM codes WHERE expires_at < ?`, now)
}

func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on any platform phial runs on
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
