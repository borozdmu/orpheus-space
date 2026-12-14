-- name: InsertDispatchReceipt :exec
INSERT INTO occurrence_dispatch_receipts(occurrence_id,owner_revision,request_path,request_body,intent,intent_mac) VALUES ($1,$2,$3,$4,$5,$6);
-- name: GetDispatchReceipt :one
SELECT * FROM occurrence_dispatch_receipts WHERE occurrence_id=$1 FOR UPDATE;
-- name: ReadDispatchReceipt :one
SELECT * FROM occurrence_dispatch_receipts WHERE occurrence_id=$1;
-- name: CommitDispatchReceipt :execrows
UPDATE occurrence_dispatch_receipts SET accepted_response=$2,accepted_mac=$3,session_id=$4,run_id=$5
WHERE occurrence_id=$1 AND accepted_response IS NULL;
-- name: PrepareSignedOccurrence :one
UPDATE schedule_occurrences SET state='private_dispatching',private_dispatch=true,fingerprint=$2,reusable=$3,updated_at=$4,next_attempt_at=TIMESTAMPTZ '9999-12-31 00:00:00+00'
WHERE id=$1 AND state IN ('pending','private_pending') RETURNING *;
-- name: StartSignedDispatch :one
UPDATE schedule_occurrences SET private_dispatch_attempted=true,uncertain=true,updated_at=$2
WHERE id=$1 AND state='private_dispatching' AND NOT private_dispatch_attempted RETURNING *;
-- name: RetrySignedDispatch :exec
UPDATE schedule_occurrences SET error_code=$2,uncertain=true,private_retry_at=$3,updated_at=$4
WHERE id=$1 AND state='private_dispatching';
-- name: AcceptSignedOccurrence :execrows
UPDATE schedule_occurrences SET state='private_accepted',run_status='accepted',observed_at=$2,updated_at=$2,error_code=NULL,private_retry_at=$2,uncertain=false
WHERE id=$1 AND state='private_dispatching' AND private_dispatch_attempted;
-- name: DeferProtectedPreparation :exec
UPDATE schedule_occurrences SET state='private_pending',private_dispatch=true,error_code='occurrence_admission_unavailable',next_attempt_at=TIMESTAMPTZ '9999-12-31 00:00:00+00',private_retry_at=$2,updated_at=$3 WHERE id=$1 AND state IN ('pending','private_pending');
-- name: ObserveSignedRun :exec
UPDATE schedule_occurrences SET run_status=$2,observed_at=$3,updated_at=$3,execution_started_at=$4,finished_at=$5,run_error_code=$6,sync_error_code=NULL,completed_at=$7,private_retry_at=$8
WHERE id=$1 AND state='private_accepted';
-- name: ObserveSignedFailure :exec
UPDATE schedule_occurrences SET sync_error_code='occurrence_status_unavailable',private_retry_at=$2,updated_at=$3
WHERE id=$1 AND state='private_accepted';
-- name: ReadOccurrenceEnrollment :one
SELECT * FROM schedule_occurrence_enrollments WHERE schedule_id=$1;
