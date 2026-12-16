-- +goose Up
-- A dedicated read-only role may read an exact private occurrence through the
-- scoped handler. The API role still grants no list capability to that peer.
ALTER POLICY schedule_occurrences_access ON schedule_occurrences
  USING (EXISTS (SELECT 1 FROM schedules s WHERE s.id = schedule_occurrences.schedule_id))
  WITH CHECK (current_user <> 'space_private_receipt_reader'
    AND EXISTS (SELECT 1 FROM schedules s WHERE s.id = schedule_occurrences.schedule_id));

-- +goose Down
ALTER POLICY schedule_occurrences_access ON schedule_occurrences
  USING (EXISTS (SELECT 1 FROM schedules s WHERE s.id = schedule_occurrences.schedule_id))
  WITH CHECK (EXISTS (SELECT 1 FROM schedules s WHERE s.id = schedule_occurrences.schedule_id));
