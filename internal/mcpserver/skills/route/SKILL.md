---
name: route
description: Decide how to write a new phial (subject, kind, paths and code anchors) and whether to remember, supersede, retract or confirm. Use before you call remember, supersede or retract, or when you are not sure where a fact belongs in phial.
---

# Route a phial

A phial is one durable statement. This skill tells you where it goes and which tool to call.

## 1. Decide if it is a phial

Write a phial when the user states, or you find, a durable fact: a decision, a convention, a
deploy target, a host, a version, a preference, or a trap that cost time.

Do not write a phial for:

- a fact that is true only for the current task,
- a fact that the repo already shows, such as the contents of a file or a function signature,
- a secret value. Never store a password, a token, an API key, a private key or a connection
  string with credentials. You can store the name of the secret and where it lives: "the Anthropic API
  key is in agenix".

## 2. Choose the tool

Call `recall` with a few specific words from the fact first, with `subject` if you know it.

| What you found | Tool |
| --- | --- |
| No active phial says this. | `remember` |
| An active phial says this with the same meaning, and you checked that it is true. | `confirm` with its ID |
| An active phial says this, but a detail is now different. | `supersede` with its ID, the new text and `why` |
| An active phial says something that is no longer true, and nothing replaces it. | `retract` with its ID and a `reason` |

Never `remember` a second phial that contradicts an active one. Supersede the old one.
`remember` with text identical to an active phial in the same subject confirms that phial and
makes no copy.

## 3. Choose the subject

| Subject | What goes there | Example |
| --- | --- | --- |
| `profile` | Who the user is: name, role, accounts, machines they own. | "Uses remus as the primary dev Mac." |
| `areas/<project>` | Facts about one project or repo. | "phial deploys to alastor at phial.hogwarts.dev." |
| `topics/<name>` | Cross-project preferences and knowledge. | "Prefers Conventional Commits in one short line." |
| `people/<name>` | Facts about one other person. | "Alex reviews the Nix modules." |

- Use the area that `get_context` returned for this workspace. If it returned none, use
  `areas/<repo-name>`. Pass `repo` with the git remote, so later sessions find the area.
- When `remember` makes a new subject, pass `description` with one line about it.
- Subject segments are lowercase letters, digits, `.`, `_` or `-`. Areas and topics can nest,
  for example `areas/homelab/netbox`. People subjects do not nest.
- A fact about how the user works in every project goes to a topic or the profile, not to the
  current area.
- An area marked `(shared: <pool>)` is read by other people. Put only facts about the shared
  project there. Put the user's own preferences in `profile` or a topic.

## 4. Choose the kind

| Kind | Use it for | Good example |
| --- | --- | --- |
| `decision` | A choice that was made, with the reason. | "Recall uses SQLite FTS5 BM25, not embeddings, to keep one binary." |
| `invariant` | A rule that must always hold. | "One SQLite file per identity and per pool." |
| `gotcha` | A trap: what goes wrong, why, and the fix. | "Claude Code drops an idle SSE stream after 720 s; the server pings every 30 s." |
| `preference` | How the user likes a thing done. | "Wants commits signed with GPG, not with the SSH agent." |
| `convention` | A rule for how work is done in a project or team. | "Branch names are `jaspermayone/<issue>-<short-name>`." |
| `fact` | Plain description: a host, a version, an identity. | "alastor is the NixOS VPS for tunnels and status pages." |

If two kinds fit, choose the one that tells a future agent what to do with it. A choice with a
reason is a `decision`, not a `fact`.

## 5. Write the text

- One statement per call. Split a list of facts into several calls.
- Include the specifics: names, hosts, versions, paths, dates and the reason.
- Write it so that it is true without this conversation. Name the project, not "this repo".

| Bad | Good |
| --- | --- |
| "Has a deployment." | "Deploys to alastor at phial.hogwarts.dev with the Nix module `services.phial`." |
| "We changed the DB thing." | "acme-api moved from Postgres to SQLite on 2026-10-04 to make backups one file copy." |
| "Uses SSH and HTTPS and GPG and 1Password." | Three phials, one for each fact. |
| "The token is ghp_..." | Do not store it. Store where the token lives. |

## 6. Choose paths

- Add one or two dotted lowercase paths, for example `deploy.target` or `auth.oauth.proxy`.
- Reuse the paths that the subject already has. Call `outline` with the subject and depth 2 to
  see them.
- The first segment is the area of concern (`deploy`, `auth`, `store`, `ci`). Add a second
  segment only when it helps a later `recall` with `path`.

## 7. Add code anchors (loci)

- Add `loci` only when the fact is about specific code. Use repo-relative `file`,
  `file#symbol` or `#symbol`, for example `internal/store/store.go#ListSubjects`.
- Pass `repo` with the git remote when you add loci.
- A locus lets `verify` mark the phial `(stale: ...)` when the code changes, so pick the
  symbol that the fact depends on.

## 8. Supersede, retract and confirm

- `supersede`: give the new full text, not a patch. Set `why` to one line for the ledger, for
  example "moved behind Traefik". Kind, paths and loci stay the same unless you pass new ones.
- `retract`: give a `reason` that says what changed, for example "acme-api removed the
  Postgres store in v2.3".
- `confirm`: call it only after you checked the phial against the repo, the live system or the
  user. It resets the age of the phial for ranking.
- A phial in a shared pool can be by another person. In a shared pool, `supersede` and
  `retract` change nothing: they file a proposal and return a link, and the user decides in
  phial's web UI. Give the user the link.
