//go:build integration

package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
)

func TestLookupEditReceiptScopeEpochAndOwnerGeneration(t *testing.T) {
	s, in := fixture(t)
	alice, bob := "alice@example.com", "bob@example.com"
	in.OwnerEmail = &alice
	admin, owner := access.Principal{ManageAll: true}, access.Principal{Email: &alice}
	task, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, before, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	if _, err = s.UpdateRevision(t.Context(), owner, task.ID, []byte(`{"prompt":"Secret lookup test"}`), testEpoch, before, key); err != nil {
		t.Fatal(err)
	}
	_, applied, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	assertUnknown := func(actor access.Principal, id, key uuid.UUID, epoch string) {
		t.Helper()
		got, err := s.LookupEditReceipt(t.Context(), actor, id, key, epoch)
		if err != nil || got != nil {
			t.Fatalf("expected unknown, got %v, %v", got, err)
		}
	}
	got, err := s.LookupEditReceipt(t.Context(), owner, task.ID, key, testEpoch)
	if err != nil || got == nil || *got != applied {
		t.Fatalf("unexpected applied proof: %v, %v", got, err)
	}
	var receiptJSON string
	if err = s.Pool.QueryRow(t.Context(), `SELECT row_to_json(r)::text FROM schedule_update_receipts r WHERE key=$1`, key).Scan(&receiptJSON); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(receiptJSON, "Secret lookup test") || strings.Contains(receiptJSON, testEpoch) {
		t.Fatal("receipt retained prompt or raw epoch")
	}
	assertUnknown(access.Principal{Email: &bob}, task.ID, key, testEpoch)
	assertUnknown(admin, uuid.New(), key, testEpoch)
	assertUnknown(admin, other.ID, key, testEpoch)
	assertUnknown(admin, task.ID, uuid.New(), testEpoch)
	assertUnknown(admin, task.ID, key, "different-epoch")
	assertUnknown(admin, task.ID, key, "")
	// Later edits do not erase the positive proof; it identifies the applied revision,
	// not the current card or a safe revision for a new edit.
	if _, err = s.Update(t.Context(), admin, task.ID, []byte(`{"name":"Later"}`)); err != nil {
		t.Fatal(err)
	}
	got, err = s.LookupEditReceipt(t.Context(), owner, task.ID, key, testEpoch)
	if err != nil || got == nil || *got != applied {
		t.Fatalf("lost committed proof: %v, %v", got, err)
	}
	if _, err = s.Update(t.Context(), admin, task.ID, []byte(`{"owner_email":"bob@example.com"}`)); err != nil {
		t.Fatal(err)
	}
	assertUnknown(owner, task.ID, key, testEpoch)
	assertUnknown(access.Principal{Email: &bob}, task.ID, key, testEpoch)
	assertUnknown(admin, task.ID, key, testEpoch)
	if _, err = s.Update(t.Context(), admin, task.ID, []byte(`{"owner_email":"alice@example.com"}`)); err != nil {
		t.Fatal(err)
	}
	assertUnknown(owner, task.ID, key, testEpoch) // owner ABA is not the original generation
	if err = s.Delete(t.Context(), admin, task.ID); err != nil {
		t.Fatal(err)
	}
	assertUnknown(admin, task.ID, key, testEpoch)
}

// Generic Space administrators may transfer an owner in the conditional PATCH
// itself. The receipt belongs to the resulting owner generation, not to the
// actor who sent that PATCH. Gateway policy may prohibit such a transfer.
func TestLookupReceiptForConditionalOwnerTransfer(t *testing.T) {
	s, in := fixture(t)
	alice, bob := "alice@example.com", "bob@example.com"
	in.OwnerEmail = &alice
	admin := access.Principal{ManageAll: true}
	task, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, before, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	if _, err = s.UpdateRevision(t.Context(), admin, task.ID, []byte(`{"owner_email":"bob@example.com","prompt":"Private transferred task"}`), testEpoch, before, key); err != nil {
		t.Fatal(err)
	}
	_, applied, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.LookupEditReceipt(t.Context(), access.Principal{Email: &alice}, task.ID, key, testEpoch); err != nil || got != nil {
		t.Fatalf("old owner must get unknown: %v, %v", got, err)
	}
	for _, current := range []access.Principal{{Email: &bob}, admin} {
		got, err := s.LookupEditReceipt(t.Context(), current, task.ID, key, testEpoch)
		if err != nil || got == nil || *got != applied {
			t.Fatalf("current manager must get only the applied revision: %v, %v", got, err)
		}
	}
}

func TestLookupEditReceiptLegacyAndCreateNamespaceAreUnknown(t *testing.T) {
	s, in := fixture(t)
	admin := access.Principal{ManageAll: true}
	key := uuid.New()
	task, err := s.Create(t.Context(), admin, in, &key)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.LookupEditReceipt(t.Context(), admin, task.ID, key, testEpoch); err != nil || got != nil {
		t.Fatalf("create key must not prove an edit: %v, %v", got, err)
	}
	// Rows from old binaries have no epoch binding. They remain unknown even if
	// the UUID and owner match; never manufacture an epoch for historical data.
	if _, err = s.Pool.Exec(t.Context(), `INSERT INTO schedule_update_receipts(key,fingerprint,schedule_id,owner_revision,applied_revision) SELECT $1,$2,id,owner_revision,edit_revision FROM schedules WHERE id=$3`, key, strings.Repeat("0", 64), task.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LookupEditReceipt(t.Context(), admin, task.ID, key, testEpoch); err != nil || got != nil {
		t.Fatalf("legacy receipt must be unknown: %v, %v", got, err)
	}
}

func TestLookupEditReceiptWaitsForTransactionAndRollbackIsUnknown(t *testing.T) {
	s, in := fixture(t)
	admin := access.Principal{ManageAll: true}
	task, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, commit := range []bool{false, true} {
		t.Run(map[bool]string{false: "rollback", true: "commit"}[commit], func(t *testing.T) {
			tx, err := s.Pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			var ownerRev, editRev int64
			if err = tx.QueryRow(t.Context(), `UPDATE schedules SET prompt=$2 WHERE id=$1 RETURNING owner_revision,edit_revision`, task.ID, uuid.NewString()).Scan(&ownerRev, &editRev); err != nil {
				t.Fatal(err)
			}
			key := uuid.New()
			if _, err = tx.Exec(t.Context(), `INSERT INTO schedule_update_receipts(key,fingerprint,schedule_id,owner_revision,applied_revision,epoch_binding) VALUES($1,$2,$3,$4,$5,$6)`, key, strings.Repeat("0", 64), task.ID, ownerRev, editRev, receiptEpochBinding(testEpoch)); err != nil {
				t.Fatal(err)
			}
			short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if got, err := s.LookupEditReceipt(short, admin, task.ID, key, testEpoch); got != nil || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("in-flight outcome must not become proof: %v, %v", got, err)
			}
			if commit {
				err = tx.Commit(t.Context())
			} else {
				err = tx.Rollback(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.LookupEditReceipt(t.Context(), admin, task.ID, key, testEpoch)
			if err != nil {
				t.Fatal(err)
			}
			if commit {
				if got == nil || *got != Revision(testEpoch, task.ID, editRev) {
					t.Fatalf("expected committed proof, got %v", got)
				}
			} else if got != nil {
				t.Fatalf("rollback must remain unknown, got %v", *got)
			}
		})
	}
}
