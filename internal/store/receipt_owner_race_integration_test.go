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

func TestLookupEditReceiptWaitsForConcurrentOwnerChange(t *testing.T) {
	s, in := fixture(t)
	alice, bob := "alice@example.com", "bob@example.com"
	in.OwnerEmail = &alice
	admin, owner := access.Principal{ManageAll: true}, access.Principal{Email: &alice}
	task, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, revision, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	if _, err = s.UpdateRevision(t.Context(), owner, task.ID, []byte(`{"name":"Changed"}`), testEpoch, revision, key); err != nil {
		t.Fatal(err)
	}
	// Hold the owner change open; a lookup must not emit the old owner's receipt
	// from an earlier snapshot before the writer commits or rolls back.
	tx, err := s.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err = tx.Exec(t.Context(), `UPDATE schedules SET owner_email=$2 WHERE id=$1`, task.ID, bob); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if got, err := s.LookupEditReceipt(short, owner, task.ID, key, testEpoch); got != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent owner change must not yield proof: %v, %v", got, err)
	}
	if err = tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []access.Principal{owner, {Email: &bob}, admin} {
		got, err := s.LookupEditReceipt(t.Context(), actor, task.ID, key, testEpoch)
		if err != nil || got != nil {
			t.Fatalf("changed owner generation must be unknown: %v, %v", got, err)
		}
	}
}
