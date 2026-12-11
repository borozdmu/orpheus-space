# Private scheduled occurrence admission

Space remains the only scheduler. The [private OpenAPI contract](../api/occurrence-admission.json) is not mounted on either public listener. It defines a worker-to-Core Unix socket protocol, not the Telegram or Box delivery protocol.

## Trust and enrollment

An ordinary Space schedule keeps the existing execution path. A protected schedule has an immutable `schedule_occurrence_enrollments` row. This row can be inserted only for a paused, quiescent schedule with the exact current `owner_revision`. An enrollment still fences the legacy path if a key disappears, the owner changes and changes back, or a request changes its service or model. The database parks even an old planner's insert into an enrolled schedule as private pending. Pending, prepared and accepted protected occurrences have internal states unrecognized by old binaries and a far-future value in the legacy work-selection timestamp. They cannot poison the old work batch while unrelated schedules still run. Their original path and bytes exist only in the private receipt table; the old columns remain null. The accepted pair also lives only in the private table, so an old API cannot obtain it through its ordinary occurrence-result handler. The legacy attempt counter cannot be changed for a protected row, even by an old write that does not change `state`. A registry-known ID missing its enrollment also fails closed; absence is not evidence that an enrolled schedule was ever ordinary. When registry or proof is unavailable, the original slot remains pending with a bounded retry. After repairing inventory, restart the worker to load it; it does not skip or regenerate the slot.

The optional `ORPHEUS_OCCURRENCE_PROVISIONING_FILE` is worker-only. It is an absolute, protected JSON file of the following shape:

```text
{ "tenants": [ {
  "tenant_id", "key_id", "space_deployment_id", "dispatch_epoch",
  "socket_path", "intent_key_file", "request_key_file", "response_key_file",
  "schedules": [ {
    "schedule_id", "owner_email", "owner_id", "owner_generation", "workspace_id",
    "instance_id", "runtime_agent_id", "generation_id", "policy_agent",
    "deployment_id", "operator_binding_id", "registration_id",
    "registration_digest", "target_digest"
  } ]
} ] }
```

Paths must be trusted absolute paths; the registry and key files must be owned by root or the worker UID and have mode `0400` or `0600`. The Unix socket must not be accessible to others. Generate three independent 32-byte random secrets per tenant; file format is 64 lowercase hex characters with optional final LF. Equal secret material across any tenants or purposes is rejected. Do not mount these files into API, AgentBox, connector, or model processes. Do not use the Space bearer, edit grant, interactive agent key, or public Core key. Even with separate keys, the Space worker and Core supervisor are trusted across configured tenants; use OS/process boundaries where each tenant operator must not trust the others.

The registrar must establish Core's exact owner, workspace/runtime-agent instance and generation, and verified Box enrollment before assigning a schedule ID. `registration_digest` identifies the whole independently verified immutable registration revision. `target_digest` is the Box deployment-target digest bound to that enrollment, not a model/profile/slug identifier. Core must independently match the entire protected enrollment, including allowed request configuration and services; signatures must not turn editable profile/template/services or request metadata into authority. The matching Space `binding_key` is `hex(SHA256("orpheus.space.reuse.v1\n" + tenant_id + LF + space_deployment_id + LF + dispatch_epoch + LF + Go compact JSON of Binding in its declared field order))`. The owner email only checks the matching Space row; it does not derive tenant, owner, or destination. Use the same `Registry.ContextKey` to provision the database row. This branch does not implement a production registrar, grant public registration, reconcile enrollment publication, or authorize legacy registrations based on local email equality. Do not enable protected dispatch without independently verified enrollment at both ends.

## Transport and timestamps

Only the three documented relative paths are allowed. The outer JSON, decoded intent JSON, and positive response must reject duplicates, unknown/missing fields, noncanonical UUIDs and timestamps. All Base64 is URL-safe without padding. Digests and MACs are 64 lowercase hex characters. All UTC timestamps use six fractional digits and a literal `Z`; the deadline is preparation time plus 60 seconds. Stable nonce and fresh per-call request ID are distinct RFC 4122 UUIDv4; each call also carries an independently generated 32-byte challenge encoded as lowercase hex. The decoded intent and positive response are limited to 4096 bytes each. Space uses at most 1 MiB of Core request bytes; Core also enforces its own body limit and a 2 MiB protocol ceiling.

The exact HMAC-SHA256 inputs (ASCII domain strings ending in LF, bytes untouched) are:

| Proof | Input |
| --- | --- |
| `intent_signature` | `orpheus.scheduled-occurrence.intent.v1\n` + exact decoded intent bytes |
| `X-Orpheus-Scheduled-Occurrence-Request-MAC` | `orpheus.scheduled-occurrence.request.v1\n` + exact scope path + LF + exact raw request wrapper bytes |
| `X-Orpheus-Scheduled-Occurrence-Response-MAC` | `orpheus.scheduled-occurrence.response.v1\n` + exact raw response bytes |

`request_sha256` covers the exact original Core request body, not reformatted JSON. `request_path` is `/api/v1/sessions` or `/api/v1/sessions/{canonical UUID}/runs`; only the latter has a known intended session ID and its accepted session must match. `request_key` is the exact Core request idempotency UUID. `owner_generation` and `dispatch_revision` are integer PostgreSQL counters, starting at zero; never round-trip the signed raw JSON through a JavaScript number. `scheduled_at` comes from the immutable occurrence slot, not the user's locale, clock or message. Body names, user messages, model IDs and PII are not in the signed intent. The protected builder does not project the Space owner email or legacy access-context/hook credentials into the Core request. Instructions and model selection come from the provisioned Core profile. A protected schedule with a user model override fails explicitly. Prompt bytes remain private request material and must not be logged.

## Lifecycle and failure

1. Space creates its normal pending occurrence. Under the schedule lock, it prepares the exact Core request bytes and records the signed intent in the same PostgreSQL transaction as `pending → dispatching`.
2. Before network I/O, a second short transaction rechecks the owner generation, edit revision, status and deadline; it records up to one dispatch attempt. A pause or edit that wins before this fence cancels that prepared occurrence. No RPC is made under a DB lock.
3. Core must authenticate against the tenant's listener, revalidate its enrollment, and atomically commit the exact intent fingerprint, key and immutable run pair with the run admission. Only a response authenticated for the fresh challenge and exact intent proves acceptance. Core may recover the same accepted pair, never reuse the same occurrence or key for a different intent. Session reuse requires the same enrolled scope and an already verified parent session. No accepted pair is needed before admission.
4. Space stores the raw positive proof and run pair in one transaction. Replays keep the original pair and proof; a different pair conflicts. Core response errors, a missing receipt, a rollback, failover, rotated keys, mismatched epochs or timeouts do not prove failure. After the first attempt Space uses **only read-only `reconcile`**, omitting request bytes. A crash between marking and sending can leave an unknown outcome that requires operator investigation. Neither side interprets missing/404 as permission to run again.
5. Space observes protected runs only via the tenant-signed `/status` route. The request uses the read-only reconcile wrapper and a fresh challenge. The response matches the accepted intent digest and exact pair, and permits only state and nullable lifecycle timestamps. Space never fetches a full Core Run document or uses the legacy Core bearer for a protected run. Missing or invalid private status remains unknown and blocks subsequent slots for that schedule.
6. Public Space history still reports execution state but does not publish managed run/session IDs or result text. Generic public read access is not a trusted delivery authority. Box delivery must use a separate authenticated Core projection of the durable acceptance and terminal run, revalidate its independently enrolled registration and audience, and verify exact intent/pair. The Space-to-Core keys are never shared with Box. Legacy ordinary result reads are unchanged.

**Pause is not recall.** Pausing prevents new slots and cancels pending work; an occurrence that crossed the dispatch fence may still start or deliver a result after the pause. It does not cancel a running task or delete its result. An unknown pause response must not be shown as confirmed.

Upgrade and verify migrations, fence all older binaries, then enroll protected schedules. A mixed-version worker cannot execute enrolled schedules. Stop and roll every old worker before activating enrollment so protected work does not stall while an old process owns the scheduler lock. On restore/clone/rollback stop and drain workers and Core first, keep the external list of protected IDs, rotate/pin the Space dispatch epoch and fence the old Core listener. Never bring a restored pre-enrollment database online without the trusted external protected inventory; losing both witnesses cannot distinguish legacy from protected. An epoch mismatch blocks the original enrollment and neither read-only status polling nor absence justifies automatic re-enrollment or redispatch. The migration refuses to remove the fence once any schedule is enrolled. Deploying a schema or database predating enrollment requires a separately reviewed restore, with workers and Core stopped and protected identities kept outside the restored database. Do not publish production results until Core admission, independent verified registration, and Box delivery have passed joint review.
