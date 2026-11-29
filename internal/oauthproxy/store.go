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
	ErrNoClient = errors.New("unknown client")
	ErrNoCode   = errors.New("unknown or expired code")
	ErrNoState  = errors.New("unknown or expired authorization")
)

// Token endpoint authentication methods the proxy supports. A client that
// keeps no secret (every MCP client that runs on a user's machine) registers
// as "none" and is held to PKCE instead.
const (
	AuthBasic  = "client_secret_basic"
	AuthPost   = "client_secret_post"
	AuthNone   = "none"
	pendingTTL = 15 * time.Minute // a sign-in may include a password and MFA
	codeTTL    = 2 * time.Minute  // one redirect hop, then straight to /oauth/token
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
  created_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pending (
  state        TEXT PRIMARY KEY,
  client_id    TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  client_state TEXT NOT NULL,
  challenge    TEXT NOT NULL,
  scope        TEXT NOT NULL,
  verifier     TEXT NOT NULL,
  expires_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS codes (
  code_hash    TEXT PRIMARY KEY,
  client_id    TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  challenge    TEXT NOT NULL,
  token        TEXT NOT NULL,
  issued_at    INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS pending_expiry ON pending (expires_at);
CREATE INDEX IF NOT EXISTS codes_expiry ON codes (expires_at);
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
	Created      time.Time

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

// AllowsRedirect reports whether uri was registered. The comparison is
// exact: a prefix or wildcard match would let an attacker who registers one
// path redirect a code anywhere under the host.
func (c *Client) AllowsRedirect(uri string) bool {
	for _, u := range c.RedirectURIs {
		if u == uri {
			return true
		}
	}
	return false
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
	_, err = d.db.ExecContext(ctx,
		`INSERT INTO clients (client_id, secret_hash, name, redirect_uris, auth_method, scope, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.ID, hash, c.Name, string(uris), c.AuthMethod, c.Scope, now.Unix())
	if err != nil {
		return err
	}
	c.Created = now
	c.secretHash = hash
	return nil
}

// Client returns a registered client, or ErrNoClient.
func (d *DB) Client(ctx context.Context, id string) (*Client, error) {
	var c Client
	var uris string
	var created int64
	err := d.db.QueryRowContext(ctx,
		`SELECT client_id, secret_hash, name, redirect_uris, auth_method, scope, created_at
		 FROM clients WHERE client_id = ?`, id).
		Scan(&c.ID, &c.secretHash, &c.Name, &uris, &c.AuthMethod, &c.Scope, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoClient
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return nil, err
	}
	c.Created = time.Unix(created, 0).UTC()
	return &c, nil
}

// CountClients reports how many clients are registered. Registration is
// open, so the caller uses this to cap the table.
func (d *DB) CountClients(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients`).Scan(&n)
	return n, err
}

// Pending is an authorization that has gone out to the upstream and not come
// back yet. It remembers where to send the user next, and what the client
// must later prove with PKCE.
type Pending struct {
	State       string // phial's state toward the upstream; the lookup key
	ClientID    string
	RedirectURI string // the client's, already checked against its registration
	ClientState string // the client's own state, returned to it untouched
	Challenge   string // the client's PKCE S256 challenge
	Scope       string
	Verifier    string // phial's PKCE verifier toward the upstream
	Expires     time.Time
}

// PutPending stores an authorization in flight.
func (d *DB) PutPending(ctx context.Context, p Pending) error {
	d.prune(ctx)
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO pending (state, client_id, redirect_uri, client_state, challenge, scope, verifier, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		p.State, p.ClientID, p.RedirectURI, p.ClientState, p.Challenge, p.Scope, p.Verifier,
		d.Now().Add(pendingTTL).Unix())
	return err
}

// TakePending consumes the authorization for state. It is removed whether or
// not the upstream succeeded, so a state cannot be replayed.
func (d *DB) TakePending(ctx context.Context, state string) (Pending, error) {
	var p Pending
	var exp int64
	err := d.db.QueryRowContext(ctx,
		`DELETE FROM pending WHERE state = ?
		 RETURNING state, client_id, redirect_uri, client_state, challenge, scope, verifier, expires_at`, state).
		Scan(&p.State, &p.ClientID, &p.RedirectURI, &p.ClientState, &p.Challenge, &p.Scope, &p.Verifier, &exp)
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
	return p, nil
}

// Code is one of phial's authorization codes, holding the upstream token
// response until the client collects it.
type Code struct {
	ClientID    string
	RedirectURI string
	Challenge   string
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
		`INSERT INTO codes (code_hash, client_id, redirect_uri, challenge, token, issued_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		hashSecret(code), c.ClientID, c.RedirectURI, c.Challenge, string(c.Token),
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
		 RETURNING client_id, redirect_uri, challenge, token, issued_at, expires_at`, hashSecret(code)).
		Scan(&c.ClientID, &c.RedirectURI, &c.Challenge, &token, &issued, &exp)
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

// prune drops expired rows. It runs on each write, which is often enough:
// both tables only grow while sign-ins are in flight.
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
