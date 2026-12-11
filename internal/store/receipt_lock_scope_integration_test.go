//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
)

func TestForeignReceiptLookupDoesNotWaitOnLockedSchedule(t *testing.T) {
	s, in := fixture(t)
	alice, bob := "alice@example.com", "bob@example.com"
	in.OwnerEmail = &alice
	admin, owner, foreign := access.Principal{ManageAll: true}, access.Principal{Email: &alice}, access.Principal{Email: &bob}
	task, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, before, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	if _, err = s.UpdateRevision(t.Context(), owner, task.ID, []byte(`{"name":"Updated"}`), testEpoch, before, key); err != nil {
		t.Fatal(err)
	}
	// The held row lock must affect authorized managers, but not someone who
	// cannot manage this schedule. UUID guesses must not create foreign row locks.
	tx, err := s.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err = tx.Exec(t.Context(), `SELECT id FROM schedules WHERE id=$1 FOR UPDATE`, task.ID); err != nil {
		t.Fatal(err)
	}
	foreignCtx, cancelForeign := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelForeign()
	got, err := s.LookupEditReceipt(foreignCtx, foreign, task.ID, key, testEpoch)
	if err != nil || got != nil {
		t.Fatalf("foreign lookup must return unknown without waiting: %v, %v", got, err)
	}
	for _, actor := range []access.Principal{owner, admin} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		got, err = s.LookupEditReceipt(ctx, actor, task.ID, key, testEpoch)
		cancel()
		if got != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("authorized lookup must wait for the owner lock: %v, %v", got, err)
		}
	}
	if err = tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []access.Principal{owner, admin} {
		got, err = s.LookupEditReceipt(t.Context(), actor, task.ID, key, testEpoch)
		if err != nil || got == nil {
			t.Fatalf("authorized lookup after lock release: %v, %v", got, err)
		}
	}
}
