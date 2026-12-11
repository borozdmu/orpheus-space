//go:build integration && legacycompat

package worker

import (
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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
	coreapi "github.com/orpheus-agents/orpheus/client"
)

func TestPinnedOldWorkerCannotDispatchPrivatePreparedOccurrence(t *testing.T) {
	binary := os.Getenv("SPACE_PINNED_OLD_WORKER")
	if !filepath.IsAbs(binary) {
		t.Fatal("SPACE_PINNED_OLD_WORKER must name the exact d11187f binary")
	}
	w, _, _, _, now, task := managedWorker(t)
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
	protected := func(name string) schedule.Schedule {
		t.Helper()
		input := task.Input
		input.Name = name
		obj, err := w.Store.Create(t.Context(), access.Principal{ManageAll: true}, input, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, spec := addAdmissionPeer(t, new(coreFixture), obj, name, len(name))
		registry := w.Admission
		w.Admission = fixtureRegistry(t, spec)
		enroll(t, w, obj)
		w.Admission = registry
		return obj
	}
	outage := protected("outage")
	plannedByOld := protected("old-planner")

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
	var mu sync.Mutex
	seen := map[uuid.UUID]int{}
	public := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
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
	t.Cleanup(func() {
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
}
