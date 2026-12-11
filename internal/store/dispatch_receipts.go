package store

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus-space/internal/occurrenceauth"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

var ErrDispatchConflict = errors.New("occurrence_dispatch_conflict")

// BeginSignedDispatch is the last local cancellation fence. The first caller
// flips attempts to 1 in the same transaction that checks owner/revision/status.
// Once committed, even a crash before sending is unknown: recovery only looks up.
func (s *Store) BeginSignedDispatch(ctx context.Context, occ db.ScheduleOccurrence, receipt db.OccurrenceDispatchReceipt, in occurrenceauth.Intent, now time.Time) (bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	row, err := q.LockSchedule(ctx, occ.ScheduleID)
	if err != nil {
		return false, err
	}
	current, err := q.GetOccurrence(ctx, db.GetOccurrenceParams{ScheduleID: occ.ScheduleID, ID: occ.ID})
	if err != nil {
		return false, err
	}
	if current.State != "dispatching" || current.Attempts != 0 || !current.PrivateDispatch {
		return false, nil
	}
	stored, err := q.GetDispatchReceipt(ctx, occ.ID)
	if err != nil {
		return false, err
	}
	if !sameIntent(stored, receipt) || current.RequestKey != occ.RequestKey || !bytes.Equal(current.RequestBody, occ.RequestBody) || current.RequestPath == nil || occ.RequestPath == nil || *current.RequestPath != *occ.RequestPath || !current.ScheduledAt.Equal(occ.ScheduledAt) {
		return false, ErrDispatchConflict
	}
	if row.Status != "active" || row.DeletedAt != nil || row.OwnerRevision != receipt.OwnerRevision || row.EditRevision != in.DispatchRevision || !occurrenceauth.DispatchAllowed(in, now) {
		err = q.FinishDispatch(ctx, db.FinishDispatchParams{ID: occ.ID, State: "cancelled", ErrorCode: new("schedule_dispatch_fenced"), CompletedAt: new(now)})
		if err != nil {
			return false, err
		}
		return false, tx.Commit(ctx)
	}
	if _, err = q.StartSignedDispatch(ctx, db.StartSignedDispatchParams{ID: occ.ID, UpdatedAt: now}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, tx.Commit(ctx)
}

func sameIntent(a, b db.OccurrenceDispatchReceipt) bool {
	return a.OccurrenceID == b.OccurrenceID && a.OwnerRevision == b.OwnerRevision && bytes.Equal(a.Intent, b.Intent) && a.IntentMac == b.IntentMac
}

// AcceptSigned commits the exact proof and its run pair atomically. A fresh
// challenge can yield different response bytes for the same immutable pair.
// An already committed proof is never replaced.
func (s *Store) AcceptSigned(ctx context.Context, occ db.ScheduleOccurrence, receipt db.OccurrenceDispatchReceipt, accepted occurrenceauth.Accepted, now time.Time) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	row, err := q.LockSchedule(ctx, occ.ScheduleID)
	if err != nil {
		return err
	}
	current, err := q.GetOccurrence(ctx, db.GetOccurrenceParams{ScheduleID: occ.ScheduleID, ID: occ.ID})
	if err != nil {
		return err
	}
	stored, err := q.GetDispatchReceipt(ctx, occ.ID)
	if err != nil {
		return err
	}
	if !current.PrivateDispatch || !sameIntent(stored, receipt) || current.RequestKey != occ.RequestKey || current.RequestPath == nil || occ.RequestPath == nil || *current.RequestPath != *occ.RequestPath || !bytes.Equal(current.RequestBody, occ.RequestBody) || !current.ScheduledAt.Equal(occ.ScheduledAt) {
		return ErrDispatchConflict
	}
	if stored.AcceptedResponse != nil {
		if current.State == "accepted" && current.SessionID != nil && current.RunID != nil && *current.SessionID == accepted.SessionID && *current.RunID == accepted.RunID {
			return nil
		}
		return ErrDispatchConflict
	}
	count, err := q.CommitDispatchReceipt(ctx, db.CommitDispatchReceiptParams{OccurrenceID: occ.ID, AcceptedResponse: accepted.Raw, AcceptedMac: &accepted.MAC})
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrDispatchConflict
	}
	count, err = q.AcceptSignedOccurrence(ctx, db.AcceptSignedOccurrenceParams{ID: occ.ID, SessionID: &accepted.SessionID, RunID: &accepted.RunID, ObservedAt: &now})
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrDispatchConflict
	}
	// An owner transfer (including ABA) cannot attach a former user's session to
	// this schedule. Before the transfer, current provenance was already frozen.
	if current.Reusable && row.OwnerRevision == receipt.OwnerRevision && row.DeletedAt == nil {
		if err = q.SaveReusableSession(ctx, db.SaveReusableSessionParams{ID: occ.ScheduleID, ReusableSessionID: &accepted.SessionID, ReusableFingerprint: current.Fingerprint}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
