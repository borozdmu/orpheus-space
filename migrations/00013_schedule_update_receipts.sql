-- +goose Up
ALTER TABLE schedules ADD COLUMN owner_revision bigint NOT NULL DEFAULT 0;

-- +goose StatementBegin
CREATE FUNCTION advance_schedule_owner_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.owner_email IS DISTINCT FROM OLD.owner_email THEN
        NEW.owner_revision := OLD.owner_revision + 1;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER schedule_owner_revision BEFORE UPDATE OF owner_email ON schedules
FOR EACH ROW EXECUTE FUNCTION advance_schedule_owner_revision();

CREATE TABLE schedule_update_receipts (
    key uuid PRIMARY KEY,
    fingerprint text NOT NULL,
    schedule_id uuid NOT NULL REFERENCES schedules(id),
    owner_revision bigint NOT NULL,
    applied_revision bigint NOT NULL
);

-- +goose Down
DROP TABLE schedule_update_receipts;
DROP TRIGGER schedule_owner_revision ON schedules;
DROP FUNCTION advance_schedule_owner_revision();
ALTER TABLE schedules DROP COLUMN owner_revision;
