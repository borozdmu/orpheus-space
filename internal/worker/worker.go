// Package worker schedules and reconciles occurrences with the Orpheus core.
package worker

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus-space/internal/core"
	"github.com/orpheus-agents/orpheus-space/internal/occurrenceauth"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
	coreapi "github.com/orpheus-agents/orpheus/client"
	"golang.org/x/sync/errgroup"
)

type Core interface {
	Dispatch(context.Context, string, []byte, uuid.UUID) (coreapi.Accepted, error)
	ActiveRun(context.Context, uuid.UUID) (*uuid.UUID, error)
	Run(context.Context, uuid.UUID, uuid.UUID) (coreapi.Run, error)
}
type Worker struct {
	Admission      *occurrenceauth.Registry
	Poll           time.Duration
	Store          *store.Store
	Core           Core
	Build          store.BuildSnapshot
	BuildProtected store.BuildSnapshot
	Now            func() time.Time
	Check          func(context.Context) error
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}
func (w *Worker) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.Check != nil {
		return w.Check(ctx)
	}
	return nil
}
func (w *Worker) Tick(ctx context.Context) error {
	if err := w.check(ctx); err != nil {
		return err
	}
	// Reconcile before planning: actual core finished_at determines catch-up.
	if err := w.work(ctx); err != nil {
		return err
	}
	ids, err := db.New(w.Store.Pool).DueSchedules(ctx, new(w.now()))
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err = w.check(ctx); err != nil {
			return err
		}
		if err = w.Store.Plan(ctx, id, w.now(), w.Admission.Contains(id)); err != nil {
			return err
		}
	}
	return w.work(ctx)
}
func (w *Worker) work(ctx context.Context) error {
	rows, err := db.New(w.Store.Pool).WorkOccurrences(ctx, new(w.now()))
	if err != nil {
		return err
	}
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for _, row := range rows {
		group.Go(func() error { return w.reconcile(ctx, row) })
	}
	return group.Wait()
}
func (w *Worker) reconcile(ctx context.Context, occ db.ScheduleOccurrence) error {
	if err := w.check(ctx); err != nil {
		return err
	}
	var err error
	if occ.State == "pending" || occ.State == "private_pending" {
		occ, err = w.Store.Prepare(ctx, occ.ScheduleID, occ.ID, w.now(), w.Build, store.PrepareAdmission{Known: w.Admission.Contains(occ.ScheduleID), Build: w.BuildProtected})
		if err != nil {
			return err
		}
	}
	if occ.State == "private_accepted" {
		return w.observePrivate(ctx, occ)
	}
	if occ.State == "accepted" {
		return w.observe(ctx, occ)
	}
	if occ.State != "dispatching" && occ.State != "private_dispatching" {
		return nil
	}
	q := db.New(w.Store.Pool)
	retry := func(code string) error {
		delay := 15 * time.Second
		return q.RetryOccurrence(ctx, db.RetryOccurrenceParams{ID: occ.ID, ErrorCode: &code, Uncertain: true, NextAttemptAt: new(w.now().Add(delay)), UpdatedAt: w.now()})
	}
	if occ.State == "dispatching" {
		// Inflight legacy dispatches cannot exist for a correctly enrolled schedule:
		// enrollment itself locks the schedule and requires no active occurrence.
		_, markerErr := q.ReadOccurrenceEnrollment(ctx, occ.ScheduleID)
		if markerErr == nil || w.Admission.Contains(occ.ScheduleID) {
			return retry("occurrence_admission_unavailable")
		}
		if !errors.Is(markerErr, pgx.ErrNoRows) {
			return markerErr
		}
		return w.dispatchLegacy(ctx, occ)
	}
	retry = func(code string) error {
		return q.RetrySignedDispatch(ctx, db.RetrySignedDispatchParams{ID: occ.ID, ErrorCode: &code, PrivateRetryAt: new(w.now().Add(15 * time.Second)), UpdatedAt: w.now()})
	}
	receipt, err := q.ReadDispatchReceipt(ctx, occ.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return retry("occurrence_admission_unavailable")
	}
	if err != nil {
		return err
	}
	signed := occurrenceauth.SignedIntent{Raw: receipt.Intent, MAC: receipt.IntentMac}
	in, err := w.Admission.VerifyStored(occ.ScheduleID, occ.ID, occ.RequestKey, receipt.OwnerRevision, receipt.RequestPath, receipt.RequestBody, occ.ScheduledAt, signed)
	if err != nil {
		return retry("occurrence_admission_unavailable")
	}
	dispatch := !occ.PrivateDispatchAttempted
	if dispatch {
		started, err := w.Store.BeginSignedDispatch(ctx, occ, receipt, in, w.now())
		if err != nil || !started {
			return err
		}
	}
	if err = w.check(ctx); err != nil {
		return err
	}
	accepted, err := w.Admission.Send(ctx, in, signed, receipt.RequestBody, dispatch)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return retry("occurrence_admission_unknown")
	}
	return w.Store.AcceptSigned(ctx, occ, receipt, accepted, w.now())
}
func (w *Worker) observe(ctx context.Context, occ db.ScheduleOccurrence) error {
	q := db.New(w.Store.Pool)
	run, err := w.Core.Run(ctx, *occ.SessionID, *occ.RunID)
	if err == nil && core.Terminal(run.Status) && run.FinishedAt == nil {
		err = &core.Failure{Code: "core_invalid_response", Uncertain: true}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return q.ObserveFailure(ctx, db.ObserveFailureParams{ID: occ.ID, SyncErrorCode: new(core.ErrorCode(err)), NextAttemptAt: new(w.now().Add(15 * time.Second)), UpdatedAt: w.now()})
	}
	var code *string
	if run.Error != nil {
		code = &run.Error.Code
	}
	var completed *time.Time
	next := new(w.now().Add(5 * time.Second))
	if core.Terminal(run.Status) {
		completed = new(w.now())
		next = nil
	}
	return q.ObserveRun(ctx, db.ObserveRunParams{ID: occ.ID, RunStatus: new(string(run.Status)), ObservedAt: new(w.now()), ExecutionStartedAt: run.ExecutionStartedAt, FinishedAt: run.FinishedAt, RunErrorCode: code, CompletedAt: completed, NextAttemptAt: next})
}

func (w *Worker) dispatchLegacy(ctx context.Context, occ db.ScheduleOccurrence) error {
	var err error
	q := db.New(w.Store.Pool)
	if occ.ErrorCode != nil && *occ.ErrorCode == "session_busy" {
		sid, err := uuid.Parse(strings.TrimSuffix(strings.TrimPrefix(*occ.RequestPath, "/api/v1/sessions/"), "/runs"))
		if err == nil {
			active, readErr := w.Core.ActiveRun(ctx, sid)
			wait := readErr != nil
			if readErr == nil && active != nil {
				run, e := w.Core.Run(ctx, sid, *active)
				wait = e != nil || !core.Terminal(run.Status)
			}
			if wait {
				return q.RetryOccurrence(ctx, db.RetryOccurrenceParams{ID: occ.ID, ErrorCode: occ.ErrorCode, Uncertain: occ.Uncertain, NextAttemptAt: new(w.now().Add(5 * time.Second)), UpdatedAt: w.now()})
			}
		}
	}
	previousUncertainty := occ.Uncertain
	occ, err = q.MarkAttempt(ctx, db.MarkAttemptParams{ID: occ.ID, UpdatedAt: w.now()})
	if err != nil {
		return err
	}
	if err = w.check(ctx); err != nil {
		return err
	}
	accepted, err := w.Core.Dispatch(ctx, *occ.RequestPath, occ.RequestBody, occ.RequestKey)
	if err == nil {
		return w.Store.Accept(ctx, occ, accepted.SessionID, accepted.RunID, w.now())
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	failure, known := errors.AsType[*core.Failure](err)
	code := core.ErrorCode(err)
	uncertain := previousUncertainty || !known || failure.Uncertain

	retry := uncertain || code == "capacity_exhausted" || code == "session_busy" || code == "idempotency_conflict" || known && (failure.Status == 429 || failure.Status >= 500)
	if !retry {
		return q.FinishDispatch(ctx, db.FinishDispatchParams{ID: occ.ID, State: "failed", ErrorCode: &code, CompletedAt: new(w.now())})
	}
	delay := time.Second * time.Duration(1<<min(occ.Attempts, 6))
	return q.RetryOccurrence(ctx, db.RetryOccurrenceParams{ID: occ.ID, ErrorCode: &code, Uncertain: uncertain, NextAttemptAt: new(w.now().Add(delay)), UpdatedAt: w.now()})
}

func (w *Worker) observePrivate(ctx context.Context, occ db.ScheduleOccurrence) error {
	q := db.New(w.Store.Pool)
	retry := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return q.ObserveSignedFailure(ctx, db.ObserveSignedFailureParams{ID: occ.ID, PrivateRetryAt: new(w.now().Add(15 * time.Second)), UpdatedAt: w.now()})
	}
	receipt, err := q.ReadDispatchReceipt(ctx, occ.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return retry()
	}
	if err != nil {
		return err
	}
	if receipt.AcceptedMac == nil || receipt.SessionID == nil || receipt.RunID == nil {
		return retry()
	}
	signed := occurrenceauth.SignedIntent{Raw: receipt.Intent, MAC: receipt.IntentMac}
	in, err := w.Admission.VerifyStored(occ.ScheduleID, occ.ID, occ.RequestKey, receipt.OwnerRevision, receipt.RequestPath, receipt.RequestBody, occ.ScheduledAt, signed)
	if err != nil {
		return retry()
	}
	run, err := w.Admission.Status(ctx, in, signed, occurrenceauth.Accepted{SessionID: *receipt.SessionID, RunID: *receipt.RunID, Raw: receipt.AcceptedResponse, MAC: *receipt.AcceptedMac})
	if err != nil {
		return retry()
	}
	now := w.now()
	next := new(now.Add(5 * time.Second))
	var completed *time.Time
	var code *string
	if core.Terminal(run.Status) {
		completed = new(now)
		next = nil
	}
	if run.Status == coreapi.RunStatusFailed {
		code = new("scheduled_run_failed")
	}
	return q.ObserveSignedRun(ctx, db.ObserveSignedRunParams{ID: occ.ID, RunStatus: new(string(run.Status)), ObservedAt: new(now), ExecutionStartedAt: run.ExecutionStartedAt, FinishedAt: run.FinishedAt, RunErrorCode: code, CompletedAt: completed, PrivateRetryAt: next})
}
