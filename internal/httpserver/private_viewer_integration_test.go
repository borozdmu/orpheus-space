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
	"errors"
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
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
)

func TestPrivateViewerCurrentCommit(t *testing.T) {
	publicHTTP, srv, login := accessFixture(t)
	admin := srv.Store.Pool
	apiDB := privateRole(t, admin, "space_private_api", map[string]string{
		"schedules": "SELECT, INSERT, UPDATE", "schedule_occurrences": "SELECT, UPDATE", "private_schedule_receipts": "SELECT, INSERT",
	})
	viewerDB := privateRole(t, admin, store.PrivateViewerRole, map[string]string{
		"schedules":                 "SELECT (id, name, prompt, cron, timezone, status, next_run_at, owner_email, edit_revision, private_binding, private_workspace, private_agent, deleted_at), UPDATE (id)",
		"private_schedule_receipts": "SELECT",
	})
	management := store.Store{Pool: apiDB, Catalog: testutil.Catalog{}, DefaultProfile: "default", DefaultTemplate: "sandbox"}
	viewerDBStore := store.Store{Pool: viewerDB}
	if err := viewerDBStore.CheckPrivateViewerRole(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := viewerDBStore.CheckRole(t.Context(), ""); err == nil {
		t.Fatal("viewer role accepted as generic public role")
	}
	workspace, otherWorkspace := "test:work", "test:other"
	scope := store.PrivateScope{Workspace: workspace, Agent: "agent.gen21", Binding: uuid.New()}
	epoch, providerEpoch := uuid.NewString(), uuid.NewString()
	prompt := " \n  Привет, 世界 \u2028\n\t🦀 café cafe\u0301\n" + strings.Repeat("α", 22000) + "\n"
	owner := "owner@example.com"
	in := schedule.Input{Name: "Private approved briefing", Prompt: prompt, Cron: "* * * * *", Timezone: "UTC", Status: "paused", SessionMode: "new", OwnerEmail: &owner}
	createKey := uuid.New()
	task, revision, err := management.CreatePrivate(t.Context(), scope, in, createKey, epoch)
	if err != nil {
		t.Fatal(err)
	}
	legacyTask, err := srv.Store.Create(t.Context(), access.Principal{ManageAll: true}, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	observerKey, observerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 201)
	readerKey, readerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 202)
	otherReaderKey, otherReaderCert := privateCert(t, x509.ExtKeyUsageClientAuth, 203)
	wrongRecipientKey, wrongRecipientCert := privateCert(t, x509.ExtKeyUsageClientAuth, 204)
	untrustedKey, _ := privateCert(t, x509.ExtKeyUsageClientAuth, 205)
	serverKey, serverCert := privateCert(t, x509.ExtKeyUsageServerAuth, 206)
	pub, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, otherSigner, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const recipient = "work.cabinet.private.v1"
	hash := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	spki := func(cert *x509.Certificate) string { return hash(string(cert.RawSubjectPublicKeyInfo)) }
	config := map[string]any{
		"peers": map[string]viewerPeer{
			spki(observerCert):       {WorkspaceID: workspace, Role: "observer"},
			spki(readerCert):         {WorkspaceID: workspace, Role: "reader", Recipient: recipient},
			spki(wrongRecipientCert): {WorkspaceID: workspace, Role: "reader", Recipient: "work.cabinet.other.v1"},
			spki(otherReaderCert):    {WorkspaceID: otherWorkspace, Role: "reader", Recipient: recipient},
		},
		"providers": map[string]map[string]string{
			workspace:      {"epoch": providerEpoch, "publicKey": hex.EncodeToString(pub)},
			otherWorkspace: {"epoch": uuid.NewString(), "publicKey": hex.EncodeToString(otherPub)},
		},
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, duplicate := range []*x509.Certificate{observerCert, readerCert} {
		knownManager := `{"` + spki(duplicate) + `":"` + workspace + `"}`
		if _, err := PrivateViewerTLS(serverKey, string(encoded), knownManager); err == nil {
			t.Fatal("same private management key allowed in viewer scope")
		}
	}
	peers, err := PrivateViewerTLS(serverKey, string(encoded), "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(PrivateViewerHandler(&viewerDBStore, epoch, peers))
	server.TLS = peers.TLS
	server.StartTLS()
	t.Cleanup(server.Close)
	trust := x509.NewCertPool()
	trust.AddCert(serverCert)
	clientFor := func(pair tls.Certificate) *http.Client {
		t.Helper()
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: trust, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Timeout: 5 * time.Second}
	}
	observer, reader, wrongRecipient, crossWorkspace, untrusted := clientFor(observerKey), clientFor(readerKey), clientFor(wrongRecipientKey), clientFor(otherReaderKey), clientFor(untrustedKey)
	call := func(c *http.Client, method, path, body string, s store.PrivateScope) (int, []byte, error) {
		request, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		request.Header.Set("Schedule-Workspace", s.Workspace)
		request.Header.Set("Schedule-Agent", s.Agent)
		request.Header.Set("Schedule-Binding", s.Binding.String())
		request.Header.Set("Content-Type", "application/json")
		resp, err := c.Do(request)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		result, err := io.ReadAll(resp.Body)
		if resp.Header.Get("Cache-Control") != "no-store" && err == nil {
			err = fmt.Errorf("missing viewer cache guard / status %d", resp.StatusCode)
		}
		return resp.StatusCode, result, err
	}
	assert := func(c *http.Client, method, path, body string, s store.PrivateScope, expected int) []byte {
		t.Helper()
		status, out, err := call(c, method, path, body, s)
		if err != nil || status != expected {
			t.Fatalf("%s %s got status %d at expected %d: %s (%v)", method, path, status, expected, out, err)
		}
		if expected != 200 && bytes.Contains(out, []byte("Привет")) {
			t.Fatal("prompt escaped on denied read")
		}
		return out
	}
	path := "/internal/v1/private-schedule-viewer/" + task.ID.String()
	if _, _, err := call(untrusted, "GET", path+"/observe", "", scope); err == nil {
		t.Fatal("unpinned client completed TLS")
	}
	for _, headers := range []map[string]string{{"Authorization": "Bearer key"}, login(new("admin@example.com"))} {
		request(t, publicHTTP, "GET", path+"/observe", "", headers, 404)
		request(t, publicHTTP, "POST", path+"/read", `{}`, headers, 404)
		request(t, publicHTTP, "GET", "/api/v1/schedules/"+task.ID.String(), "", headers, 404)
	}
	assert(observer, "GET", "/internal/v1/private-schedule-viewer/"+legacyTask.ID.String()+"/observe", "", scope, 404)
	assert(reader, "GET", path+"/observe", "", scope, 403)
	assert(observer, "POST", path+"/read", "{}", scope, 403)
	assert(observer, "GET", path+"/observe", "", store.PrivateScope{Workspace: workspace, Agent: "other.gen1", Binding: scope.Binding}, 404)
	observation := func() store.PrivateViewerObservation {
		t.Helper()
		out := assert(observer, "GET", path+"/observe", "", scope, 200)
		if bytes.Contains(out, []byte("Привет")) || bytes.Contains(out, []byte(`"prompt"`)) {
			t.Fatal("observation exposed prompt bytes")
		}
		var state store.PrivateViewerObservation
		if err := json.Unmarshal(out, &state); err != nil || state.Schema != "space-private-viewer-observation.v1" || !viewerHex(state.CommitEvidenceDigest) {
			t.Fatal("malformed observation", err)
		}
		return state
	}
	observed := observation()
	var fingerprint, epochBinding string
	if err := admin.QueryRow(t.Context(), "SELECT fingerprint, epoch_binding FROM private_schedule_receipts WHERE key=$1", createKey).Scan(&fingerprint, &epochBinding); err != nil {
		t.Fatal(err)
	}
	expectedCommit := hash("space.private.viewer.commit.v1\ncreate\n" + scope.Binding.String() + "\n" + createKey.String() + "\n" + task.ID.String() + "\n0\n" + epochBinding + "\n" + fingerprint + "\n")
	if observed.WorkspaceID != workspace || observed.AgentGeneration != scope.Agent || observed.SpaceBindingID != scope.Binding || observed.ScheduleID != task.ID || observed.Revision != revision || observed.PromptDigest != hash(prompt) || observed.OwnerDigest != hash(owner) || observed.SpaceEpoch != epoch || observed.CommitEvidenceDigest != expectedCommit {
		t.Fatal("observation did not bind exact locked row and receipt")
	}
	audience := hash("same verified private Work response target")
	fixtureProviderPermit := func(o store.PrivateViewerObservation) viewerPermit {
		return viewerPermit{Schema: "space-private-viewer-read-permit.v1", Action: "viewer_read", WorkspaceID: o.WorkspaceID, AgentGeneration: o.AgentGeneration,
			SpaceBindingID: o.SpaceBindingID.String(), ScheduleID: o.ScheduleID.String(), Revision: o.Revision, PromptDigest: o.PromptDigest, OwnerDigest: o.OwnerDigest,
			SpaceEpoch: o.SpaceEpoch, CommitEvidenceDigest: o.CommitEvidenceDigest, BindingID: uuid.NewString(), ProviderEpoch: providerEpoch, ProvenanceDigest: hash("verified Box provenance"),
			OperationID: uuid.NewString(), ViewerSubject: "current workspace admin, no author or Kord person", AccountEpoch: hash("Work-account-epoch"), Recipient: recipient,
			AudienceDigest: audience, ViewerProofDigest: hash("signed Work proof"), ExpiresAtMs: time.Now().Add(4 * time.Second).UnixMilli()}
	}
	requestBody := func(claims viewerPermit, key ed25519.PrivateKey, domain, bodyAudience string) string {
		t.Helper()
		raw, err := json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(key, append([]byte(domain), raw...))
		return `{"permit":"` + base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(sig) + `","audienceDigest":"` + bodyAudience + `"}`
	}
	claims := fixtureProviderPermit(observed)
	full := assert(reader, "POST", path+"/read", requestBody(claims, signer, "kord.schedule.content.private-viewer-read.v1\n", audience), scope, 200)
	var decoded struct {
		Schema, ScheduleID, Revision, PromptDigest, Prompt, Name, Cron, Timezone, Status string
		NextRunAt                                                                        *time.Time
	}
	if err := json.Unmarshal(full, &decoded); err != nil || decoded.Schema != "space-private-viewer-read.v1" || decoded.Prompt != prompt || decoded.PromptDigest != hash(prompt) || decoded.Revision != revision || decoded.ScheduleID != task.ID.String() || decoded.Name != task.Name || decoded.Cron != task.Cron || decoded.Timezone != task.Timezone || decoded.Status != task.Status || decoded.NextRunAt != nil {
		t.Fatal("full prompt changed across authorized read", err)
	}
	validBody := requestBody(claims, signer, viewerDomain, audience)
	assert(wrongRecipient, "POST", path+"/read", validBody, scope, 403)
	assert(crossWorkspace, "POST", path+"/read", validBody, scope, 403)
	assert(reader, "POST", path+"/read", requestBody(claims, otherSigner, viewerDomain, audience), scope, 403)
	assert(reader, "POST", path+"/read", requestBody(claims, signer, "kord.schedule.content.viewer-read.v1\n", audience), scope, 403)
	assert(reader, "POST", path+"/read", requestBody(claims, signer, viewerDomain, hash("other audience")), scope, 403)
	for _, alter := range []func(*viewerPermit){
		func(p *viewerPermit) { p.CommitEvidenceDigest = hash("wrong receipt") },
		func(p *viewerPermit) { p.PromptDigest = hash("wrong prompt") },
		func(p *viewerPermit) { p.OwnerDigest = hash("wrong owner") },
		func(p *viewerPermit) { p.ProvenanceDigest = "" },
		func(p *viewerPermit) { p.SpaceEpoch = uuid.NewString() },
		func(p *viewerPermit) { p.ProviderEpoch = uuid.NewString() },
		func(p *viewerPermit) { p.ExpiresAtMs = time.Now().Add(-time.Second).UnixMilli() },
		func(p *viewerPermit) { p.ExpiresAtMs = time.Now().Add(9 * time.Second).UnixMilli() },
	} {
		bad := fixtureProviderPermit(observed)
		alter(&bad)
		assert(reader, "POST", path+"/read", requestBody(bad, signer, viewerDomain, audience), scope, 403)
	}
	_, updated, err := management.UpdatePrivate(t.Context(), scope, task.ID, []byte(`{"prompt":"Новое точное ТЗ"}`), epoch, revision, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	stale := fixtureProviderPermit(observed)
	assert(reader, "POST", path+"/read", requestBody(stale, signer, viewerDomain, audience), scope, 403)
	o2 := observation()
	if o2.Revision != updated || o2.PromptDigest != hash("Новое точное ТЗ") || o2.CommitEvidenceDigest == observed.CommitEvidenceDigest {
		t.Fatal("current viewer observation failed to advance revision and evidence")
	}
	fixtureAdmin := stdlib.OpenDBFromPool(admin)
	defer func() { _ = fixtureAdmin.Close() }()
	provider, err := migrate.Provider(fixtureAdmin, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := viewerDB.Exec(t.Context(), "UPDATE schedules SET id=id WHERE id=$1", task.ID); err == nil {
		t.Fatal("viewer role unexpectedly rewrote protected row")
	}
	if _, err := provider.DownTo(t.Context(), 15); err != nil {
		t.Fatal(err)
	}
	assert(observer, "GET", path+"/observe", "", scope, 404)
	if _, err := provider.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	if observation() != o2 {
		t.Fatal("viewer up/down changed current data")
	}
	permit := requestBody(fixtureProviderPermit(o2), signer, viewerDomain, audience)
	assert(reader, "POST", path+"/read", permit, scope, 200)
	if _, err := management.DeletePrivate(t.Context(), scope, task.ID, epoch, updated, uuid.New()); err != nil {
		t.Fatal(err)
	}
	assert(observer, "GET", path+"/observe", "", scope, 404)
	assert(reader, "POST", path+"/read", permit, scope, 403)
}

func TestPrivateInventoryRevisionFence(t *testing.T) {
	admin := testutil.Database(t)
	storage := store.Store{Pool: privateRole(t, admin, "space_private_api", map[string]string{
		"schedules": "SELECT, INSERT, UPDATE", "private_schedule_receipts": "SELECT, INSERT", "schedule_occurrences": "SELECT, UPDATE",
	}), Catalog: testutil.Catalog{}, DefaultProfile: "default", DefaultTemplate: "sandbox"}
	const workspace, agent = "workspace:fence", "agent:fence.gen7"
	epoch := uuid.NewString()
	create := func(agentGeneration string) (store.PrivateScope, schedule.Schedule, string) {
		t.Helper()
		scope := store.PrivateScope{Workspace: workspace, Agent: agentGeneration, Binding: uuid.New()}
		row, rev, err := storage.CreatePrivate(t.Context(), scope, schedule.Input{
			Name: "Safe metadata", Prompt: "Must never appear in inventory", Cron: "0 12 * * *", Timezone: "Europe/Moscow", Status: "paused", SessionMode: "new", OwnerEmail: new("fixture@example.com"),
		}, uuid.New(), epoch)
		if err != nil {
			t.Fatal(err)
		}
		return scope, row, rev
	}
	scope, first, firstRev := create(agent)
	create(agent)
	items, cursor, generation, err := storage.ListPrivate(t.Context(), workspace, agent, epoch, 1, "", "")
	if err != nil || cursor == nil || !viewerHex(generation) || len(items) != 1 || items[0].Cron != "0 12 * * *" || items[0].Timezone != "Europe/Moscow" {
		t.Fatal(items, cursor, generation, err)
	}
	one, err := storage.GetPrivateInventoryItem(t.Context(), scope, first.ID, epoch)
	if err != nil || one.Revision != firstRev || one.Binding != scope.Binding || one.Cron != "0 12 * * *" {
		t.Fatal(one, err)
	}
	create("other:fence.gen1")
	items, last, seen, err := storage.ListPrivate(t.Context(), workspace, agent, epoch, 1, *cursor, generation)
	if err != nil || last != nil || seen != generation || len(items) != 1 {
		t.Fatal(items, last, seen, err)
	}
	create(agent)
	assertConflict := func(token, want string) {
		t.Helper()
		_, _, _, err := storage.ListPrivate(t.Context(), workspace, agent, epoch, 1, token, want)
		if problem, ok := errors.AsType[*schedule.Error](err); !ok || problem.Problem.Code != "private_inventory_changed" {
			t.Fatal("not a changed registry", err)
		}
	}
	assertConflict(*cursor, "")
	assertConflict("", generation)
	_, cursor, generation, err = storage.ListPrivate(t.Context(), workspace, agent, epoch, 1, "", "")
	if err != nil || cursor == nil {
		t.Fatal(cursor, err)
	}
	_, updated, err := storage.UpdatePrivate(t.Context(), scope, first.ID, []byte(`{"cron":"0 13 * * *"}`), epoch, firstRev, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	assertConflict(*cursor, generation)
	_, cursor, generation, err = storage.ListPrivate(t.Context(), workspace, agent, epoch, 1, "", "")
	if err != nil || cursor == nil {
		t.Fatal(cursor, err)
	}
	if _, err := storage.DeletePrivate(t.Context(), scope, first.ID, epoch, updated, uuid.New()); err != nil {
		t.Fatal(err)
	}
	assertConflict(*cursor, generation)
	items, last, _, err = storage.ListPrivate(t.Context(), workspace, agent, epoch, 2, "", "")
	if err != nil || last != nil || len(items) != 2 {
		t.Fatal(items, last, err)
	}
	for _, item := range items {
		if item.ID == first.ID {
			t.Fatal("retired row persisted in private inventory")
		}
	}
}
