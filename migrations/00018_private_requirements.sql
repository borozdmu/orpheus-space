-- +goose Up
CREATE TABLE private_schedule_requirements (
  schedule_id uuid NOT NULL,
  applied_revision bigint NOT NULL,
  opaque_receipt text NOT NULL CHECK (octet_length(opaque_receipt) BETWEEN 1 AND 196608),
  PRIMARY KEY (schedule_id, applied_revision),
  FOREIGN KEY (schedule_id, applied_revision) REFERENCES private_schedule_receipts(schedule_id, applied_revision)
);
ALTER TABLE private_schedule_requirements ENABLE ROW LEVEL SECURITY;
ALTER TABLE private_schedule_requirements FORCE ROW LEVEL SECURITY;
CREATE POLICY private_schedule_requirements_read ON private_schedule_requirements FOR SELECT
  USING (current_user IN ('space_private_api', 'space_private_viewer'));
CREATE POLICY private_schedule_requirements_insert ON private_schedule_requirements FOR INSERT
  WITH CHECK (current_user = 'space_private_api');

-- Worker-only bookkeeping does not advance edit_revision. Every actual edit of
-- an attached row must point at new evidence in the same transaction, including
-- with an older private API binary that doesn't use this column.
ALTER TABLE schedules ADD COLUMN private_requirements_revision bigint,
  ADD CONSTRAINT schedule_requirements_current CHECK (private_requirements_revision IS NULL OR
    (private_binding IS NOT NULL AND private_requirements_revision = edit_revision)),
  ADD CONSTRAINT schedule_requirements_commit FOREIGN KEY (id, private_requirements_revision)
    REFERENCES private_schedule_requirements(schedule_id, applied_revision) DEFERRABLE INITIALLY DEFERRED;

-- +goose StatementBegin
CREATE FUNCTION retain_private_requirements() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    IF OLD.private_requirements_revision IS NOT NULL AND NEW.private_requirements_revision IS NULL THEN
        RAISE EXCEPTION 'attached private schedule requirements cannot be stripped';
    END IF;
    IF NEW.private_requirements_revision IS DISTINCT FROM OLD.private_requirements_revision AND current_user <> 'space_private_api' THEN
        RAISE EXCEPTION 'private schedule requirements must be written by the private API';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER retain_private_requirements BEFORE UPDATE OF private_requirements_revision ON schedules
  FOR EACH ROW EXECUTE FUNCTION retain_private_requirements();

-- +goose Down
-- Validate while holding the table lock; no rollback may remove attached evidence.
ALTER TABLE schedules ADD CONSTRAINT no_private_requirements_on_rollback CHECK (private_requirements_revision IS NULL);
DROP TRIGGER retain_private_requirements ON schedules;
DROP FUNCTION retain_private_requirements();
ALTER TABLE schedules DROP CONSTRAINT no_private_requirements_on_rollback, DROP CONSTRAINT schedule_requirements_commit,
  DROP CONSTRAINT schedule_requirements_current, DROP COLUMN private_requirements_revision;
DROP TABLE private_schedule_requirements;
