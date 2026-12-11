//go:build integration

package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
)

// Even a no-op pause must change the revision, otherwise an older activation
// that was delayed before committing could reactivate the schedule afterwards.
func TestPauseOfPausedScheduleFencesOlderActivation(t *testing.T) {
	s, input := fixture(t)
	input.Status = "paused"
	actor := access.Principal{ManageAll: true}
	created, err := s.Create(t.Context(), actor, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, oldRevision, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"status":"paused"}`), testEpoch, oldRevision, uuid.New()); err != nil {
		t.Fatal(err)
	}
	card, newRevision, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil || card.Status != "paused" || oldRevision == newRevision {
		t.Fatalf("pause did not fence the old revision: status=%q err=%v", card.Status, err)
	}
	_, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"status":"active"}`), testEpoch, oldRevision, uuid.New())
	requireStatus(t, err, 412)
	card, err = s.Get(t.Context(), created.ID)
	if err != nil || card.Status != "paused" {
		t.Fatalf("stale activation changed the paused schedule: status=%q err=%v", card.Status, err)
	}
}

// If activation wins first, a pause based on the old revision must not be
// reported successful. A fresh authorized read is required before trying again.
func TestActivationBeforePauseRequiresFreshRevision(t *testing.T) {
	s, input := fixture(t)
	input.Status = "paused"
	actor := access.Principal{ManageAll: true}
	created, err := s.Create(t.Context(), actor, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, original, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"status":"active"}`), testEpoch, original, uuid.New()); err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"status":"paused"}`), testEpoch, original, uuid.New())
	requireStatus(t, err, 412)
	card, current, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil || card.Status != "active" {
		t.Fatalf("expected active after winning activation: status=%q err=%v", card.Status, err)
	}
	if _, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"status":"paused"}`), testEpoch, current, uuid.New()); err != nil {
		t.Fatal(err)
	}
	card, err = s.Get(t.Context(), created.ID)
	if err != nil || card.Status != "paused" {
		t.Fatalf("fresh pause did not succeed: status=%q err=%v", card.Status, err)
	}
}

// This is an actual PostgreSQL CAS race, not a worker/delivery cancellation
// guarantee. If activation wins, a newly authorized pause must read again.
func TestConcurrentPauseAndActivationUseOneRevision(t *testing.T) {
	s, input := fixture(t)
	input.Status = "paused"
	actor := access.Principal{ManageAll: true}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for range 8 {
		created, err := s.Create(ctx, actor, input, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, revision, err := s.GetRevision(ctx, created.ID, testEpoch)
		if err != nil {
			t.Fatal(err)
		}
		type outcome struct {
			patch string
			err   error
		}
		results := make(chan outcome, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, patch := range []string{`{"status":"paused"}`, `{"status":"active"}`} {
			wg.Go(func() {
				<-start
				_, err := s.UpdateRevision(ctx, actor, created.ID, []byte(patch), testEpoch, revision, uuid.New())
				results <- outcome{patch: patch, err: err}
			})
		}
		close(start)
		wg.Wait()
		close(results)
		var success, conflict int
		var winner string
		for result := range results {
			if result.err == nil {
				winner = result.patch
				success++
				continue
			}
			var problem *schedule.Error
			if errors.As(result.err, &problem) && problem.Status == 412 {
				conflict++
				continue
			}
			t.Fatalf("patch %s: %v", result.patch, result.err)
		}
		if success != 1 || conflict != 1 {
			t.Fatalf("success=%d conflict=%d", success, conflict)
		}
		card, latest, err := s.GetRevision(ctx, created.ID, testEpoch)
		if err != nil {
			t.Fatal(err)
		}
		if (winner == `{"status":"active"}` && card.Status != "active") || (winner == `{"status":"paused"}` && card.Status != "paused") {
			t.Fatalf("winner %s did not determine status %q", winner, card.Status)
		}
		if card.Status == "active" {
			if _, err = s.UpdateRevision(ctx, actor, created.ID, []byte(`{"status":"paused"}`), testEpoch, latest, uuid.New()); err != nil {
				t.Fatal(err)
			}
		}
		card, err = s.Get(ctx, created.ID)
		if err != nil || card.Status != "paused" {
			t.Fatalf("fresh pause did not leave the schedule paused: status=%q err=%v", card.Status, err)
		}
	}
}
