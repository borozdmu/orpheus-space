-- name: LockPrivateViewerSchedule :one
SELECT id, name, prompt, cron, timezone, status, next_run_at, owner_email, edit_revision FROM schedules
WHERE id = @id AND private_binding = @binding AND private_workspace = @workspace AND private_agent = @agent
  AND deleted_at IS NULL FOR SHARE;

-- name: GetPrivateViewerReceipt :one
SELECT operation, key, fingerprint, epoch_binding FROM private_schedule_receipts
WHERE schedule_id = @id AND binding_id = @binding AND applied_revision = @revision;

-- name: GetPrivateViewerModel :one
SELECT model FROM schedules WHERE id = @id AND private_binding = @binding AND private_workspace = @workspace AND private_agent = @agent
  AND deleted_at IS NULL;
