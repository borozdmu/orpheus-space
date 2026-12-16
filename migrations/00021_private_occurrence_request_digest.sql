-- +goose Up
-- Digest only the stored prepared request. The operator reassigns this view to
-- space_private_api and grants SELECT to the receipt reader explicitly.
CREATE VIEW private_receipt_reader_occurrence_digests WITH (security_barrier=true) AS
SELECT o.id, o.schedule_id,
  pg_catalog.encode(pg_catalog.sha256(o.request_body),'hex') AS request_body_sha256
FROM schedule_occurrences o
JOIN schedules s ON s.id = o.schedule_id
WHERE s.private_binding IS NOT NULL AND s.deleted_at IS NULL;

-- +goose Down
DROP VIEW private_receipt_reader_occurrence_digests;
