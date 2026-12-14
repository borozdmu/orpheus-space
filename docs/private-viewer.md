# Cabinet reads of private schedule prompts

This opt-in path discloses the current full prompt to a verified cabinet reader. It does not create, edit, activate or run a schedule. It does not make the legacy portal, SAML session or public Space bearer a cabinet credential.

## Flow

1. Provider uses its workspace-enrolled observer certificate to fetch metadata over the [private viewer API](../api/private-viewer.openapi.yaml). Space locks the exact private row and returns the binding, opaque revision, prompt/owner digests, Space epoch and commit evidence. It does not return the prompt. Preflight metadata can be used to bind Work's item-specific proof on a trusted server, never in the browser or a model tool.
2. Provider verifies the authenticated Work viewer and private response audience, independently re-observes the exact item, and verifies Box provenance and any marked source restrictions for that revision. Provider, not Space, applies the policy: a verified workspace administrator may read the entire stored brief of any task in the exact workspace without personal source rights, an author match or Kord editor identity; other eligible viewers need the existing per-agent schedule entitlement. This is schedule content, not authority to fetch underlying sources or execute the task. Kord continues to protect actual data access and execution. Space does not classify personal data or infer authorship.
3. Provider issues a signed viewer permit for that item, revision and audience. The cabinet reader uses a separate workspace/recipient-enrolled client certificate to send it to Space. Space authenticates the peer before reading a body, verifies the permit, and compares the same locked row and receipt. Under the same lock Space returns `name`, `cron`, `timezone`, `status` and `nextRunAt`, plus the exact prompt, ID, revision and digest. `nextRunAt` is the worker’s observation at read time: it can change independently of the signed content revision and is not a promise of an atomic future dispatch time. The delivery channel comes from the independently verified Box registration, not Space. The response has `Cache-Control: no-store`; the JSON `prompt` string preserves exact UTF-8 bytes after decoding. The cabinet reader must verify the returned ID, revision and digest and recheck the same real Work session and private destination immediately before release. Space cannot verify the browser audience itself.

The Space tuple is `workspaceId`, opaque `agentGeneration`, `spaceBindingId`, and `scheduleId`. `agentGeneration` is the exact registered `Schedule-Agent` string, not an inferred Work UUID. Provider maps its independent `bindingId` and Work lifecycle identifiers to this tuple using authenticated Box provenance. Metadata from the existing private management list is not proof. Raw management reads must never serve as a cabinet fallback. A permit is only a point-in-time read authorization; it is not a permanent ACL, run grant, edit receipt or delivery proof.

## Permit and observation

Use TLS 1.3 with explicit server hostname, trusted CA and an operator-pinned leaf SPKI. Observer and reader pins are separate, and all viewer pins must be disjoint from the management pins supplied to the server. Separate instances must maintain that disjointness operationally. Provider signing public keys are unique per workspace in the enrollment; no shared management credential, proxy termination, anonymous route or redirects. Requests carry exactly one `Schedule-Workspace`, `Schedule-Agent` and `Schedule-Binding` from the exact registration. Empty, foreign, legacy or deleted rows cannot be disclosed. The full prompt and owner are hashed as their exact stored UTF-8, with no Unicode or whitespace normalization.

`commitEvidenceDigest` is lowercase SHA-256 over the prefix `space.private.viewer.commit.v1\n` followed by each of the following seven fields and a final line feed after each: operation (`create`/`edit`), canonical Space binding UUID, committed receipt key UUID, canonical schedule UUID, applied numeric row revision in decimal, stored receipt epoch binding and stored request fingerprint. Space reads the unique receipt for the exact current revision and current external Space epoch under the row lock. Historical, absent, or epoch-stale evidence cannot authorize a read. No historical text is returned. Provider signs the observed hash verbatim and cannot use it to reconstruct the receipt or infer source provenance.

The permit has exactly two canonical unpadded base64url segments: raw JSON metadata and its Ed25519 signature. Sign `kord.schedule.content.private-viewer-read.v1\n` followed by the raw metadata bytes. Metadata has no extra fields:

```text
schema = space-private-viewer-read-permit.v1
action = viewer_read
workspaceId, agentGeneration, spaceBindingId, scheduleId
revision, promptDigest, ownerDigest, spaceEpoch, commitEvidenceDigest
bindingId, providerEpoch, provenanceDigest, operationId
viewerSubject, accountEpoch, recipient, audienceDigest, viewerProofDigest, expiresAtMs
```

All hashes are lowercase hexadecimal SHA-256. `bindingId` and `operationId` are canonical UUIDv4; `spaceBindingId` is independent of `bindingId`. The observer's `spaceEpoch` is the canonical external Space revision UUID. The Provider key and `providerEpoch` come from operator enrollment. Provider issues permits for at most 5 seconds and never beyond the Work/provenance authorization; Space checks expiry before and after the database check. A permit cannot be transferred to a different registered workspace, reader or audience. A repeated read by the same enrolled reader for the same audience within the permit window is idempotent, not a way to bypass the Work release recheck. An edit that commits before the viewer obtains its lock rejects the previous revision; revocation or edits after the authorized read cannot recall bytes already delivered.

## Opt-in and rollback

Set `ORPHEUS_PRIVATE_VIEWER_ADDRESS`, `ORPHEUS_PRIVATE_VIEWER_DATABASE_URL`, `ORPHEUS_PRIVATE_VIEWER_CERT`, `ORPHEUS_PRIVATE_VIEWER_KEY`, `ORPHEUS_PRIVATE_VIEWER_ENROLLMENT` (operator-managed exact JSON), and the same `ORPHEUS_SCHEDULE_REVISION_EPOCH` used by the private management API. The listener negotiates HTTP/1.1 over TLS 1.3. It is never mounted on the public or private management mux. Enrollment format:

```json
{
  "peers": {
    "<provider-observer leaf SPKI SHA-256>": {"workspaceId":"workspace:a","role":"observer","recipient":""},
    "<cabinet-reader leaf SPKI SHA-256>": {"workspaceId":"workspace:a","role":"reader","recipient":"schedule-content-viewer-example"}
  },
  "providers": {
    "workspace:a": {"publicKey":"<raw Ed25519 public key, lowercase hex>","epoch":"<canonical Provider epoch UUID>"}
  }
}
```

Use a separate non-owning `space_private_viewer` login with schema `USAGE`, `SELECT` on `schedules` columns `id,name,prompt,cron,timezone,status,next_run_at,owner_email,edit_revision,private_binding,private_workspace,private_agent,deleted_at`, `UPDATE` on `schedules.id` only (needed for PostgreSQL `FOR SHARE` but denied for actual rewrites by RLS), and `SELECT` on `private_schedule_receipts`. Grant no occurrence access, private management writes, `DELETE`, `TRUNCATE`, `TRIGGER`, `REFERENCES`, inherited privileges or privileged roles. The database role is trusted to read the private columns needed by the viewer service and must not be shared. The startup checks are not a substitute for reviewing every database login and removing prior privileged credentials.

Install migration 16 before enabling the listener. Stop and drain the viewer, revoke its login and retire viewer certificates before rolling back migration 16; the rollback excludes the viewer role and keeps migration 15 and the private rows. The [private schedule database fence](private-schedules.md) still applies. Never deploy with a guessed Provider entitlement, Work identity or Box source-provenance adapter. This branch does not mount these external product components or authorize production activation.

## Scoped inventory completeness

The existing management listener's list and exact `/metadata` endpoint disclose `id`, `binding_id`, `name`, `cron`, `timezone`, `status`, `next_run_at`, and `revision`, never prompt bytes. The gateway must independently authorize each requested agent and each displayed item. Every list page returns `Schedule-Inventory-Revision`; its cursor is bound to the exact workspace, agent, epoch and revision digest. An intervening insert, edit or removal causes a `409 private_inventory_changed`, even for an insert sorting before the cursor. Discard that traversal and restart within the caller's retry budget. A fresh request with `If-Schedule-Inventory-Revision` (no cursor, `limit=1` is enough) rechecks the digest for the same agent after collecting the inventory. Worker-only next-run changes do not change this revision. A complete multi-agent registry additionally requires trusted enumeration of all applicable agent bindings, and consistent successful rechecks; the per-agent fence does not attest that external enumeration.

## Reproduce the local cross-service fixture

Use a disposable `TEST_DATABASE_URL` and a local Provider checkout at `0f85b5a9c888980b1aaf0748440809c0728fa268` with its test `.venv`. Export `TEST_PROVIDER_VIEWER_ROOT` as the absolute checkout path and run:

```sh
go test -race -tags integration,providerfixture -count=1 -run '^TestPrivateViewerProviderInterop$' ./internal/httpserver
```

This is a manual cross-repository gate where the private Provider source is authorized; the public Space CI does not fetch it. The default Space CI still exercises the same real PostgreSQL and TLS checks using an independent test signer. This runs real Provider observation, preflight, Work-signature verification and permit issuance against Space's TLS listener and PostgreSQL state, then reads through a separate enrolled reader certificate. The Work session authority, Box provenance and root-owned file checks are synthetic in this isolated test; this is not production evidence. Neither process uses live credentials or a non-loopback target.

A cabinet reader that supports migration 17 may opt in to an additional nullable `model` field on the already authorized `/read` response using `Schedule-Include-Model: 1`. The model is read under the same row lock and content revision; `null` means the execution profile default. Grant the dedicated viewer role `SELECT (model) ON schedules` to enable that opt-in. The original response is unchanged without the header and requires no new grant. No model is added to the observer, list metadata, or public routes.
