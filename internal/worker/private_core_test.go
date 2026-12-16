package worker

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/core"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
	coreapi "github.com/orpheus-agents/orpheus/client"
)

type observedRequest struct {
	method, path, authorization, idempotencyKey string
	body                                        []byte
}

type observedEndpoint struct {
	mu       sync.Mutex
	requests []observedRequest
}

func (e *observedEndpoint) add(r *http.Request, body []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.requests = append(e.requests, observedRequest{
		method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization"),
		idempotencyKey: r.Header.Get("Idempotency-Key"), body: body,
	})
}

func (e *observedEndpoint) snapshot() []observedRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]observedRequest(nil), e.requests...)
}

func fakeCoreEndpoint(t *testing.T, bearer string, log *observedEndpoint, sid, rid uuid.UUID, status int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		log.add(r, raw)
		if r.Header.Get("Authorization") != "Bearer "+bearer {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": sid, "run_id": rid})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sessions/"+sid.String():
			_ = json.NewEncoder(w).Encode(coreapi.Session{ID: sid, ActiveRunID: &rid})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sessions/"+sid.String()+"/runs/"+rid.String():
			finished := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
			_ = json.NewEncoder(w).Encode(coreapi.Run{ID: rid, SessionID: sid, Status: coreapi.RunStatusCompleted, FinishedAt: &finished})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestWorkerPrivateRoutesUsePrivateCoreEndpoint(t *testing.T) {
	psid, prid := uuid.New(), uuid.New()
	lsid, lrid := uuid.New(), uuid.New()
	privateLog, legacyLog := new(observedEndpoint), new(observedEndpoint)
	privateServer := fakeCoreEndpoint(t, "private-secret", privateLog, psid, prid, 0)
	legacyServer := fakeCoreEndpoint(t, "core-secret", legacyLog, lsid, lrid, 0)
	privateClient, err := core.New(privateServer.URL, "private-secret")
	if err != nil {
		t.Fatal(err)
	}
	legacyClient, err := core.New(legacyServer.URL, "core-secret")
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{Core: legacyClient, PrivateCore: privateClient}
	revision := "epoch:schedule:1"
	path, key := "/api/v1/sessions", uuid.New()
	body := []byte(`{"namespace":"schedule","external_key":"private","messages":[]}`)
	occ := db.ScheduleOccurrence{PrivateRevision: &revision, RequestPath: &path, RequestBody: body, RequestKey: key, SessionID: &psid, RunID: &prid}
	accepted, err := w.dispatchOccurrence(t.Context(), occ)
	if err != nil || accepted.SessionID != psid || accepted.RunID != prid {
		t.Fatal(accepted, err)
	}
	requests := privateLog.snapshot()
	if len(requests) != 1 || len(legacyLog.snapshot()) != 0 {
		t.Fatal("private dispatch reached wrong endpoint", requests, legacyLog.snapshot())
	}
	req := requests[0]
	if req.method != http.MethodPost || req.path != path || req.authorization != "Bearer private-secret" ||
		req.idempotencyKey != key.String() || string(req.body) != string(body) {
		t.Fatalf("private dispatch wire mismatch: %#v", req)
	}
	run, err := w.runStatus(t.Context(), occ, psid, prid)
	if err != nil || run.ID != prid || run.SessionID != psid || run.Status != coreapi.RunStatusCompleted {
		t.Fatal(run, err)
	}
	active, err := w.activeRun(t.Context(), occ, psid)
	if err != nil || active == nil || *active != prid {
		t.Fatal(active, err)
	}
	requests = privateLog.snapshot()
	if len(requests) != 3 || len(legacyLog.snapshot()) != 0 {
		t.Fatal("private status requests reached wrong endpoint", requests, legacyLog.snapshot())
	}
	if requests[1].method != http.MethodGet || requests[1].path != "/api/v1/sessions/"+psid.String()+"/runs/"+prid.String() ||
		requests[1].authorization != "Bearer private-secret" || requests[2].path != "/api/v1/sessions/"+psid.String() {
		t.Fatal(requests)
	}

	legacyPath, legacyKey := "/api/v1/sessions", uuid.New()
	legacyBody := []byte(`{"namespace":"schedule","external_key":"legacy"}`)
	legacyOcc := db.ScheduleOccurrence{RequestPath: &legacyPath, RequestBody: legacyBody, RequestKey: legacyKey, SessionID: &lsid, RunID: &lrid}
	accepted, err = w.dispatchOccurrence(t.Context(), legacyOcc)
	if err != nil || accepted.SessionID != lsid || accepted.RunID != lrid {
		t.Fatal(accepted, err)
	}
	run, err = w.runStatus(t.Context(), legacyOcc, lsid, lrid)
	if err != nil || run.ID != lrid {
		t.Fatal(run, err)
	}
	requests = legacyLog.snapshot()
	if len(requests) != 2 || requests[0].authorization != "Bearer core-secret" ||
		requests[0].idempotencyKey != legacyKey.String() || string(requests[0].body) != string(legacyBody) ||
		requests[1].path != "/api/v1/sessions/"+lsid.String()+"/runs/"+lrid.String() {
		t.Fatal(requests)
	}
	if len(privateLog.snapshot()) != 3 {
		t.Fatal("legacy occurrence reached private endpoint")
	}
}

func TestWorkerPrivateFailureDoesNotFallback(t *testing.T) {
	sid, rid := uuid.New(), uuid.New()
	privateLog, legacyLog := new(observedEndpoint), new(observedEndpoint)
	privateServer := fakeCoreEndpoint(t, "private-secret", privateLog, sid, rid, http.StatusServiceUnavailable)
	legacyServer := fakeCoreEndpoint(t, "core-secret", legacyLog, sid, rid, 0)
	privateClient, err := core.New(privateServer.URL, "private-secret")
	if err != nil {
		t.Fatal(err)
	}
	legacyClient, err := core.New(legacyServer.URL, "core-secret")
	if err != nil {
		t.Fatal(err)
	}
	revision := "epoch:schedule:1"
	path, key := "/api/v1/sessions", uuid.New()
	occ := db.ScheduleOccurrence{PrivateRevision: &revision, RequestPath: &path, RequestBody: []byte(`{}`), RequestKey: key, SessionID: &sid, RunID: &rid}
	w := &Worker{Core: legacyClient, PrivateCore: privateClient}
	if _, err := w.dispatchOccurrence(t.Context(), occ); err == nil {
		t.Fatal("private dispatch error succeeded")
	}
	if _, err := w.runStatus(t.Context(), occ, sid, rid); err == nil {
		t.Fatal("private status error succeeded")
	}
	if len(legacyLog.snapshot()) != 0 || len(privateLog.snapshot()) != 2 {
		t.Fatal("private failure used wrong endpoint", legacyLog.snapshot(), privateLog.snapshot())
	}
	withoutPrivate := &Worker{Core: legacyClient}
	if _, err := withoutPrivate.dispatchOccurrence(t.Context(), occ); err == nil {
		t.Fatal("missing private client dispatched")
	}
	if _, err := withoutPrivate.activeRun(t.Context(), occ, sid); err == nil {
		t.Fatal("missing private client read active run")
	}
	if _, err := withoutPrivate.runStatus(t.Context(), occ, sid, rid); err == nil {
		t.Fatal("missing private client read run")
	}
	if len(legacyLog.snapshot()) != 0 {
		t.Fatal("missing private client fell back to ordinary Core")
	}
	legacyBody := []byte(`{"namespace":"schedule","external_key":"legacy"}`)
	legacyOcc := db.ScheduleOccurrence{RequestPath: &path, RequestBody: legacyBody, RequestKey: uuid.New(), SessionID: &sid, RunID: &rid}
	if _, err := w.dispatchOccurrence(t.Context(), legacyOcc); err != nil {
		t.Fatal(err)
	}
	requests := legacyLog.snapshot()
	if len(requests) != 1 || requests[0].authorization != "Bearer core-secret" || string(requests[0].body) != string(legacyBody) {
		t.Fatal(requests)
	}
}
