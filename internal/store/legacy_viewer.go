package store

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

const LegacyViewerRole = "space_legacy_cabinet_viewer"
const LegacyRegistrarRole = "space_legacy_cabinet_registrar"

type LegacyViewerObservation struct {
	PrivateViewerObservation
	RouteEvidenceDigest string `json:"routeEvidenceDigest"`
	RouteStateDigest    string `json:"routeStateDigest"`
}

// InspectLegacyViewer takes the same row locks used by legacy edits and
// enrollment revocation. No field on the actual schedule is written.
func (s *Store) InspectLegacyViewer(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch string, includeModel bool, inspect func(LegacyViewerObservation, PrivateViewerCard) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	selection := db.LockEnrolledLegacyScheduleParams{ID: id, Binding: scope.Binding, Workspace: scope.Workspace, Agent: scope.Agent}
	row, err := q.LockEnrolledLegacySchedule(ctx, selection)
	if errors.Is(err, pgx.ErrNoRows) {
		return schedule.Fail(404, "legacy_mapping_unavailable", "No verified current legacy schedule mapping is available.")
	}
	if err != nil {
		return err
	}
	// Lock in the same order as a route edit: schedule, then enrollment.
	enrollment, err := q.LockLegacyViewerEnrollment(ctx, db.LockLegacyViewerEnrollmentParams(selection))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (enrollment.RouteEvidenceDigest != row.RouteEvidenceDigest || enrollment.RouteStateDigest != row.RouteStateDigest)) {
		return schedule.Fail(404, "legacy_mapping_unavailable", "No verified current legacy schedule mapping is available.")
	}
	if err != nil {
		return err
	}
	owner := ""
	if row.OwnerEmail != nil {
		owner = *row.OwnerEmail
	}
	observed := PrivateViewerObservation{
		Schema: "space-legacy-viewer-observation.v1", WorkspaceID: scope.Workspace, AgentGeneration: scope.Agent,
		SpaceBindingID: scope.Binding, ScheduleID: id, Revision: Revision(epoch, id, row.EditRevision),
		PromptDigest: viewerDigest(row.Prompt), OwnerDigest: viewerDigest(owner), SpaceEpoch: epoch,
	}
	state := LegacyViewerObservation{PrivateViewerObservation: observed, RouteEvidenceDigest: row.RouteEvidenceDigest, RouteStateDigest: row.RouteStateDigest}
	state.CommitEvidenceDigest = viewerDigest(strings.Join([]string{
		"space.legacy.viewer.commit.v1", id.String(), scope.Workspace, scope.Agent, scope.Binding.String(),
		state.RouteEvidenceDigest, state.RouteStateDigest, epoch, state.Revision, state.PromptDigest, state.OwnerDigest, "",
	}, "\n"))
	card := PrivateViewerCard{Name: row.Name, Prompt: row.Prompt, Cron: row.Cron, Timezone: row.Timezone, Status: row.Status, NextRunAt: row.NextRunAt}
	if includeModel {
		card.Model = &row.Model
	}
	if err := inspect(state, card); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CheckLegacyViewerRole(ctx context.Context) error {
	if err := s.CheckRole(ctx, LegacyViewerRole); err != nil {
		return err
	}
	const check = `SELECT c.relrowsecurity AND c.relforcerowsecurity AND c.relowner <> r.oid
	 AND EXISTS (SELECT 1 FROM pg_proc f WHERE f.oid=to_regprocedure('revoke_changed_legacy_viewer_route()') AND f.proowner=c.relowner AND f.prosecdef)
	 AND (SELECT count(*) FROM pg_trigger t WHERE t.tgrelid='schedules'::regclass
	   AND t.tgfoid=to_regprocedure('revoke_changed_legacy_viewer_route()') AND t.tgenabled IN ('O','A')
	   AND ((t.tgname='revoke_changed_legacy_viewer_route' AND t.tgtype=17)
	     OR (t.tgname='revoke_deleted_legacy_viewer_route' AND t.tgtype=9)))=2
	 AND has_column_privilege(r.oid,'schedules','id','UPDATE')
	 AND NOT has_any_column_privilege(r.oid,'schedules','INSERT') AND NOT has_table_privilege(r.oid,'schedules','DELETE')
	 AND NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid='schedules'::regclass AND attnum > 0 AND NOT attisdropped AND attname <> 'id'
	   AND has_column_privilege(r.oid,'schedules',attname,'UPDATE'))
	 AND has_table_privilege(r.oid,c.oid,'SELECT') AND has_column_privilege(r.oid,c.oid,'revoked_at','UPDATE')
	 AND NOT has_table_privilege(r.oid,c.oid,'DELETE,TRUNCATE,TRIGGER,REFERENCES') AND NOT has_any_column_privilege(r.oid,c.oid,'INSERT,REFERENCES')
	 AND NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid=c.oid AND attnum>0 AND NOT attisdropped AND attname <> 'revoked_at'
	   AND has_column_privilege(r.oid,c.oid,attname,'UPDATE'))
	 AND NOT has_any_column_privilege(r.oid,'schedule_occurrences','SELECT,INSERT,UPDATE')
	 AND NOT has_table_privilege(r.oid,'schedule_occurrences','DELETE')
	 AND NOT has_any_column_privilege(r.oid,'private_schedule_receipts','SELECT,INSERT,UPDATE')
	 FROM pg_class c CROSS JOIN pg_roles r WHERE c.oid=to_regclass('legacy_schedule_viewer_enrollments') AND r.rolname=current_user`
	var safe bool
	if err := s.Pool.QueryRow(ctx, check).Scan(&safe); err != nil {
		return err
	}
	if !safe {
		return errors.New("legacy viewer database role does not meet the read-only fence")
	}
	return nil
}

// VerifySameDatabase uses the PostgreSQL database-local advisory lock namespace
// rather than comparing secret DSNs or hostname aliases. It is a startup check.
func (s *Store) VerifySameDatabase(ctx context.Context, other *Store) error {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	key := int64(binary.BigEndian.Uint64(raw[:]))
	public, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = public.Rollback(context.Background()) }()
	var publicSchema string
	if err := public.QueryRow(ctx, "SELECT current_schema()").Scan(&publicSchema); err != nil {
		return err
	}
	if _, err := public.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
		return err
	}
	private, err := other.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = private.Rollback(context.Background()) }()
	var privateSchema string
	var acquired bool
	if err := private.QueryRow(ctx, "SELECT current_schema(), pg_try_advisory_xact_lock($1)", key).Scan(&privateSchema, &acquired); err != nil {
		return err
	}
	if acquired || privateSchema != publicSchema {
		return errors.New("legacy viewer must use the same PostgreSQL database and schema")
	}
	return nil
}
