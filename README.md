# Flightdeck

A single, cross-project context layer for Nathan + agents. One schema spanning
every project (projects · items · activity), shaped for agents to **read context
→ do work → log what changed**. Go backend, embedded React kanban, MCP server —
all one self-contained binary.

## Run (Docker + Tailscale)

The service is part of `~/docker-services/docker-compose.yml`, on the shared
Postgres 17. It binds to the Tailscale IP only.

```bash
# one-time: create the DB (already added to init-scripts for clean rebuilds)
docker compose exec postgres psql -U postgres -c "CREATE DATABASE flightdeck;"

# build + run
docker compose up -d --build flightdeck
```

- **UI / API / MCP:** http://100.79.61.79:4300 (Tailscale)
- **Public connector (Squawk-authenticated MCP only):** https://flightdeck.nathanblatter.com
- Health: `GET /healthz` (unauthenticated)
- Migrations run automatically on startup (goose, embedded).

## API keys

Generate keys with the `keygen` subcommand (prints the raw key once):

```bash
docker compose exec flightdeck flightdeck keygen "my agent" read,write,ingest
docker compose exec flightdeck flightdeck keygen "site widget" ingest
docker compose exec flightdeck flightdeck keygen "ci evals" ingest 365 --projects ai-therapist
```

Usage: `flightdeck keygen <name> <scope[,scope...]> [expiry-days] [--projects slug[,slug...]]`
(`--projects=slug` also works, anywhere in the argument list).

Send the key as the `X-API-Key` header. The UI stores it in `localStorage`.

### Scopes

| Scope | Grants |
|---|---|
| `read` | every GET route (orient, search, context, the SSE stream) |
| `write` | create/update/log routes, and `/mcp` (MCP needs a write-capable key) |
| `ingest` | the write-only intake surface: `POST /api/ingest/bug`, `POST /api/ingest/capture`, `POST /api/ingest/attachments/{id}` (fresh reporter/capture items only), `GET /api/ingest/projects` |

### Project restriction

A key can be limited to specific projects. Without a restriction (the default,
and every key minted before this existed) a key reaches every project.

- **Ingest-only.** Project limits are enforced on the ingest surface only. A
  restricted key may hold only the `ingest` scope: `keygen` and
  `keys restrict` refuse anything else, and so does the database (a CHECK on
  `api_keys`). A restricted key is refused with
  `403 project-restricted keys are limited to the ingest surface` on every
  other route, `/mcp` and the SSE stream, whatever its scopes; that check lives
  in the auth middleware, and a test walks every registered route to prove it.
- **On the ingest surface**, `bug` and `capture` answer `403` for a project
  outside the list (also for a slug that does not exist, so the key cannot
  probe which projects exist); `attachments/{id}` answers `403` for an item in
  another project; `GET /api/ingest/projects` lists only the allowed projects.
- **Stored as project ids.** The CLI takes slugs (or an alias, such as an old
  slug kept after a rename; an exact slug wins, an ambiguous alias is refused)
  and resolves them once. A renamed project stays allowed. A deleted project
  stays denied, even if a new project reuses its slug: a key whose only
  project is gone can write nowhere. Requests themselves name projects by
  exact slug, as before.

Restrict or unrestrict an existing key without changing its secret:

```bash
docker compose exec flightdeck flightdeck keys restrict <id> ai-therapist[,other-project]
docker compose exec flightdeck flightdeck keys unrestrict <id>
```

`restrict` replaces any previous list. To change scopes, mint a new key.

### List, revoke, rotate

```bash
docker compose exec flightdeck flightdeck keys list      # shows scopes and projects=all|slug,... per key
docker compose exec flightdeck flightdeck keys revoke <id>
docker compose exec flightdeck flightdeck keys rotate <id>  # new secret, same id, scopes and projects
```

In `keys list`, a restricted key's deleted project shows as `deleted:<id>`.
The setup wizard (`WORK-SETUP.md`) mints unrestricted keys.

## HTTP API (`/api`)

- `GET/POST /projects`, `GET/PATCH /projects/{slug}` — projects can nest into a
  tree via `parent` (a project slug; PATCH `""` re-roots, cycles are rejected
  with 400); `GET /context/{slug}` lists direct `children`. Each project has a
  `domain` (`life|school|work`, default work; `GET /projects?domain=` and
  `GET /context?domain=` filter by it) and a `sensitivity` (`normal|private`).
  Private projects are omitted from every cross-project surface — MCP
  `list_projects`, `get_global_context`, `search`, `/next-action`, `/stale`,
  `usage_report` top projects — unless the call names the slug; the web UI
  shows them with a 🔒 marker
- `DELETE /projects/{slug}?confirm={slug}` — permanently deletes a project and
  all its items and activity. Two-step by design: PATCH `status=archived` first
  (reversible — hides the project from orient reads, listings and pickers), then
  DELETE to purge. Refused with 409 if the project isn't archived or still has
  child projects; archived projects are reachable via `GET /projects?status=archived`
- `GET/POST /items`, `GET/PATCH/DELETE /items/{id}` (filters: project, status, type, assignee, tag, q, updated_since)
- `GET/POST /activity` (filters: project, item_id, kind, since)
- `GET/POST /context-impact` — audit and record agent-reported helpful, ignored, or harmful context outcomes (`GET` filters: days, project, limit)
- `GET /context/{slug}` — project orient bundle (open items flagged `blocked`/`blocked_by`); `GET /context` — horizontal view
- `GET /next-action?project=&limit=` — ranked open, unblocked items ("what to work on")
- `GET /digest/{slug}?since=` — compact rollup of recent activity (counts, decisions, summary)
- `GET /stale?in_progress_days=&bug_days=` — idle in_progress items, untriaged bugs, stale summaries
- `POST /links` `{from, to, kind}` · `DELETE /links/{id}` · `GET /items/{id}/links` — item dependencies (`blocks`|`relates_to`|`parent_of`)
- `POST /items/{id}/refs` `{kind, ref, label?}` · `GET /items/{id}/refs` · `DELETE /refs/{id}` — code grounding (`commit`|`file`|`pr`|`branch`|`url`)
- items accept `idempotency_key` (safe-retry create), `acceptance_criteria` (`[{text, done}]`, definition-of-done) and `recur` (an interval `P<n>D|W|M|Y` applied to `due_at`, or free text an agent interprets — completing a recurring item spawns its successor, linked `relates_to` and returned as `spawned`; empty string clears it on PATCH); activity accepts `confidence` (`unspecified`|`inferred`|`confirmed`) and a `rejected` kind for dead-end approaches
- `GET/POST /webhooks`, `DELETE /webhooks/{id}` — event subscribers (`{project?, url, events?, secret?}`)
- `GET /search?q=` — cascading recall over items + activity: Postgres full-text → semantic (pgvector cosine) → trigram fuzzy
- `POST /ingest/bug` — `{site, url, message, severity?, meta?}` (ingest scope; CORS-enabled and per-IP rate-limited for cross-site widget use)

## MCP (`/mcp`, streamable-HTTP)

Wire into a Claude Code project's `.mcp.json` (needs a write-capable key):

```json
{
  "mcpServers": {
    "flightdeck": {
      "type": "http",
      "url": "http://100.79.61.79:4300/mcp",
      "headers": { "X-API-Key": "fd_your_agent_key" }
    }
  }
}
```

Tools — orient: `list_projects`, `get_project_context`, `get_global_context`,
`search`, `list_items`, `get_item`, `next_action`, `digest`, `stale`. Log:
`create_project`, `update_project`, `create_item`, `update_item`, `log_activity`,
`update_project_summary`, `set_project_instructions`, `link_items`,
`unlink_items`, `add_item_ref`, `list_item_refs`, `record_context_impact`,
`archive_project`.

**Reply shapes (MCP only; REST always returns whole records).** Replies are
lean by default and `verbosity: "full"` returns the whole record:

| Tool | Default reply | `verbosity` |
|---|---|---|
| `list_items`, `search` items | lean row: `ref`, `type`, `title`, body truncated to 280 characters, `status`, `priority`, `tags`, `updated_at`, plus `assignee`, `external_ref`, `metadata`, `due_at`, `recur` when set, `source` when it is not `agent`, and `acceptance_total` + `acceptance_unmet` instead of the checklist | `full`: whole items, untruncated. `list_items` also takes `brief`: `ref`, `title`, `status`, `priority`, `type`, `tags`, `due_at` |
| `search` activity | `item_id`, `kind`, `actor`, body truncated to 600 characters, `confidence`, `metadata`, `created_at`; `project_id` only when the search was not scoped to a project | `full`: whole rows with `id` and `project_id` |
| `create_item`, `create_items`, `update_item`, `complete_item` | acknowledgement: `id`, `ref`, `title`, `type`, `status`, `priority`, `version`, plus `due_at`, `recur`, `acceptance_total`/`acceptance_unmet`, `spawned`, `nudges` when present | `full`: the whole stored item |
| `log_activity` | acknowledgement: `id`, `kind`, `actor`, `created_at`, `item_id` when attached | `full`: the whole stored activity |

`get_item` always returns the whole item and takes the `ref` from any row.
The exact JSON of each is pinned in
`internal/integration/testdata/mcp_shapes/`.

## Public connector (claude.ai web + Claude mobile)

The claude.ai "Connectors" dialog, which is also how the phone app gets MCP
servers, needs a public https URL and only speaks OAuth, so the Tailscale
address and `X-API-Key` cannot be used there. The connector authenticates
through **Squawk** (https://squawk.nathanblatter.com), Nathan's auth service:
Squawk is the OAuth authorization server, and flightdeck is a plain RFC 9728
protected resource that verifies Squawk's ES256 tokens against its JWKS.
Nothing about clients, logins or tokens lives in flightdeck.

Setting `FLIGHTDECK_PUBLIC_URL` (the https origin the tunnel forwards) turns
on a second, minimal surface served only under that hostname:

- `GET /.well-known/oauth-protected-resource/mcp` — the protected-resource
  document naming Squawk as the authorization server and `read`/`write` as
  the supported scopes
- `/mcp` — Squawk bearer tokens only (audience = flightdeck's service id,
  `write` scope required); a raw API key is refused on the public hostname.
  A missing or invalid token gets a 401 whose `WWW-Authenticate` carries the
  `resource_metadata` hint, so the client discovers Squawk on its own.

Everything else (the UI, `/api`, `/metrics`, `/healthz`) answers 404 on the
public hostname, so what the tunnel forwards does not matter. Every call
through the connector runs as the actor `claude-connector` with the token's
scopes, so activity and usage telemetry attribute to it like any API key.

Environment:

- `FLIGHTDECK_PUBLIC_URL` — enables the public surface (e.g. `https://flightdeck.nathanblatter.com`)
- `FLIGHTDECK_AUTH_ISSUER` — Squawk origin; defaults to `https://squawk.nathanblatter.com`
- `FLIGHTDECK_AUTH_SERVICE_ID` — flightdeck's service id in the Squawk console;
  required when the public URL is set (the binary refuses to start without it)

Deployment here is a `cloudflared` sidecar (`flightdeck-tunnel` in
`~/docker-services/docker-compose.yml`, token in the untracked `.env`) that
forwards `flightdeck.nathanblatter.com` to the container. The resource URL
`https://flightdeck.nathanblatter.com/mcp` is registered on the flightdeck
service in the Squawk console. To add it: Settings → Connectors → Add custom
connector → `https://flightdeck.nathanblatter.com/mcp`. Claude reads the
metadata, registers itself at Squawk, and the connector is approved once in
the Squawk console (passkey); tokens then flow and the connector appears on
web, desktop and mobile.

Purging an archived project is deliberately *not* an MCP tool — archiving is
reversible so agents may do it, but destroying history is a human decision and
lives only on `DELETE /projects/{slug}` and the web UI's danger zone.

## Sharing a project across instances

Two flightdeck instances can keep one project in step through a mailbox server
(`cmd/flightdeck-mailbox`) that neither can reach directly. Both sides may
write; payloads are encrypted end to end and the mailbox host cannot read them.

**Set up the mailbox host once.** It needs to be reachable from both instances.
`MAILBOX_ADMIN_TOKEN` gates mailbox creation; `MAILBOX_SANS` lists the
addresses it will be reached on. See `deploy/` for the systemd unit.

**Give each instance a bundle.** Access is mutual TLS, so an instance without a
client certificate cannot complete a handshake at all:

```sh
ssh mailbox-host 'flightdeck-mailbox issue work-laptop' > work-laptop.json
```

**Point that instance at the host.** The endpoint accepts the bundle as-is with
a `url` added, so there is nothing to rename:

```sh
jq '. + {url: "https://<mailbox-host>"}' work-laptop.json \
  | curl -X PUT http://localhost:4300/api/shares/config \
      -H "X-API-Key: $FLIGHTDECK_KEY" -H 'Content-Type: application/json' -d @-
```

Add `admin_token` only where you want to *create* invites. An instance with a
bundle but no admin token can join shares but not start them — which is usually
what you want for a secondary machine.

**Share a project.** From the project drawer, name the other instance and
create an invite; paste it into that instance's "Join shared". The invite
carries the mailbox address, a client certificate, both mailbox tokens, and the
project's encryption key, so the joining instance needs no prior setup — and
the code should travel somewhere you trust and is shown only once.

`get_project_context` surfaces `rejected_approaches` (dead-end/out-of-scope
notes) and freshness (`activities_since_summary`) so an agent can judge whether
to trust the summary; items carry `acceptance_criteria` + `acceptance_unmet` (the
definition-of-done contract). `create_item`'s `idempotency_key` makes creation
safe to retry in autonomous loops; `log_activity`'s `confidence` distinguishes
human-confirmed truth from agent-inferred claims.

## Context effectiveness analytics

`record_context_impact` and `POST /api/context-impact` record one reported
effect of retrieved context in a caller-defined work session. The allowed
effect/mechanism pairs are:

- `helpful`: `decision_changed`, `prevented_error`,
  `duplicate_work_avoided`, or `reconstruction_saved`
- `neutral`: `ignored`
- `harmful`: `stale_or_incorrect`

Each report includes evidence and may include the relevant project item,
context references, a signed estimate of minutes saved or lost, and an
idempotency key. Identical retries return the original event; changed input
under an existing key returns a conflict. Impact events stay outside the
project activity feed so measurement does not become context noise. Raw
reports are available through `GET /api/context-impact`.

The usage report (`GET /api/usage?days=`, MCP `usage_report`) also carries an
`actors` block: per-caller calls, errors, orient vs write counts, searches,
latency, and top tools. The actor is the API key's name (the public connector
reports as `claude-connector`), so one key per client or device gives
per-device telemetry.

The existing REST and MCP usage report includes a `context_effectiveness`
section with contribution, prevented-error, duplicate-work-avoidance, harm,
and estimated-time measures across distinct `(actor, session_id)` pairs. Its
`measurement_basis` is always `reported_impacts`: these values
describe agent reports, not a proven causal effect. A controlled retrospective
or randomized evaluation is still required to establish what would have
happened without Flightdeck context.

`next_action` ranks open, unblocked items (dependency-aware via `link_items`
`blocks` edges); `digest` rolls up recent activity since a timestamp; `stale`
surfaces housekeeping targets for a scheduled agent. Webhooks (managed over the
HTTP API) POST a JSON envelope on `item.created`, `item.status_changed`, and
`activity.logged`, signed with `X-Flightdeck-Signature: sha256=…` when a secret
is set.

## Bug widget

Embed on any public site (uses an ingest-only key):

```html
<script src="http://100.79.61.79:4300/bug-widget.js"
        data-flightdeck-url="http://100.79.61.79:4300"
        data-site="finforge"
        data-key="fd_your_ingest_key" defer></script>
```

## Search tiers

`search` blends exact full-text (AND of every term), an **any-term** tier, and
**semantic** (meaning-based) recall with reciprocal-rank fusion; queries of one
or two words with no hit anywhere fall back to trigram for typos and ref
fragments.

The any-term tier runs when exact FTS returns fewer than 5 items
(`FLIGHTDECK_FTS_ANY_MIN_FTS`) and the query has 2+ lexemes. It ORs the
lexemes and keeps rows matching at least half of them
(`FLIGHTDECK_FTS_ANY_MIN_COVERAGE`, default `0.5`) and at least 2 lexemes for
3+ word queries — so a natural-language agent query lands on the item that
carries most of its words, while a never-filed topic sharing one word still
returns nothing.

`flightdeck search-eval --days N` replays the logged searches of the last N
days through the current engine (without logging) and prints a per-tier
before/after table, so a recall change is judged on real agent queries.

The semantic tier embeds items with OpenAI `text-embedding-3-small` (1536-dim,
pgvector HNSW cosine index) so conceptually-related items surface even with no
shared keywords.

- Requires the `vector` extension — the shared Postgres runs the drop-in
  `pgvector/pgvector:pg17` image.
- Set `OPENAI_API_KEY` (compose reads it from an untracked `.env`). Optional:
  `FLIGHTDECK_EMBED_MODEL` (default `text-embedding-3-small`),
  `FLIGHTDECK_SEMANTIC_MAX_DISTANCE` (default `0.6`).
- **If `OPENAI_API_KEY` is unset, the embedder no-ops and search degrades
  cleanly to lexical-only (FTS + trigram)** — nothing breaks.
- A background worker backfills missing embeddings (on create, and after a
  title/body edit invalidates them); writes never block on the embedding API.

## Develop

```bash
# backend (needs DATABASE_URL to the shared Postgres on localhost:5432)
export DATABASE_URL="postgres://postgres:postgres@localhost:5432/flightdeck"
go run ./cmd/flightdeck serve            # :8080

# regenerate type-safe queries after editing internal/store/queries/*.sql
sqlc generate

# CI (.github/workflows/ci.yml) runs go build/vet/test and the web build on push/PR.

# frontend (proxies /api to :8080)
cd web && npm install && npm run dev
```

## Layout

```
cmd/flightdeck/main.go   serve | migrate | keygen | keys; wires /api, /mcp, embedded UI
internal/store/          sqlc-generated queries + pgx pool + goose runner
internal/service/        shared logic (item create → activity, status_change log)
internal/api/            HTTP handlers
internal/mcp/            MCP SDK tool registrations
internal/auth/           X-API-Key middleware + scopes
internal/dto/            compact agent-friendly JSON shapes (shared api+mcp)
internal/embed/          OpenAI embeddings client (semantic search)
internal/pgvec/          NULL-aware pgvector.Vector wrapper
migrations/              goose SQL (embedded)
web/                     React + Vite + TS kanban (built → go:embed dist)
bug-widget.js            embeddable reporter (also served at /bug-widget.js)
```
