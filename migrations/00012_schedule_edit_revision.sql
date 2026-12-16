-- +goose Up
ALTER TABLE schedules ADD COLUMN edit_revision bigint NOT NULL DEFAULT 0;

-- +goose StatementBegin
CREATE FUNCTION advance_schedule_edit_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.edit_revision := OLD.edit_revision + 1;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER schedule_edit_revision BEFORE UPDATE OF name, prompt, cron, timezone, status, model, session_mode, owner_email, services, profile, template, deleted_at ON schedules FOR EACH ROW EXECUTE FUNCTION advance_schedule_edit_revision();

-- +goose Down
DROP TRIGGER schedule_edit_revision ON schedules;
DROP FUNCTION advance_schedule_edit_revision();
ALTER TABLE schedules DROP COLUMN edit_revision;
