-- name: InsertDispatchReceipt :exec
INSERT INTO occurrence_dispatch_receipts(occurrence_id,owner_revision,intent,intent_mac) VALUES ($1,$2,$3,$4);
-- name: GetDispatchReceipt :one
SELECT * FROM occurrence_dispatch_receipts WHERE occurrence_id=$1 FOR UPDATE;
-- name: ReadDispatchReceipt :one
SELECT * FROM occurrence_dispatch_receipts WHERE occurrence_id=$1;
-- name: CommitDispatchReceipt :execrows
UPDATE occurrence_dispatch_receipts SET accepted_response=$2,accepted_mac=$3
WHERE occurrence_id=$1 AND accepted_response IS NULL;
-- name: StartSignedDispatch :one
UPDATE schedule_occurrences SET attempts=1,uncertain=true,updated_at=$2
WHERE id=$1 AND state='dispatching' AND attempts=0 RETURNING *;
-- name: AcceptSignedOccurrence :execrows
UPDATE schedule_occurrences SET state='accepted',session_id=$2,run_id=$3,run_status='accepted',observed_at=$4,updated_at=$4,error_code=NULL,next_attempt_at=$4,uncertain=false
WHERE id=$1 AND state='dispatching' AND attempts=1;
-- name: ReadOccurrenceEnrollment :one
SELECT * FROM schedule_occurrence_enrollments WHERE schedule_id=$1;
