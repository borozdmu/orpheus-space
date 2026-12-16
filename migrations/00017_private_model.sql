-- +goose Up
ALTER TABLE schedules DROP CONSTRAINT schedule_private_shape,
  ADD CONSTRAINT schedule_private_shape CHECK (
  (private_binding IS NULL AND private_workspace IS NULL AND private_agent IS NULL) OR
  (private_binding IS NOT NULL AND private_binding <> '00000000-0000-0000-0000-000000000000'
   AND private_workspace IS NOT NULL AND private_workspace ~ '^[A-Za-z0-9._:-]{1,200}$'
   AND private_agent IS NOT NULL AND private_agent ~ '^[A-Za-z0-9._:-]{1,200}$'
   AND owner_email IS NOT NULL AND session_mode = 'new'));

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enforce_private_schedule() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.private_binding IS NOT NULL AND (current_user <> 'space_private_api' OR NEW.status <> 'paused' OR NEW.next_run_at IS NOT NULL) THEN
            RAISE EXCEPTION 'private schedule must be created paused by the private API';
        END IF;
    ELSIF (NEW.private_workspace, NEW.private_agent, NEW.private_binding)
          IS DISTINCT FROM (OLD.private_workspace, OLD.private_agent, OLD.private_binding) THEN
        RAISE EXCEPTION 'schedule privacy and binding are immutable';
    ELSIF OLD.private_binding IS NOT NULL AND
          (NEW.owner_email, NEW.profile, NEW.template, NEW.services, NEW.session_mode)
          IS DISTINCT FROM (OLD.owner_email, OLD.profile, OLD.template, OLD.services, OLD.session_mode) THEN
        RAISE EXCEPTION 'private schedule execution binding is immutable';
    ELSIF OLD.private_binding IS NOT NULL AND current_user <> 'space_private_api' AND
          (NEW.name, NEW.prompt, NEW.cron, NEW.timezone, NEW.status, NEW.deleted_at, NEW.model)
          IS DISTINCT FROM (OLD.name, OLD.prompt, OLD.cron, OLD.timezone, OLD.status, OLD.deleted_at, OLD.model) THEN
        RAISE EXCEPTION 'private schedule edits require the private API role';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Fail transactionally rather than silently discarding an explicit private model.
ALTER TABLE schedules DROP CONSTRAINT schedule_private_shape,
  ADD CONSTRAINT schedule_private_shape CHECK (
  (private_binding IS NULL AND private_workspace IS NULL AND private_agent IS NULL) OR
  (private_binding IS NOT NULL AND private_binding <> '00000000-0000-0000-0000-000000000000'
   AND private_workspace IS NOT NULL AND private_workspace ~ '^[A-Za-z0-9._:-]{1,200}$'
   AND private_agent IS NOT NULL AND private_agent ~ '^[A-Za-z0-9._:-]{1,200}$'
   AND owner_email IS NOT NULL AND session_mode = 'new' AND model IS NULL));

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enforce_private_schedule() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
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
