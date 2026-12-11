-- +goose Up
ALTER TABLE schedule_occurrences ADD COLUMN private_dispatch boolean NOT NULL DEFAULT false;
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
-- +goose StatementBegin
CREATE FUNCTION fence_occurrence_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.state IN ('dispatching','accepted') AND OLD.state IS DISTINCT FROM NEW.state AND
    (NEW.private_dispatch IS DISTINCT FROM EXISTS (SELECT 1 FROM schedule_occurrence_enrollments WHERE schedule_id=NEW.schedule_id)) THEN
   RAISE EXCEPTION 'schedule occurrence dispatch mode is fenced' USING ERRCODE = 'check_violation';
 END IF;
 IF NEW.private_dispatch AND OLD.state IS DISTINCT FROM NEW.state AND NEW.state IN ('dispatching','accepted') AND NOT EXISTS (
   SELECT 1 FROM occurrence_dispatch_receipts r WHERE r.occurrence_id=NEW.id AND (NEW.state='dispatching' OR r.accepted_response IS NOT NULL)
 ) THEN
   RAISE EXCEPTION 'schedule occurrence requires its committed proof' USING ERRCODE = 'check_violation';
 END IF;
 RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER schedule_occurrence_dispatch_fence BEFORE UPDATE OF state ON schedule_occurrences FOR EACH ROW EXECUTE FUNCTION fence_occurrence_dispatch();
CREATE TABLE occurrence_dispatch_receipts (
 occurrence_id uuid PRIMARY KEY REFERENCES schedule_occurrences(id),
 owner_revision bigint NOT NULL CHECK (owner_revision >= 0),
 intent bytea NOT NULL CHECK (octet_length(intent) BETWEEN 1 AND 4096),
 intent_mac text NOT NULL CHECK (intent_mac ~ '^[0-9a-f]{64}$'),
 accepted_response bytea,
 accepted_mac text,
 CHECK ((accepted_response IS NULL) = (accepted_mac IS NULL)),
 CHECK (accepted_mac IS NULL OR (accepted_mac ~ '^[0-9a-f]{64}$' AND octet_length(accepted_response) BETWEEN 1 AND 4096))
);
-- +goose Down
DROP TABLE occurrence_dispatch_receipts;
DROP TRIGGER schedule_occurrence_dispatch_fence ON schedule_occurrences;
DROP FUNCTION fence_occurrence_dispatch();
DROP TRIGGER occurrence_enrollment_fence ON schedule_occurrence_enrollments;
DROP FUNCTION fence_occurrence_enrollment();
DROP TABLE schedule_occurrence_enrollments;
ALTER TABLE schedule_occurrences DROP COLUMN private_dispatch;
