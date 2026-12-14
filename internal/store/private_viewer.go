package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

const PrivateViewerRole = "space_private_viewer"

type PrivateViewerObservation struct {
	Schema               string    `json:"schema"`
	WorkspaceID          string    `json:"workspaceId"`
	AgentGeneration      string    `json:"agentGeneration"`
	SpaceBindingID       uuid.UUID `json:"spaceBindingId"`
	ScheduleID           uuid.UUID `json:"scheduleId"`
	Revision             string    `json:"revision"`
	PromptDigest         string    `json:"promptDigest"`
	OwnerDigest          string    `json:"ownerDigest"`
	SpaceEpoch           string    `json:"spaceEpoch"`
	CommitEvidenceDigest string    `json:"commitEvidenceDigest"`
}

type PrivateViewerCard struct {
	Name      string     `json:"name"`
	Prompt    string     `json:"prompt"`
	Cron      string     `json:"cron"`
	Timezone  string     `json:"timezone"`
	Status    string     `json:"status"`
	NextRunAt *time.Time `json:"nextRunAt"`
	Model     **string   `json:"model,omitempty"`
}

func viewerDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func currentViewerEvidence(id, binding uuid.UUID, revision int64, receipt db.GetPrivateViewerReceiptRow) string {
	return viewerDigest(strings.Join([]string{
		"space.private.viewer.commit.v1", receipt.Operation, binding.String(), receipt.Key.String(), id.String(),
		strconv.FormatInt(revision, 10), receipt.EpochBinding, receipt.Fingerprint, "",
	}, "\n"))
}

// InspectPrivateViewer linearizes a current observation/read against the same
// schedule lock used by the private edit transaction. The caller authorizes any
// release of the prompt before leaving this callback. It is not a history read.
func (s *Store) InspectPrivateViewer(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch string, includeModel bool, inspect func(PrivateViewerObservation, PrivateViewerCard) error) error {
	return s.withPrivateViewerCurrent(ctx, scope, id, epoch, func(q *db.Queries, row db.LockPrivateViewerScheduleRow, current PrivateViewerObservation) error {
		card := PrivateViewerCard{Name: row.Name, Prompt: row.Prompt, Cron: row.Cron, Timezone: row.Timezone, Status: row.Status, NextRunAt: row.NextRunAt}
		if includeModel {
			model, err := q.GetPrivateViewerModel(ctx, db.GetPrivateViewerModelParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent})
			if err != nil {
				return err
			}
			card.Model = &model
		}
		return inspect(current, card)
	})
}

func (s *Store) ObservePrivateRequirements(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch string) (PrivateRequirementsObservation, error) {
	var out PrivateRequirementsObservation
	err := s.withPrivateViewerCurrent(ctx, scope, id, epoch, func(q *db.Queries, row db.LockPrivateViewerScheduleRow, current PrivateViewerObservation) error {
		token, err := q.GetPrivateRequirements(ctx, db.GetPrivateRequirementsParams{ID: id, Revision: row.EditRevision})
		if err != nil {
			return missing(err)
		}
		out = PrivateRequirementsObservation{Revision: current.Revision, CommitEvidenceDigest: current.CommitEvidenceDigest, RequirementsDigest: viewerDigest(token), OpaqueReceipt: token}
		return nil
	})
	return out, err
}

func (s *Store) withPrivateViewerCurrent(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch string, inspect func(*db.Queries, db.LockPrivateViewerScheduleRow, PrivateViewerObservation) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	selector := db.LockPrivateViewerScheduleParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent}
	row, err := q.LockPrivateViewerSchedule(ctx, selector)
	if err != nil {
		return missing(err)
	}
	receipt, err := q.GetPrivateViewerReceipt(ctx, db.GetPrivateViewerReceiptParams{ID: id, Binding: scope.Binding, Revision: row.EditRevision})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (row.OwnerEmail == nil || receipt.EpochBinding != receiptEpochBinding(epoch))) {
		return schedule.Fail(404, "private_viewer_evidence_unavailable", "Current private schedule evidence is unavailable.")
	}
	if err != nil {
		return err
	}
	current := PrivateViewerObservation{
		Schema: "space-private-viewer-observation.v1", WorkspaceID: scope.Workspace, AgentGeneration: scope.Agent, SpaceBindingID: scope.Binding,
		ScheduleID: id, Revision: Revision(epoch, id, row.EditRevision), PromptDigest: viewerDigest(row.Prompt), OwnerDigest: viewerDigest(*row.OwnerEmail),
		SpaceEpoch: epoch, CommitEvidenceDigest: currentViewerEvidence(id, scope.Binding, row.EditRevision, receipt),
	}
	if err := inspect(q, row, current); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CheckPrivateViewerRole requires a separate non-owning login, an installed
// migration, and no tuple-changing grants. The id-column UPDATE grant is only
// used by PostgreSQL to take the row share lock and is denied by RLS for writes.
func (s *Store) CheckPrivateViewerRole(ctx context.Context) error {
	if err := s.CheckRole(ctx, PrivateViewerRole); err != nil {
		return err
	}
	const check = `SELECT to_regclass('private_schedule_receipt_revision') IS NOT NULL
	 AND has_column_privilege(current_user, 'schedules', 'id', 'UPDATE')
	 AND NOT has_any_column_privilege(current_user, 'schedules', 'INSERT')
	 AND NOT has_table_privilege(current_user, 'schedules', 'DELETE')
	 AND NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid='schedules'::regclass AND attnum > 0 AND NOT attisdropped AND attname <> 'id'
	    AND has_column_privilege(current_user,'schedules',attname,'UPDATE'))
	 AND NOT has_any_column_privilege(current_user, 'private_schedule_receipts', 'INSERT,UPDATE')
	 AND NOT has_table_privilege(current_user, 'private_schedule_receipts', 'DELETE')
	 AND NOT has_any_column_privilege(current_user, 'schedule_occurrences', 'SELECT,INSERT,UPDATE')
	 AND NOT has_table_privilege(current_user, 'schedule_occurrences', 'DELETE')`
	var safe bool
	if err := s.Pool.QueryRow(ctx, check).Scan(&safe); err != nil {
		return err
	}
	if !safe {
		return errors.New("private viewer role does not meet the read-only fence")
	}
	return nil
}
