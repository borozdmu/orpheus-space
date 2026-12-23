# Private schedules (opt-in, gateway only)

The private gateway can write a verified Provider owner into the existing
`owner_email` field as `provider:<workspace UUID>:<principal ID>`. The
workspace must match the authenticated gateway scope. The principal is a
positive signed 64-bit integer in canonical decimal form. The gateway gets
both values from the same authorized run. A client cannot select either.
Receipts cover the complete value. Edits preserve it. Previously stored
email owners retain their identity and execution settings.

The private worker passes this identity to its local dispatch service only.
It omits it from message text and metadata. Provider-owned jobs obtain fresh
authorization from the dispatcher for each occurrence. They cannot inherit
an email owner's execution scope, hooks or hook credentials.

## Separate receipt reader

The optional reader peer is enabled only by setting
`ORPHEUS_PRIVATE_RECEIPT_READER_PINS` (JSON: SPKI → workspace) and
`ORPHEUS_PRIVATE_RECEIPT_READER_DATABASE_URL` together. Its key must not also
be used as a gateway key. Only POST create-receipt verification,
GET of the exact card and GET of a specific occurrence by its ID are allowed; the list
and result of occurrences are unavailable. Workspace, agent and binding are checked as usual.
Capability `space-private-receipt-reader.v3` explicitly declares the exact
occurrence format `exact-v2`; it differs from the ordinary history card and must not
be passed to an old history client as a compatible structure. In addition to the previous
fields it returns `request_body_sha256` — the SHA-256 of the actually prepared
bytes of `request_body`, computed by SQL, not `fingerprint`; the body is not disclosed.
Existing gateway peers and their rights are unchanged.

After migrations 18, 20 and 21, the operator separately creates an unprivileged login
`space_private_receipt_reader` with SELECT on `schedules` and `private_schedule_receipts`,
and on `schedule_occurrences` only on the columns `id`, `schedule_id`, `scheduled_at`,
`state`, `session_id`, `run_id`, `private_revision`, `request_key`, `fingerprint`.
The operator reassigns ownership of view `private_receipt_reader_occurrence_digests`
(`security_barrier=true`) to `space_private_api` without superuser, CREATE and
rolbypassrls and explicitly grants `SELECT` on this view only to the reader.
`request_body` and the remaining columns are unavailable; other rights and access to sequences
are not granted. `private_revision` lets the consumer compare the revision at which
the run was prepared with the current card, but does not make this check atomic. The role
can see private rows of all teams by SQL reads; access to the SQL account
must be only at the server, and scope restriction is enforced by the HTTP handler.
The application fails on excess privileges in the current schema, standby or
database identity mismatch; each reader acquire rechecks the physical
identity. These checks do not replace a privilege audit in other schemas or functions,
or the external fence and epoch rotation on restore. Operation through a pooler or
failover without verifying these conditions is not ready for release. Obtaining
`pg_control_system()` is verified on PostgreSQL 16; other versions are unconfirmed.

Private schedules have an immutable `(workspace, agent generation, binding UUID, owner, profile, template, services, session mode)` and start paused. They are never public Space schedules. Public API keys, SAML users and SAML admins cannot enumerate, read, edit or delete one, or read its history or results. The legacy portal and existing schedule semantics are unchanged. This API is not the admin cabinet or a browser interface.

## Transport and authorization

- A separate HTTPS listener negotiates TLS 1.3 only. Space authenticates the connecting gateway's operator-pinned leaf SPKI at the handshake and before handling the request. Each approved gateway key maps to exactly one workspace; a mismatched workspace claim is refused before body access. The gateway must verify the server identity and pin its leaf SPKI. No plaintext, forwarded client certificate, public key, SAML cookie or public reverse-proxy entry is supported.
- The pinned gateway is a trusted broker for every agent in its pinned workspace. Space does not enforce human Kord permissions: the broker must independently check fresh Provider permission for the exact workspace and agent generation before each request and for every list entry before display, and resolve the immutable registration binding. It must not pass through model- or UI-supplied actor or scope claims. Another editor whom the gateway authorizes for the same scope may edit without changing the owner. Never distribute this key to tools, agents or browser clients, or enable the route before the verified Provider broker is mounted.
- Routes require exactly one `Schedule-Workspace` and `Schedule-Agent` (case-sensitive `[A-Za-z0-9._:-]{1,200}`) and `Schedule-Binding` (canonical nonzero UUID). Metadata inventory omits `Schedule-Binding`. Binding is globally unique; choose and persist a fresh random UUID for each registration. IDs are not credentials.

| Method and path (prefix `/internal/v1/private-schedules`) | Response |
| --- | --- |
| `GET` (root) | `200` metadata-only page for the requested workspace and agent; no brief text. |
| `POST` (root) | `201` native Schedule, `Schedule-Revision`. JSON create fields; paused, new session, optional model, required owner. Profile/template default to operator execution defaults. |
| `GET /{id}` | `200` native Schedule, `Schedule-Revision`; wrong binding, legacy ID or absent record: `404`. |
| `PATCH /{id}` | `200` native Schedule, `Schedule-Revision`. Only `name`, `prompt`, `cron`, `timezone`, `status`, `model`; requires the opaque token in `If-Schedule-Revision`. Mismatch: `412`. `status:active` is an explicit gateway-authorized activation. |
| `DELETE /{id}` | Soft delete with the original `If-Schedule-Revision` and an edit key. No body or query parameters. Returns `200`, `Schedule-Revision` and the deletion receipt. |
| `GET /create-receipt` | `200` with receipt for the exact create key and scope. |
| `POST /create-receipt` | Read-only comparison of the submitted create body with the stored normalized input for the exact key and scope. Returns the same receipt format; mismatch and missing receipt both return `unknown`. |
| `GET /{id}/edit-receipt` | `200` with receipt for the exact edit or deletion key, schedule and scope. |
| `GET /{id}/occurrences[/{occurrence_id}[/result]]` | `200` scoped private history/status/result after a current authorization at the trusted gateway. |

Receipt verification confirms the normalized input, not byte-for-byte JSON equality. The normalization is the same as creation, including default profile and template. An operator changing these defaults between creation and verification may cause a safe mismatch. The input is validated again using the current time; a request no longer valid then fails validation instead of confirming the receipt. The comparison never creates a schedule. As with the existing lookup, `unknown` is not proof of failure or permission to repeat a write. Older servers return `405` for this new method; clients must fail closed.

The model override has the same semantics as ordinary Space: a nonempty string chooses that model in the existing execution profile, omission uses that profile default on create and preserves the current override on edit, and explicit `null` clears the override. The trusted gateway must authorize the selected model for the operator-owned agent profile; the string is not authority to change the profile, sandbox, data scope, or delivery. Space does not claim that its old Core catalog supplies an independent per-agent model entitlement.

All mutations and receipt lookups require one canonical, nonzero `Idempotency-Key` UUID. Create and edit are separate key namespaces scoped to a binding. PATCH and DELETE share the edit namespace. Responses never carry a public Space card URL. Bodies are UTF-8 JSON (unique keys, valid Unicode), up to 1 MiB; prompts are stored intact, including whitespace. JSON content type is `application/json`. A conflicting intent under the same key returns `409 idempotency_conflict`. A replay after a later edit returns `409 already_applied_current_changed` and no historical card. Receipt lookup returns `{"status":"applied","schedule_id":"…","applied_revision":"…"}` for a committed operation, or `{"status":"unknown","schedule_id":null,"applied_revision":null}` for no matching proof. Timeouts and storage errors are also unknown. **Unknown must not be used to retry or replace the mutation.** Persist the exact input, scope, key and epoch before a write; use read-only recovery, never a public endpoint fallback. A positive receipt confirms a database commit, not current activation, delivery authority, or current content.

## Conditional deletion

The gateway must authorize the action against the original registration and current Provider rights. Use the private management credential and the exact schedule revision. Cabinet reads still require the [separate viewer permit](private-viewer.md). For edits from the cabinet, omit the model and all execution and delivery fields. Pause with `{"status":"paused"}`.

DELETE locks the same row as PATCH and worker admission. A stale revision returns `412`. A successful deletion sets `deleted_at`, pauses the schedule, clears the next run, cancels pending occurrences and commits one edit receipt in the same transaction. The original binding stays reserved. Space retains the schedule and its history, but excludes them from inventory, cards, viewer reads, occurrences and results.

The response and subsequent `GET /{id}/edit-receipt` for the deletion key contain only `status` set to `applied`, `schedule_id`, `applied_revision` and the stored UTC timestamp `deleted_at` (RFC 3339). Repeating DELETE with the original revision and key returns the same proof. Reusing the deletion key for a different revision or a PATCH returns `409`. A new key on a deleted schedule returns `404`. Other receipt lookups for the deleted schedule return `unknown`. After a lost response, use the read-only receipt lookup. An absent card does not prove a specific deletion.

## Native worker and output scope

Private execution is disabled unless the operator explicitly sets `ORPHEUS_PRIVATE_EXECUTION_VERIFIED=true` on both the private API and new worker. The existing worker uses the same planner, occurrence state and old Core `POST /api/v1/sessions`; no signed occurrence, Core Actions, new scheduler, or reuse. A paused or unactivated cron is not planned. Before an outbound attempt, the worker takes the same schedule lock as the editor and checks the exact revision prepared for that occurrence. An edit, pause or deletion that commits first fences that prepared request. An ambiguous outbound outcome is never resubmitted on the private path, even if its revision is unchanged. The nonterminal occurrence blocks later slots until an operator reconciles against authoritative Core evidence; this release has no automatic reconciliation path. An edit, pause or deletion does not recall an attempt already admitted, any accepted Core run, or data already processed. Use the same external revision epoch on all API and worker replicas.

When `ORPHEUS_PRIVATE_EXECUTION_VERIFIED=true`, the worker additionally requires `ORPHEUS_PRIVATE_WORKER_URL` and a non-empty `ORPHEUS_PRIVATE_WORKER_API_KEY` different from `ORPHEUS_API_KEY`; configured values are never logged. The URL must be exactly `http://127.0.0.1:<1024..65535>`, with no path, query, fragment or userinfo: this is the loopback listener opened by Box `RootNativeRuntime.listen` in the same network namespace. Missing or invalid settings fail worker startup before any private send. Private occurrences dispatch, observe accepted runs and reconcile `session_busy` only through this endpoint; failure there never falls back to the ordinary Core. Legacy occurrences continue through `ORPHEUS_BASE_URL`/`ORPHEUS_API_KEY` in the same process. Without the verified flag, old workers ignore the new settings and behave unchanged.

See the [private OpenAPI](../api/private-schedules.openapi.yaml) for the full gateway wire.

The existing Core request contains the full prompt. Only enable where every admitted agent's Core session, run, history and results are visible only to the appropriate operators and users. Core `447638c` admits SAML readers and read-only keys to generic session/history routes with no per-schedule isolation. A shared Core with such readers is not a suitable target; this is a deployment prerequisite, not a hardcoded restriction to one user or agent.

Core's existing run-only `ORPHEUS_SPACE_CONTEXT` carries `version=private-v1`, `workspace`, `agent`, `binding_id`, `schedule_revision`, existing schedule/occurrence UUIDs, owner and scheduled time. These fields are references, not bearer rights. Provider/Box must authenticate the trusted runtime and recheck the exact registration, revision, current data permission and destination membership before source reads or delivery. Ordinary prompt/front matter must never establish this authority. Verify the approved worker route, profile/template/services, run-only delivery and Core readership with real operator evidence before enabling. The existing single-target Telegram/Mattermost helper by itself proves none of this. The feature does not implement external gates, a cabinet disclosure verifier, a workspace-wide browser inventory or provisioning. For cabinet prompt access, use a distinct verified Provider `viewer-read` contract bound to current revision and full prompt digest; never make the management credential available to the browser. Keep activation unavailable until those gates are in place.

## Database and rollout fence

Apply migration 15 with a dedicated migration role; the application roles must not own the schema/tables/functions, have schema `CREATE`, `BYPASSRLS`, be superusers, or be able to assume a more privileged role. The API checks its public and private database identities on listener startup; the new worker checks its identity before private execution. The database uses forced row-level security for schedules, occurrences, and private receipts. Public SQL also filters private rows explicitly, including the list watermark. Private schedules and occurrences use separate descending sequences; private work does not advance public cursors. A single legacy API/worker database role can still be used by those two legacy services, but must be an unprivileged login; **do not keep any old instance using the former owner/superuser or new private worker role**. Closely review other readers, inherited privileges, role grants, SECURITY DEFINER functions, backups/replicas and every discarded/rotated credential. The checks are not a cluster-wide inventory or evidence that old connections were fenced.

Provision separately:

| Identity | Required grants in the application schema |
| --- | --- |
| Legacy runtime (public API and rollback worker) | Schema `USAGE`; existing normal DML on legacy tables, sequences and migrations read. Never grant membership in a private or migration role. |
| `space_private_api` login | Schema `USAGE`; `SELECT, INSERT, UPDATE` on schedules; `SELECT, UPDATE` on schedule occurrences; `SELECT, INSERT` on private receipts; `USAGE` on `private_schedule_sequence`. No DELETE, TRUNCATE, DDL, or schema ownership. |
| `space_private_worker` login | Schema `USAGE`; `SELECT` on migrations; `SELECT` on schedules and `UPDATE` only on next-run and reusable-state columns; `SELECT, INSERT, UPDATE` on occurrences; `USAGE` on both the legacy occurrence sequence and `private_occurrence_sequence`. No receipts, DELETE, TRUNCATE, DDL, or schema ownership. |

Rollout:

1. Verify Kord/Provider/Box and Core audience above in isolation. Keep private execution disabled. Drain all old writers including old worker; check database sessions and retire privileged credentials before enabling. Do not copy application or private credentials to an older binary.
2. Apply the migration, provision the roles, verify direct old worker and old API behavior with their fenced login, then start the upgraded server and worker. The API's `DATABASE_URL` remains the legacy/public connection. Configure `ORPHEUS_PRIVATE_SCHEDULES_ADDRESS`, `ORPHEUS_PRIVATE_SCHEDULES_DATABASE_URL`, `ORPHEUS_PRIVATE_SCHEDULES_CERT`, `ORPHEUS_PRIVATE_SCHEDULES_KEY`, `ORPHEUS_PRIVATE_GATEWAY_WORKSPACE_PINS` (JSON map of lowercase hex leaf SPKI SHA-256 to workspace), and `ORPHEUS_SCHEDULE_REVISION_EPOCH`. Route the private listener directly from the authenticated gateway, not through the public virtual host. Do not enable private execution with different databases or epochs across processes.
3. Verify failing and successful mTLS, tenant scope, positive receipts, and protected result handling. Enable private execution only after documenting the external gates. Changing the Core target or its audience requires re-attestation.
4. For rollback, disable private ingress and the execute flag, drain dispatch/existing accepted runs, revoke private runtime credentials, rotate the revision epoch, and start an old worker or API only with the fenced legacy role. Keep migration 15 applied while any private rows remain, even soft-deleted. Down migration locks and refuses if any private schedule is present. For a full down migration, stop writers first and use an explicitly approved archive-and-purge procedure under the migration role, then rotate the epoch and verify roles again; do not make a public copy of the schedules. Apply the same fencing and epoch rotation on restore. No restore/down/up is a safe replay boundary for a missing receipt.

Migration 17 allows an explicit model override on a private row and otherwise retains the execution binding fence. A down migration refuses while any private explicit override remains, including on retired rows; it does not erase choices. Stop writers and use an explicitly authorized downgrade procedure rather than assigning null automatically.
