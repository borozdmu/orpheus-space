-- +goose Up
ALTER TABLE schedule_occurrences ADD COLUMN private_dispatch boolean NOT NULL DEFAULT false;
ALTER TABLE schedule_occurrences ADD COLUMN private_dispatch_attempted boolean NOT NULL DEFAULT false;
ALTER TABLE schedule_occurrences ADD COLUMN private_retry_at timestamptz;
ALTER TABLE schedule_occurrences DROP CONSTRAINT schedule_occurrences_state_check;
ALTER TABLE schedule_occurrences ADD CONSTRAINT schedule_occurrences_state_check CHECK (state IN ('pending','private_pending','dispatching','private_dispatching','private_accepted','accepted','skipped','failed','cancelled'));
CREATE TABLE schedule_occurrence_enrollments (
 schedule_id uuid PRIMARY KEY REFERENCES schedules(id),
 owner_revision bigint NOT NULL CHECK (owner_revision >= 0),
 binding_key text NOT NULL CHECK (binding_key ~ '^[0-9a-f]{64}$')
);
-- +goose StatementBegin
CREATE FUNCTION fence_occurrence_enrollment() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' THEN
   RAISE EXCEPTION 'occurrence enrollment is immutable' USING ERRCODE = 'check_violation';
 END IF;
 PERFORM 1 FROM schedules WHERE id=NEW.schedule_id AND owner_email IS NOT NULL AND owner_revision=NEW.owner_revision AND status='paused' AND deleted_at IS NULL FOR UPDATE;
 IF NOT FOUND OR EXISTS (SELECT 1 FROM schedule_occurrences WHERE schedule_id=NEW.schedule_id AND completed_at IS NULL) THEN
   RAISE EXCEPTION 'occurrence enrollment requires a paused, quiescent exact owner generation' USING ERRCODE = 'check_violation';
 END IF;
 RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER occurrence_enrollment_fence BEFORE INSERT OR UPDATE OR DELETE ON schedule_occurrence_enrollments FOR EACH ROW EXECUTE FUNCTION fence_occurrence_enrollment();
-- An old planner can still own the advisory lock during recovery. Park its
-- protected pending insert before it reaches the old work-selection query.
-- +goose StatementBegin
CREATE FUNCTION fence_occurrence_planning() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.state='private_pending' OR (NEW.state='pending' AND EXISTS (
   SELECT 1 FROM schedule_occurrence_enrollments WHERE schedule_id=NEW.schedule_id
 )) THEN
   NEW.state := 'private_pending';
   NEW.private_dispatch := true;
   NEW.next_attempt_at := TIMESTAMPTZ '9999-12-31 00:00:00+00';
 END IF;
 RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER schedule_occurrence_planning_fence BEFORE INSERT ON schedule_occurrences FOR EACH ROW EXECUTE FUNCTION fence_occurrence_planning();
-- +goose StatementBegin
CREATE FUNCTION fence_occurrence_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.private_dispatch AND NOT NEW.private_dispatch THEN
   RAISE EXCEPTION 'private dispatch mode cannot change' USING ERRCODE = 'check_violation';
 END IF;
 IF OLD.private_dispatch_attempted AND NOT NEW.private_dispatch_attempted THEN
   RAISE EXCEPTION 'a private dispatch attempt cannot be reset' USING ERRCODE = 'check_violation';
 END IF;
 IF NEW.private_dispatch AND (NEW.attempts <> 0 OR NEW.session_id IS NOT NULL OR NEW.run_id IS NOT NULL OR NEW.state IN ('pending','dispatching','accepted') OR
    (NEW.state IN ('private_pending','private_dispatching','private_accepted') AND (NEW.request_path IS NOT NULL OR NEW.request_body IS NOT NULL OR
      NEW.next_attempt_at IS DISTINCT FROM TIMESTAMPTZ '9999-12-31 00:00:00+00'))) THEN
   RAISE EXCEPTION 'private dispatch cannot enter the legacy claim path' USING ERRCODE = 'check_violation';
 END IF;
 IF NEW.state IN ('dispatching','private_dispatching','private_accepted','accepted') AND OLD.state IS DISTINCT FROM NEW.state AND
    (NEW.private_dispatch IS DISTINCT FROM EXISTS (SELECT 1 FROM schedule_occurrence_enrollments WHERE schedule_id=NEW.schedule_id)) THEN
   RAISE EXCEPTION 'schedule occurrence dispatch mode is fenced' USING ERRCODE = 'check_violation';
 END IF;
 IF NEW.state IN ('private_pending','private_dispatching','private_accepted') AND NOT NEW.private_dispatch THEN
   RAISE EXCEPTION 'schedule occurrence requires private mode' USING ERRCODE = 'check_violation';
 END IF;
 IF NEW.private_dispatch AND OLD.state IS DISTINCT FROM NEW.state AND NEW.state IN ('private_dispatching','private_accepted') AND NOT EXISTS (
   SELECT 1 FROM occurrence_dispatch_receipts r WHERE r.occurrence_id=NEW.id AND (NEW.state='private_dispatching' OR (r.accepted_response IS NOT NULL AND NEW.private_dispatch_attempted))
 ) THEN
   RAISE EXCEPTION 'schedule occurrence requires its committed proof' USING ERRCODE = 'check_violation';
 END IF;
 RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER schedule_occurrence_dispatch_fence BEFORE UPDATE OF state, attempts, private_dispatch, private_dispatch_attempted, request_path, request_body, next_attempt_at, session_id, run_id ON schedule_occurrences FOR EACH ROW EXECUTE FUNCTION fence_occurrence_dispatch();
CREATE TABLE occurrence_dispatch_receipts (
 occurrence_id uuid PRIMARY KEY REFERENCES schedule_occurrences(id),
 owner_revision bigint NOT NULL CHECK (owner_revision >= 0),
 request_path text NOT NULL,
 request_body bytea NOT NULL CHECK (octet_length(request_body) BETWEEN 1 AND 1048576),
 intent bytea NOT NULL CHECK (octet_length(intent) BETWEEN 1 AND 4096),
 intent_mac text NOT NULL CHECK (intent_mac ~ '^[0-9a-f]{64}$'),
 accepted_response bytea,
 accepted_mac text,
 session_id uuid,
 run_id uuid,
 CHECK ((accepted_response IS NULL) = (accepted_mac IS NULL)),
 CHECK ((accepted_response IS NULL) = (session_id IS NULL)),
 CHECK ((accepted_response IS NULL) = (run_id IS NULL)),
 CHECK (accepted_mac IS NULL OR (accepted_mac ~ '^[0-9a-f]{64}$' AND octet_length(accepted_response) BETWEEN 1 AND 4096))
);
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM schedule_occurrence_enrollments) OR EXISTS (SELECT 1 FROM schedule_occurrences WHERE private_dispatch) THEN
   RAISE EXCEPTION 'cannot remove an activated occurrence dispatch fence' USING ERRCODE = 'check_violation';
 END IF;
END $$;
-- +goose StatementEnd
DROP TABLE occurrence_dispatch_receipts;
DROP TRIGGER schedule_occurrence_dispatch_fence ON schedule_occurrences;
DROP TRIGGER schedule_occurrence_planning_fence ON schedule_occurrences;
DROP FUNCTION fence_occurrence_planning();
DROP FUNCTION fence_occurrence_dispatch();
DROP TRIGGER occurrence_enrollment_fence ON schedule_occurrence_enrollments;
DROP FUNCTION fence_occurrence_enrollment();
DROP TABLE schedule_occurrence_enrollments;
ALTER TABLE schedule_occurrences DROP CONSTRAINT schedule_occurrences_state_check;
ALTER TABLE schedule_occurrences ADD CONSTRAINT schedule_occurrences_state_check CHECK (state IN ('pending','dispatching','accepted','skipped','failed','cancelled'));
ALTER TABLE schedule_occurrences DROP COLUMN private_retry_at;
ALTER TABLE schedule_occurrences DROP COLUMN private_dispatch_attempted;
ALTER TABLE schedule_occurrences DROP COLUMN private_dispatch;
