//go:build integration

package httpserver

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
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
	"github.com/orpheus-agents/orpheus-space/internal/migrate"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
)

func TestPrivateRequirementsCommitContinuity(t *testing.T) {
	admin := testutil.Database(t)
	mgmt := store.Store{Pool: privateRole(t, admin, "space_private_api", map[string]string{
		"schedules": "SELECT, INSERT, UPDATE", "schedule_occurrences": "SELECT, UPDATE", "private_schedule_receipts": "SELECT, INSERT",
		"private_schedule_requirements": "SELECT, INSERT",
	}), Catalog: testutil.Catalog{}, DefaultProfile: "default", DefaultTemplate: "sandbox"}
	view := store.Store{Pool: privateRole(t, admin, store.PrivateViewerRole, map[string]string{
		"schedules":                 "SELECT (id, name, prompt, cron, timezone, status, next_run_at, owner_email, edit_revision, private_binding, private_workspace, private_agent, deleted_at), UPDATE (id)",
		"private_schedule_receipts": "SELECT", "private_schedule_requirements": "SELECT",
	})}
	if err := mgmt.CheckPrivateRequirementsRole(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := view.CheckPrivateViewerRole(t.Context()); err != nil {
		t.Fatal(err)
	}
	databaseOwner := &store.Store{Pool: admin}
	if err := databaseOwner.VerifySameDatabase(t.Context(), &mgmt); err != nil {
		t.Fatal("distinct runtime roles on the same schema", err)
	}
	if err := databaseOwner.VerifySameDatabase(t.Context(), &view); err != nil {
		t.Fatal("viewer role on the same schema", err)
	}
	other := &store.Store{Pool: testutil.Database(t)}
	if err := databaseOwner.VerifySameDatabase(t.Context(), other); err == nil {
		t.Fatal("different schema accepted as the private database")
	}
	spaceEpoch, providerEpoch := uuid.NewString(), uuid.NewString()
	scope := store.PrivateScope{Workspace: uuid.NewString(), Agent: "tested.agent.gen4", Binding: uuid.New()}
	serverKey, serverCert := privateCert(t, x509.ExtKeyUsageServerAuth, 600)
	writerKey, writerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 601)
	editorKey, editorCert := privateCert(t, x509.ExtKeyUsageClientAuth, 602)
	observerKey, observerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 603)
	readerKey, readerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 604)
	spki := func(c *x509.Certificate) string { return requirementsHash(c.RawSubjectPublicKeyInfo) }
	public, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	managementPins := `{"` + spki(writerCert) + `":"` + scope.Workspace + `","` + spki(editorCert) + `":"` + scope.Workspace + `"}`
	signersJSON := `{"` + scope.Workspace + `":{"epoch":"` + providerEpoch + `","publicKey":"` + hex.EncodeToString(public) + `"}}`
	signers, err := ParsePrivateRequirementsSigners(signersJSON)
	if err != nil {
		t.Fatal(err)
	}
	managementTLS, err := PrivateTLS(serverKey, managementPins)
	if err != nil {
		t.Fatal(err)
	}
	management := httptest.NewUnstartedServer(PrivateHandlerWithRequirements(&mgmt, spaceEpoch, managementTLS, nil, signers))
	management.TLS = managementTLS.TLS
	management.StartTLS()
	t.Cleanup(management.Close)
	const recipient = "work.cabinet.fixture"
	viewerJSON := `{"peers":{"` + spki(observerCert) + `":{"role":"observer","workspaceId":"` + scope.Workspace + `","recipient":""},"` + spki(readerCert) + `":{"role":"reader","workspaceId":"` + scope.Workspace + `","recipient":"` + recipient + `"}},"providers":` + signersJSON + `}`
	viewerTLS, err := PrivateViewerTLS(serverKey, viewerJSON, managementPins)
	if err != nil {
		t.Fatal(err)
	}
	viewer := httptest.NewUnstartedServer(PrivateViewerHandler(&view, spaceEpoch, viewerTLS))
	viewer.TLS = viewerTLS.TLS
	viewer.StartTLS()
	t.Cleanup(viewer.Close)
	roots := x509.NewCertPool()
	roots.AddCert(serverCert)
	clientFor := func(key tls.Certificate) *http.Client {
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{key}}}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 4 * time.Second}
	}
	writer, editor, observer, reader := clientFor(writerKey), clientFor(editorKey), clientFor(observerKey), clientFor(readerKey)
	request := func(client *http.Client, host, method, path, key, revision, contentType string, body []byte, want int) ([]byte, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, host+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"Schedule-Workspace": scope.Workspace, "Schedule-Agent": scope.Agent, "Schedule-Binding": scope.Binding.String(), "Schedule-Revision": revision, "If-Schedule-Revision": revision, "Idempotency-Key": key, "Content-Type": contentType} {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		out, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = out.Body.Close() }()
		raw, err := io.ReadAll(out.Body)
		if err != nil || out.StatusCode != want || out.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d, want %d: %s (%v)", method, path, out.StatusCode, want, raw, err)
		}
		return raw, out.Header.Get("Schedule-Revision")
	}
	var aead cipher.AEAD
	b, err := aes.NewCipher(make([]byte, 32)) // Disposable independent fixture key.
	if err != nil {
		t.Fatal(err)
	}
	aead, err = cipher.NewGCM(b)
	if err != nil {
		t.Fatal(err)
	}
	frame := func(claims privateRequirementsClaims, body []byte) ([]byte, string) {
		t.Helper()
		m, err := json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		nonce := make([]byte, aead.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			t.Fatal(err)
		}
		encrypted := aead.Seal(nonce, nonce, []byte(`{"synthetic_scope":"never sent in clear"}`), append([]byte(privateRequirementsDomain), m...))
		encoded := base64.RawURLEncoding.EncodeToString(m) + "." + base64.RawURLEncoding.EncodeToString(encrypted)
		token := encoded + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(signer, []byte(privateRequirementsDomain+encoded)))
		prefix := binary.BigEndian.AppendUint32(nil, uint32(len(token)))
		return append(append(prefix, token...), body...), token
	}
	hash := func(value string) string { return requirementsHash([]byte(value)) }
	const bin = "application/octet-stream"
	const jsonContent = "application/json"
	const owner = "fixture@example.com"
	const prompt = "  Начальная инструкция · 世界 🌊\n"
	body, err := json.Marshal(map[string]string{"name": "Test", "prompt": prompt, "cron": "* * * * *", "timezone": "UTC", "owner_email": owner})
	if err != nil {
		t.Fatal(err)
	}
	makeClaims := func(op string, key string, body []byte, resultPrompt, peer string) privateRequirementsClaims {
		return privateRequirementsClaims{Schema: "space-private-requirements-attachment.v1", Action: op, WorkspaceID: scope.Workspace, AgentGeneration: scope.Agent, SpaceBindingID: scope.Binding.String(), OperationID: key, SpaceEpoch: spaceEpoch, ProviderEpoch: providerEpoch, BodyDigest: requirementsHash(body), PromptDigest: hash(resultPrompt), OwnerDigest: hash(owner), WriterSPKISHA256: peer, ExpiresAtMs: time.Now().Add(8 * time.Second).UnixMilli()}
	}
	// A pre-existing private row keeps its legacy behavior, but even an
	// enrolled workspace cannot claim a current trusted attachment for it.
	protectedScope := scope
	scope.Binding = uuid.New()
	legacy, legacyRevision, err := mgmt.CreatePrivate(t.Context(), scope, schedule.Input{
		Name: "Existing unattached schedule", Prompt: prompt, Cron: "* * * * *", Timezone: "UTC", Status: "paused", SessionMode: "new", OwnerEmail: new(owner),
	}, uuid.New(), spaceEpoch)
	if err != nil {
		t.Fatal(err)
	}
	request(observer, viewer.URL, "GET", viewerPath+legacy.ID.String()+"/requirements", "", "", "", nil, 404)
	oldPatch := []byte(`{"name":"Ordinary legacy edit"}`)
	oldKey := uuid.NewString()
	oldClaims := makeClaims("edit", oldKey, oldPatch, prompt, spki(writerCert))
	oldClaims.ScheduleID, oldClaims.PriorRevision, oldClaims.PriorRequirementsDigest = new(legacy.ID.String()), &legacyRevision, new(hash("guessed prior"))
	oldFrame, _ := frame(oldClaims, oldPatch)
	request(writer, management.URL, "PATCH", privateRequirementsPath+"/"+legacy.ID.String(), oldKey, legacyRevision, bin, oldFrame, 403)
	request(writer, management.URL, "PATCH", privatePath+"/"+legacy.ID.String(), oldKey, legacyRevision, jsonContent, oldPatch, 200)
	scope = protectedScope
	createID := uuid.NewString()
	create := makeClaims("create", createID, body, prompt, spki(writerCert))
	framed, receipt := frame(create, body)
	request(writer, management.URL, "POST", privatePath, createID, "", jsonContent, body, 403)
	request(editor, management.URL, "POST", privateRequirementsPath, createID, "", bin, framed, 403)
	bad := create
	bad.BodyDigest = hash("different bytes")
	badFrame, _ := frame(bad, body)
	request(writer, management.URL, "POST", privateRequirementsPath, createID, "", bin, badFrame, 403)
	reply, revision := request(writer, management.URL, "POST", privateRequirementsPath, createID, "", bin, framed, 201)
	row := readTask(t, reply)
	if row.Prompt != prompt || row.Status != "paused" || revision == "" {
		t.Fatal("wrong created private card")
	}
	_, replayed := request(writer, management.URL, "POST", privateRequirementsPath, createID, "", bin, framed, 201)
	if replayed != revision {
		t.Fatal("replay changed committed revision")
	}
	otherFrame, _ := frame(create, body)
	request(writer, management.URL, "POST", privateRequirementsPath, createID, "", bin, otherFrame, 409)
	viewPath := viewerPath + row.ID.String()
	observerGet := func(path string) []byte {
		t.Helper()
		raw, _ := request(observer, viewer.URL, "GET", viewPath+path, "", "", "", nil, 200)
		return raw
	}
	currentRequirements := func() store.PrivateRequirementsObservation {
		t.Helper()
		var state store.PrivateRequirementsObservation
		raw := observerGet("/requirements")
		if err := json.Unmarshal(raw, &state); err != nil || bytes.Contains(raw, []byte("never sent in clear")) || bytes.Contains(raw, []byte(prompt)) {
			t.Fatal("requirements observation leaked clear body", err)
		}
		return state
	}
	initial := currentRequirements()
	if initial.Revision != revision || initial.OpaqueReceipt != receipt || initial.RequirementsDigest != hash(receipt) {
		t.Fatal("not the exact committed requirement")
	}
	request(reader, viewer.URL, "GET", viewPath+"/requirements", "", "", "", nil, 403)
	request(writer, management.URL, "PATCH", privatePath+"/"+row.ID.String(), uuid.NewString(), revision, jsonContent, []byte(`{"name":"unauthenticated replacement"}`), 409)
	for _, q := range []string{"UPDATE schedules SET prompt='legacy writer' WHERE id=$1", "UPDATE schedules SET private_requirements_revision=NULL WHERE id=$1"} {
		if _, err := mgmt.Pool.Exec(t.Context(), q, row.ID); err == nil {
			t.Fatal("database allowed requirements stripping", q)
		}
	}
	const updatedPrompt = "  Новый текст. e\u0301 🦀\n"
	patch, err := json.Marshal(map[string]string{"prompt": updatedPrompt, "model": "provider/approved.fixture"})
	if err != nil {
		t.Fatal(err)
	}
	editKey := uuid.NewString()
	edit := makeClaims("edit", editKey, patch, updatedPrompt, spki(editorCert))
	edit.ScheduleID, edit.PriorRevision, edit.PriorRequirementsDigest = new(row.ID.String()), &revision, new(initial.RequirementsDigest)
	wrongPrior := edit
	wrongPrior.PriorRequirementsDigest = new(hash("different prior"))
	badFrame, _ = frame(wrongPrior, patch)
	editPath := privateRequirementsPath + "/" + row.ID.String()
	request(editor, management.URL, "PATCH", editPath, editKey, revision, bin, badFrame, 403)
	wrongResult := edit
	wrongResult.PromptDigest = hash("not the stored prompt")
	badFrame, _ = frame(wrongResult, patch)
	request(editor, management.URL, "PATCH", editPath, editKey, revision, bin, badFrame, 403)
	if currentRequirements() != initial {
		t.Fatal("denied edit changed the private receipt")
	}
	framed, receipt = frame(edit, patch)
	edited, updated := request(editor, management.URL, "PATCH", editPath, editKey, revision, bin, framed, 200)
	if s := readTask(t, edited); s.Prompt != updatedPrompt || s.OwnerEmail == nil || *s.OwnerEmail != owner || s.Model == nil || *s.Model != "provider/approved.fixture" {
		t.Fatal("valid editor did not preserve the exact immutable binding")
	}
	latest := currentRequirements()
	if latest.Revision != updated || latest.OpaqueReceipt != receipt || latest.RequirementsDigest != hash(receipt) || latest.CommitEvidenceDigest == initial.CommitEvidenceDigest {
		t.Fatal("attachment not advanced atomically")
	}
	stale := edit
	stale.OperationID = uuid.NewString()
	staleFrame, _ := frame(stale, patch)
	request(editor, management.URL, "PATCH", editPath, stale.OperationID, revision, bin, staleFrame, 412)
	var state store.PrivateViewerObservation
	if err := json.Unmarshal(observerGet("/observe"), &state); err != nil || state.CommitEvidenceDigest != latest.CommitEvidenceDigest {
		t.Fatal(state, err)
	}
	permit := viewerPermit{Schema: "space-private-viewer-read-permit.v1", Action: "viewer_read", WorkspaceID: state.WorkspaceID, AgentGeneration: state.AgentGeneration,
		SpaceBindingID: state.SpaceBindingID.String(), ScheduleID: state.ScheduleID.String(), Revision: state.Revision, PromptDigest: state.PromptDigest, OwnerDigest: state.OwnerDigest,
		SpaceEpoch: spaceEpoch, CommitEvidenceDigest: state.CommitEvidenceDigest, BindingID: uuid.NewString(), ProviderEpoch: providerEpoch, ProvenanceDigest: latest.RequirementsDigest,
		OperationID: uuid.NewString(), ViewerSubject: "verified workspace admin fixture", AccountEpoch: hash("account"), Recipient: recipient, AudienceDigest: hash("audience"), ViewerProofDigest: hash("work-proof"), ExpiresAtMs: time.Now().Add(4 * time.Second).UnixMilli()}
	claims, err := json.Marshal(permit)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(claims) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(signer, append([]byte(viewerDomain), claims...)))
	readBody := []byte(fmt.Sprintf(`{"permit":%q,"audienceDigest":%q}`, encoded, permit.AudienceDigest))
	complete, _ := request(reader, viewer.URL, "POST", viewPath+"/read", "", "", jsonContent, readBody, 200)
	var card struct{ Prompt string }
	if err := json.Unmarshal(complete, &card); err != nil || card.Prompt != updatedPrompt || strings.Contains(string(complete), receipt) {
		t.Fatal("exact prompt or requirements exclusion failed", err)
	}
	db := stdlib.OpenDBFromPool(admin)
	defer func() { _ = db.Close() }()
	migration, err := migrate.Provider(db, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migration.DownTo(t.Context(), 17); err == nil {
		t.Fatal("rollback would remove attached requirements")
	}
}
