//go:build integration && legacycompat

package worker

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/occurrenceauth"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
	coreapi "github.com/orpheus-agents/orpheus/client"
)

func TestPinnedOldWorkerCannotDispatchPrivatePreparedOccurrence(t *testing.T) {
	binary := os.Getenv("SPACE_PINNED_OLD_WORKER")
	if !filepath.IsAbs(binary) {
		t.Fatal("SPACE_PINNED_OLD_WORKER must name the exact d11187f binary")
	}
	w, corePeer, _, _, now, task := managedWorker(t)
	var ids []uuid.UUID
	for range 2 {
		ordinary := task.Input
		ordinary.Name = "existing ordinary schedule"
		legacy, err := w.Store.Create(t.Context(), access.Principal{ManageAll: true}, ordinary, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, legacy.ID)
	}
	// One protected row already reached pending because the inventory was down;
	// another is due but must be planned by the old binary itself.
	protected := func(name string) (schedule.Schedule, *admissionPeer, *occurrenceauth.Registry) {
		t.Helper()
		input := task.Input
		input.Name = name
		obj, err := w.Store.Create(t.Context(), access.Principal{ManageAll: true}, input, nil)
		if err != nil {
			t.Fatal(err)
		}
		peer, spec := addAdmissionPeer(t, corePeer, obj, name, len(name))
		registry := w.Admission
		ownedRegistry := fixtureRegistry(t, spec)
		w.Admission = ownedRegistry
		enroll(t, w, obj)
		w.Admission = registry
		return obj, peer, ownedRegistry
	}
	outage, _, _ := protected("outage")
	plannedByOld, _, _ := protected("old-planner")
	acceptedTask, acceptedPeer, acceptedRegistry := protected("accepted")

	*now = time.Now().UTC().Truncate(time.Microsecond)
	prepared := prepareManaged(t, w, task, *now)
	outageTime := now.Add(-30 * time.Second)
	if err := w.Store.Plan(t.Context(), outage.ID, outageTime); err != nil {
		t.Fatal(err)
	}
	outageID := history(t, w, outage.ID)[0].ID
	if _, err := w.Store.Prepare(t.Context(), outage.ID, outageID, outageTime, w.Build); err != nil {
		t.Fatal(err)
	}
	outageDB, err := db.New(w.Store.Pool).GetOccurrence(t.Context(), db.GetOccurrenceParams{ScheduleID: outage.ID, ID: outageID})
	if err != nil || outageDB.State != "private_pending" || outageDB.ErrorCode == nil || *outageDB.ErrorCode != "occurrence_admission_unavailable" || outageDB.PrivateRetryAt == nil || outageDB.PrivateRetryAt.After(*now) {
		t.Fatal("expected an overdue private pending retry")
	}

	if prepared.State != "private_dispatching" || prepared.RequestPath != nil || prepared.RequestBody != nil || prepared.PrivateDispatchAttempted {
		t.Fatal("private request is visible to an old worker")
	}
	if _, err := w.Store.Pool.Exec(t.Context(), `UPDATE schedule_occurrences SET attempts=attempts+1 WHERE id=$1`, prepared.ID); err == nil {
		t.Fatal("unguarded private claim changed legacy attempts")
	}
	// This is the exact old MarkAttempt predicate, which must never return the row.
	upd, err := w.Store.Pool.Exec(t.Context(), `UPDATE schedule_occurrences SET attempts=attempts+1,uncertain=true,updated_at=$2 WHERE id=$1 AND state='dispatching'`, prepared.ID, *now)
	if err != nil || upd.RowsAffected() != 0 {
		t.Fatal("legacy MarkAttempt found private work")
	}
	// A new worker has already durably accepted this run before rollback. The
	// old binary must neither re-dispatch it nor poll its protected pair publicly.
	w.Admission = acceptedRegistry
	w.BuildProtected = AuthenticatedBuilder(fixtureExecution(), acceptedRegistry)
	accepted := prepareManaged(t, w, acceptedTask, *now)
	acceptErr := func() error {
		corePeer.mu.Unlock()
		defer corePeer.mu.Lock()
		return w.reconcile(t.Context(), accepted)
	}()
	if acceptErr != nil {
		t.Fatal(acceptErr)
	}
	q := db.New(w.Store.Pool)
	proof, err := q.ReadDispatchReceipt(t.Context(), accepted.ID)
	if err != nil || proof.RunID == nil || proof.SessionID == nil || len(acceptedPeer.calls) != 1 {
		t.Fatal("protected acceptance was not committed before rollback")
	}
	if _, err = w.Store.Update(t.Context(), access.Principal{ManageAll: true}, acceptedTask.ID, []byte(`{"status":"paused"}`)); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	seen := map[uuid.UUID]int{}
	protectedReads := 0
	public := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			if strings.Contains(r.URL.Path, proof.SessionID.String()) || strings.Contains(r.URL.Path, proof.RunID.String()) {
				mu.Lock()
				protectedReads++
				mu.Unlock()
			}
			rw.WriteHeader(503)
			return
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		var req coreapi.CreateSession
		var sid uuid.UUID
		if json.Unmarshal(raw, &req) == nil && req.ExternalKey != nil {
			sid, _ = uuid.Parse(*req.ExternalKey)
		}
		mu.Lock()
		seen[sid]++
		mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(202)
		_ = json.NewEncoder(rw).Encode(coreapi.Accepted{SessionID: uuid.New(), RunID: uuid.New(), MessageID: uuid.New()})
	}))
	defer public.Close()
	loc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := loc.Addr().(*net.TCPAddr).Port
	_ = loc.Close()
	u, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	query.Set("search_path", w.Store.Pool.Config().ConnConfig.RuntimeParams["search_path"])
	u.RawQuery = query.Encode()
	migrations, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "orpheus-space.toml")
	fixtureWriteFile(t, cfg, []byte("[execution.agent]\nprofile=\"default\"\n[execution.sandbox]\ntemplate=\"sandbox\"\n"))
	old := exec.CommandContext(t.Context(), binary, "worker")
	old.Env = []string{"DATABASE_URL=" + u.String(), "ORPHEUS_BASE_URL=" + public.URL, "ORPHEUS_API_KEY=fixture-key", "ORPHEUS_CONFIG_FILE=" + cfg, "ORPHEUS_MIGRATIONS_DIR=" + migrations, "ORPHEUS_SYSTEM_HOST=127.0.0.1", "ORPHEUS_SYSTEM_PORT=" + strconv.Itoa(port), "WORKER_POLL_SECONDS=0.025"}
	old.Stdout, old.Stderr = os.Stderr, os.Stderr
	old.Cancel = func() error { return old.Process.Signal(os.Interrupt) }
	old.WaitDelay = 3 * time.Second
	if err = old.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- old.Wait() }()
	stopOnce := new(sync.Once)
	stopOld := func() {
		stopOnce.Do(func() {
			_ = old.Process.Signal(os.Interrupt)
			select {
			case e := <-done:
				if e != nil {
					t.Errorf("pinned worker did not exit cleanly: %v", e)
				}
			case <-time.After(4 * time.Second):
				_ = old.Process.Kill()
				t.Error("pinned worker did not exit")
			}
		})
	}
	t.Cleanup(stopOld)

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		legacyCalls := seen[ids[0]] == 1 && seen[ids[1]] == 1
		mu.Unlock()
		oldPlanned, planErr := db.New(w.Store.Pool).ActiveOccurrence(t.Context(), plannedByOld.ID)
		if legacyCalls && planErr == nil && oldPlanned.State == "private_pending" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(seen) != 2 || seen[ids[0]] != 1 || seen[ids[1]] != 1 {
		t.Errorf("pinned worker legacy and private requests: %v", seen)
	}
	mu.Unlock()
	pulse := http.Client{Timeout: time.Second}
	response, err := pulse.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/ready")
	if err != nil {
		t.Fatalf("pinned worker is no longer serving: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal("pinned worker lost leadership or readiness")
	}
	for _, protected := range []uuid.UUID{outage.ID, plannedByOld.ID} {
		row, e := db.New(w.Store.Pool).ActiveOccurrence(t.Context(), protected)
		if e != nil || row.State != "private_pending" || row.RequestPath != nil || row.RequestBody != nil || row.Attempts != 0 || row.PrivateDispatchAttempted {
			t.Fatal("pinned worker did not park or ignored protected pending fence")
		}
	}
	row, err := db.New(w.Store.Pool).GetOccurrence(t.Context(), db.GetOccurrenceParams{ScheduleID: task.ID, ID: prepared.ID})
	if err != nil || row.State != "private_dispatching" || row.PrivateDispatchAttempted || row.Attempts != 0 {
		t.Fatal("pinned worker touched private occurrence")
	}
	during, err := q.GetOccurrence(t.Context(), db.GetOccurrenceParams{ScheduleID: acceptedTask.ID, ID: accepted.ID})
	if err != nil || during.State != "private_accepted" || during.RunStatus == nil || *during.RunStatus != "accepted" || during.FinishedAt != nil || len(acceptedPeer.calls) != 1 {
		t.Fatal("old worker touched an accepted protected run")
	}
	stopOld()
	mu.Lock()
	if protectedReads != 0 || len(seen) != 2 {
		t.Errorf("old worker accessed protected Core state: %d protected reads", protectedReads)
	}
	mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	lease, err := Acquire(ctx, w.Store.Pool.Config().ConnConfig)
	if err != nil {
		t.Fatalf("new worker could not take over: %v", err)
	}
	defer lease.Close()
	w.Check = lease.Check
	coreRun := corePeer.runs[*proof.RunID]
	coreRun.Status = coreapi.RunStatusCompleted
	coreRun.FinishedAt = new(now.Add(time.Second))
	corePeer.runs[*proof.RunID] = coreRun
	*now = now.Add(5 * time.Second)
	tick(t, w, corePeer)
	after, err := q.GetOccurrence(t.Context(), db.GetOccurrenceParams{ScheduleID: acceptedTask.ID, ID: accepted.ID})
	afterProof, proofErr := q.ReadDispatchReceipt(t.Context(), accepted.ID)
	if err != nil || proofErr != nil || after.State != "private_accepted" || after.RunStatus == nil || *after.RunStatus != "completed" || after.FinishedAt == nil || afterProof.RunID == nil || *afterProof.RunID != *proof.RunID || len(acceptedPeer.calls) != 2 || acceptedPeer.calls[1] != "/internal/v1/schedule-occurrences/status" || len(history(t, w, acceptedTask.ID)) != 1 {
		t.Fatal("new worker did not recover the same accepted occurrence and pair through status only")
	}

}
