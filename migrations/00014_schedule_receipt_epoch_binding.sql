-- +goose Up
-- Legacy receipts cannot prove their issuance epoch and remain unbound.
ALTER TABLE schedule_update_receipts ADD COLUMN epoch_binding text NOT NULL DEFAULT ''
    CHECK (epoch_binding = '' OR epoch_binding ~ '^[0-9a-f]{64}$');

-- +goose Down
ALTER TABLE schedule_update_receipts DROP COLUMN epoch_binding;
