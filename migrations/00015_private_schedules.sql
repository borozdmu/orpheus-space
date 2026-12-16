-- +goose Up
CREATE SEQUENCE private_schedule_sequence AS bigint INCREMENT BY -1 MINVALUE -9223372036854775807 MAXVALUE -1 START WITH -1;
CREATE SEQUENCE private_occurrence_sequence AS bigint INCREMENT BY -1 MINVALUE -9223372036854775807 MAXVALUE -1 START WITH -1;
ALTER TABLE schedules ADD COLUMN private_workspace text,
                      ADD COLUMN private_agent text,
                      ADD COLUMN private_binding uuid,
                      ADD CONSTRAINT schedule_private_shape CHECK (
  (private_binding IS NULL AND private_workspace IS NULL AND private_agent IS NULL) OR
  (private_binding IS NOT NULL AND private_binding <> '00000000-0000-0000-0000-000000000000'
   AND private_workspace IS NOT NULL AND private_workspace ~ '^[A-Za-z0-9._:-]{1,200}$'
   AND private_agent IS NOT NULL AND private_agent ~ '^[A-Za-z0-9._:-]{1,200}$'
   AND owner_email IS NOT NULL AND session_mode = 'new' AND model IS NULL));
CREATE UNIQUE INDEX schedules_private_binding ON schedules(private_binding) WHERE private_binding IS NOT NULL;
ALTER TABLE schedule_occurrences ADD COLUMN private_revision text;

CREATE TABLE private_schedule_receipts (
  operation text NOT NULL CHECK (operation IN ('create', 'edit')),
  key uuid NOT NULL,
  binding_id uuid NOT NULL,
  schedule_id uuid NOT NULL REFERENCES schedules(id) DEFERRABLE INITIALLY DEFERRED,
  fingerprint text NOT NULL,
  epoch_binding text NOT NULL,
  applied_revision bigint NOT NULL,
  PRIMARY KEY (operation, binding_id, key)
);

ALTER TABLE schedules ENABLE ROW LEVEL SECURITY;
ALTER TABLE schedules FORCE ROW LEVEL SECURITY;
CREATE POLICY schedules_access ON schedules
  USING (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END)
  WITH CHECK (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END);

ALTER TABLE schedule_occurrences ENABLE ROW LEVEL SECURITY;
ALTER TABLE schedule_occurrences FORCE ROW LEVEL SECURITY;
CREATE POLICY schedule_occurrences_access ON schedule_occurrences
  USING (EXISTS (SELECT 1 FROM schedules s WHERE s.id = schedule_occurrences.schedule_id))
  WITH CHECK (EXISTS (SELECT 1 FROM schedules s WHERE s.id = schedule_occurrences.schedule_id));

ALTER TABLE private_schedule_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE private_schedule_receipts FORCE ROW LEVEL SECURITY;
CREATE POLICY private_schedule_receipts_access ON private_schedule_receipts
  USING (current_user = 'space_private_api') WITH CHECK (current_user = 'space_private_api');

-- +goose StatementBegin
CREATE FUNCTION enforce_private_schedule() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.private_binding IS NOT NULL AND (current_user <> 'space_private_api' OR NEW.status <> 'paused' OR NEW.next_run_at IS NOT NULL) THEN
            RAISE EXCEPTION 'private schedule must be created paused by the private API';
        END IF;
    ELSIF (NEW.private_workspace, NEW.private_agent, NEW.private_binding)
          IS DISTINCT FROM (OLD.private_workspace, OLD.private_agent, OLD.private_binding) THEN
        RAISE EXCEPTION 'schedule privacy and binding are immutable';
    ELSIF OLD.private_binding IS NOT NULL AND
          (NEW.owner_email, NEW.profile, NEW.template, NEW.services, NEW.session_mode, NEW.model)
          IS DISTINCT FROM (OLD.owner_email, OLD.profile, OLD.template, OLD.services, OLD.session_mode, OLD.model) THEN
        RAISE EXCEPTION 'private schedule execution binding is immutable';
    ELSIF OLD.private_binding IS NOT NULL AND current_user <> 'space_private_api' AND
          (NEW.name, NEW.prompt, NEW.cron, NEW.timezone, NEW.status, NEW.deleted_at)
          IS DISTINCT FROM (OLD.name, OLD.prompt, OLD.cron, OLD.timezone, OLD.status, OLD.deleted_at) THEN
        RAISE EXCEPTION 'private schedule edits require the private API role';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER enforce_private_schedule BEFORE INSERT OR UPDATE ON schedules FOR EACH ROW EXECUTE FUNCTION enforce_private_schedule();

-- +goose Down
-- Validation checks every tuple, including tuples hidden from the migration role by RLS.
-- The constraint holds an exclusive table lock until the migration commits.
ALTER TABLE schedules ADD CONSTRAINT no_private_schedule_on_rollback CHECK (private_binding IS NULL);
DROP TRIGGER enforce_private_schedule ON schedules;
DROP FUNCTION enforce_private_schedule();
DROP TABLE private_schedule_receipts;
DROP SEQUENCE private_schedule_sequence;
DROP SEQUENCE private_occurrence_sequence;
DROP POLICY schedule_occurrences_access ON schedule_occurrences;
ALTER TABLE schedule_occurrences NO FORCE ROW LEVEL SECURITY;
ALTER TABLE schedule_occurrences DISABLE ROW LEVEL SECURITY;
DROP POLICY schedules_access ON schedules;
ALTER TABLE schedules NO FORCE ROW LEVEL SECURITY;
ALTER TABLE schedules DISABLE ROW LEVEL SECURITY;
DROP INDEX schedules_private_binding;
ALTER TABLE schedule_occurrences DROP COLUMN private_revision;
ALTER TABLE schedules DROP CONSTRAINT no_private_schedule_on_rollback, DROP CONSTRAINT schedule_private_shape,
                      DROP COLUMN private_workspace, DROP COLUMN private_agent, DROP COLUMN private_binding;
