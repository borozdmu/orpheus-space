-- +goose Up
-- The viewer login can see only private rows. UPDATE privilege on the id column
-- is used to acquire a share lock, but WITH CHECK forbids an actual rewrite.
ALTER POLICY schedules_access ON schedules
  USING (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_viewer' THEN private_binding IS NOT NULL
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END)
  WITH CHECK (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_viewer' THEN false
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END);
ALTER POLICY private_schedule_receipts_access ON private_schedule_receipts
  USING (current_user IN ('space_private_api', 'space_private_viewer'))
  WITH CHECK (current_user = 'space_private_api');
CREATE UNIQUE INDEX private_schedule_receipt_revision ON private_schedule_receipts(schedule_id, applied_revision);

-- +goose Down
DROP INDEX private_schedule_receipt_revision;
ALTER POLICY private_schedule_receipts_access ON private_schedule_receipts
  USING (current_user = 'space_private_api') WITH CHECK (current_user = 'space_private_api');
ALTER POLICY schedules_access ON schedules
  USING (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_viewer' THEN false
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END)
  WITH CHECK (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_viewer' THEN false
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END);
