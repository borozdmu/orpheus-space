-- +goose Up
-- The operator provisions a separate NOINHERIT, non-owner login and grants
-- SELECT on schedules and private_schedule_receipts only. No role is created
-- or granted by this migration.
ALTER POLICY schedules_access ON schedules
  USING (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_viewer' THEN private_binding IS NOT NULL
    WHEN 'space_private_receipt_reader' THEN private_binding IS NOT NULL
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END)
  WITH CHECK (CASE current_user
    WHEN 'space_private_api' THEN private_binding IS NOT NULL
    WHEN 'space_private_viewer' THEN false
    WHEN 'space_private_receipt_reader' THEN false
    WHEN 'space_private_worker' THEN true
    ELSE private_binding IS NULL END);
ALTER POLICY private_schedule_receipts_access ON private_schedule_receipts
  USING (current_user IN ('space_private_api', 'space_private_viewer', 'space_private_receipt_reader'))
  WITH CHECK (current_user = 'space_private_api');

-- +goose Down
ALTER POLICY private_schedule_receipts_access ON private_schedule_receipts
  USING (current_user IN ('space_private_api', 'space_private_viewer'))
  WITH CHECK (current_user = 'space_private_api');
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
