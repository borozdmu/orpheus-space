<p align="center">
  <a href="https://orpheus-agents.github.io/">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset=".github/orpheus-logo.svg">
      <img src=".github/orpheus-logo-light.svg" alt="Orpheus" width="240">
    </picture>
  </a>
</p>

# Orpheus Space

Shared settings for Orpheus agent users. Go 1.27, PostgreSQL 16.

Space manages and executes schedules through the Orpheus core. The API and worker
are separate commands using the same database and image.
[Orpheus Space Web](https://github.com/orpheus-agents/orpheus-space-web) provides the browser interface with its own SAML login.

## Local development

Requirements: Docker, Docker Compose v2.24 or newer, Make.

```sh
cp .env.dist .env
cp orpheus-space.toml.dist orpheus-space.toml
make start
curl -fsS http://localhost:9110/ready
curl -fsS -H 'Authorization: Bearer local-space-key' http://localhost:8010/api/v1/schedules
```

`make stop` preserves database volumes. The API listens on local port 8010 and
system probes on 9110; container defaults match core (8000/9100). Compose supplies
`.env`; the binary does not load dotenv files. Space uses its own database DSN.
Set `ORPHEUS_BASE_URL` and `ORPHEUS_API_KEY` in `.env` to connect a core instance
reachable from Docker. `make start-worker` starts the planner separately;
`make start` runs only the API/database. The worker requires core credentials;
the API can run without them, but catalog reads, result reads, creation and
selection validation returns 503. Unchanged services or clearing their full
selection require no service catalog. Local reads and other edits remain available.
Generated core client version: v0.6.0. No AgentBox credentials are needed here.

## API

See [profile and template selection](docs/profile-and-template-selection.md) for
defaults, validation and the migration of existing schedules.

The contract lives in [api/openapi.yaml](api/openapi.yaml), served as
`GET /openapi.json`. Generated Go server types and the public [Go client](client/README.md)
are checked into this repository. Import `github.com/orpheus-agents/orpheus-space/client`
and pin a release tag of the root module.

| Endpoint | Behavior |
| --- | --- |
| `GET/POST /api/v1/schedules` | List/create schedules |
| `GET/PATCH/DELETE /api/v1/schedules/{id}` | Read/edit/soft delete |
| `GET /api/v2/schedules/{id}/edit-receipt` | Read a positive conditional-edit receipt or an unknown outcome |
| `GET /api/v1/services` | Complete service catalog, descriptions and ENV names without values |
| `GET /api/v1/profiles` | Public Orpheus profiles with descriptions and `is_default` |
| `GET /api/v1/templates` | Orpheus templates with descriptions and `is_default` |
| `GET /api/v1/schedules/settings` | Browser auth mode |
| `POST /api/v1/schedules/preview` | Five future UTC times for cron/timezone |
| `GET /api/v1/schedules/{id}/occurrences` | Stored history, cursor pagination |
| `GET /api/v1/schedules/{id}/occurrences/{occurrence_id}` | Stored status/error and observation time |
| `GET /api/v1/schedules/{id}/occurrences/{occurrence_id}/result` | Explicit core read of current run status, final message and error |
| `POST /api/v1/schedules/{id}/reset-session` | Detach reusable session; 409 while an occurrence is active |
| `GET /api/v1/auth/session` | Public browser access state |

All users with access can read all public schedules and their history/results.
The [private gateway API](docs/private-schedules.md) accepts immutable
workspace-scoped Provider principals. Public schedules and portal logins
continue to use email addresses. SAML
administrators listed in `[access].admin_emails` can manage any schedule; other
SAML users can create only for themselves and change only schedules whose
`owner_email` matches their session email. This includes pause/resume, delete
and session reset. Only administrators can assign, change or clear an owner.
Users without a session email can only read. Bearer keys and local `anonymous`
mode retain full access. Missing owner means a shared schedule, editable only
with full access. Each response includes `can_edit` for the current caller;
deleted schedules always report false. Repeated
`owner_email` filters use OR semantics; `unowned=true` selects shared schedules
and cannot be combined with email filters. Email addresses are trimmed/lowercased;
provider-specific aliases are not merged. List order is `(created_at DESC, id DESC)`.
Pass `next_cursor` back as `cursor` with the same filters. New inserts do not enter
an ongoing traversal; edits and deletions reflect current data.

### Conditional edits (v2)

`GET /api/v2/schedules/{id}` returns `Schedule-Revision` for that row's stored
editable fields and deletion. It is an opaque edit token, not an ETag of the
response: execution history, next run, links and `can_edit` may change independently.
`PATCH` on the same v2 path requires exactly one `If-Schedule-Revision` from that
GET and a nonzero UUID `Idempotency-Key`. Persist the key before sending; retry
an ambiguous response using the identical key, revision and JSON patch; the server epoch must not have changed.
The receipt and update commit in one Space database transaction. The receipt
stores only a request fingerprint, schedule ID, revisions and a domain-separated
hash of the external epoch, not a copy of the prompt or card. Existing receipts
without an epoch binding cannot be recovered through the read-only lookup.
Replays recheck current management access and deletion. A subsequent owner
change after the receipt is recorded invalidates replay, even if the original
owner is later restored. If no later edit occurred, replay returns the current
card; live execution fields can differ.
If a later edit occurred, 409 `already_applied_current_changed` confirms that the
original operation committed without returning a historical card. A key reused
for a different request returns 409 `idempotency_conflict`; a stale revision
without a receipt returns 412. Receipt keys never expire; operators must monitor
storage growth.

`GET /api/v2/schedules/{id}/edit-receipt` accepts the update UUID in the
`Idempotency-Key` header and returns `applied` with the opaque applied revision,
only when the current principal can manage the non-deleted schedule and its
owner generation and external epoch still match. Every other case, including a
missing or uncommitted receipt, a legacy receipt without an epoch binding, a
subsequent owner change or ABA, a wrong schedule/key, and a changed epoch,
returns `unknown`.
A timeout or storage error is also an unknown outcome. **Unknown never proves
failure and does not by itself authorize a PATCH retry.** Only the separately
reviewed original idempotency protocol can decide whether to retry with the
same request, key and epoch and independent current authorization.

The positive receipt proves only that an edit committed under this key for this
schedule and epoch; it does not prove which patch was intended or authorize a
later action. The gateway must create and durably bind a unique key to its exact
intent, reauthenticate the actor and route, and preserve the journal and epoch
across recovery. If that continuity is lost, stop with an unknown outcome. The
Space shared bearer is not human, tenant, or delivery-route identity. The
returned applied revision describes the committed edit, not necessarily the
current schedule. Generic Space permits administrators to transfer ownership in
the conditional edit itself. That edit's receipt uses the resulting owner
generation: the new owner who knows the key may receive `applied`, while the
old owner receives `unknown`. A receipt does not identify the editing actor or
prove ownership was not transferred; gateway ordinary edits must forbid transfer
independently. Create and update keys use separate namespaces.

On restore or epoch rotation, rotate the external revision epoch before serving
traffic and fence every stale replica and old binary. Without that deployment
fence, an old process may answer under its old epoch; this endpoint cannot prove
the configuration is globally current. Permission and owner checks are local
point-in-time checks, not cross-service atomic revocation.

Request fingerprints may reveal information about low-entropy
inputs: restrict database access and do not log them. Existing v1 clients and their unconditional PATCH are unchanged. During a
mixed-version rollout, old servers return 404 on v2; treat this as unavailable,
not permission to fall back to v1. A response timeout may occur after commit.
Current access is checked while holding the schedule row lock; an already checked
response can race a later revocation after that lock is released. Space's shared
bearer is a service credential, not proof of a person or tenant; the gateway must
establish those separately. The receipt does not make Space and Box storage atomic.

The v2 route returns 503 unless `ORPHEUS_SCHEDULE_REVISION_EPOCH` is set to a
nonzero canonical UUID. Use the same externally managed value on every API replica;
keep it outside database backups. This is an edit-concurrency feature, not an
access-control boundary or protection from database administrators. It does not
make external gateway registrations and Space writes one transaction: an external
registration can change independently before or after a Space conditional update.

Before enabling conditional clients, apply migrations, ensure every writer uses the
revision trigger, and verify that the v2 route and header work through the actual
load balancer. Old binaries must never serve the v2 path. Before any restore,
rollback or migration down/up, stop and drain all API and worker instances and
other writers, disable conditional traffic, rotate the epoch to a fresh UUID on
all API replicas, restore the database and migrations, then start only compatible
instances with the same new epoch. Rotate on database cloning too. Never reuse an
old epoch or run replicas with different epochs against one database. Rotation
invalidates all previously issued revisions; clients must fetch a new one. Keep v2
unavailable until these steps are complete; if the trigger is disabled or bypassed,
rotate the epoch before re-enabling it. These are operational requirements, not
conditions automatically enforced by Space.

Each schedule object includes `url`, an absolute Space Web card link built from
`ORPHEUS_PUBLIC_URL`, or null when that setting is absent. Links use the configured
public origin, not request headers or the CLI host. They are computed at response
time, including idempotent replays; changing the public origin updates links
without changing stored schedules.

Create requires name, prompt, five-field cron and IANA timezone. Defaults are
`profile` and `template` from execution settings, `status=active`,
`session_mode=new`, `model=null`, `owner_email=null`, `services=[]`. For SAML
non-admins, an omitted owner uses the session email; explicitly passing another
owner or null returns 403 `schedule_forbidden`. PATCH permits repeating one's
own normalized email but cannot change or clear it.
Macros, seconds, years and inline TZ are rejected. `Local` is not a timezone input.
DST follows cron wall-clock semantics: missing times are skipped, repeated times
occur twice. Preview uses the same parser as persistence.

Send a UUID `Idempotency-Key` when creating: retries of the same normalized input
return the original response, including after later edits/deletion; a different
input returns 409. Permissions are checked before replay. The replay's
`can_edit` uses current ownership/deletion, even though its other schedule fields
remain the original snapshot. Keys do not expire. PATCH changes only supplied fields; null
clears model/owner, while `services: []` clears selected services. Pause removes the next
run time. Resume or cron/timezone changes calculate a new future time. Other edits
preserve the planned time. DELETE hides a schedule from lists but keeps its card
with `deleted_at`; repeated DELETE returns 204.

Errors use `error: {code, message, phase, details}`. Validation details identify
the location and field, for example `["body", "name"]` or `["query", "limit"]`,
with codes such as `required`, `invalid_type`, `unknown_field` and `invalid_value`.
API responses are no-store.

## Execution and recovery

Operators can configure [explicit execution bindings](docs/execution-bindings.md)
for a selected service, with fixed owner mappings and hook-only delivery
credentials. Bindings require a compatible core and an appropriately scoped
schedule-management boundary; an owner email alone grants no data authority.

The worker holds a PostgreSQL advisory lock on a dedicated connection; a second
worker waits, retrying acquisition once per second on its dedicated connection.
While waiting, `/health` returns 200 and `/ready` returns 503; no schedules are
planned or dispatched. The worker logs `lock_busy` once and `lock_acquired` when
leadership becomes available. SIGTERM cancels the wait and closes the connection.
Database connection/query failures still stop the worker. Connection loss after
acquisition cancels requests and stops planning. Run one replica with Recreate.
Eight concurrent requests, HTTP timeouts, and bounded backoff isolate unavailable
schedules. System probes run on the worker's own
9100 listener, separate from the API container.

After downtime, only the latest due period is considered. Periods during a
previous run are skipped using its actual `finished_at`; unknown outcomes block
new execution until reconciled. There is no catch-up queue. `accepted` means the
core accepted the request; `run_status` records execution separately. Read errors
retain the last status and `observed_at`, setting `sync_error_code`.

This includes core 404 (`run_not_found` / `session_not_found`): Space keeps polling,
blocks further executions and returns 409 on session reset. A missing run does not
prove completion; for example, a wrong core URL may hide a still-running task.
Check `ORPHEUS_BASE_URL` and restore access to the original core/run. Once its
terminal status is observed, planning resumes using its actual `finished_at`.
If the core data is permanently lost, operator investigation is required; there
is no automatic failure or force-reset API.

Agent message front matter renders `scheduled_at` and `dispatched_at` in the
schedule's timezone with the applicable UTC offset. `last_successful_run` contains
`scheduled_at`, `execution_started_at` (when known), and `finished_at` of the
most recent earlier run with status `completed` for this schedule. It is omitted
until the first success. Failed, cancelled, or skipped occurrences do not advance
it; resetting the reusable session does not clear schedule history. Metadata
contains the same previous-run timestamps in UTC. These times help the agent
choose a reporting period, but do not assert which data the previous run processed.

```yaml
last_successful_run:
    scheduled_at: 2026-10-02T09:00:00+03:00
    execution_started_at: 2026-10-02T09:00:02+03:00
    finished_at: 2026-10-02T09:02:10+03:00
```

The previous success is read when preparing the request and saved with it.
Retries preserve these timestamps even if stored history later changes.

Before dispatch, Space persists the exact request bytes, path and idempotency key.
Retries and restarts reuse them. Pause/delete cancels pending work; dispatching
work is reconciled even after pause/delete, without cancelling an accepted run.
An uncertain outcome stays unresolved on later auth/replay errors. Agent failures
are not retried automatically. None of the snapshots contain secret ENV values.

`new` creates single-run sessions. `reuse` continues the same session until profile,
template, model, service codes, session mode or effective base configuration changes,
or an explicit reset. Prompt/name/owner/cron edits preserve session history. Old sessions are not
deleted by Space. Capacity and session-busy errors retry the same request;
idempotency conflicts block that occurrence for operator investigation.

Lists, cards, history, settings and reset use only Space's database. Catalog
endpoints and `result` explicitly read Orpheus. Result reads never write returned
text/status back to local history.
Missing runs return 404, not-started occurrences 409, and core auth/network failures
503. The core remains the only archive of messages and full results.

## Configuration and authentication

Configure browser administrators in `orpheus-space.toml`:

```toml
[access]
admin_emails = ["admin@example.com"]
```

An omitted or empty list means no SAML administrators. Addresses use the same
normalization as ownership; invalid addresses and normalized duplicates fail
startup. Restart the API after changes; existing sessions acquire their current
permissions on their next request without another login. This section does not
affect execution settings or reusable session fingerprints. Before upgrading,
configure administrators to retain browser management of shared schedules.

| Environment | Purpose |
| --- | --- |
| `ORPHEUS_BASE_URL`, `ORPHEUS_API_KEY` | Core origin/key for dispatch, polling and explicit results |
| `ORPHEUS_PRIVATE_WORKER_URL`, `ORPHEUS_PRIVATE_WORKER_API_KEY` | Worker-only private dispatch endpoint/key, required together when `ORPHEUS_PRIVATE_EXECUTION_VERIFIED=true`; exact `http://127.0.0.1:<1024..65535>`, independent key, no fallback to ordinary Core |
| `DATABASE_URL` | Space's PostgreSQL DSN; required |
| `PUBLIC_API_KEYS` | JSON array of Space Bearer keys |
| `ORPHEUS_BROWSER_AUTH` | `api_only` (default), explicit local `anonymous`, or `saml` |
| `ORPHEUS_PUBLIC_URL` | Exact HTTP(S) origin; web origin for schedule links and browser writes; HTTPS for SAML |
| `ORPHEUS_SCHEDULE_REVISION_EPOCH` | Optional externally managed nonzero canonical UUID enabling v2 conditional edits; rotate after restore/rollback as described above |
| `ORPHEUS_CONFIG_FILE` | Space access and execution TOML, default `orpheus-space.toml` |
| `ORPHEUS_MIGRATIONS_DIR` | Goose files, default `migrations` |
| `ORPHEUS_HOST`, `ORPHEUS_PORT` | API bind, defaults `0.0.0.0:8000` |
| `ORPHEUS_SYSTEM_HOST`, `ORPHEUS_SYSTEM_PORT` | System bind, defaults `0.0.0.0:9100` |
| `WORKER_POLL_SECONDS` | Positive polling interval in seconds, default 1; fractions supported. Lock monitoring stays at 1 second |
| `MAX_REQUEST_BYTES` | Body limit, default 1048576, range 4096–1048576 |

A valid Bearer key grants read/write access. Any supplied invalid or empty
Authorization header returns 401 without falling back to cookies or anonymous access.
Without Bearer, `api_only` returns 401, `anonymous` allows reads/writes, and `saml`
requires a valid Space browser session. Cookie and anonymous writes require the
exact configured Origin and `X-Orpheus-CSRF: 1`. The IdP callback validates its
signed response, pending request and browser nonce instead of that CSRF header.

SAML uses the same configuration names and SP-initiated flow as core:
`SAML_SP_ENTITY_ID`, `SAML_IDP_METADATA_FILE`, `SAML_SP_CERT_FILE`,
`SAML_SP_KEY_FILE`, `BROWSER_SESSION_TTL_SECONDS` (43200 by default, 300–86400).
Configure a separate Keycloak client, HTTPS public origin, and POST ACS
`<origin>/auth/callback`; metadata is served at `/saml/metadata`.
The certificate/key can be shared with core when configured by the operator;
client identity, database records and cookies remain separate.
`serve` reads metadata and keys at startup; restart it after rotating files.
`worker` does not read SAML files or require these settings.

`GET /api/v1/auth/session` reports mode, authenticated/read/write access,
`can_manage_all`, nullable
user (subject, display name and email) and expiry. Email is normalized using the
same rules as schedule ownership. Configure an IdP attribute whose Name or
FriendlyName is `email` (in Keycloak, a User Property mapper from `email` to SAML
attribute `email`). An email-format NameID is also accepted. Since email grants ownership and admin
rights, the IdP must supply a verified organizational identity: users must not
be able to assert an arbitrary email, including another user's or an admin's.
Space trusts the signed IdP assertion and does not independently verify mailbox
ownership. Missing or invalid email stays null, allowing read access only.
`write_access` means the caller can
create and modify permitted schedules; `can_manage_all` additionally allows
managing every owner, and is also true for Bearer and anonymous access.
Existing browser sessions acquire
email on the next SAML login. `/auth/login?next=/schedules` starts login;
`next` must be a local path. `POST /auth/logout` requires Origin/CSRF and revokes
only Space's local session. It does not sign out of Keycloak or core. The
`__Host-orpheus_space_session` cookie is Secure, HttpOnly, SameSite=Lax, Path=/,
without Domain. Core cookies and client email headers do not confer access.
No authorization request calls core. Auth storage failure returns 503 without
clearing the cookie. Invalid/expired cookies produce 401 on protected routes;
the public session endpoint clears them and reports an unauthenticated state.

Only hashes of opaque session/nonce tokens are stored. Pending login consumption
and session creation are atomic. Every 10 minutes the active worker removes expired
login requests and browser sessions in bounded batches. With
`ORPHEUS_PRIVATE_EXECUTION_VERIFIED=true` on both commands, the API takes over
cleanup through its public `DATABASE_URL` (`space_legacy`). The private worker
needs no browser table access. On rollback, disable the flag on both commands
and restore the worker's legacy connection to resume worker cleanup.

Space checks ownership inside write transactions. Transferring a schedule
revokes the previous owner's write access.
Login/callback/metadata return 404 outside SAML.

The TOML configuration follows core's agent/sandbox/limits structure; see
[orpheus-space.toml.dist](orpheus-space.toml.dist). `instructions_file` and inline
`instructions` are mutually exclusive. Omitting both preserves core profile
instructions. An explicit empty string clears them. Schedules store only explicit
service codes, with no defaults or base ENV lists. All callers with read access
can browse the complete core catalog. Users who can edit a schedule can select
any service, including one with a Space API key. The key retains full API access.

Unknown service codes return 422. Any changed nonempty service selection,
including partial removal, or resuming a paused schedule validates the catalog. Unchanged selections and clearing services can be
saved while core is unavailable. The core worker resolves ENV values. A service
selection change starts new context for reusable sessions. After changing ENV
membership under the same service code, reset the schedule's context to apply it.
Prepared occurrence requests retain their original body and idempotency key.

## Development checks

All tools run in containers; host Go/Python is unnecessary.

| Command | Purpose |
| --- | --- |
| `make tools` / `tools-build` | Ensure/rebuild pinned tools image |
| `make start` / `stop` / `migrate` | Local API and PostgreSQL lifecycle |
| `make generate` / `generate-check` | OpenAPI server/client and sqlc generation/check |
| `make generate-client` / `generate-client-check` | Client-only generation/check |
| `make sqlc-check` | Prepare queries against an isolated Goose schema |
| `make fix` / `gofix` | Format and apply Go fixes |
| `make test` / `test-go-race` | Unit, PostgreSQL, migration and race tests |
| `make test-client` / `build-client` | Public client checks |
| `make lint` / `deadcode` / `vuln` | API/Go/Docker lint, dead code, vulnerability scans |
| `make build` / `docker-build` / `smoke` | Compile/build and test production image |
| `make test-saml` | Signed SAML round trip against an isolated test Keycloak |
| `make check` | Full applicable suite |

Tests use isolated schemas on `test-db` and exercise migrations Up/Down/Up.
Unit and integration tests sign SAML responses with a fixture IdP; `make test-saml`
additionally runs login, SSO re-login, logout and revocation against a real Keycloak
in Compose (profile `saml-test`, no production credentials). Run it after SAML changes.
`/health` checks the process; `/ready` requires all migrations shipped with the
service to be applied. System routes are not mounted on the public API listener.
SIGTERM drains HTTP requests. Unexpected API failures log the method, route pattern, innermost error type and,
for PostgreSQL errors, SQLSTATE without error text or request values. Cancelled
requests are not logged as failures. Invalid TOML
reports its line and column without including configuration values. Command
failures include `phase`, a safe `reason`, the underlying `error_type`, and
`sqlstate` for PostgreSQL errors. Worker phases distinguish configuration,
database setup, migrations, leadership acquisition, probes and scheduler execution.
Raw database, network and upstream error messages are not logged.

## CI and release

PR and main CI run `make check` and `make smoke`. After review and green PR CI,
merge and tag the merge commit without waiting for repeated main CI. Version tags
publish `retailcrm/orpheus-space` for linux/amd64 and linux/arm64 using
`vars.DOCKERHUB_USERNAME` and `secrets.DOCKERHUB_TOKEN`. Public client source shares
the same module tag. CLI binaries, skill assets and checksums are attached by tag CI.

## CLI and agent skill

Download the Linux amd64/arm64 CLI archive and skill archive from the same GitHub
release, verify them against `checksums.txt`, and put the binary on PATH. Unpack
`orpheus-space_<version>_skill.tar.gz` into the agent's skills directory; keep the
`references/` subdirectory. The server image and CLI are separate executables.

```sh
export ORPHEUS_SPACE_HOST=http://localhost:8010
export ORPHEUS_SPACE_API_KEY=local-space-key
orpheus-space schedule list --owner-email alice@example.com --json
orpheus-space services --json
orpheus-space profiles --json
orpheus-space templates --json
orpheus-space schedule create --file schedule.json --json
orpheus-space schedule history <id> --json
orpheus-space schedule result <id> <occurrence-id> --json
```

`--file -` reads stdin. `--host` overrides the origin; keys are accepted only via
ENV. Redirects are never followed. Output is JSON, indented by default or compact
with `--json`; errors are JSON on stderr. Exit codes: 0 success, 1 error.
Each list/history call reads one page. Reuse `next_cursor` with the same filters.
`profiles`, `templates` and `result` explicitly access Orpheus; other reads use
Space's stored data.

Create generates an idempotency UUID or accepts `--idempotency-key`. After an error,
the diagnostic includes that key: retry the same input with the same key. The CLI
does not retry automatically. API error diagnostics contain HTTP status and a
known error code, not arbitrary upstream messages or credential-bearing URLs.

See [the agent skill](skills/orpheus-space/SKILL.md) for author identification from
connector metadata, ownership filters, prompt context, timezone and service selection.
Mattermost is one example of a connector metadata contract.
These are agent instructions, not server authorization rules.

`make build-cli` checks the CLI build; `make release-cli VERSION=dev` produces
Linux archives, the complete skill and checksums under `bin/release/`. Tag CI
publishes these alongside the server image. For a local sandbox test, install
these files only in a temporary sandbox; production template integration is separate.
