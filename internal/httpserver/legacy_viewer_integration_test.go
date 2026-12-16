//go:build integration

package httpserver

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/migrate"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
)

func TestLegacyViewerExactCurrentMapping(t *testing.T) {
	publicHTTP, server, login := accessFixture(t)
	admin := server.Store.Pool
	runtime := &store.Store{Pool: privateRole(t, admin, store.LegacyViewerRole, map[string]string{
		"schedules":                          "SELECT (id,name,prompt,cron,timezone,status,next_run_at,model,owner_email,edit_revision,profile,template,services,session_mode,private_binding,deleted_at), UPDATE (id)",
		"legacy_schedule_viewer_enrollments": "SELECT, UPDATE (revoked_at)",
	})}
	registrar := privateRole(t, admin, store.LegacyRegistrarRole, map[string]string{
		"schedules":                          "SELECT (id,owner_email,profile,template,services,session_mode,private_binding,deleted_at)",
		"legacy_schedule_viewer_enrollments": "SELECT, INSERT, UPDATE (revoked_at)",
	})
	const migrationOwner = "space_fixture_legacy_migration_owner"
	_ = privateRole(t, admin, migrationOwner, nil)
	// Exercise the real forced-RLS path: the trigger and table use a non-super
	// migration owner, and the ordinary legacy writer has no new table grant.
	if _, err := admin.Exec(t.Context(), "ALTER FUNCTION revoke_changed_legacy_viewer_route() OWNER TO "+migrationOwner+"; ALTER TABLE legacy_schedule_viewer_enrollments OWNER TO "+migrationOwner); err != nil {
		t.Fatal(err)
	}
	oldWriter := privateRole(t, admin, "space_fixture_old_legacy_writer", map[string]string{"schedules": "SELECT (id), INSERT, DELETE, UPDATE (owner_email, deleted_at)"})
	if err := server.Store.VerifySameDatabase(t.Context(), runtime); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CheckLegacyViewerRole(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CheckRole(t.Context(), ""); err == nil {
		t.Fatal("legacy viewer accepted as the public role")
	}
	clock := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Minute)
	server.Store.Now = func() time.Time { return clock }
	principal := access.Principal{ManageAll: true}
	const prompt = " \n  Старое ТЗ · 世界 🦀\n\t"
	old, err := server.Store.Create(t.Context(), principal, schedule.Input{
		Name: "Existing Telegram cron", Prompt: prompt, Cron: "* * * * *", Timezone: "Europe/Moscow", Status: "active", SessionMode: "reuse", Model: new("existing-model"),
	}, nil)
	if err != nil || old.NextRunAt == nil {
		t.Fatal(old.ID, err)
	}
	scope := store.PrivateScope{Workspace: uuid.NewString(), Agent: "verified.agent.gen9", Binding: uuid.New()}
	spaceEpoch, providerEpoch := uuid.NewString(), uuid.NewString()
	hash := func(raw string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) }
	const recipient = "schedule-content-viewer-cabinet"
	ca, caCert := privateCert(t, x509.ExtKeyUsageServerAuth, 701)
	observerKey, observerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 702)
	readerKey, readerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 703)
	pub, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pin := func(cert *x509.Certificate) string { return hash(string(cert.RawSubjectPublicKeyInfo)) }
	enrollment, err := json.Marshal(map[string]any{
		"peers": map[string]viewerPeer{
			pin(observerCert): {WorkspaceID: scope.Workspace, Role: "observer"},
			pin(readerCert):   {WorkspaceID: scope.Workspace, Role: "reader", Recipient: recipient},
		},
		"providers": map[string]any{scope.Workspace: map[string]string{"epoch": providerEpoch, "publicKey": hex.EncodeToString(pub)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	peers, err := PrivateViewerTLS(ca, string(enrollment), "")
	if err != nil {
		t.Fatal(err)
	}
	viewer := httptest.NewUnstartedServer(PrivateViewerHandlerWithLegacy(server.Store, runtime, spaceEpoch, peers))
	viewer.TLS = peers.TLS
	viewer.StartTLS()
	t.Cleanup(viewer.Close)
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	clientFor := func(key tls.Certificate) *http.Client {
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{key}}}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Timeout: 4 * time.Second}
	}
	observer, reader := clientFor(observerKey), clientFor(readerKey)
	path := legacyViewerPath + old.ID.String()
	call := func(client *http.Client, method, suffix, body string, requested store.PrivateScope, code int) []byte {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, viewer.URL+path+suffix, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Schedule-Workspace", requested.Workspace)
		r.Header.Set("Schedule-Agent", requested.Agent)
		r.Header.Set("Schedule-Binding", requested.Binding.String())
		if method == "POST" {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Schedule-Include-Model", "1")
		}
		out, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = out.Body.Close() }()
		reply, err := io.ReadAll(out.Body)
		if err != nil || out.StatusCode != code || out.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d expected %d: %s (%v)", method, suffix, out.StatusCode, code, reply, err)
		}
		if code != 200 && bytes.Contains(reply, []byte("Старое ТЗ")) {
			t.Fatal("denied legacy read leaked the prompt")
		}
		return reply
	}
	unavailable := call(observer, "GET", "/observe", "", scope, 404)
	if !bytes.Contains(unavailable, []byte("legacy_mapping_unavailable")) {
		t.Fatal("ambiguous/unmapped source must be unavailable")
	}
	const enrollSQL = `INSERT INTO legacy_schedule_viewer_enrollments(binding_id,schedule_id,workspace,agent_generation,route_evidence_digest,route_state_digest)
 SELECT $1,id,$3,$4,$5,space_legacy_viewer_route_state(owner_email,profile,template,services,session_mode)
 FROM schedules WHERE id=$2 AND private_binding IS NULL AND deleted_at IS NULL`
	evidence := hash("independent signed test route registration")
	if _, err := registrar.Exec(t.Context(), enrollSQL, scope.Binding, old.ID, scope.Workspace, scope.Agent, evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := registrar.Exec(t.Context(), enrollSQL, uuid.New(), old.ID, uuid.NewString(), "ambiguous.gen", evidence); err == nil {
		t.Fatal("two current tenant mappings accepted")
	}
	if _, err := admin.Exec(t.Context(), "ALTER FUNCTION revoke_changed_legacy_viewer_route() OWNER TO CURRENT_USER"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CheckLegacyViewerRole(t.Context()); err == nil {
		t.Fatal("function/registry ownership drift passed startup")
	}
	if _, err := oldWriter.Exec(t.Context(), "UPDATE schedules SET owner_email='must-not-succeed@example.com' WHERE id=$1", old.ID); err == nil {
		t.Fatal("route changed silently with a drifted trigger owner")
	}
	if _, err := admin.Exec(t.Context(), "ALTER FUNCTION revoke_changed_legacy_viewer_route() OWNER TO "+migrationOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), "ALTER TABLE schedules DISABLE TRIGGER revoke_deleted_legacy_viewer_route"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CheckLegacyViewerRole(t.Context()); err == nil {
		t.Fatal("disabled deletion trigger passed startup")
	}
	if _, err := admin.Exec(t.Context(), "ALTER TABLE schedules ENABLE TRIGGER revoke_deleted_legacy_viewer_route"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CheckLegacyViewerRole(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, headers := range []map[string]string{{"Authorization": "Bearer key"}, login(new("admin@example.com"))} {
		request(t, publicHTTP, "GET", "/api/v1/schedules/"+old.ID.String(), "", headers, 200)
		request(t, publicHTTP, "GET", path+"/observe", "", headers, 404)
		request(t, publicHTTP, "POST", path+"/read", "{}", headers, 404)
	}
	wrongTenant := scope
	wrongTenant.Workspace = uuid.NewString()
	call(observer, "GET", "/observe", "", wrongTenant, 403)
	wrongAgent := scope
	wrongAgent.Agent = "other.agent"
	call(observer, "GET", "/observe", "", wrongAgent, 404)
	call(reader, "GET", "/observe", "", scope, 403)
	observe := func() store.LegacyViewerObservation {
		t.Helper()
		raw := call(observer, "GET", "/observe", "", scope, 200)
		var state store.LegacyViewerObservation
		if err := json.Unmarshal(raw, &state); err != nil || bytes.Contains(raw, []byte(`"prompt"`)) || bytes.Contains(raw, []byte("Старое ТЗ")) {
			t.Fatal("invalid legacy observation", err)
		}
		return state
	}
	state := observe()
	if state.Schema != "space-legacy-viewer-observation.v1" || state.WorkspaceID != scope.Workspace || state.SpaceBindingID != scope.Binding || state.RouteEvidenceDigest != evidence || state.PromptDigest != hash(prompt) || state.OwnerDigest != hash("") || !viewerHex(state.RouteStateDigest) {
		t.Fatal("legacy mapping evidence differs")
	}
	const audience = "same real private Work response fixture"
	makePermit := func(st store.LegacyViewerObservation, domain string) string {
		t.Helper()
		p := legacyViewerPermit{viewerPermit: viewerPermit{Schema: "space-legacy-viewer-read-permit.v1", Action: "viewer_read", WorkspaceID: st.WorkspaceID, AgentGeneration: st.AgentGeneration,
			SpaceBindingID: st.SpaceBindingID.String(), ScheduleID: st.ScheduleID.String(), Revision: st.Revision, PromptDigest: st.PromptDigest, OwnerDigest: st.OwnerDigest, SpaceEpoch: spaceEpoch, CommitEvidenceDigest: st.CommitEvidenceDigest,
			BindingID: uuid.NewString(), ProviderEpoch: providerEpoch, ProvenanceDigest: hash("trusted Box registry"), OperationID: uuid.NewString(), ViewerSubject: "verified workspace admin with no Kord source entitlement",
			AccountEpoch: hash("Work account"), Recipient: recipient, AudienceDigest: hash(audience), ViewerProofDigest: hash("signed Work proof"), ExpiresAtMs: time.Now().Add(4 * time.Second).UnixMilli()}, RouteEvidenceDigest: st.RouteEvidenceDigest, RouteStateDigest: st.RouteStateDigest}
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		signed := base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(signer, append([]byte(domain), raw...)))
		return fmt.Sprintf(`{"permit":%q,"audienceDigest":%q}`, signed, p.AudienceDigest)
	}
	call(reader, "POST", "/read", makePermit(state, viewerDomain), scope, 403)
	call(reader, "POST", "/read", makePermit(state, legacyViewerDomain), wrongTenant, 403)
	badRoute := state
	badRoute.RouteEvidenceDigest = hash("different approved route")
	call(reader, "POST", "/read", makePermit(badRoute, legacyViewerDomain), scope, 403)
	validated := call(reader, "POST", "/read", makePermit(state, legacyViewerDomain), scope, 200)
	var card struct {
		Schema, Prompt, Cron, Timezone, Status, Model string
		NextRunAt                                     *time.Time
	}
	if err := json.Unmarshal(validated, &card); err != nil || card.Schema != "space-legacy-viewer-read.v1" || card.Prompt != prompt || card.Cron != old.Cron || card.Timezone != old.Timezone || card.Status != "active" || card.Model != "existing-model" || card.NextRunAt == nil || !card.NextRunAt.Equal(*old.NextRunAt) {
		t.Fatal("legacy viewer changed active schedule fields or exact brief", err)
	}
	if _, err := runtime.Pool.Exec(t.Context(), "UPDATE legacy_schedule_viewer_enrollments SET revoked_at=now() WHERE binding_id=$1", scope.Binding); err == nil {
		t.Fatal("viewer role revoked enrollment")
	}
	if _, err := runtime.Pool.Exec(t.Context(), "UPDATE schedules SET id=id WHERE id=$1", old.ID); err == nil {
		t.Fatal("viewer role rewrote legacy schedule")
	}
	if _, err := server.Store.Update(t.Context(), principal, old.ID, []byte(`{"prompt":"Новое точное ТЗ"}`)); err != nil {
		t.Fatal(err)
	}
	call(reader, "POST", "/read", makePermit(state, legacyViewerDomain), scope, 403)
	updated := observe()
	if updated.Revision == state.Revision || updated.PromptDigest != hash("Новое точное ТЗ") || updated.RouteStateDigest != state.RouteStateDigest {
		t.Fatal("legacy edit did not invalidate prior read")
	}
	call(reader, "POST", "/read", makePermit(updated, legacyViewerDomain), scope, 200)
	if err := server.Store.Plan(t.Context(), old.ID, time.Now().UTC()); err != nil {
		t.Fatal("legacy planner stopped after enrollment", err)
	}
	var count int
	if err := admin.QueryRow(t.Context(), "SELECT count(*) FROM schedule_occurrences WHERE schedule_id=$1", old.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("existing active legacy cron was not planned", count, err)
	}
	// Hold revocation uncommitted, wait until the HTTP reader is actually
	// blocked on a PG row lock, then commit. It must not disclose using the
	// pre-revocation version. No unverified request is used to enroll a row.
	tx, err := registrar.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), "UPDATE legacy_schedule_viewer_enrollments SET revoked_at=now() WHERE binding_id=$1", scope.Binding); err != nil {
		t.Fatal(err)
	}
	pending, err := http.NewRequestWithContext(t.Context(), "POST", viewer.URL+path+"/read", strings.NewReader(makePermit(updated, legacyViewerDomain)))
	if err != nil {
		t.Fatal(err)
	}
	pending.Header.Set("Content-Type", "application/json")
	pending.Header.Set("Schedule-Workspace", scope.Workspace)
	pending.Header.Set("Schedule-Agent", scope.Agent)
	pending.Header.Set("Schedule-Binding", scope.Binding.String())
	type result struct {
		code int
		err  error
	}
	results := make(chan result, 1)
	go func() {
		res, err := reader.Do(pending)
		if err != nil {
			results <- result{err: err}
			return
		}
		_ = res.Body.Close()
		results <- result{code: res.StatusCode}
	}()
	deadline := time.Now().Add(2 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		if err := admin.QueryRow(t.Context(), "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE usename=$1 AND wait_event_type='Lock')", store.LegacyViewerRole).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case result := <-results:
			t.Fatal("legacy reader did not wait for revocation lock", result)
		case <-tick.C:
			if time.Now().After(deadline) {
				t.Fatal("legacy reader never blocked on revocation lock")
			}
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if done := <-results; done.err != nil || done.code != 403 {
		t.Fatal("revoked legacy binding released a prompt", done)
	}
	if _, err := registrar.Exec(t.Context(), "UPDATE legacy_schedule_viewer_enrollments SET revoked_at=NULL WHERE binding_id=$1", scope.Binding); err == nil {
		t.Fatal("revoked binding resurrected")
	}
	call(observer, "GET", "/observe", "", scope, 404)
	oldScope := scope
	scope.Binding = uuid.New()
	if _, err := registrar.Exec(t.Context(), enrollSQL, scope.Binding, old.ID, scope.Workspace, scope.Agent, evidence); err != nil {
		t.Fatal(err)
	}
	regenerated := observe()
	call(observer, "GET", "/observe", "", oldScope, 404)
	const oldOwnerSQL = "UPDATE schedules SET owner_email=$2 WHERE id=$1"
	if _, err := oldWriter.Exec(t.Context(), oldOwnerSQL, old.ID, nil); err != nil {
		t.Fatal("ordinary legacy no-op changed scheduling", err)
	}
	if noop := observe(); noop.RouteStateDigest != regenerated.RouteStateDigest {
		t.Fatal("no-op change revoked a valid route")
	}
	for _, owner := range []*string{new("route-moved@example.com"), nil} {
		if _, err := oldWriter.Exec(t.Context(), oldOwnerSQL, old.ID, owner); err != nil {
			t.Fatal("legacy UPDATE failed", err)
		}
		call(observer, "GET", "/observe", "", scope, 404)
		call(reader, "POST", "/read", makePermit(regenerated, legacyViewerDomain), scope, 403)
	}
	if _, err := registrar.Exec(t.Context(), "UPDATE legacy_schedule_viewer_enrollments SET revoked_at=NULL WHERE binding_id=$1", scope.Binding); err == nil {
		t.Fatal("route ABA caused enrollment resurrection")
	}
	scope.Binding = uuid.New()
	if _, err := registrar.Exec(t.Context(), enrollSQL, scope.Binding, old.ID, scope.Workspace, scope.Agent, evidence); err != nil {
		t.Fatal("fresh verified enrollment failed after ABA", err)
	}
	call(reader, "POST", "/read", makePermit(observe(), legacyViewerDomain), scope, 200)
	second, err := server.Store.Create(t.Context(), principal, schedule.Input{Name: "Mapped then deleted", Prompt: "Only while current", Cron: "* * * * *", Timezone: "UTC", Status: "paused", SessionMode: "new"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	path = legacyViewerPath + second.ID.String()
	scope.Binding = uuid.New()
	if _, err := registrar.Exec(t.Context(), enrollSQL, scope.Binding, second.ID, scope.Workspace, scope.Agent, evidence); err != nil {
		t.Fatal(err)
	}
	toDelete := observe()
	if err := server.Store.Delete(t.Context(), principal, second.ID); err != nil {
		t.Fatal(err)
	}
	call(observer, "GET", "/observe", "", scope, 404)
	call(reader, "POST", "/read", makePermit(toDelete, legacyViewerDomain), scope, 403)
	// These raw legacy writers predate the viewer. Restoring a deleted row
	// or reusing its ID cannot restore the old mapping or block the writer.
	if _, err := oldWriter.Exec(t.Context(), "UPDATE schedules SET deleted_at=NULL WHERE id=$1", second.ID); err != nil {
		t.Fatal(err)
	}
	call(observer, "GET", "/observe", "", scope, 404)
	scope.Binding = uuid.New()
	if _, err := registrar.Exec(t.Context(), enrollSQL, scope.Binding, second.ID, scope.Workspace, scope.Agent, evidence); err != nil {
		t.Fatal(err)
	}
	beforeHardDelete := observe()
	if _, err := oldWriter.Exec(t.Context(), "DELETE FROM schedules WHERE id=$1", second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := oldWriter.Exec(t.Context(), `INSERT INTO schedules(id,name,prompt,cron,timezone,status,session_mode,profile,template,services,created_at,updated_at,cron_started_at)
 VALUES($1,$2,$3,$4,$5,'paused','new',$6,$7,$8,now(),now(),now())`, second.ID, second.Name, second.Prompt, second.Cron, second.Timezone, second.Profile, second.Template, second.Services); err != nil {
		t.Fatal(err)
	}
	call(observer, "GET", "/observe", "", scope, 404)
	call(reader, "POST", "/read", makePermit(beforeHardDelete, legacyViewerDomain), scope, 403)
	scope.Binding = uuid.New()
	if _, err := registrar.Exec(t.Context(), enrollSQL, scope.Binding, second.ID, scope.Workspace, scope.Agent, evidence); err != nil {
		t.Fatal(err)
	}
	call(reader, "POST", "/read", makePermit(observe(), legacyViewerDomain), scope, 200)
	db := stdlib.OpenDBFromPool(admin)
	defer func() { _ = db.Close() }()
	provider, err := migrate.Provider(db, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	// Receipt-reader migration 20 follows legacy viewer 19; roll back both
	// so this still exercises removal and recreation of the legacy registry.
	if _, err := provider.DownTo(t.Context(), 18); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	unchanged, err := server.Store.Get(t.Context(), old.ID)
	if err != nil || unchanged.Status != "active" || unchanged.Prompt != "Новое точное ТЗ" || unchanged.SessionMode != "reuse" {
		t.Fatal("viewer migration changed legacy data", err)
	}
}
