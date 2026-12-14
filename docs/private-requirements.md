# Attaching Kord requirements to a private schedule revision

This opt-in path persists Provider-signed, encrypted evidence along with a private schedule mutation. Space does not classify the prompt or decide that a native runtime grant represents an applicable content restriction. It has no decryption key. Provider proves the current Work viewer and binding; workspace admins may read the stored brief regardless of their personal source rights. Kord source access and execution remain protected independently. Absence of an attachment is not a classification or permission to expose the prompt.

## Write transport

Use the existing pinned private management TLS 1.3 endpoint and scope headers. [The framed API](../api/private-requirements.openapi.yaml) is separate from the public mux and the ordinary private mutation paths:

- `POST /internal/v1/private-schedule-requirements` with the exact existing paused private create JSON.
- `PATCH /internal/v1/private-schedule-requirements/{id}` with the exact existing private CAS edit JSON and `If-Schedule-Revision`.

Both require `Idempotency-Key`. The content type is `application/octet-stream`. The body is a four-byte unsigned big-endian token length, the exact ASCII token, then the original UTF-8 JSON bytes. Token maximum: 196608 bytes; JSON maximum: 1 MiB. The same gateway journal must persist the exact JSON, token, binding and operation key before transmission. Positive receipt lookup is on the existing private management endpoints. A timeout, unknown receipt or expired signature is not authorization to retry or replace the write.

The token has three canonical unpadded base64url segments: raw metadata JSON, 12-byte nonce plus AES-GCM ciphertext/tag, and the Ed25519 signature. The signed message is `kord.schedule.content.private-write-requirements.v1\n` followed by the exact ASCII first and second segments separated by a dot. The AES-GCM AAD is the same prefix followed by raw metadata JSON; only Provider opens the ciphertext.

Metadata has exactly these fields:

```text
schema = space-private-requirements-attachment.v1
action = create | edit
workspaceId, agentGeneration, spaceBindingId, operationId
scheduleId, priorRevision, priorRequirementsDigest
bodyDigest, promptDigest, ownerDigest, writerSpkiSha256
spaceEpoch, providerEpoch, expiresAtMs
```

All hashes are lowercase hexadecimal SHA-256. `bodyDigest` hashes exact mutation JSON bytes. `promptDigest` and `ownerDigest` hash the resulting exact stored UTF-8 values. `writerSpkiSha256` hashes the actual gateway client certificate's DER SPKI, which Provider must independently resolve from trusted enrollment. The Space workspace and exact immutable agent generation, binding UUID, externally configured Space epoch and operation key must match. Provider issues admission for no more than ten seconds; Space checks expiry after acquiring current state and before attaching. This deadline does not expire committed history or make an old attachment current.

Create claims use explicit nulls for `scheduleId`, `priorRevision` and `priorRequirementsDigest`; Space assigns the schedule ID and associates the attachment with the actual applied revision. Edit claims bind the exact current schedule ID, opaque prior revision, and SHA-256 of the current attachment token. No retroactive attachment onto an unattached row is accepted. A different permitted editor can produce a new valid attachment via Provider; owner, workspace, profile, template, agent and route binding remain immutable. The request conveys neither a human actor claim nor a source classification.

## Atomicity and observation

The schedule, applied private mutation receipt and opaque attachment commit in the same PostgreSQL transaction. The per-revision receipt fingerprint includes the exact attachment digest. A retry or replay cannot substitute another token. Current attached rows have a deferred foreign key to their exact committed attachment and a check tying the attachment marker to the edit revision. An old binary or unprotected private edit cannot advance an attached row without new evidence. Worker-only bookkeeping does not advance the edit revision. Read-only positive confirmation still reports only the applied schedule and revision.

Only the enrolled Provider observer may read `GET /internal/v1/private-schedule-viewer/{id}/requirements`. With the same exact scope and row lock used by `/observe`, the response is `{revision,commitEvidenceDigest,requirementsDigest,opaqueReceipt}`. It does not expose a prompt or decrypted requirements. The existing observer shape, management cards, inventories, public API and cabinet reader responses are unchanged. Provider must compare this response to the exact independent current observation and Box/Work facts before issuing any viewer permit. A `404` is not proof of no restrictions. Ordinary private metadata receipts still do not establish historic Kord source scope.

## Operator setup

Apply migration 18 before starting either private listener. Stop and drain all corresponding writers/readers during schema rollback. The API checks that its private pools share the same PostgreSQL advisory lock namespace and current schema as the public pool at startup; operate against one reviewed database. This is a startup check, not an assertion about later recycled connections: do not use multi-host or load-balanced pooling that can route different runtime roles to different databases/schemas, and restart/re-verify the fence after failover. Set `ORPHEUS_PRIVATE_REQUIREMENTS_PROVIDERS` on the private management API to an exact JSON map `{ "workspace-id": { "epoch": "uuid", "publicKey": "lowercase-hex-ed25519-public-key" } }`. Only enrolled workspaces can use the framed write path; those workspaces must use it for new private tasks. A previously attached schedule must continue to use it even if enrollment is later disabled. Existing unattached schedules keep their legacy write semantics and cannot use this endpoint to acquire fabricated history. Their missing attachment is not authorization to read. Do not mistake execution grants for a viewer policy. Verify the Provider current workspace, registration and private response audience adapter, and rotate stale issuers as part of rollout. Space does not provision Provider issuers, Box proof wiring or Kord rights.

Grant the fenced `space_private_api` login `SELECT, INSERT` on `private_schedule_requirements`. The existing dedicated `space_private_viewer` login may be granted `SELECT` to enable the Provider observer; the viewer certificate still cannot access that route. Do not grant UPDATE, DELETE, TRUNCATE, ownership, or elevated roles. No grant needs to change for unconfigured legacy public services. If other authorized legacy writers exist, review and drain them according to the existing database rollout fence. Migration 18 down refuses while attachment markers remain and does not erase real evidence. Do not use a privileged rollback to turn private data into public rows. No production enablement follows from this draft.
