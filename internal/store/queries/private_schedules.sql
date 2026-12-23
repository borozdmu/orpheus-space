-- name: LockWorkerSchedule :one
SELECT * FROM schedules WHERE id = @id AND (@allow_private::boolean OR private_binding IS NULL) FOR UPDATE;

-- name: CreatePrivateSchedule :one
INSERT INTO schedules (id, sequence, name, prompt, cron, timezone, status, model, session_mode, owner_email, services,
                       created_at, updated_at, cron_started_at, profile, template, private_workspace, private_agent, private_binding) OVERRIDING SYSTEM VALUE
VALUES (@id, nextval('private_schedule_sequence'), @name, @prompt, @cron, @timezone, 'paused', @model, 'new', @owner_email, @services,
        @now, @now, @now, @profile, @template, @workspace, @agent, @binding) RETURNING *;

-- name: GetPrivateSchedule :one
SELECT * FROM schedules WHERE id = @id AND private_binding = @binding AND private_workspace = @workspace AND private_agent = @agent
  AND deleted_at IS NULL;

-- name: LockPrivateSchedule :one
-- The writer needs the final revision for a deletion replay. Reads still exclude deleted rows.
SELECT * FROM schedules WHERE id = @id AND private_binding = @binding AND private_workspace = @workspace AND private_agent = @agent
  FOR UPDATE;

-- name: WritePrivateSchedule :one
UPDATE schedules SET name = @name, prompt = @prompt, cron = @cron, timezone = @timezone, status = @status, model = @model,
                     updated_at = @updated_at, next_run_at = @next_run_at, cron_started_at = @cron_started_at
WHERE id = @id AND private_binding IS NOT NULL AND deleted_at IS NULL RETURNING *;

-- name: DeletePrivateSchedule :one
UPDATE schedules SET deleted_at = @now, updated_at = @now, status = 'paused', next_run_at = NULL
WHERE id = @id AND private_binding = @binding AND private_workspace = @workspace AND private_agent = @agent
  AND deleted_at IS NULL RETURNING edit_revision, deleted_at;

-- name: InsertPrivateReceipt :one
INSERT INTO private_schedule_receipts (operation, binding_id, key, schedule_id, fingerprint, epoch_binding, applied_revision)
VALUES (@operation, @binding_id, @key, @schedule_id, @fingerprint, @epoch_binding, @applied_revision)
ON CONFLICT DO NOTHING RETURNING key;

-- name: GetPrivateReceipt :one
SELECT r.*, s.deleted_at FROM private_schedule_receipts r JOIN schedules s ON s.id = r.schedule_id
WHERE r.operation = @operation AND r.binding_id = @binding_id AND r.key = @key
  AND s.private_binding = r.binding_id AND s.private_workspace = @workspace AND s.private_agent = @agent
  AND (s.deleted_at IS NULL OR (r.operation = 'edit' AND r.applied_revision = s.edit_revision));

-- name: InsertPrivateOccurrence :one
INSERT INTO schedule_occurrences(id,sequence,schedule_id,scheduled_at,state,created_at,updated_at,completed_at,request_key,error_code) OVERRIDING SYSTEM VALUE
VALUES ($1,nextval('private_occurrence_sequence'),$2,$3,$4,$5,$5,$6,$7,$8) RETURNING *;

-- name: ListPrivateSchedules :many
SELECT id, private_binding, name, cron, timezone, status, next_run_at, edit_revision FROM schedules
WHERE private_binding IS NOT NULL AND private_workspace = @workspace AND private_agent = @agent
  AND deleted_at IS NULL AND (NOT @has_position::boolean OR id > @position::uuid)
ORDER BY id LIMIT @page_limit::int;

-- name: ListPrivateOccurrences :many
SELECT * FROM schedule_occurrences WHERE schedule_id = @schedule_id
 AND (NOT @has_position::boolean OR (scheduled_at,id) < (@position_time::timestamptz,@position_id::uuid))
 ORDER BY scheduled_at DESC,id DESC LIMIT @page_limit::int;

-- name: GetPrivateInventoryItem :one
SELECT id, private_binding, name, cron, timezone, status, next_run_at, edit_revision FROM schedules
WHERE id = @id AND private_binding = @binding AND private_workspace = @workspace AND private_agent = @agent AND deleted_at IS NULL;

-- name: GetPrivateInventoryRevision :one
SELECT encode(sha256(convert_to(COALESCE(string_agg(id::text || ':' || edit_revision::text, ',' ORDER BY id), ''), 'UTF8')), 'hex')::text
FROM schedules WHERE private_binding IS NOT NULL AND private_workspace = @workspace AND private_agent = @agent AND deleted_at IS NULL;
