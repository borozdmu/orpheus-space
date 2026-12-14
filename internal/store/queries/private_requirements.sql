-- name: InsertPrivateRequirements :exec
INSERT INTO private_schedule_requirements(schedule_id, applied_revision, opaque_receipt)
VALUES (@id, @revision, @opaque_receipt);

-- name: GetPrivateRequirements :one
SELECT opaque_receipt FROM private_schedule_requirements WHERE schedule_id = @id AND applied_revision = @revision;
