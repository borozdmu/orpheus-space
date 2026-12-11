//go:build integration

package store

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
)

func TestUpdateReceiptConcurrentReplayAndConflict(t *testing.T) {
	s, in := fixture(t)
	admin := access.Principal{ManageAll: true}
	created, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, rev, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	var wg sync.WaitGroup
	results := make(chan []byte, 2)
	failures := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			out, err := s.UpdateRevision(t.Context(), admin, created.ID, []byte(`{"name":"Updated","prompt":"Spec"}`), testEpoch, rev, key)
			if err != nil {
				failures <- err
				return
			}
			b, err := json.Marshal(out)
			if err != nil {
				failures <- err
				return
			}
			results <- b
		})
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	var first string
	n := 0
	for b := range results {
		if n > 0 && first != string(b) {
			t.Fatal("replay did not preserve snapshot")
		}
		first = string(b)
		n++
	}
	if n != 2 {
		t.Fatalf("got %d results", n)
	}
	out, err := s.UpdateRevision(t.Context(), admin, created.ID, []byte(`{ "prompt" : "Spec", "name":"Updated" }`), testEpoch, rev, key)
	if err != nil || out.Name != "Updated" {
		t.Fatal(out, err)
	}
	_, err = s.UpdateRevision(t.Context(), admin, created.ID, []byte(`{"name":"Different"}`), testEpoch, rev, key)
	requireStatus(t, err, 409)
	other, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, otherRev, err := s.GetRevision(t.Context(), other.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRevision(t.Context(), admin, other.ID, []byte(`{"name":"Updated","prompt":"Spec"}`), testEpoch, otherRev, key)
	requireStatus(t, err, 409)
	_, err = s.UpdateRevision(t.Context(), admin, created.ID, []byte(`{"name":"Updated","prompt":"Spec"}`), "1d012e19-8f78-4ad0-8271-935b383a80de", rev, key)
	requireStatus(t, err, 409)
	if _, err := s.Update(t.Context(), admin, created.ID, []byte(`{"name":"Later"}`)); err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRevision(t.Context(), admin, created.ID, []byte(`{"name":"Updated","prompt":"Spec"}`), testEpoch, rev, key)
	var problem *schedule.Error
	if !errors.As(err, &problem) || problem.Status != 409 || problem.Problem.Code != "already_applied_current_changed" {
		t.Fatalf("unexpected replay: %v", err)
	}
	var containsPrompt bool
	if err := s.Pool.QueryRow(t.Context(), `SELECT row_to_json(r)::text LIKE '%Spec%' FROM schedule_update_receipts r WHERE key=$1`, key).Scan(&containsPrompt); err != nil || containsPrompt {
		t.Fatal("receipt retained prompt", err)
	}
}

func TestUpdateReceiptConcurrentConflictingPayload(t *testing.T) {
	s, in := fixture(t)
	admin := access.Principal{ManageAll: true}
	task, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, rev, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	var wg sync.WaitGroup
	failures := make(chan error, 2)
	for _, name := range []string{"First", "Second"} {
		wg.Go(func() {
			raw, _ := json.Marshal(map[string]string{"name": name})
			_, err := s.UpdateRevision(t.Context(), admin, task.ID, raw, testEpoch, rev, key)
			failures <- err
		})
	}
	wg.Wait()
	close(failures)
	success, conflict := 0, 0
	for err := range failures {
		if err == nil {
			success++
		} else {
			requireStatus(t, err, 409)
			conflict++
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("success=%d conflict=%d", success, conflict)
	}
}

func TestUpdateReceiptConcurrentDifferentSchedules(t *testing.T) {
	s, in := fixture(t)
	admin := access.Principal{ManageAll: true}
	first, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	var wg sync.WaitGroup
	failures := make(chan error, 2)
	for _, task := range []schedule.Schedule{first, second} {
		_, rev, err := s.GetRevision(t.Context(), task.ID, testEpoch)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			_, err := s.UpdateRevision(t.Context(), admin, task.ID, []byte(`{"name":"One key"}`), testEpoch, rev, key)
			failures <- err
		})
	}
	wg.Wait()
	close(failures)
	success, conflict := 0, 0
	for err := range failures {
		if err == nil {
			success++
		} else {
			requireStatus(t, err, 409)
			conflict++
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("success=%d conflict=%d", success, conflict)
	}
	var changed int
	if err := s.Pool.QueryRow(t.Context(), `SELECT count(*) FROM schedules WHERE id=ANY($1::uuid[]) AND name='One key'`, []uuid.UUID{first.ID, second.ID}).Scan(&changed); err != nil || changed != 1 {
		t.Fatal(changed, err)
	}
}

func TestUpdateReceiptRequiresCurrentAuthorizationAndOwner(t *testing.T) {
	s, in := fixture(t)
	alice, bob := "alice@example.com", "bob@example.com"
	in.OwnerEmail = &alice
	admin := access.Principal{ManageAll: true}
	task, err := s.Create(t.Context(), admin, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, rev, err := s.GetRevision(t.Context(), task.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.New()
	patch := []byte(`{"prompt":"Secret specification"}`)
	_, err = s.UpdateRevision(t.Context(), access.Principal{Email: &alice}, task.ID, patch, testEpoch, rev, key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Update(t.Context(), admin, task.ID, []byte(`{"owner_email":"bob@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRevision(t.Context(), access.Principal{Email: &alice}, task.ID, patch, testEpoch, rev, key)
	requireStatus(t, err, 403)
	_, err = s.UpdateRevision(t.Context(), access.Principal{Email: &bob}, task.ID, patch, testEpoch, rev, key)
	requireStatus(t, err, 409)
	_, err = s.UpdateRevision(t.Context(), admin, task.ID, patch, testEpoch, rev, key)
	requireStatus(t, err, 409)
	_, err = s.Update(t.Context(), admin, task.ID, []byte(`{"owner_email":"alice@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRevision(t.Context(), access.Principal{Email: &alice}, task.ID, patch, testEpoch, rev, key)
	requireStatus(t, err, 409)
	if err := s.Delete(t.Context(), admin, task.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRevision(t.Context(), admin, task.ID, patch, testEpoch, rev, key)
	requireStatus(t, err, 409)
}
