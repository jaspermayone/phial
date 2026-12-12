# phial

A memory server for coding agents and chat agents. Each memory is one record, a phial: one
durable statement with a kind, a status, a source and the person who wrote it. The server keeps
a store for each user and shared pools for teams, and serves them over MCP, HTTP and a browser
UI. Every change is in a ledger, so a phial, a subject or a pool shows its changes over time as
diffs.

phial is inspired by [lard](https://tangled.org/dunkirk.sh/lard) and
[entire-brain](https://github.com/entireio/entire-brain). Its record model comes from entire-brain,
and its transport and subject layout come from lard. See [docs/design.md](docs/design.md).

## Run it

```sh
export PHIAL_TOKEN=$(openssl rand -hex 32)   # or PHIAL_TOKEN_FILE=/run/agenix/phial-token
go run ./cmd/phial serve                     # listens on 127.0.0.1:7480
```

- MCP: `POST /mcp` with `Authorization: Bearer <token>`.
- Browser UI: `http://127.0.0.1:7480/`. Sign in with the same token.
- Health: `GET /healthz` (no auth).

With `auth.mode = "oauth"` the bearer token is an OAuth access token from your authorization
server, each user gets their own store, and only `auth.allowed_users` get in. Add it to Claude
Code:

```sh
claude mcp add --scope user --transport http --client-id <client> --client-secret \
  phial https://phial.hogwarts.dev/mcp
```

### Clients that have to register themselves

That command works because you can paste a client id. A hosted client cannot: it reads the
authorization server metadata, looks for a `registration_endpoint` (RFC 7591), and stops when
there is none. Authentik has no dynamic client registration, so such a client could not sign in
to phial at all.

`auth.proxy_registration = true` fixes that. phial then becomes the authorization server its
clients see: it registers each one itself, and runs the code flow against the upstream with its
own single client and one fixed redirect URI. The upstream never learns that more than one client
exists, and phial mints no tokens of its own, so the bearer check and introspection are unchanged.

**Taking the flow over means taking the consent over with it.** To the upstream every proxied
sign-in is the same already-trusted client, so the upstream has nothing new to ask about. phial
therefore asks: a self-registered client reaches the upstream only after you approve it by name on
phial's own consent page, at `/oauth/consent`. The page shows the client's name, its id and the
address it sends you back to, and it marks a client that registered itself. You must be signed in
to phial's UI to approve, and the subject that approved has to be the subject the upstream then
signs in.

Without that step the open registration endpoint would be an account-takeover path: anyone could
register a client pointing at their own address, send you one link, and collect your tokens when
you signed in. Registration on its own now grants nothing, because an unapproved client is inert.

There is no "do not ask again", and no client skips the page. Two earlier attempts at this added
exemptions to save a click, and an adversarial review found that each one re-opened the hole the
page exists to close. The page is the only place you can see which app is asking, so it is not
optional.

Two kinds of client are treated differently, in two narrow ways:

- **First-party**, meaning `auth.client_id` and `auth.first_party_clients`. These are ids you
  configured, so their consent page carries no "this app registered itself" warning, they may use
  a loopback redirect URI they could not register ahead of time, and they may use the device grant
  that `phial-client` signs in with. They still authenticate, and they are still approved by hand
  every time.
- **Self-registered**, meaning everything from `/oauth/register`. These must use a redirect URI
  they registered exactly, and cannot use the device grant.

`auth.first_party_clients` is deliberately separate from `auth.accepted_audiences`. The audience
list answers "whose tokens do I accept", which is a different question, and an id listed there
must not thereby become a client phial treats as its own.

To turn it on:

1. Add `<public_url>/oauth/callback` to the redirect URIs of phial's own client on the provider.
2. Put `auth.client_id` in `auth.accepted_audiences`. Every proxied token now carries that client
   id in `aud`, because Authentik ignores the RFC 8707 resource indicator. phial adds this for you
   at startup; set it in the config too if you pin the audience list elsewhere.
3. Set `auth.proxy_registration = true` and restart.

It is off by default. Turning it on changes which authorization server the discovery documents
name, so an upgrade must not switch it silently. Clients, approvals and codes live in
`<data_dir>/oauth.db`. A registration that never signs anyone in is dropped after 30 days, and a
full table evicts its least recently used client rather than refusing new ones.

## The client

`phial-client` runs on each machine. It logs in with the device-code grant, uploads Claude Code
sessions for extraction, links them to the commits made during the session (with their
`Entire-Checkpoint` trailers), sends entire-brain memories one way into phial, checks code
anchors, and serves `brief` and `verify` to a local agent over MCP.

```sh
export PHIAL_CLIENT_ID=<public client>   # PHIAL_CLIENT_SECRET only for a confidential client
phial-client login --url https://phial.hogwarts.dev --root ~/dev
phial-client sync                 # new sessions since the last sync
phial-client service install      # sync every 5 minutes (launchd or systemd --user)
phial-client verify ~/dev/phial   # check this repo's code anchors
phial-client brief "add a login page"
phial-client granola login        # connect Granola's agent brief (once per machine)
claude mcp add --scope user phial-local -- phial-client mcp
```

### Granola

`phial-client granola login` connects phial to the agent brief that Granola writes from your
meetings every morning. It registers phial-client with Granola's authorization server, then runs
the device-code login. After that, each `sync` (and so the launchd service) reads the brief
through Granola's MCP server at most every 6 hours. It sends the brief only when the text
changed.

```mermaid
flowchart LR
  granola[Granola MCP<br/>get_agent_brief] -->|every 6h, if changed| client[phial-client sync]
  client -->|session source granola-brief| server[phial /api/ingest]
  server --> extract[extraction]
  extract -->|new| phials[(phials)]
  extract -->|near an existing phial| review[review queue]
```

The server reads a brief as Granola's summary, not as your own words. It keeps durable context
(role, projects, collaborators, glossary, working style) and skips the day's priorities. The
Granola tokens are in the `[granola]` table of `client.toml`. `phial-client granola logout`
removes them.

### Claude Code memory

Each `sync` also reads the memory notes that Claude Code saves in
`~/.claude/projects/<project>/memory/*.md`. It skips `MEMORY.md`, because that file is only an
index. It sends each new or changed note once: `client.toml` keeps the hash of the version sent
in `memory_seen`. The notes of one project go up together, as sessions with the source
`claude-memory`, so the server routes project notes to that repository's area.

All memory directories are read, also those outside `roots`, because each note is a fact that
was saved on purpose. The server splits a note into one phial per fact. A note that repeats an
existing phial confirms it.

## Commands

```text
phial serve                          run the server
phial import lard --dir DIR          import a lard memory dir or backup tenant (dry run)
phial import lard --url URL          import from a running lard server (dry run)
                  [--user ID] [--token-file F] [--apply]
phial extract [--user ID]            run one extraction pass now
phial users                          list identities with a store, and the pools
phial rank-report [--user ID] [--limit N]
phial stats [--user ID] [--days N] [--top N] [--json]   usage and health report (alias: vitality)
phial purge ID --reason TEXT [--user ID]   remove one phial for good (writes an audit line)
```

## MCP tools

Server: `get_context`, `recall`, `outline`, `read`, `remember`, `supersede`, `retract`,
`confirm`, `changes`, `review`. Client: `brief`, `verify`. There is no delete tool: phials are
kept forever, and old or stale ones rank lower.

MCP never applies or rejects a proposal, and it never retracts or supersedes a phial in a shared
pool. It files a proposal and gives a link to `<public_url>/proposals/<id>`, where the user
decides in the web UI. See section 7.5 of `docs/design.md`.

## Configuration

The server reads `$PHIAL_CONFIG`, or `~/.config/phial/config.toml`. Environment variables win.

| TOML key | env var | default | description |
| --- | --- | --- | --- |
| `addr` | `PHIAL_ADDR` | `127.0.0.1:7480` | listen address |
| `data_dir` | `PHIAL_DATA_DIR` | `$XDG_DATA_HOME/phial` | `users/<id>/phial.db` and `pools/<name>/phial.db` |
| `public_url` | `PHIAL_PUBLIC_URL` | | external URL; `https://` marks UI cookies Secure |
| `primary_user` | `PHIAL_PRIMARY_USER` | `local` | identity for token sign-ins and the CLI |
| `auth.mode` | `PHIAL_AUTH` | `token` | `token`, `oauth`, or `none` on loopback only |
| `auth.token` | `PHIAL_TOKEN` | | bearer token (mode token) and the UI password, 32+ chars |
| `auth.token_file` | `PHIAL_TOKEN_FILE` | | file that holds the token |
| `auth.allowed_users` | `PHIAL_ALLOWED_USERS` | everyone | identities (OAuth `sub`) that may sign up |
| `auth.issuer` | `PHIAL_OAUTH_ISSUER` | | OIDC issuer (mode oauth) |
| `auth.introspection_url` | `PHIAL_OAUTH_INTROSPECTION_URL` | discovery | RFC 7662 endpoint |
| `auth.client_id` | `PHIAL_OAUTH_CLIENT_ID` | | client for introspection and the UI sign-in |
| `auth.client_secret` | `PHIAL_OAUTH_CLIENT_SECRET` | | its secret (or `client_secret_file`) |
| `auth.accepted_audiences` | `PHIAL_ACCEPTED_AUDIENCES` | | audiences besides `<public_url>/mcp` |
| `auth.ui_login` | `PHIAL_UI_LOGIN` | `token` | `token` or `oauth` (needs `<public_url>/auth/callback` registered) |
| `auth.proxy_registration` | `PHIAL_PROXY_REGISTRATION` | `false` | phial registers MCP clients itself (needs `<public_url>/oauth/callback` registered); see below |
| `auth.first_party_clients` | `PHIAL_FIRST_PARTY_CLIENTS` | `[client_id]` | upstream client ids you own; they may use a loopback redirect URI and the device grant |
| `llm.provider` | `PHIAL_LLM_PROVIDER` | `anthropic` | `anthropic` (the Claude API) or `openai` (any OpenAI-compatible endpoint) |
| `llm.model` | `PHIAL_LLM_MODEL` | | extraction model, e.g. `claude-haiku-5-5`; empty keeps extraction off |
| `llm.base_url` | `PHIAL_LLM_BASE_URL` | OpenRouter for `openai` | endpoint; optional override for `anthropic` |
| `llm.api_key` | `PHIAL_LLM_API_KEY` | | its key (or `api_key_file`) |
| `extract.interval`, `extract.quiet` | | `1m`, `5m` | worker cadence and the quiet period |
| `ranking.*` | | design 7.1 | half-lives, floors and trust values |

A shared pool:

```toml
[[pools]]
name = "crane"
members = ["jsp", "teammate"]      # read and write
readers = ["guest"]            # read only
subjects = ["areas/crane"]     # and its children
```

## Develop

```sh
gofmt -l . && go vet ./... && go test -race ./...
nix build          # the package, with phial and phial-client
```

The UI fonts are IBM Plex Sans and IBM Plex Mono, under the SIL Open Font License
(`internal/web/static/fonts/OFL.txt`).
