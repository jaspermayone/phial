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
// so the upstream has nothing new to ask the user about. phial therefore
// asks, every time, with no exceptions:
//
//   - Every authorization reaches the upstream only after the user approves
//     it on phial's consent page, by POST, with a CSRF token. There is no
//     "do not ask again", and no client skips the page. Two earlier attempts
//     at this added exemptions to save a click, and each one re-opened the
//     hole the page exists to close.
//   - The browser is pinned when the request is created, not when it is
//     approved, so a request made anywhere else cannot be approved in the
//     user's browser.
//   - The subject that approved has to be the subject the upstream signs in,
//     and has to pass auth.allowed_users.
//
// A first-party client, meaning auth.client_id and auth.first_party_clients,
// gets exactly one thing: a consent page without the "this app registered
// itself" warning, and permission to use a loopback redirect URI it could
// not register ahead of time. It authenticates like any other client and it
// is never approved silently.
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
	"log/slog"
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
	ErrNotYours  = errors.New("this authorization was started in another browser")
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
	// idleClientTTL drops a self-registered client that never signed anyone
	// in. Without it the open registration endpoint fills the table once and
	// refuses every later registration.
	idleClientTTL = 30 * 24 * time.Hour
	// bindingTTL bounds how long a refresh-token binding is kept. A refresh
	// token does not outlive an upstream session by much, and the table
	// would otherwise grow for ever.
	bindingTTL = 90 * 24 * time.Hour
)

// schemaVersion is bumped whenever the tables change. This database holds no
// durable user data: a client can register again and a code lives two
// minutes, so an older file is rebuilt rather than migrated. Without the
// check, an older file made the server fail to start on an unknown column.
const schemaVersion = 3

const schema = `
CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL);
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
  browser      TEXT NOT NULL,
  expires_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS codes (
  code_hash    TEXT PRIMARY KEY,
  client_id    TEXT NOT NULL,
  upstream_id  TEXT NOT NULL DEFAULT '',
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
  upstream_id TEXT NOT NULL DEFAULT '',
  bound_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS pending_expiry ON pending (expires_at);
CREATE INDEX IF NOT EXISTS codes_expiry ON codes (expires_at);
CREATE INDEX IF NOT EXISTS clients_idle ON clients (first_party, used_at, created_at);
`

// dropAll rebuilds the file when its schema is from an older version.
const dropAll = `
DROP TABLE IF EXISTS approvals;
DROP TABLE IF EXISTS refresh_bindings;
DROP TABLE IF EXISTS codes;
DROP TABLE IF EXISTS pending;
DROP TABLE IF EXISTS clients;
DROP TABLE IF EXISTS schema_version;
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
	if err := d.migrate(); err != nil {
		sdb.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) migrate() error {
	// Tell a brand-new file from one written before the version table
	// existed. Both answer 0 to the query below, the first because the table
	// is empty and the second because the query errors, and treating the
	// second as new leaves its old columns in place: CREATE TABLE IF NOT
	// EXISTS is a no-op on a table that exists, so the file would be stamped
	// current while missing columns the code needs. Three reviewers found
	// that, each by a different route.
	var tables int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('clients', 'pending', 'codes', 'refresh_bindings')`).
		Scan(&tables); err != nil {
		return fmt.Errorf("oauthproxy schema probe: %w", err)
	}
	var versioned int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_version'`).
		Scan(&versioned); err != nil {
		return fmt.Errorf("oauthproxy schema probe: %w", err)
	}
	have := 0
	switch {
	case versioned > 0:
		if err := d.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&have); err != nil {
			return fmt.Errorf("oauthproxy schema version: %w", err)
		}
		// A versioned file with no row is as unknown as an unversioned one.
		if have == 0 && tables > 0 {
			have = 1
		}
	case tables > 0:
		have = 1 // an unversioned file that already holds the old tables
	}
	if have != 0 && have != schemaVersion {
		slog.Warn("oauthproxy: rebuilding the client database for a new schema; clients will register again",
			"had", have, "want", schemaVersion)
		if _, err := d.db.Exec(dropAll); err != nil {
			return fmt.Errorf("oauthproxy rebuild: %w", err)
		}
		have = 0
	}
	if _, err := d.db.Exec(schema); err != nil {
		return fmt.Errorf("oauthproxy schema: %w", err)
	}
	if have == 0 {
		if _, err := d.db.Exec(`DELETE FROM schema_version`); err != nil {
			return err
		}
		if _, err := d.db.Exec(`INSERT INTO schema_version (version) VALUES (?)`, schemaVersion); err != nil {
			return err
		}
	}
	return nil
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
	// FirstParty marks a client the operator configured: auth.client_id and
	// auth.first_party_clients. It buys two things and no more: a consent
	// page without the self-registered warning, and a loopback redirect URI
	// it could not register ahead of time. It does not skip consent and it
	// does not skip client authentication.
	FirstParty bool
	Created    time.Time

	secretHash string
}

// Public reports whether the client keeps no secret and is held to PKCE.
func (c *Client) Public() bool { return c.AuthMethod == AuthNone }

// CheckSecret compares a presented secret in constant time. A client with no
// stored secret accepts none, so a secret sent for one is always wrong.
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
// A first-party client also gets a loopback URI, because the operator's own
// clients (Claude Code, phial-client) pick a port at run time and cannot
// register it first. That is safe only because the consent page names the
// exact address before anything is approved.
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

// SeedFirstParty records the operator's own client ids and clears the mark
// from any id that is no longer configured, so removing one from the config
// and redeploying actually takes its privileges away.
func (d *DB) SeedFirstParty(ctx context.Context, ids []string) error {
	now := d.Now().Unix()
	keep := make([]any, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		// A first-party client authenticates with whatever the upstream
		// expects; phial stores no secret of its own for it.
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO clients (client_id, secret_hash, name, redirect_uris, auth_method, scope, first_party, created_at)
			 VALUES (?, '', ?, '[]', ?, '', 1, ?)
			 ON CONFLICT (client_id) DO UPDATE SET first_party = 1`,
			id, id, AuthNone, now)
		if err != nil {
			return fmt.Errorf("seed first-party client %q: %w", id, err)
		}
		keep = append(keep, id)
	}
	q := `UPDATE clients SET first_party = 0 WHERE first_party = 1`
	if len(keep) > 0 {
		q += ` AND client_id NOT IN (?` + strings_Repeat(`, ?`, len(keep)-1) + `)`
	}
	if _, err := d.db.ExecContext(ctx, q, keep...); err != nil {
		return fmt.Errorf("clear stale first-party marks: %w", err)
	}
	return nil
}

// strings_Repeat avoids importing strings for one placeholder list.
func strings_Repeat(s string, n int) string {
	out := ""
	for range n {
		out += s
	}
	return out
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

// touchClient records that a client got as far as an approval, which keeps
// it clear of the idle sweep and of eviction while a sign-in is in flight.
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

// EvictIdleClients drops self-registered clients that never reached an
// approval and are older than idleClientTTL.
func (d *DB) EvictIdleClients(ctx context.Context) (int64, error) {
	cutoff := d.Now().Add(-idleClientTTL).Unix()
	res, err := d.db.ExecContext(ctx,
		`DELETE FROM clients WHERE first_party = 0 AND used_at = 0 AND created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EvictOldestClient drops the least recently useful self-registered client
// that is older than one request lifetime, and reports "" when there is none.
//
// The age floor is what protects a sign-in in flight. Sparing only the rows
// that look busy did not: a user sitting on the consent page with a password
// and MFA to enter has no approved row yet, and an attacker who fills the
// table and keeps registering reaches them. Refusing to evict anything young
// means such a flood blocks new registrations for a while, which is visible,
// rather than dropping a real user mid-sign-in, which is silent.
func (d *DB) EvictOldestClient(ctx context.Context) (string, error) {
	var id string
	now := d.Now().Unix()
	err := d.db.QueryRowContext(ctx,
		`DELETE FROM clients WHERE client_id = (
		   SELECT c.client_id FROM clients c
		   WHERE c.first_party = 0
		     AND c.created_at < ?
		     AND NOT EXISTS (
		       SELECT 1 FROM pending p
		       WHERE p.client_id = c.client_id AND p.state IS NOT NULL AND p.expires_at >= ?)
		     AND NOT EXISTS (
		       SELECT 1 FROM codes k
		       WHERE k.client_id = c.client_id AND k.expires_at >= ?)
		   ORDER BY c.used_at ASC, c.created_at ASC LIMIT 1
		 ) RETURNING client_id`, now-int64(requestTTL.Seconds()), now, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Leave no bindings behind pointing at an id that no longer exists.
	_, _ = d.db.ExecContext(ctx, `DELETE FROM refresh_bindings WHERE client_id = ?`, id)
	return id, nil
}

// Pending is one authorization, in one of two phases. /oauth/authorize
// creates it with no State and no Subject: a request waiting for the user to
// approve it, already pinned to the browser that started it. Approve fills
// in the state, the subject and the upstream URL, and it becomes an
// authorization in flight.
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
	Browser     string // hash of the browser cookie, set when it was created
	Expires     time.Time
}

// PutRequest stores an authorization waiting for consent and returns its
// handle. Browser must be the hash of the cookie given to the browser that
// made the request: without it, a handle made elsewhere could be approved in
// the user's browser.
func (d *DB) PutRequest(ctx context.Context, p Pending) (string, error) {
	if p.Browser == "" {
		return "", errors.New("an authorization request needs a browser binding")
	}
	d.prune(ctx)
	id := randomString(24)
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO pending (id, state, client_id, redirect_uri, client_state, challenge, scope, verifier, browser, expires_at)
		 VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, p.ClientID, p.RedirectURI, p.ClientState, p.Challenge, p.Scope, p.Verifier, p.Browser,
		d.Now().Add(requestTTL).Unix())
	if err != nil {
		return "", err
	}
	return id, nil
}

// Request reads an unapproved request by its handle, for the browser that
// created it. A mismatched browser gets ErrNotYours.
func (d *DB) Request(ctx context.Context, id, browser string) (Pending, error) {
	var p Pending
	var state sql.NullString
	var exp int64
	err := d.db.QueryRowContext(ctx,
		`SELECT id, state, client_id, redirect_uri, client_state, challenge, scope, verifier, browser, expires_at
		 FROM pending WHERE id = ?`, id).
		Scan(&p.ID, &state, &p.ClientID, &p.RedirectURI, &p.ClientState, &p.Challenge, &p.Scope,
			&p.Verifier, &p.Browser, &exp)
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
	if browser == "" || subtle.ConstantTimeCompare([]byte(browser), []byte(p.Browser)) != 1 {
		return Pending{}, ErrNotYours
	}
	return p, nil
}

// Approve marks a request approved by subject, under the state the caller
// minted. It fails if the request is gone, expired, already approved or was
// started in another browser, so one consent cannot start two sign-ins.
//
// The state comes in rather than out so that approving is a single write.
// An earlier version minted it here and stored the upstream URL in a second
// statement, which left a row approved but unusable when the second one
// failed, with no way to re-approve it.
func (d *DB) Approve(ctx context.Context, id, subject, browser, state string) error {
	req, err := d.Request(ctx, id, browser)
	if err != nil {
		return err
	}
	res, err := d.db.ExecContext(ctx,
		`UPDATE pending SET state = ?, subject = ?, expires_at = ?
		 WHERE id = ? AND state IS NULL AND expires_at >= ?`,
		state, subject, d.Now().Add(pendingTTL).Unix(), id, d.Now().Unix())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNoRequest
	}
	// An approved client is in flight, so it must not be evicted now.
	d.touchClient(ctx, req.ClientID)
	return nil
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
	// This row is gone now, and the code does not exist yet: the upstream
	// exchange and introspection run in between. Touching the client keeps it
	// off the front of the eviction order for that window.
	d.touchClient(ctx, p.ClientID)
	return p, nil
}

// Code is one of phial's authorization codes, holding the upstream token
// response until the client collects it.
type Code struct {
	ClientID string
	// UpstreamID is the upstream client id the token was actually obtained
	// under. A refresh has to use the same one, and it is not always the
	// downstream client: the code flow always exchanges as auth.client_id.
	UpstreamID  string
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
		`INSERT INTO codes (code_hash, client_id, upstream_id, redirect_uri, challenge, subject, token, issued_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		hashSecret(code), c.ClientID, c.UpstreamID, c.RedirectURI, c.Challenge, c.Subject, string(c.Token),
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
		 RETURNING client_id, upstream_id, redirect_uri, challenge, subject, token, issued_at, expires_at`, hashSecret(code)).
		Scan(&c.ClientID, &c.UpstreamID, &c.RedirectURI, &c.Challenge, &c.Subject, &token, &issued, &exp)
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
// It also records the upstream client id the token was issued under, which a
// refresh has to reuse: the code flow always exchanges as auth.client_id even
// for a first-party downstream client, so the two are not always the same.
func (d *DB) BindRefresh(ctx context.Context, token, clientID, upstreamID string) error {
	if token == "" {
		return nil
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO refresh_bindings (token_hash, client_id, upstream_id, bound_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT (token_hash) DO UPDATE SET
		   client_id = excluded.client_id, upstream_id = excluded.upstream_id, bound_at = excluded.bound_at`,
		hashSecret(token), clientID, upstreamID, d.Now().Unix())
	return err
}

// RefreshOwner returns the client a refresh token belongs to and the upstream
// client id it was issued under. The client is "" when the token was never
// bound here.
func (d *DB) RefreshOwner(ctx context.Context, token string) (clientID, upstreamID string, err error) {
	err = d.db.QueryRowContext(ctx,
		`SELECT client_id, upstream_id FROM refresh_bindings WHERE token_hash = ?`, hashSecret(token)).
		Scan(&clientID, &upstreamID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return clientID, upstreamID, err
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
	_, _ = d.db.ExecContext(ctx, `DELETE FROM refresh_bindings WHERE bound_at < ?`,
		d.Now().Add(-bindingTTL).Unix())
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
