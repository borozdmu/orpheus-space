//go:build integration

package store

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
)

const testEpoch = "2d012e19-8f78-4ad0-8271-935b383a80de"

func TestConditionalConcurrentUpdates(t *testing.T) {
	s, input := fixture(t)
	actor := access.Principal{ManageAll: true}
	created, err := s.Create(t.Context(), actor, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, revision, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, patch := range []string{`{"name":"First"}`, `{"name":"Second"}`} {
		wg.Go(func() {
			_, err := s.UpdateRevision(t.Context(), actor, created.ID, []byte(patch), testEpoch, revision, uuid.New())
			results <- err
		})
	}
	wg.Wait()
	close(results)
	var success, conflicts int
	for err := range results {
		if err == nil {
			success++
			continue
		}
		var problem *schedule.Error
		if errors.As(err, &problem) && problem.Status == 412 {
			conflicts++
			continue
		}
		t.Fatal(err)
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("success=%d conflicts=%d", success, conflicts)
	}
}

func TestRevisionTracksOldWritersAndNotWorkerState(t *testing.T) {
	s, input := fixture(t)
	actor := access.Principal{ManageAll: true}
	created, err := s.Create(t.Context(), actor, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, first, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate worker-only mutations; these are deliberately outside the edit token.
	if _, err = s.Pool.Exec(t.Context(), `UPDATE schedules SET reusable_session_id=$2 WHERE id=$1`, created.ID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	_, same, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil || same != first {
		t.Fatal(same, err)
	}
	// An old unconditional writer that writes identical values still invalidates tokens.
	if _, err = s.Update(t.Context(), actor, created.ID, []byte(`{"name":"Report"}`)); err != nil {
		t.Fatal(err)
	}
	_, changed, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil || changed == first {
		t.Fatal(changed, err)
	}
	_, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"name":"Stale"}`), testEpoch, first, uuid.New())
	requireStatus(t, err, 412)
	_, rotated, err := s.GetRevision(t.Context(), created.ID, "1d012e19-8f78-4ad0-8271-935b383a80de")
	if err != nil || rotated == changed {
		t.Fatal(rotated, err)
	}
	_, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"name":"Stale"}`), "1d012e19-8f78-4ad0-8271-935b383a80de", changed, uuid.New())
	requireStatus(t, err, 412)
	if _, err = s.UpdateRevision(t.Context(), actor, created.ID, []byte(`{"name":"Current"}`), testEpoch, changed, uuid.New()); err != nil {
		t.Fatal(err)
	}
}

func TestConditionalRechecksAuthorization(t *testing.T) {
	s, input := fixture(t)
	alice := "alice@example.com"
	bob := "bob@example.com"
	input.OwnerEmail = &alice
	admin := access.Principal{ManageAll: true}
	created, err := s.Create(t.Context(), admin, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, revision, err := s.GetRevision(t.Context(), created.ID, testEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(t.Context(), admin, created.ID, []byte(`{"owner_email":"bob@example.com"}`)); err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRevision(t.Context(), access.Principal{Email: &alice}, created.ID, []byte(`{"name":"Denied"}`), testEpoch, revision, uuid.New())
	requireStatus(t, err, 403)
	_, err = s.UpdateRevision(t.Context(), access.Principal{Email: &bob}, created.ID, []byte(`{"name":"Stale"}`), testEpoch, revision, uuid.New())
	requireStatus(t, err, 412)
	current, err := s.Get(t.Context(), created.ID)
	if err != nil || current.Name != input.Name {
		t.Fatal(current, err)
	}
}
