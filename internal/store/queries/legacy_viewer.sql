-- name: LockEnrolledLegacySchedule :one
SELECT s.id, s.name, s.prompt, s.cron, s.timezone, s.status, s.next_run_at, s.model, s.owner_email, s.edit_revision,
       e.route_evidence_digest, e.route_state_digest
FROM schedules s
JOIN legacy_schedule_viewer_enrollments e ON e.schedule_id = s.id
WHERE s.id = @id AND s.private_binding IS NULL AND s.deleted_at IS NULL
  AND e.binding_id = @binding AND e.workspace = @workspace AND e.agent_generation = @agent AND e.revoked_at IS NULL
  AND e.route_state_digest = space_legacy_viewer_route_state(s.owner_email,s.profile,s.template,s.services,s.session_mode)
FOR SHARE OF s;

-- name: LockLegacyViewerEnrollment :one
SELECT route_evidence_digest, route_state_digest FROM legacy_schedule_viewer_enrollments
WHERE schedule_id = @id AND binding_id = @binding AND workspace = @workspace AND agent_generation = @agent AND revoked_at IS NULL
FOR SHARE;
