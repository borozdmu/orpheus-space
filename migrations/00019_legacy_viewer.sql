-- +goose Up
CREATE TABLE legacy_schedule_viewer_enrollments (
  binding_id uuid PRIMARY KEY CHECK (binding_id <> '00000000-0000-0000-0000-000000000000'),
  schedule_id uuid NOT NULL CHECK (schedule_id <> '00000000-0000-0000-0000-000000000000'),
  workspace text NOT NULL CHECK (workspace ~ '^[A-Za-z0-9._:-]{1,200}$'),
  agent_generation text NOT NULL CHECK (agent_generation ~ '^[A-Za-z0-9._:-]{1,200}$'),
  route_evidence_digest text NOT NULL CHECK (route_evidence_digest ~ '^[a-f0-9]{64}$'),
  route_state_digest text NOT NULL CHECK (route_state_digest ~ '^[a-f0-9]{64}$'),
  revoked_at timestamptz
);
CREATE UNIQUE INDEX legacy_schedule_one_current_binding ON legacy_schedule_viewer_enrollments(schedule_id) WHERE revoked_at IS NULL;

ALTER TABLE legacy_schedule_viewer_enrollments ENABLE ROW LEVEL SECURITY;
ALTER TABLE legacy_schedule_viewer_enrollments FORCE ROW LEVEL SECURITY;
CREATE POLICY legacy_viewer_read ON legacy_schedule_viewer_enrollments FOR SELECT
  USING (current_user IN ('space_legacy_cabinet_viewer', 'space_legacy_cabinet_registrar') OR
    current_user = (SELECT pg_catalog.pg_get_userbyid(relowner) FROM pg_catalog.pg_class WHERE oid = 'legacy_schedule_viewer_enrollments'::regclass));
CREATE POLICY legacy_viewer_admit ON legacy_schedule_viewer_enrollments FOR INSERT
  WITH CHECK (current_user = 'space_legacy_cabinet_registrar' AND revoked_at IS NULL);
-- Share locks require an UPDATE grant on one column. The viewer can take the
-- lock but cannot write. Only the registrar may revoke a binding.
CREATE POLICY legacy_viewer_revoke ON legacy_schedule_viewer_enrollments FOR UPDATE
  USING (current_user IN ('space_legacy_cabinet_viewer', 'space_legacy_cabinet_registrar') OR
    current_user = (SELECT pg_catalog.pg_get_userbyid(relowner) FROM pg_catalog.pg_class WHERE oid = 'legacy_schedule_viewer_enrollments'::regclass))
  WITH CHECK (revoked_at IS NOT NULL AND (current_user = 'space_legacy_cabinet_registrar' OR
    current_user = (SELECT pg_catalog.pg_get_userbyid(relowner) FROM pg_catalog.pg_class WHERE oid = 'legacy_schedule_viewer_enrollments'::regclass)));

-- +goose StatementBegin
CREATE FUNCTION retain_legacy_viewer_enrollment() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    IF OLD.revoked_at IS NOT NULL OR NEW.revoked_at IS NULL OR
       (NEW.binding_id, NEW.schedule_id, NEW.workspace, NEW.agent_generation, NEW.route_evidence_digest, NEW.route_state_digest)
         IS DISTINCT FROM (OLD.binding_id, OLD.schedule_id, OLD.workspace, OLD.agent_generation, OLD.route_evidence_digest, OLD.route_state_digest) THEN
        RAISE EXCEPTION 'a legacy viewer enrollment may only be revoked';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER retain_legacy_viewer_enrollment BEFORE UPDATE ON legacy_schedule_viewer_enrollments
  FOR EACH ROW EXECUTE FUNCTION retain_legacy_viewer_enrollment();

-- +goose StatementBegin
CREATE FUNCTION space_legacy_viewer_route_state(text,text,text,text[],text) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path = pg_catalog AS $$
  SELECT encode(sha256(convert_to(jsonb_build_array($1,$2,$3,to_jsonb($4),$5)::text, 'UTF8')), 'hex');
$$;
-- +goose StatementEnd

-- Ordinary legacy writers need no enrollment table grant. The trigger owner
-- can only use this entrypoint to revoke the active mapping for the old row.
-- +goose StatementBegin
CREATE FUNCTION revoke_changed_legacy_viewer_route() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname=TG_TABLE_SCHEMA AND c.relname='legacy_schedule_viewer_enrollments'
          AND pg_catalog.pg_get_userbyid(c.relowner)=current_user
    ) THEN
        RAISE EXCEPTION 'legacy viewer revocation function no longer owns its registry';
    END IF;
    EXECUTE format('UPDATE %I.legacy_schedule_viewer_enrollments SET revoked_at=clock_timestamp() WHERE schedule_id=$1 AND revoked_at IS NULL', TG_TABLE_SCHEMA)
      USING OLD.id;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION revoke_changed_legacy_viewer_route() FROM PUBLIC;
CREATE TRIGGER revoke_changed_legacy_viewer_route AFTER UPDATE OF id, deleted_at, owner_email, profile, template, services, session_mode ON schedules
  FOR EACH ROW WHEN (OLD.private_binding IS NULL AND
    (OLD.id, OLD.deleted_at, OLD.owner_email, OLD.profile, OLD.template, OLD.services, OLD.session_mode)
      IS DISTINCT FROM (NEW.id, NEW.deleted_at, NEW.owner_email, NEW.profile, NEW.template, NEW.services, NEW.session_mode))
  EXECUTE FUNCTION revoke_changed_legacy_viewer_route();
CREATE TRIGGER revoke_deleted_legacy_viewer_route AFTER DELETE ON schedules
  FOR EACH ROW WHEN (OLD.private_binding IS NULL)
  EXECUTE FUNCTION revoke_changed_legacy_viewer_route();

-- The legacy viewer uses the existing legacy visibility branch for SELECT / row
-- locks, but no SQL mutations. Operators and legacy applications are unchanged.
ALTER POLICY schedules_access ON schedules
  WITH CHECK (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_worker' THEN true
    WHEN 'space_private_viewer' THEN false
    WHEN 'space_private_receipt_reader' THEN false
    WHEN 'space_legacy_cabinet_viewer' THEN false
    WHEN 'space_legacy_cabinet_registrar' THEN false
    ELSE private_binding IS NULL END);

-- +goose Down
DROP TRIGGER revoke_deleted_legacy_viewer_route ON schedules;
DROP TRIGGER revoke_changed_legacy_viewer_route ON schedules;
DROP FUNCTION revoke_changed_legacy_viewer_route();
ALTER POLICY schedules_access ON schedules
  WITH CHECK (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_worker' THEN true
    WHEN 'space_private_viewer' THEN false
    WHEN 'space_private_receipt_reader' THEN false
    WHEN 'space_legacy_cabinet_viewer' THEN false
    WHEN 'space_legacy_cabinet_registrar' THEN false
    ELSE private_binding IS NULL END);
DROP TABLE legacy_schedule_viewer_enrollments;
DROP FUNCTION retain_legacy_viewer_enrollment();
DROP FUNCTION space_legacy_viewer_route_state(text,text,text,text[],text);
