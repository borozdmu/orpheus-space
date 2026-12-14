//go:build integration

package worker

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/config"
	"github.com/orpheus-agents/orpheus-space/internal/occurrenceauth"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
	"github.com/orpheus-agents/orpheus-space/internal/testutil/occurrencetls"
	coreapi "github.com/orpheus-agents/orpheus/client"
)

const (
	iDomain = "orpheus.scheduled-occurrence.intent.v1\n"
	qDomain = "orpheus.scheduled-occurrence.request.v1\n"
	aDomain = "orpheus.scheduled-occurrence.response.v1\n"
	qHeader = "X-Orpheus-Scheduled-Occurrence-Request-MAC"
	aHeader = "X-Orpheus-Scheduled-Occurrence-Response-MAC"
)

func fixtureMAC(key, prefix string, raw []byte) string {
	k, _ := hex.DecodeString(key)
	mac := hmac.New(sha256.New, k)
	_, _ = io.WriteString(mac, prefix)
	_, _ = mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

type admissionPeer struct {
	fixture                         *coreFixture
	binding                         occurrenceauth.Binding
	tenant, keyID, iKey, qKey, aKey string
	epoch, space                    uuid.UUID
	records                         map[uuid.UUID]acceptRecord
	usedKeys                        map[uuid.UUID]uuid.UUID
	lastResponse                    []byte
	lastMAC                         string
	calls                           []string
	forge, replay, wrongPair        bool
	badStatus                       string
	block                           chan struct{}
}

type acceptRecord struct {
	digest    string
	pair      coreapi.Accepted
	timestamp string
}

func (p *admissionPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.block != nil {
		close(p.block)
		<-r.Context().Done()
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil || r.Method != "POST" || !hmac.Equal([]byte(r.Header.Get(qHeader)), []byte(fixtureMAC(p.qKey, qDomain+r.URL.Path+"\n", raw))) {
		w.WriteHeader(401)
		return
	}
	var out struct {
		Schema    string `json:"schema"`
		RequestID string `json:"request_id"`
		Challenge string `json:"challenge"`
		Intent    string `json:"intent"`
		Signature string `json:"intent_signature"`
		Body      string `json:"request_body"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Schema != "scheduled_occurrence_request.v1" || len(out.Challenge) != 64 || len(out.RequestID) != 36 {
		w.WriteHeader(400)
		return
	}
	inRaw, err := base64.RawURLEncoding.Strict().DecodeString(out.Intent)
	var in occurrenceauth.Intent
	if err != nil || json.Unmarshal(inRaw, &in) != nil || in.Schema != "scheduled_occurrence_intent.v1" || !hmac.Equal([]byte(out.Signature), []byte(fixtureMAC(p.iKey, iDomain, inRaw))) {
		w.WriteHeader(401)
		return
	}
	if in.Binding != p.binding || in.TenantID != p.tenant || in.KeyID != p.keyID || in.DispatchEpoch != p.epoch || in.SpaceDeploymentID != p.space {
		w.WriteHeader(403)
		return
	}
	p.fixture.mu.Lock()
	p.calls = append(p.calls, r.URL.Path)
	record, exists := p.records[in.OccurrenceID]
	priorResponse, priorMAC := p.lastResponse, p.lastMAC
	forge, replay, wrongPair := p.forge, p.replay, p.wrongPair
	p.fixture.mu.Unlock()
	hashed := fmt.Sprintf("%x", sha256.Sum256(inRaw))
	if exists && record.digest != hashed {
		w.WriteHeader(409)
		return
	}
	var lose bool
	switch r.URL.Path {
	case "/internal/v1/schedule-occurrences/reconcile":
		if out.Body != "" {
			w.WriteHeader(400)
			return
		}
		if !exists {
			w.WriteHeader(404)
			return
		}
	case "/internal/v1/schedule-occurrences/status":
		if out.Body != "" || !exists {
			w.WriteHeader(404)
			return
		}
		p.fixture.mu.Lock()
		run, ok := p.fixture.runs[record.pair.RunID]
		bad := p.badStatus
		p.fixture.mu.Unlock()
		if !ok {
			w.WriteHeader(404)
			return
		}
		pair := record.pair
		if bad == "pair" {
			pair.RunID = uuid.New()
		}
		nullable := func(v *time.Time) any {
			if v == nil {
				return nil
			}
			return v.UTC().Format("2006-01-02T15:04:05.000000Z")
		}
		doc := map[string]any{"schema": "scheduled_occurrence_status.v1", "request_id": out.RequestID, "challenge": out.Challenge, "intent_sha256": record.digest, "session_id": pair.SessionID.String(), "run_id": pair.RunID.String(), "run_status": string(run.Status), "execution_started_at": nullable(run.ExecutionStartedAt), "finished_at": nullable(run.FinishedAt)}
		if bad == "result" {
			doc["final_message"] = "not allowed"
		}
		response, _ := json.Marshal(doc)
		key := p.aKey
		if bad == "mac" {
			key = strings.Repeat("d", 64)
		}
		w.Header().Set(aHeader, fixtureMAC(key, aDomain, response))
		_, _ = w.Write(response)
		return
	case "/internal/v1/schedule-occurrences/dispatch":
		body, e := base64.RawURLEncoding.Strict().DecodeString(out.Body)
		if e != nil || in.RequestSHA256 != fmt.Sprintf("%x", sha256.Sum256(body)) {
			w.WriteHeader(400)
			return
		}
		if !exists {
			p.fixture.mu.Lock()
			if prior, used := p.usedKeys[in.RequestKey]; used && prior != in.OccurrenceID {
				p.fixture.mu.Unlock()
				w.WriteHeader(409)
				return
			}
			lose, p.fixture.lose = p.fixture.lose, false
			p.fixture.mu.Unlock()
			req := httptest.NewRequest("POST", in.RequestPath, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer core-key")
			req.Header.Set("Idempotency-Key", in.RequestKey.String())
			rec := httptest.NewRecorder()
			p.fixture.ServeHTTP(rec, req)
			if rec.Code != 202 {
				w.WriteHeader(rec.Code)
				return
			}
			var pair coreapi.Accepted
			if json.Unmarshal(rec.Body.Bytes(), &pair) != nil {
				w.WriteHeader(500)
				return
			}
			record = acceptRecord{digest: hashed, pair: pair, timestamp: in.ScheduledAt}
			p.fixture.mu.Lock()
			p.records[in.OccurrenceID] = record
			p.usedKeys[in.RequestKey] = in.OccurrenceID
			p.fixture.mu.Unlock()
		}
	default:
		w.WriteHeader(404)
		return
	}
	if lose {
		w.WriteHeader(503)
		return
	}
	pair := record.pair
	if wrongPair {
		pair.SessionID = uuid.New()
	}
	response, _ := json.Marshal(map[string]string{"schema": "scheduled_occurrence_accepted.v1", "request_id": out.RequestID, "challenge": out.Challenge, "intent_sha256": record.digest, "session_id": pair.SessionID.String(), "run_id": pair.RunID.String(), "accepted_at": record.timestamp})
	signature := fixtureMAC(p.aKey, aDomain, response)
	p.fixture.mu.Lock()
	p.lastResponse, p.lastMAC = response, signature
	p.fixture.mu.Unlock()
	if replay && priorResponse != nil {
		response, signature = priorResponse, priorMAC
	}
	if forge {
		signature = strings.Repeat("0", 64)
	}
	w.Header().Set(aHeader, signature)
	w.WriteHeader(200)
	_, _ = w.Write(response)
}

func fixtureWriteFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func addAdmissionPeer(t *testing.T, f *coreFixture, task schedule.Schedule, tenant string, j int) (*admissionPeer, map[string]any) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(tmp, "soa-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	b := occurrenceauth.Binding{ScheduleID: task.ID, OwnerID: tenant + "-opaque-owner", WorkspaceID: uuid.New(), InstanceID: uuid.New(), RuntimeAgentID: tenant + "-runtime", GenerationID: uuid.New(), PolicyAgent: "test", DeploymentID: uuid.New(), OperatorBindingID: uuid.New(), RegistrationID: uuid.New(), RegistrationDigest: strings.Repeat("a", 64), TargetDigest: strings.Repeat("b", 64)}
	p := &admissionPeer{fixture: f, binding: b, tenant: tenant, keyID: tenant + "-key", epoch: uuid.New(), space: uuid.New(), records: map[uuid.UUID]acceptRecord{}, usedKeys: map[uuid.UUID]uuid.UUID{}}
	raw, _ := json.Marshal(b)
	var scheduleSpec map[string]any
	_ = json.Unmarshal(raw, &scheduleSpec)
	scheduleSpec["owner_email"] = *task.OwnerEmail
	spec := map[string]any{"tenant_id": p.tenant, "key_id": p.keyID, "space_deployment_id": p.space, "dispatch_epoch": p.epoch, "socket_path": path, "schedules": []any{scheduleSpec}}
	for i, k := range []struct {
		name  string
		value *string
	}{{"intent", &p.iKey}, {"request", &p.qKey}, {"response", &p.aKey}} {
		*k.value = fmt.Sprintf("%064x", j*10+i+1)
		fp := filepath.Join(dir, k.name)
		fixtureWriteFile(t, fp, []byte(*k.value))
		spec[k.name+"_key_file"] = fp
	}
	credentials := occurrencetls.New(t, dir, tenant)
	spec["tls_server_name"], spec["tls_client_name"] = credentials.ServerName, credentials.ClientName
	spec["tls_ca_file"], spec["tls_server_cert_file"] = credentials.CAFile, credentials.ServerCertFile
	spec["tls_client_cert_file"], spec["tls_client_key_file"] = credentials.ClientCertFile, credentials.ClientKeyFile
	server := &http.Server{Handler: p, ReadHeaderTimeout: 2 * time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
	go func() { _ = server.Serve(tls.NewListener(l, credentials.ServerTLS)) }()
	t.Cleanup(func() { _ = server.Close() })
	return p, spec
}

func fixtureRegistry(t *testing.T, specs ...map[string]any) *occurrenceauth.Registry {
	t.Helper()
	// Registry is placed in the already protected fixture directory.
	path := filepath.Join(filepath.Dir(specs[0]["socket_path"].(string)), "registry.json")
	raw, err := json.Marshal(map[string]any{"tenants": specs})
	if err != nil {
		t.Fatal(err)
	}
	fixtureWriteFile(t, path, raw)
	r, err := occurrenceauth.LoadRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSignedOccurrencesTwoTenantsAndForgedReplay(t *testing.T) {
	w, f, now, first := fixture(t, "first@example.test")
	secondInput := first.Input
	secondInput.OwnerEmail = new("second@example.test")
	second, err := w.Store.Create(t.Context(), access.Principal{ManageAll: true}, secondInput, nil)
	if err != nil {
		t.Fatal(err)
	}
	p1, s1 := addAdmissionPeer(t, f, first, "one", 1)
	p2, s2 := addAdmissionPeer(t, f, second, "two", 2)
	w.Admission = fixtureRegistry(t, s1, s2)
	w.BuildProtected = AuthenticatedBuilder(fixtureExecution(), w.Admission)
	enroll(t, w, first)
	enroll(t, w, second)
	p1.forge = true
	*now = now.Add(time.Minute)
	tick(t, w, f)
	a, b := history(t, w, first.ID)[0], history(t, w, second.ID)[0]
	if a.State != "dispatching" || b.State != "accepted" || len(f.requests) != 2 {
		t.Fatalf("unexpected dispatch states: %s %s, creates %d", a.State, b.State, len(f.requests))
	}
	if strings.Contains(string(f.requests[0].body), "@example.test") || strings.Contains(string(f.requests[1].body), "@example.test") {
		t.Fatal("owner email escaped to Core request body")
	}
	q := db.New(w.Store.Pool)
	original, err := q.ReadDispatchReceipt(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := q.ReadDispatchReceipt(t.Context(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	replace := func(receipt db.OccurrenceDispatchReceipt) {
		t.Helper()
		if _, e := w.Store.Pool.Exec(t.Context(), `UPDATE occurrence_dispatch_receipts SET intent=$2,intent_mac=$3 WHERE occurrence_id=$1`, a.ID, receipt.Intent, receipt.IntentMac); e != nil {
			t.Fatal(e)
		}
	}
	const reconcileRoute = "/internal/v1/schedule-occurrences/reconcile"
	assertFirst := func(phase, state string, reconciles int) {
		t.Helper()
		originalSlot, readErr := w.Store.Occurrence(t.Context(), first.ID, a.ID)
		dispatchCalls, reconcileCalls := 0, 0
		for _, call := range p1.calls {
			switch call {
			case "/internal/v1/schedule-occurrences/dispatch":
				dispatchCalls++
			case reconcileRoute:
				reconcileCalls++
			}
		}
		if readErr != nil || originalSlot.State != state || dispatchCalls != 1 || reconcileCalls != reconciles || len(f.requests) != 2 || len(p1.records) != 1 || len(p2.records) != 1 {
			t.Fatalf("%s: original state=%q read_failed=%t tenant_dispatches=%d tenant_reconciles=%d core_creates=%d tenant_acceptances=%d/%d; want state=%s dispatches=1 reconciles=%d creates=2 acceptances=1/1",
				phase, originalSlot.State, readErr != nil, dispatchCalls, reconcileCalls, len(f.requests), len(p1.records), len(p2.records), state, reconciles)
		}
	}
	replace(foreign)
	*now = now.Add(20 * time.Second)
	tick(t, w, f)
	assertFirst("cross-tenant receipt rejected before Core", "dispatching", 0)
	replace(original)

	p1.forge, p1.replay = false, true
	*now = now.Add(20 * time.Second)
	tick(t, w, f)
	assertFirst("stale signed challenge rejected", "dispatching", 1)
	p1.replay = false
	// Reconciliation succeeds on the next cron boundary. The original slot
	// becomes accepted while the newer slot is skipped because it is running.
	*now = a.ScheduledAt.Add(time.Minute)
	tick(t, w, f)
	assertFirst("fresh reconcile at next cron boundary", "accepted", 2)
	for _, originalSlot := range []schedule.Occurrence{a, b} {
		rows := history(t, w, originalSlot.ScheduleID)
		if len(rows) != 2 {
			t.Fatalf("cron boundary: expected original and one skipped slot, got %d", len(rows))
		}
		newer, older := rows[0], rows[1]
		if older.ID != originalSlot.ID || older.State != "accepted" || newer.State != "skipped" || !newer.ScheduledAt.Equal(*now) || newer.ErrorCode == nil || *newer.ErrorCode != "previous_run_active" {
			t.Fatalf("cron boundary: original_match=%t original_state=%s newer_state=%s newer_at_boundary=%t previous_run_active=%t",
				older.ID == originalSlot.ID, older.State, newer.State, newer.ScheduledAt.Equal(*now), newer.ErrorCode != nil && *newer.ErrorCode == "previous_run_active")
		}
	}
	row, err := db.New(w.Store.Pool).ReadDispatchReceipt(t.Context(), a.ID)
	if err != nil || row.AcceptedResponse == nil || row.AcceptedMac == nil || strings.Contains(string(row.Intent), "@example.test") {
		t.Fatal("receipt was not stored or contained PII")
	}
	local, err := q.GetOccurrence(t.Context(), db.GetOccurrenceParams{ScheduleID: first.ID, ID: a.ID})
	if err != nil || local.SessionID != nil || local.RunID != nil {
		t.Fatal("legacy occurrence columns contained a protected pair")
	}
	proof := occurrenceauth.Accepted{SessionID: *row.SessionID, RunID: *row.RunID, Raw: row.AcceptedResponse, MAC: *row.AcceptedMac}
	if err = w.Store.AcceptSigned(t.Context(), local, row, proof, *now); err != nil {
		t.Fatalf("same pair replay: %v", err)
	}
	proof.RunID = uuid.New()
	if err = w.Store.AcceptSigned(t.Context(), local, row, proof, *now); !errors.Is(err, store.ErrDispatchConflict) {
		t.Fatalf("different pair was not a conflict: %v", err)
	}

	observed, err := w.Store.Occurrence(t.Context(), first.ID, a.ID)
	if err != nil || observed.SessionID != nil || observed.RunID != nil {
		t.Fatal("public view leaked private Core IDs")
	}
	if _, err = w.Store.Occurrence(t.Context(), second.ID, a.ID); err == nil {
		t.Fatal("cross-schedule occurrence access")
	}
}

func fixtureExecution() config.Config {
	var cfg config.Config
	cfg.Execution.Agent.Profile = "default"
	cfg.Execution.Sandbox.Template = "sandbox"
	cfg.Execution.Limits.RunTimeoutSeconds = 3600
	return cfg
}

func enroll(t *testing.T, w *Worker, task schedule.Schedule) {
	t.Helper()
	k, ok := w.Admission.ContextKey(task.ID, task.OwnerEmail, 0)
	if !ok {
		t.Fatal("fixture enrollment missing")
	}
	ctx := t.Context()
	actor := access.Principal{ManageAll: true}
	if _, err := w.Store.Update(ctx, actor, task.ID, []byte(`{"status":"paused"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Store.Pool.Exec(ctx, `INSERT INTO schedule_occurrence_enrollments(schedule_id,owner_revision,binding_key) VALUES($1,0,$2)`, task.ID, k); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Store.Update(ctx, actor, task.ID, []byte(`{"status":"active"}`)); err != nil {
		t.Fatal(err)
	}
}

func prepareManaged(t *testing.T, w *Worker, task schedule.Schedule, now time.Time) db.ScheduleOccurrence {
	t.Helper()
	if err := w.Store.Plan(t.Context(), task.ID, now); err != nil {
		t.Fatal(err)
	}
	item := history(t, w, task.ID)[0]
	prepared, err := w.Store.Prepare(t.Context(), task.ID, item.ID, now, w.Build, store.PrepareAdmission{Known: true, Build: w.BuildProtected})
	if err != nil {
		t.Fatal(err)
	}
	return prepared
}

func managedWorker(t *testing.T) (*Worker, *coreFixture, *admissionPeer, map[string]any, *time.Time, schedule.Schedule) {
	t.Helper()
	w, f, now, task := fixture(t, "first@example.test")
	p, spec := addAdmissionPeer(t, f, task, "managed", 1)
	w.Admission = fixtureRegistry(t, spec)
	w.BuildProtected = AuthenticatedBuilder(fixtureExecution(), w.Admission)
	enroll(t, w, task)
	return w, f, p, spec, now, task
}

func TestEnrollmentNeverDowngradesAndLegacyContinues(t *testing.T) {
	w, f, _, _, now, task := managedWorker(t)
	for i := range 2 {
		in := task.Input
		in.Name = fmt.Sprintf("legacy%d", i)
		if _, err := w.Store.Create(t.Context(), access.Principal{ManageAll: true}, in, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Secret store unavailable after operator enrollment. Never downgrade by
	// removing/changing mutable selection or by replacing the registry.
	w.Admission = nil
	w.BuildProtected = AuthenticatedBuilder(fixtureExecution(), nil)
	if _, err := w.Store.Update(t.Context(), access.Principal{ManageAll: true}, task.ID, []byte(`{"services":["a"],"model":"other"}`)); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if err := w.Store.Plan(t.Context(), task.ID, *now); err != nil {
		t.Fatal(err)
	}
	item := history(t, w, task.ID)[0]
	// The old binary writes the old statement, without the private column.
	if _, err := w.Store.Pool.Exec(t.Context(), `UPDATE schedule_occurrences SET state='dispatching',request_path='/api/v1/sessions',request_body='{}' WHERE id=$1`, item.ID); err == nil {
		t.Fatal("old dispatch statement bypassed DB fence")
	}
	tick(t, w, f)
	if len(f.requests) != 2 || history(t, w, task.ID)[0].State != "pending" {
		t.Fatal("legacy progress or protected fail-closed regression")
	}
}

func TestProtectedPauseBeforeAndAfterDispatch(t *testing.T) {
	for _, attempted := range []bool{false, true} {
		t.Run(fmt.Sprint(attempted), func(t *testing.T) {
			w, f, p, _, now, task := managedWorker(t)
			*now = now.Add(time.Minute)
			if attempted {
				f.lose = true
				tick(t, w, f)
			} else {
				prepareManaged(t, w, task, *now)
			}
			if _, err := w.Store.Update(t.Context(), access.Principal{ManageAll: true}, task.ID, []byte(`{"status":"paused"}`)); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(20 * time.Second)
			tick(t, w, f)
			state := history(t, w, task.ID)[0].State
			if !attempted && (state != "cancelled" || len(p.calls) != 0) || attempted && (state != "accepted" || len(f.requests) != 1) {
				t.Fatalf("unexpected state after pause: %s", state)
			}
			if attempted {
				complete(f, now.Add(time.Second))
				*now = now.Add(time.Minute)
				tick(t, w, f)
			}
			if len(history(t, w, task.ID)) != 1 {
				t.Fatal("paused schedule planned more work")
			}
		})
	}
}

func TestProtectedReceiptRollbackAndNoDuplicateOnUnknown(t *testing.T) {
	w, f, p, _, now, task := managedWorker(t)
	*now = now.Add(time.Minute)
	if err := w.Store.Plan(t.Context(), task.ID, *now); err != nil {
		t.Fatal(err)
	}
	item := history(t, w, task.ID)[0]
	original := w.BuildProtected
	w.BuildProtected = func(s db.Schedule, o db.ScheduleOccurrence, last *db.ScheduleOccurrence, n time.Time) (store.Snapshot, error) {
		snap, err := original(s, o, last, n)
		if err == nil {
			snap.Receipt.MAC = "invalid"
		}
		return snap, err
	}
	_, err := w.Store.Prepare(t.Context(), task.ID, item.ID, *now, w.Build, store.PrepareAdmission{Known: true, Build: w.BuildProtected})
	if err == nil || history(t, w, task.ID)[0].State != "pending" {
		t.Fatal("prepare did not roll back")
	}
	if _, err = db.New(w.Store.Pool).ReadDispatchReceipt(t.Context(), item.ID); err == nil {
		t.Fatal("failed preparation persisted proof")
	}
	w.BuildProtected = original
	f.postError, f.postStatus = "capacity_exhausted", 503
	tick(t, w, f)
	f.postError = ""
	*now = now.Add(time.Minute)
	tick(t, w, f)
	if len(f.requests) != 1 || len(p.records) != 0 || history(t, w, task.ID)[0].State != "dispatching" {
		t.Fatal("unknown absence allowed blind new dispatch")
	}
}

func TestProtectedOwnerABAAndEpochDriftStayFenced(t *testing.T) {
	for _, kind := range []string{"owner", "epoch", "restore-before-enrollment"} {
		t.Run(kind, func(t *testing.T) {
			w, f, _, spec, now, task := managedWorker(t)
			switch kind {
			case "owner":
				for _, email := range []string{"elsewhere@example.test", *task.OwnerEmail} {
					patch, _ := json.Marshal(map[string]string{"owner_email": email})
					if _, err := w.Store.Update(t.Context(), access.Principal{ManageAll: true}, task.ID, patch); err != nil {
						t.Fatal(err)
					}
				}
			case "epoch":
				spec["dispatch_epoch"] = uuid.New()
				w.Admission = fixtureRegistry(t, spec)
				w.BuildProtected = AuthenticatedBuilder(fixtureExecution(), w.Admission)
			case "restore-before-enrollment":
				// Simulation only: in production an operator must fence stale processes
				// before restoring. Registry still knows this ID from outside the DB.
				if _, err := w.Store.Pool.Exec(t.Context(), `ALTER TABLE schedule_occurrence_enrollments DISABLE TRIGGER occurrence_enrollment_fence; DELETE FROM schedule_occurrence_enrollments; ALTER TABLE schedule_occurrence_enrollments ENABLE TRIGGER occurrence_enrollment_fence`); err != nil {
					t.Fatal(err)
				}
			}
			*now = now.Add(time.Minute)
			tick(t, w, f)
			if len(f.requests) != 0 || history(t, w, task.ID)[0].State != "pending" {
				t.Fatal("scope drift allowed dispatch")
			}
		})
	}
}

func TestProtectedProvisioningOutageRetriesSameSlot(t *testing.T) {
	w, f, p, _, now, task := managedWorker(t)
	registry, builder := w.Admission, w.BuildProtected
	w.Admission = nil
	w.BuildProtected = AuthenticatedBuilder(fixtureExecution(), nil)
	*now = now.Add(time.Minute)
	tick(t, w, f)
	before := history(t, w, task.ID)
	if len(before) != 1 || before[0].State != "pending" || before[0].ErrorCode == nil || *before[0].ErrorCode != "occurrence_admission_unavailable" || len(f.requests) != 0 {
		t.Fatal("transient unavailability was not blocked")
	}
	bad := before[0].ID
	w.Admission, w.BuildProtected = registry, builder
	*now = now.Add(16 * time.Second)
	tick(t, w, f)
	after := history(t, w, task.ID)
	if len(after) != 1 || after[0].State != "accepted" || after[0].ID != bad || len(p.records) != 1 || len(f.requests) != 1 {
		t.Fatal("original slot did not run exactly once after recovery")
	}
}

func TestProtectedStateNeverFallsBackToPublicCore(t *testing.T) {
	w, f, p, _, now, task := managedWorker(t)
	*now = now.Add(time.Minute)
	tick(t, w, f)
	occurrenceID := history(t, w, task.ID)[0].ID
	for _, bad := range []string{"pair", "result", "mac"} {
		p.badStatus = bad
		*now = now.Add(20 * time.Second)
		tick(t, w, f)
		row := history(t, w, task.ID)[0]
		if row.SyncErrorCode == nil || *row.SyncErrorCode != "occurrence_status_unavailable" || f.publicReads != 0 {
			t.Fatalf("invalid status accepted or public fallback: %s", bad)
		}
	}
	p.badStatus = ""
	complete(f, now.Add(time.Second))
	*now = now.Add(20 * time.Second)
	tick(t, w, f)
	row, err := w.Store.Occurrence(t.Context(), task.ID, occurrenceID)
	if err != nil || row.FinishedAt == nil || row.SyncErrorCode != nil || f.publicReads != 0 {
		t.Fatal("tenant-signed metadata did not recover")
	}
}
