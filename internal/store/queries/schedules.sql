-- name: CreateSchedule :one
INSERT INTO schedules (id,name,prompt,cron,timezone,status,model,session_mode,owner_email,services,created_at,updated_at,next_run_at,cron_started_at,profile,template)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$11,$12,$11,$13,$14) RETURNING *;

-- name: GetSchedule :one
SELECT * FROM schedules WHERE id=$1 AND private_binding IS NULL;

-- name: LockSchedule :one
SELECT * FROM schedules WHERE id=$1 AND private_binding IS NULL FOR UPDATE;

-- name: LockScheduleReceiptScope :one
SELECT owner_email, owner_revision, deleted_at FROM schedules
WHERE id=sqlc.arg(id)::uuid AND private_binding IS NULL AND deleted_at IS NULL
  AND (@manage_all::boolean OR (@actor_email::text <> '' AND owner_email = @actor_email::text))
FOR SHARE;

-- name: UpdateSchedule :one
UPDATE schedules SET name=$2,prompt=$3,cron=$4,timezone=$5,status=$6,model=$7,session_mode=$8,owner_email=$9,services=$10,updated_at=$11,next_run_at=$12,cron_started_at=$13,profile=$14,template=$15
WHERE id=$1 AND private_binding IS NULL RETURNING *;

-- name: DeleteSchedule :exec
UPDATE schedules SET deleted_at=$2,updated_at=$2,next_run_at=NULL WHERE id=$1 AND private_binding IS NULL AND deleted_at IS NULL;

-- name: ListSchedules :many
SELECT * FROM schedules
WHERE private_binding IS NULL AND deleted_at IS NULL
 AND sequence <= @upper_sequence::bigint
 AND (@status::text = '' OR status = @status::text)
 AND (NOT @unowned::boolean OR owner_email IS NULL)
 AND (cardinality(@owners::text[]) = 0 OR owner_email = ANY(@owners::text[]))
 AND (NOT @has_position::boolean OR (created_at,id) < (@position_time::timestamptz,@position_id::uuid))
ORDER BY created_at DESC,id DESC LIMIT @page_limit::int;

-- name: ScheduleUpperBound :one
SELECT COALESCE(max(sequence),0)::bigint FROM schedules WHERE private_binding IS NULL;

-- name: ReserveCreateKey :one
INSERT INTO schedule_create_keys (key,fingerprint) VALUES ($1,$2) ON CONFLICT DO NOTHING RETURNING key;

-- name: GetCreateKey :one
SELECT fingerprint,response FROM schedule_create_keys WHERE key=$1;

-- name: SaveCreateResponse :exec
UPDATE schedule_create_keys SET response=$2 WHERE key=$1;

-- name: GetUpdateReceipt :one
SELECT fingerprint,schedule_id,owner_revision,applied_revision FROM schedule_update_receipts WHERE key=$1;

-- name: InsertUpdateReceipt :one
INSERT INTO schedule_update_receipts (key,fingerprint,schedule_id,owner_revision,applied_revision,epoch_binding) VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT DO NOTHING RETURNING key;

-- name: LookupUpdateReceipt :one
SELECT applied_revision, epoch_binding FROM schedule_update_receipts
WHERE key=$1 AND schedule_id=$2 AND owner_revision=$3;
