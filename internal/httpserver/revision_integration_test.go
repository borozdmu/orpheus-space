//go:build integration

package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/config"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
)

func TestRevisionHTTP(t *testing.T) {
	cfg := config.Config{Auth: config.BrowserAuth{Mode: "api_only"}, PublicAPIKeys: []string{"test-key"}, MaxRequestBytes: 4096, RevisionEpoch: "2d012e19-8f78-4ad0-8271-935b383a80de"}
	storage := &store.Store{DefaultProfile: "default", DefaultTemplate: "sandbox", Catalog: testutil.Catalog{}, Pool: testutil.Database(t)}
	h, err := Handler(&Server{Core: testutil.Catalog{}, Store: storage, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Authorization": "Bearer test-key"}
	created := request(t, h, "POST", "/api/v1/schedules", createBody, headers, 201)
	var task schedule.Schedule
	if err := json.Unmarshal(created.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	v1 := "/api/v1/schedules/" + task.ID.String()
	v2 := "/api/v2/schedules/" + task.ID.String()
	first := request(t, h, "GET", v2, "", headers, 200)
	revision := first.Header().Get("Schedule-Revision")
	if revision == "" {
		t.Fatal("missing revision")
	}
	request(t, h, "PATCH", v2, `{"name":"Missing"}`, headers, 422)
	request(t, h, "PATCH", v2, `{"name":"Missing key"}`, map[string]string{"Authorization": "Bearer test-key", "If-Schedule-Revision": revision}, 422)
	request(t, h, "PATCH", v2, `{"name":"Bad key"}`, map[string]string{"Authorization": "Bearer test-key", "If-Schedule-Revision": revision, "Idempotency-Key": "bad"}, 422)
	request(t, h, "PATCH", v2, `{"name":"Nil key"}`, map[string]string{"Authorization": "Bearer test-key", "If-Schedule-Revision": revision, "Idempotency-Key": uuid.Nil.String()}, 422)
	withRevision := map[string]string{"Authorization": "Bearer test-key", "If-Schedule-Revision": revision, "Idempotency-Key": uuid.NewString()}
	originalKey := withRevision["Idempotency-Key"]
	original := request(t, h, "PATCH", v2, `{"name":"Current"}`, withRevision, 200)
	replay := request(t, h, "PATCH", v2, `{ "name" : "Current" }`, withRevision, 200)
	if original.Body.String() != replay.Body.String() {
		t.Fatal("replay changed response")
	}
	request(t, h, "PATCH", v2, `{"name":"Stale"}`, withRevision, 409)
	withRevision["Idempotency-Key"] = uuid.NewString()
	request(t, h, "PATCH", v2, `{"name":"Stale"}`, withRevision, 412)
	got := request(t, h, "GET", v1, "", headers, 200)
	if err := json.Unmarshal(got.Body.Bytes(), &task); err != nil || task.Name != "Current" {
		t.Fatal(task, err)
	}
	current := request(t, h, "GET", v2, "", headers, 200).Header().Get("Schedule-Revision")
	if current == revision || current == "" {
		t.Fatal(current)
	}
	request(t, h, "PATCH", v1, `{"name":"Old client"}`, headers, 200)
	request(t, h, "PATCH", v2, `{"name":"Stale"}`, map[string]string{"Authorization": "Bearer test-key", "If-Schedule-Revision": current, "Idempotency-Key": uuid.NewString()}, 412)
	withRevision["Idempotency-Key"] = originalKey
	applied := request(t, h, "PATCH", v2, `{"name":"Current"}`, withRevision, 409)
	if !strings.Contains(applied.Body.String(), `"already_applied_current_changed"`) {
		t.Fatal(applied.Body.String())
	}

	r := httptest.NewRequest(http.MethodPatch, v2, strings.NewReader(`{"name":"Duplicate"}`))
	r.Header.Set("Authorization", "Bearer test-key")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Add("If-Schedule-Revision", current)
	r.Header.Add("If-Schedule-Revision", current)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 422 {
		t.Fatalf("duplicate header accepted: %d %s", w.Code, w.Body.String())
	}
}

// A post-commit summary failure is recoverable with the same receipt key.
func TestRevisionSummaryFailureIsRecoverable(t *testing.T) {
	cfg := config.Config{Auth: config.BrowserAuth{Mode: "api_only"}, PublicAPIKeys: []string{"test-key"}, MaxRequestBytes: 4096, RevisionEpoch: "2d012e19-8f78-4ad0-8271-935b383a80de"}
	storage := &store.Store{DefaultProfile: "default", DefaultTemplate: "sandbox", Catalog: testutil.Catalog{}, Pool: testutil.Database(t)}
	h, err := Handler(&Server{Core: testutil.Catalog{}, Store: storage, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Authorization": "Bearer test-key"}
	created := request(t, h, "POST", "/api/v1/schedules", createBody, headers, 201)
	var task schedule.Schedule
	if err = json.Unmarshal(created.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	path := "/api/v2/schedules/" + task.ID.String()
	revision := request(t, h, "GET", path, "", headers, 200).Header().Get("Schedule-Revision")
	// Rename the history table to force the post-commit summary query to fail.
	if _, err = storage.Pool.Exec(t.Context(), `ALTER TABLE schedule_occurrences RENAME TO schedule_occurrences_unavailable`); err != nil {
		t.Fatal(err)
	}
	withRevision := map[string]string{"Authorization": "Bearer test-key", "If-Schedule-Revision": revision, "Idempotency-Key": uuid.NewString()}
	request(t, h, "PATCH", path, `{"name":"Committed"}`, withRevision, 503)
	var name string
	if err = storage.Pool.QueryRow(t.Context(), `SELECT name FROM schedules WHERE id=$1`, task.ID).Scan(&name); err != nil || name != "Committed" {
		t.Fatalf("expected committed edit, name=%q err=%v", name, err)
	}
	if _, err = storage.Pool.Exec(t.Context(), `ALTER TABLE schedule_occurrences_unavailable RENAME TO schedule_occurrences`); err != nil {
		t.Fatal(err)
	}
	request(t, h, "PATCH", path, `{"name":"Committed"}`, withRevision, 200)
}

func TestRevisionDisabled(t *testing.T) {
	h := fixture(t, "api_only")
	request(t, h, "GET", "/api/v2/schedules/38e4ada8-4a80-42eb-9fc9-d97d668337ca", "", map[string]string{"Authorization": "Bearer test-key"}, 503)
}
