//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/config"
	"github.com/orpheus-agents/orpheus-space/internal/core"
	"github.com/orpheus-agents/orpheus-space/internal/migrate"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
	"github.com/orpheus-agents/orpheus-space/internal/worker"
	coreapi "github.com/orpheus-agents/orpheus/client"
)

func privateCert(t *testing.T, usage x509.ExtKeyUsage, serial int64) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	pk, sk, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	base := x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	raw, err := x509.CreateCertificate(rand.Reader, &base, &base, pk, sk)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: sk, Leaf: cert}, cert
}

func privateRole(t *testing.T, admin *pgxpool.Pool, name string, grants map[string]string) *pgxpool.Pool {
	t.Helper()
	var schema string
	if err := admin.QueryRow(t.Context(), "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	role, namespace := pgx.Identifier{name}.Sanitize(), pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE ROLE "+role+" LOGIN PASSWORD 'local-private-fixture'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "REASSIGN OWNED BY "+role+" TO CURRENT_USER; DROP OWNED BY "+role+"; DROP ROLE "+role); err != nil {
			t.Error(err)
		}
	})
	if _, err := admin.Exec(t.Context(), "GRANT USAGE ON SCHEMA "+namespace+" TO "+role+"; GRANT USAGE ON ALL SEQUENCES IN SCHEMA "+namespace+" TO "+role); err != nil {
		t.Fatal(err)
	}
	for table, permission := range grants {
		qualified := pgx.Identifier{schema, table}.Sanitize()
		if _, err := admin.Exec(t.Context(), "GRANT "+permission+" ON "+qualified+" TO "+role); err != nil {
			t.Fatal(err)
		}
	}
	cfg := admin.Config()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = name, "local-private-fixture"
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

type privateFixtureReader struct{ testutil.Catalog }

func (privateFixtureReader) Run(context.Context, uuid.UUID, uuid.UUID) (coreapi.Run, error) {
	return coreapi.Run{Status: "completed"}, nil
}

func TestPrivateGatewayRollout(t *testing.T) {
	_, s, login := accessFixture(t)
	epoch := uuid.NewString()
	s.Config.RevisionEpoch = epoch
	public, err := Handler(s)
	if err != nil {
		t.Fatal(err)
	}
	admin := s.Store.Pool
	apiDB := privateRole(t, admin, "space_private_api", map[string]string{"schedules": "SELECT, INSERT, UPDATE", "schedule_occurrences": "SELECT, UPDATE", "private_schedule_receipts": "SELECT, INSERT"})
	readerDB := privateRole(t, admin, store.PrivateReceiptReaderRole, map[string]string{"schedules": "SELECT", "private_schedule_receipts": "SELECT", "schedule_occurrences": "SELECT (id,schedule_id,scheduled_at,state,session_id,run_id,private_revision,request_key,fingerprint)"})
	var readerSchema string
	if err := admin.QueryRow(t.Context(), "SELECT current_schema()").Scan(&readerSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), "REVOKE ALL ON ALL SEQUENCES IN SCHEMA "+pgx.Identifier{readerSchema}.Sanitize()+" FROM space_private_receipt_reader"); err != nil {
		t.Fatal(err)
	}
	legacyDB := privateRole(t, admin, "space_test_legacy_"+strings.ReplaceAll(uuid.NewString(), "-", ""), map[string]string{"schedules": "SELECT, INSERT, UPDATE, DELETE", "schedule_occurrences": "SELECT, INSERT, UPDATE, DELETE"})
	workerDB := privateRole(t, admin, "space_private_worker", map[string]string{"schedules": "SELECT, UPDATE", "schedule_occurrences": "SELECT, INSERT, UPDATE"})
	now := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	var clock atomic.Pointer[time.Time]
	clock.Store(&now)
	storage := &store.Store{Pool: apiDB, Catalog: s.Store.Catalog, DefaultProfile: "default", DefaultTemplate: "sandbox", Now: func() time.Time { return *clock.Load() }, PrivateExecution: true}
	readerStore := &store.Store{Pool: readerDB, Catalog: s.Store.Catalog, DefaultProfile: "default", DefaultTemplate: "sandbox", Now: storage.Now}
	if err := store.SameReceiptDatabase(t.Context(), storage, readerStore); err != nil {
		t.Fatal("same database rejected", err)
	}
	identity, err := store.ReceiptIdentity(t.Context(), storage.Pool)
	if err != nil {
		t.Fatal(err)
	}
	checkedConfig := readerDB.Config()
	var acquisitions atomic.Int64
	guard := store.ReceiptReaderAcquireGuard(identity)
	checkedConfig.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		acquisitions.Add(1)
		return guard(ctx, conn)
	}
	checkedPool, err := pgxpool.NewWithConfig(t.Context(), checkedConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(checkedPool.Close)
	for range 2 {
		var value int
		if err := checkedPool.QueryRow(t.Context(), "SELECT 1").Scan(&value); err != nil || value != 1 {
			t.Fatal("valid reader acquire rejected", err)
		}
	}
	if acquisitions.Load() < 2 {
		t.Fatal("reader connection was not rechecked on every acquire")
	}
	wrongConfig := readerDB.Config()
	wrongConfig.ConnConfig.RuntimeParams["search_path"] = "pg_catalog"
	wrongConfig.PrepareConn = guard
	wrongPool, err := pgxpool.NewWithConfig(t.Context(), wrongConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wrongPool.Close)
	deadline, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	var wrong int
	if err := wrongPool.QueryRow(deadline, "SELECT 1").Scan(&wrong); err == nil {
		t.Fatal("pool acquired a connection to a different schema")
	}
	otherDBConfig := admin.Config()
	otherDBConfig.ConnConfig.Database = "postgres"
	if admin.Config().ConnConfig.Database == "postgres" {
		otherDBConfig.ConnConfig.Database = "template1"
	}
	otherDB, err := pgxpool.NewWithConfig(t.Context(), otherDBConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(otherDB.Close)
	if err := store.SameReceiptDatabase(t.Context(), storage, &store.Store{Pool: otherDB}); err == nil {
		t.Fatal("different database accepted")
	}
	otherSchemaConfig := admin.Config()
	otherSchemaConfig.ConnConfig.RuntimeParams["search_path"] = "pg_catalog"
	otherSchemaDB, err := pgxpool.NewWithConfig(t.Context(), otherSchemaConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(otherSchemaDB.Close)
	if err := store.SameReceiptDatabase(t.Context(), storage, &store.Store{Pool: otherSchemaDB}); err == nil {
		t.Fatal("different schema accepted")
	}
	viewName := pgx.Identifier{readerSchema, "private_receipt_reader_occurrence_digests"}.Sanitize()
	schemaName := pgx.Identifier{readerSchema}.Sanitize()
	apiRole := pgx.Identifier{"space_private_api"}.Sanitize()
	readerRole := pgx.Identifier{store.PrivateReceiptReaderRole}.Sanitize()
	if err := readerStore.CheckPrivateReceiptReaderRole(t.Context()); err == nil {
		t.Fatal("receipt reader accepted without the operator-owned digest view")
	}
	for _, statement := range []string{
		"GRANT CREATE ON SCHEMA " + schemaName + " TO " + apiRole,
		"ALTER VIEW " + viewName + " OWNER TO " + apiRole,
		"REVOKE CREATE ON SCHEMA " + schemaName + " FROM " + apiRole,
		"GRANT SELECT ON " + viewName + " TO " + readerRole,
	} {
		if _, err := admin.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := readerStore.CheckPrivateReceiptReaderRole(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := readerDB.Exec(t.Context(), "UPDATE schedules SET name=name"); err == nil {
		t.Fatal("receipt reader database role can update schedules")
	}
	if _, err := readerDB.Exec(t.Context(), "SELECT nextval('private_schedule_sequence')"); err == nil {
		t.Fatal("receipt reader database role can advance sequences")
	}
	if _, err := readerDB.Exec(t.Context(), "SELECT request_body FROM schedule_occurrences"); err == nil {
		t.Fatal("receipt reader database role can read request bodies")
	}
	if _, err := admin.Exec(t.Context(), "GRANT SELECT (request_body) ON schedule_occurrences TO space_private_receipt_reader"); err != nil {
		t.Fatal(err)
	}
	if err := readerStore.CheckPrivateReceiptReaderRole(t.Context()); err == nil {
		t.Fatal("reader role accepted request body access")
	}
	if _, err := admin.Exec(t.Context(), "REVOKE SELECT (request_body) ON schedule_occurrences FROM space_private_receipt_reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), "GRANT USAGE ON SEQUENCE private_schedule_sequence TO space_private_receipt_reader"); err != nil {
		t.Fatal(err)
	}
	if err := readerStore.CheckPrivateReceiptReaderRole(t.Context()); err == nil {
		t.Fatal("reader role accepted sequence usage")
	}
	if _, err := admin.Exec(t.Context(), "REVOKE ALL ON SEQUENCE private_schedule_sequence FROM space_private_receipt_reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), "GRANT UPDATE ON schedule_occurrences TO space_private_receipt_reader"); err != nil {
		t.Fatal(err)
	}
	if err := readerStore.CheckPrivateReceiptReaderRole(t.Context()); err == nil {
		t.Fatal("reader role accepted occurrence mutation")
	}
	if _, err := admin.Exec(t.Context(), "REVOKE UPDATE ON schedule_occurrences FROM space_private_receipt_reader"); err != nil {
		t.Fatal(err)
	}
	expectReaderRejected := func(label, apply, revert string) {
		t.Helper()
		if _, err := admin.Exec(t.Context(), apply); err != nil {
			t.Fatal(label, err)
		}
		defer func() {
			if _, err := admin.Exec(context.Background(), revert); err != nil {
				t.Error(label, err)
			}
		}()
		if err := readerStore.CheckPrivateReceiptReaderRole(t.Context()); err == nil {
			t.Fatalf("receipt reader accepted %s", label)
		}
	}
	expectReaderRejected("digest view update", "GRANT UPDATE ON "+viewName+" TO "+readerRole, "REVOKE UPDATE ON "+viewName+" FROM "+readerRole)
	expectReaderRejected("digest view public grant", "GRANT SELECT ON "+viewName+" TO PUBLIC", "REVOKE SELECT ON "+viewName+" FROM PUBLIC")
	expectReaderRejected("digest view barrier", "ALTER VIEW "+viewName+" SET (security_barrier=false)", "ALTER VIEW "+viewName+" SET (security_barrier=true)")
	expectReaderRejected("digest view columns", "ALTER VIEW "+viewName+" RENAME COLUMN request_body_sha256 TO request_body_value", "ALTER VIEW "+viewName+" RENAME COLUMN request_body_value TO request_body_sha256")
	originalDigestView := "CREATE OR REPLACE VIEW " + viewName + " WITH (security_barrier=true) AS SELECT o.id, o.schedule_id, pg_catalog.encode(pg_catalog.sha256(o.request_body),'hex') AS request_body_sha256 FROM schedule_occurrences o JOIN schedules s ON s.id = o.schedule_id WHERE s.private_binding IS NOT NULL AND s.deleted_at IS NULL"
	// Changes the value without removing any of the old definition substrings.
	alteredDigestView := strings.Replace(originalDigestView, "'hex') AS", "'hex') || '0'::text AS", 1)
	if err := storage.CheckRole(t.Context(), "space_private_api"); err != nil {
		t.Fatal(err)
	}
	legacy := &store.Store{Pool: legacyDB, Catalog: s.Store.Catalog, DefaultProfile: "default", DefaultTemplate: "sandbox", Now: storage.Now}
	if err := legacy.CheckRole(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.CheckRole(t.Context(), ""); err == nil {
		t.Fatal("privileged DB session accepted as fenced legacy role")
	}
	wrk := &store.Store{Pool: workerDB, PrivateExecution: true, PrivateEpoch: epoch}
	if err := wrk.CheckRole(t.Context(), "space_private_worker"); err != nil {
		t.Fatal(err)
	}
	serverKey, serverCert := privateCert(t, x509.ExtKeyUsageServerAuth, 1)
	gatewayKey, gatewayCert := privateCert(t, x509.ExtKeyUsageClientAuth, 2)
	foreignKey, _ := privateCert(t, x509.ExtKeyUsageClientAuth, 3)
	otherKey, otherCert := privateCert(t, x509.ExtKeyUsageClientAuth, 4)
	readerKey, readerCert := privateCert(t, x509.ExtKeyUsageClientAuth, 5)
	readerPin := sha256.Sum256(readerCert.RawSubjectPublicKeyInfo)
	otherPin := sha256.Sum256(otherCert.RawSubjectPublicKeyInfo)
	pin := sha256.Sum256(gatewayCert.RawSubjectPublicKeyInfo)
	workspace := uuid.NewString()
	tlsServer, err := PrivateTLSWithReaders(serverKey, `{"`+hex.EncodeToString(pin[:])+`":"`+workspace+`","`+hex.EncodeToString(otherPin[:])+`":"workspace:b"}`, `{"`+hex.EncodeToString(readerPin[:])+`":"`+workspace+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	private := PrivateHandlerWithReader(storage, readerStore, epoch, tlsServer, privateFixtureReader{})
	server := httptest.NewUnstartedServer(private)
	server.TLS = tlsServer.TLS
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(serverCert)
	client := func(key tls.Certificate, version uint16) *http.Client {
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: version, MaxVersion: version, Certificates: []tls.Certificate{key}}}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 5 * time.Second}
	}
	gateway := client(gatewayKey, tls.VersionTLS13)
	reader := client(readerKey, tls.VersionTLS13)
	otherGateway := client(otherKey, tls.VersionTLS13)
	for _, refused := range []*http.Client{client(foreignKey, tls.VersionTLS13), client(gatewayKey, tls.VersionTLS12)} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+privatePath, bytes.NewBufferString("must not be handled"))
		if err != nil {
			t.Fatal(err)
		}
		if r, err := refused.Do(req); err == nil {
			_ = r.Body.Close()
			t.Fatalf("TLS rejected peer unexpectedly received HTTP %d", r.StatusCode)
		}
	}
	binding, createKey := uuid.NewString(), uuid.NewString()
	agent := "agent:a.gen3"
	callWith := func(gateway *http.Client, method, suffix, body, key, revision, ws, ak, bind string) (int, []byte, string, error) {
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+privatePath+suffix, strings.NewReader(body))
		if err != nil {
			return 0, nil, "", err
		}
		for k, v := range map[string]string{"Content-Type": "application/json", "Schedule-Workspace": ws, "Schedule-Agent": ak, "Schedule-Binding": bind, "Idempotency-Key": key, "If-Schedule-Revision": revision} {
			if v != "" {
				req.Header.Set(k, v)
			}
		}
		r, err := gateway.Do(req)
		if err != nil {
			return 0, nil, "", err
		}
		defer func() { _ = r.Body.Close() }()
		out, err := io.ReadAll(r.Body)
		return r.StatusCode, out, r.Header.Get("Schedule-Revision"), err
	}
	call := func(method, suffix, body, key, revision, ws, ak, bind string) (int, []byte, string, error) {
		return callWith(gateway, method, suffix, body, key, revision, ws, ak, bind)
	}
	type privateAssertion func(method, suffix, body, key, revision, ws, ak, bind string, status int) ([]byte, string)
	assertFor := func(t *testing.T) privateAssertion {
		return func(method, suffix, body, key, revision, ws, ak, bind string, status int) ([]byte, string) {
			t.Helper()
			code, out, rev, err := call(method, suffix, body, key, revision, ws, ak, bind)
			if err != nil || code != status {
				t.Fatalf("%s %s got %d: %s (%v); want %d", method, suffix, code, out, err, status)
			}
			return out, rev
		}
	}
	assert := assertFor(t)
	plain := httptest.NewRecorder()
	private.ServeHTTP(plain, httptest.NewRequest(http.MethodPost, privatePath, strings.NewReader("broken")))
	if plain.Code != 401 {
		t.Fatal("private mux accepted unencrypted HTTP", plain.Code)
	}
	bearer := map[string]string{"Authorization": "Bearer key"}
	request(t, public, "POST", privatePath, "{}", bearer, 404)
	in := schedule.Input{Name: "Public before private", Prompt: "public", Cron: "* * * * *", Timezone: "UTC", Status: "active", SessionMode: "new"}
	legacyTask, err := legacy.Create(t.Context(), access.Principal{ManageAll: true}, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.Store.List(t.Context(), store.Filter{}, 1, "")
	if err != nil || before.NextCursor != nil {
		t.Fatal(before, err)
	}
	prompt := "  Привет, 世界 🌊\n" + strings.Repeat("é", 12000) + "\n"
	create := func(prompt string) string {
		b, err := json.Marshal(schedule.Input{Name: "Private cron", Prompt: prompt, Cron: "* * * * *", Timezone: "UTC", Status: "paused", SessionMode: "new", OwnerEmail: new("Owner@example.com"), Services: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const initialModel, editedModel = "existing-model.fixture", "provider/edited-model.fixture"
	primary := strings.Replace(create(prompt), `"model":null`, `"model":"  `+initialModel+`  "`, 1)
	assert("POST", "", strings.Replace(create("PLACEHOLDER"), "PLACEHOLDER", `\ud800`, 1), createKey, "", workspace, agent, binding, 422)
	assert("POST", "", strings.Replace(create("bad"), `"name":`, `"actor":"model", "name":`, 1), createKey, "", workspace, agent, binding, 422)
	for _, invalid := range []string{`"model":" "`, `"model":42`, `"model":"a\u0000b"`} {
		assert("POST", "", strings.Replace(create("bad"), `"model":null`, invalid, 1), createKey, "", workspace, agent, binding, 422)
	}
	body, initial := assert("POST", "", primary, createKey, "", workspace, agent, binding, 201)
	row := readTask(t, body)
	if row.Prompt != prompt || row.URL != nil || row.Status != "paused" || row.NextRunAt != nil || row.OwnerEmail == nil || *row.OwnerEmail != "owner@example.com" || initial == "" || row.Model == nil || *row.Model != initialModel {
		t.Fatal("invalid private create", row.ID, initial)
	}
	path := "/" + row.ID.String()
	for _, check := range []struct {
		method, suffix, ws, ak, bind, body, key string
		want                                    int
	}{
		{"POST", "/create-receipt", workspace, agent, binding, primary, createKey, 200},
		{"GET", path, workspace, agent, binding, "", "", 200},
		{"POST", "", workspace, agent, binding, primary, createKey, 403},
		{"PATCH", path, workspace, agent, binding, `{"name":"changed"}`, createKey, 403},
		{"DELETE", path, workspace, agent, binding, "", "", 403},
		{"GET", "", workspace, agent, binding, "", "", 403},
		{"GET", path + "/occurrences", workspace, agent, binding, "", "", 403},
		{"GET", path, "workspace:b", agent, binding, "", "", 403},
		{"GET", path, workspace, "other-agent", binding, "", "", 404},
		{"GET", path, workspace, agent, uuid.NewString(), "", "", 404},
	} {
		code, _, _, err := callWith(reader, check.method, check.suffix, check.body, check.key, initial, check.ws, check.ak, check.bind)
		if err != nil || code != check.want {
			t.Fatalf("receipt reader %s %s got %d (%v); want %d", check.method, check.suffix, code, err, check.want)
		}
	}
	if code, capability, _, err := callWith(reader, "GET", "/receipt-reader-capabilities", "", "", "", workspace, agent, binding); err != nil || code != 200 ||
		string(capability) != `{"schema":"space-private-receipt-reader.v3","writable":false,"occurrence":"exact-v2"}` {
		t.Fatal("receipt reader did not advertise the exact capability", code, string(capability), err)
	}
	if code, _, _, err := call("GET", "/receipt-reader-capabilities", "", "", "", workspace, agent, binding); err != nil || code != 404 {
		t.Fatal("writer certificate falsely advertised the read-only reader role", code, err)
	}
	body, replay := assert("POST", "", primary, createKey, "", workspace, agent, binding, 201)
	if readTask(t, body).ID != row.ID || replay != initial {
		t.Fatal("incorrect create replay")
	}
	body, _ = assert("GET", "/create-receipt", "", createKey, "", workspace, agent, binding, 200)
	if !bytes.Contains(body, []byte(initial)) || !bytes.Contains(body, []byte(row.ID.String())) || bytes.Contains(body, []byte("prompt")) {
		t.Fatal(string(body))
	}
	verified, _ := assert("POST", "/create-receipt", primary, createKey, "", workspace, agent, binding, 200)
	if !bytes.Contains(verified, []byte(`"status":"applied"`)) || !bytes.Contains(verified, []byte(row.ID.String())) || bytes.Contains(verified, []byte("prompt")) {
		t.Fatal("same input was not confirmed", string(verified))
	}
	equivalent := strings.Replace(primary, "Private cron", "  Private cron  ", 1)
	equivalent = strings.Replace(equivalent, "Owner@example.com", "owner@example.com", 1)
	verified, _ = assert("POST", "/create-receipt", equivalent, createKey, "", workspace, agent, binding, 200)
	if !bytes.Contains(verified, []byte(`"status":"applied"`)) {
		t.Fatal("equivalent normalized input was not confirmed", string(verified))
	}
	inputDefaults := schedule.Defaults()
	inputDefaults.Status = "paused"
	verifiedInput, err := schedule.Patch(inputDefaults, []byte(primary))
	if err != nil {
		t.Fatal(err)
	}
	scope := store.PrivateScope{Workspace: workspace, Agent: agent, Binding: uuid.MustParse(binding)}
	verificationStore := *storage
	verificationStore.Now = func() time.Time { return now.Add(24 * time.Hour) }
	if receipt, err := verificationStore.VerifyPrivateCreateReceipt(t.Context(), scope, uuid.MustParse(createKey), epoch, verifiedInput); err != nil || receipt == nil {
		t.Fatal("time alone changed normalized input", receipt, err)
	}
	verificationStore.DefaultProfile = "changed-profile"
	if receipt, err := verificationStore.VerifyPrivateCreateReceipt(t.Context(), scope, uuid.MustParse(createKey), epoch, verifiedInput); err != nil || receipt != nil {
		t.Fatal("changed default profile must not confirm the prior input", receipt, err)
	}
	different := strings.Replace(primary, "Private cron", "Different cron", 1)
	unknown, _ := assert("POST", "/create-receipt", different, createKey, "", workspace, agent, binding, 200)
	if !bytes.Contains(unknown, []byte(`"status":"unknown"`)) || bytes.Contains(unknown, []byte(row.ID.String())) {
		t.Fatal("different input must not match", string(unknown))
	}
	missingKey := uuid.NewString()
	unknown, _ = assert("POST", "/create-receipt", primary, missingKey, "", workspace, agent, binding, 200)
	if !bytes.Contains(unknown, []byte(`"status":"unknown"`)) {
		t.Fatal("missing receipt must stay unknown", string(unknown))
	}
	assert("POST", "/create-receipt", primary, createKey, "", "workspace:b", agent, binding, 403)
	// This endpoint must not create even when the key is unknown.
	body, _ = assert("GET", "/create-receipt", "", missingKey, "", workspace, agent, binding, 200)
	if !bytes.Contains(body, []byte(`"status":"unknown"`)) {
		t.Fatal("verification created a receipt", string(body))
	}
	assert("GET", path, "", "", "", "workspace:b", agent, binding, 403)
	assert("PATCH", path, `{"model":"forged-model"}`, uuid.NewString(), initial, "workspace:b", agent, binding, 403)
	assert("GET", "/create-receipt", "", createKey, "", "workspace:b", agent, binding, 403)
	for _, pair := range [][2]string{{workspace, "agent:a.gen4"}} {
		assert("GET", path, "", "", "", pair[0], pair[1], binding, 404)
		assert("PATCH", path, `{"model":"forged-model"}`, uuid.NewString(), initial, pair[0], pair[1], binding, 404)
		unknown, _ := assert("GET", "/create-receipt", "", createKey, "", pair[0], pair[1], binding, 200)
		if !strings.Contains(string(unknown), `"status":"unknown"`) {
			t.Fatal(string(unknown))
		}
	}
	assert("GET", path, "", "", "", workspace, agent, uuid.NewString(), 404)
	// Two gateway-authorized editors share the binding, not the creator email.
	// Space does not accept a human actor claim, nor may an edit transfer ownership.
	assert("PATCH", path, `{"owner_email":"new@example.com"}`, uuid.NewString(), initial, workspace, agent, binding, 422)
	for _, invalid := range []string{`{"model":"   "}`, `{"model": {"profile":"other"}}`, `{"model":"a\u0000b"}`, `{"model":"provider/model","profile":"other"}`, `{"model":"provider/model","actor":"model"}`} {
		assert("PATCH", path, invalid, uuid.NewString(), initial, workspace, agent, binding, 422)
	}
	keys := [2]string{uuid.NewString(), uuid.NewString()}
	var wg sync.WaitGroup
	var codes [2]int
	var e [2]error
	for i, key := range keys {
		wg.Go(func() {
			codes[i], _, _, e[i] = call("PATCH", path, `{"name":"edited","model":"provider/edited-model.fixture"}`, key, initial, workspace, agent, binding)
		})
	}
	wg.Wait()
	if e[0] != nil || e[1] != nil || codes[0]+codes[1] != 200+412 || codes[0] == codes[1] {
		t.Fatal("CAS", codes, e)
	}
	winner := 0
	if codes[1] == 200 {
		winner = 1
	}
	winnerKey := uuid.MustParse(keys[winner])
	body, editRev := assert("GET", path, "", "", "", workspace, agent, binding, 200)
	if current := readTask(t, body); current.Prompt != prompt || current.Name != "edited" || current.Model == nil || *current.Model != editedModel || current.Profile != row.Profile {
		t.Fatal("edit lost text")
	}
	body, _ = assert("GET", path+"/edit-receipt", "", keys[winner], "", workspace, agent, binding, 200)
	if !bytes.Contains(body, []byte(editRev)) || bytes.Contains(body, []byte("prompt")) {
		t.Fatal(string(body))
	}
	body, _ = assert("GET", path+"/edit-receipt", "", keys[1-winner], "", workspace, agent, binding, 200)
	if !bytes.Contains(body, []byte(`"status":"unknown"`)) {
		t.Fatal(string(body))
	}
	assert("POST", "", primary, createKey, "", workspace, agent, binding, 409)
	assert("POST", "", create(prompt), uuid.NewString(), "", workspace, agent, binding, 409)
	if receiver, err := storage.LookupPrivateReceipt(t.Context(), store.PrivateScope{Workspace: workspace, Agent: agent, Binding: uuid.MustParse(binding)}, uuid.Nil, uuid.MustParse(createKey), uuid.NewString()); receiver != nil || err != nil {
		t.Fatal("epoch rotation did not hide old receipt", receiver, err)
	}
	if receiver, err := storage.VerifyPrivateCreateReceipt(t.Context(), scope, uuid.MustParse(createKey), uuid.NewString(), verifiedInput); receiver != nil || err != nil {
		t.Fatal("epoch rotation did not hide verified receipt", receiver, err)
	}
	if receiver, err := storage.VerifyPrivateCreateReceipt(t.Context(), scope, uuid.MustParse(createKey), "", verifiedInput); receiver != nil || err != nil {
		t.Fatal("missing epoch did not hide verified receipt", receiver, err)
	}
	admissionClosed := *storage
	admissionClosed.PrivateExecution = false
	if _, _, err := admissionClosed.UpdatePrivate(t.Context(), store.PrivateScope{Workspace: workspace, Agent: agent, Binding: uuid.MustParse(binding)}, row.ID, []byte(`{"status":"active"}`), epoch, editRev, uuid.New()); err == nil {
		t.Fatal("inactive deployment accepted activation")
	}
	activeBody, activeRev := assert("PATCH", path, `{"status":"active"}`, uuid.NewString(), editRev, workspace, agent, binding, 200)
	if active := readTask(t, activeBody); active.Model == nil || *active.Model != editedModel {
		t.Fatal("an unrelated CAS edit cleared the selected model")
	}
	if _, err := workerDB.Exec(t.Context(), "UPDATE schedules SET model='forged-model' WHERE id=$1", row.ID); err == nil {
		t.Fatal("private worker bypassed the editor boundary")
	}
	at := now.Add(time.Minute)
	clock.Store(&at)
	// The v0.10.2 due-schedule query is deliberately unmodified/unfiltered.
	// The old DB role must see and advance an ordinary due schedule and must
	// neither see nor modify the private schedule even by a known UUID.
	rows, err := legacyDB.Query(t.Context(), `SELECT id FROM schedules WHERE status='active' AND deleted_at IS NULL AND next_run_at <= $1
AND NOT EXISTS (SELECT 1 FROM schedule_occurrences o WHERE o.schedule_id=schedules.id AND o.completed_at IS NULL AND (o.state != 'accepted' OR o.sync_error_code IS NOT NULL))
ORDER BY next_run_at,id LIMIT 100`, at)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(ids) != 1 || ids[0] != legacyTask.ID {
		t.Fatal("old worker due query", ids, err)
	}
	for _, query := range []string{"UPDATE schedules SET prompt='unsafe' WHERE id=$1", "DELETE FROM schedules WHERE id=$1"} {
		tag, err := legacyDB.Exec(t.Context(), query, row.ID)
		if err != nil || tag.RowsAffected() != 0 {
			t.Fatal("legacy SQL writer reached private row", tag, err)
		}
	}
	if err := legacy.Plan(t.Context(), legacyTask.ID, at); err != nil {
		t.Fatal(err)
	}
	if err := wrk.Plan(t.Context(), row.ID, at); err != nil {
		t.Fatal(err)
	}
	var occurrenceID uuid.UUID
	if err := workerDB.QueryRow(t.Context(), "SELECT id FROM schedule_occurrences WHERE schedule_id=$1", row.ID).Scan(&occurrenceID); err != nil {
		t.Fatal(err)
	}
	readerOccPath := path + "/occurrences/" + occurrenceID.String()
	for _, check := range []struct {
		method, suffix, ws, ak, bind string
		want                         int
	}{
		{"GET", readerOccPath, workspace, agent, binding, 200},
		{"GET", path + "/occurrences", workspace, agent, binding, 403},
		{"GET", readerOccPath + "/result", workspace, agent, binding, 403},
		{"PATCH", readerOccPath, workspace, agent, binding, 403},
		{"GET", readerOccPath, "workspace:b", agent, binding, 403},
		{"GET", readerOccPath, workspace, "other-agent", binding, 404},
		{"GET", readerOccPath, workspace, agent, uuid.NewString(), 404},
		{"GET", path + "/occurrences/" + uuid.NewString(), workspace, agent, binding, 404},
	} {
		code, _, _, err := callWith(reader, check.method, check.suffix, "", "", "", check.ws, check.ak, check.bind)
		if err != nil || code != check.want {
			t.Fatalf("receipt reader exact occurrence %s %s got %d (%v); want %d", check.method, check.suffix, code, err, check.want)
		}
	}
	if err := legacyDB.QueryRow(t.Context(), "SELECT id FROM schedule_occurrences WHERE id=$1", occurrenceID).Scan(new(uuid.UUID)); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("rollback reader reached private occurrence", err)
	}
	for _, headers := range []map[string]string{bearer, login(new("owner@example.com")), login(new("other@example.com")), login(new("admin@example.com"))} {
		apiPath := "/api/v1/schedules" + path
		occ := apiPath + "/occurrences/" + occurrenceID.String()
		for _, denied := range []string{apiPath, apiPath + "/occurrences", occ, occ + "/result", "/api/v2/schedules" + path} {
			request(t, public, "GET", denied, "", headers, 404)
		}
		request(t, public, "PATCH", apiPath, `{"name":"wrong"}`, headers, 404)
		request(t, public, "POST", apiPath+"/reset-session", "", headers, 404)
		request(t, public, "DELETE", apiPath, "", headers, 404)
		conditional := map[string]string{"If-Schedule-Revision": activeRev, "Idempotency-Key": createKey}
		for k, v := range headers {
			conditional[k] = v
		}
		request(t, public, "PATCH", "/api/v2/schedules"+path, `{"name":"wrong"}`, conditional, 404)
		unknown := request(t, public, "GET", "/api/v2/schedules"+path+"/edit-receipt", "", conditional, 200)
		if !strings.Contains(unknown.Body.String(), `"status":"unknown"`) {
			t.Fatal(unknown.Body.String())
		}
		request(t, public, "GET", "/api/v1/schedules/"+legacyTask.ID.String(), "", headers, 200)
	}
	after, err := s.Store.List(t.Context(), store.Filter{}, 1, "")
	if err != nil || len(after.Items) != 1 || after.Items[0].ID != legacyTask.ID || after.NextCursor != nil {
		t.Fatal("private row affected public page", after, err)
	}
	sentDigest := testPrivateDispatch(t, wrk, row.ID, occurrenceID, binding, activeRev, epoch, at, prompt, editedModel)
	readerCode, occurrenceBody, _, err := callWith(reader, "GET", readerOccPath, "", "", "", workspace, agent, binding)
	var readerOccurrence store.PrivateReceiptReaderOccurrence
	if err != nil || readerCode != 200 || json.Unmarshal(occurrenceBody, &readerOccurrence) != nil ||
		readerOccurrence.PrivateRevision == nil || *readerOccurrence.PrivateRevision != activeRev ||
		readerOccurrence.RequestKey == uuid.Nil || readerOccurrence.RequestBodySHA256 == nil ||
		sentDigest == "" || *readerOccurrence.RequestBodySHA256 != sentDigest ||
		readerOccurrence.Fingerprint == nil || *readerOccurrence.Fingerprint == sentDigest ||
		bytes.Contains(occurrenceBody, []byte(`"request_body":`)) || bytes.Contains(occurrenceBody, []byte(prompt)) {
		t.Fatal("reader did not receive the exact prepared occurrence revision", readerCode, err)
	}
	t.Run("tampered_digest_view", func(t *testing.T) {
		if _, err := admin.Exec(t.Context(), alteredDigestView); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.Exec(context.Background(), originalDigestView); err != nil {
				t.Error(err)
			}
		})
		var altered string
		if err := readerDB.QueryRow(t.Context(), "SELECT request_body_sha256 FROM "+viewName+" WHERE id=$1 AND schedule_id=$2", occurrenceID, row.ID).Scan(&altered); err != nil || altered != sentDigest+"0" {
			t.Fatal("fixture did not change the stored request digest", err)
		}
		if err := readerStore.CheckPrivateReceiptReaderRole(t.Context()); err == nil {
			t.Error("receipt reader accepted the tampered digest view")
		}
		if _, err := readerStore.GetPrivateReceiptReaderOccurrence(t.Context(), scope, row.ID, occurrenceID); err == nil {
			t.Error("actual occurrence GET accepted the tampered digest view")
		}
		if code, _, _, err := callWith(reader, "GET", readerOccPath, "", "", "", workspace, agent, binding); err != nil || code != 503 {
			t.Error("HTTP occurrence GET did not reject the tampered digest view", code, err)
		}
	})
	expectReaderRejected("digest view invoker", "ALTER VIEW "+viewName+" SET (security_invoker=true)", "ALTER VIEW "+viewName+" RESET (security_invoker)")
	expectReaderRejected("digest view owner membership", "GRANT space_private_worker TO "+apiRole, "REVOKE space_private_worker FROM "+apiRole)
	_, editedAfterDispatch := assert("PATCH", path, `{"name":"changed after dispatch"}`, uuid.NewString(), activeRev, workspace, agent, binding, 200)
	codeAfterEdit, afterEditOccurrence, _, err := callWith(reader, "GET", readerOccPath, "", "", "", workspace, agent, binding)
	var afterEdit store.PrivateReceiptReaderOccurrence
	if err != nil || codeAfterEdit != 200 || json.Unmarshal(afterEditOccurrence, &afterEdit) != nil || afterEdit.PrivateRevision == nil ||
		*afterEdit.PrivateRevision != activeRev || *afterEdit.PrivateRevision == editedAfterDispatch ||
		afterEdit.RequestBodySHA256 == nil || *afterEdit.RequestBodySHA256 != sentDigest {
		t.Fatal("re-read lost the prepared revision after editing", codeAfterEdit, err)
	}
	activeRev = editedAfterDispatch

	otherBinding := uuid.NewString()
	otherCreateKey := uuid.NewString()
	code, otherBody, otherRev, err := callWith(otherGateway, "POST", "", create("Other workspace text"), otherCreateKey, "", "workspace:b", agent, otherBinding)
	if err != nil || code != 201 {
		t.Fatal(code, string(otherBody), err)
	}
	other := readTask(t, otherBody)
	otherPath := "/" + other.ID.String()
	assert("GET", otherPath, "", "", "", "workspace:b", agent, otherBinding, 403)
	code, _, _, err = callWith(otherGateway, "GET", path, "", "", "", workspace, agent, binding)
	if code != 403 || err != nil {
		t.Fatal("second authorized key could reach first tenant", code, err)
	}
	code, body, _, err = callWith(otherGateway, "GET", otherPath, "", "", "", "workspace:b", agent, otherBinding)
	if code != 200 || err != nil || readTask(t, body).Prompt != "Other workspace text" {
		t.Fatal("second key could not read own binding", code, err)
	}

	thirdBinding, thirdAgent := uuid.NewString(), "agent:other.gen8"
	thirdBody, _ := assert("POST", "", strings.Replace(create("Other agent text"), `,"model":null`, "", 1), uuid.NewString(), "", workspace, thirdAgent, thirdBinding, 201)
	third := readTask(t, thirdBody)
	if third.Model != nil {
		t.Fatal("default model changed when omitted")
	}
	thirdPath := "/" + third.ID.String()
	assert("GET", thirdPath, "", "", "", workspace, agent, thirdBinding, 404)
	assert("GET", thirdPath, "", "", "", workspace, thirdAgent, thirdBinding, 200)
	body, _ = assert("GET", "?limit=1", "", "", "", workspace, agent, "", 200)
	if !bytes.Contains(body, []byte(row.ID.String())) || bytes.Contains(body, []byte(thirdBinding)) || bytes.Contains(body, []byte("prompt")) {
		t.Fatal("private inventory wrong agent or full text", string(body))
	}
	occPath := path + "/occurrences/" + occurrenceID.String()
	for _, suffix := range []string{path + "/occurrences?limit=1", occPath, occPath + "/result"} {
		assert("GET", suffix, "", "", "", workspace, agent, binding, 200)
		assert("GET", suffix, "", "", "", workspace, thirdAgent, binding, 404)
		assert("GET", suffix, "", "", "", "workspace:b", agent, binding, 403)
	}

	in.Name, in.Status = "Public after private", "paused"
	later, err := legacy.Create(t.Context(), access.Principal{ManageAll: true}, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, err := legacy.List(t.Context(), store.Filter{}, 1, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != later.ID || page.NextCursor == nil {
		t.Fatal(page, err)
	}
	var cursor struct{ Upper int64 }
	decoded, err := base64.RawURLEncoding.DecodeString(*page.NextCursor)
	if err != nil || json.Unmarshal(decoded, &cursor) != nil || cursor.Upper != 2 {
		t.Fatal("private creates consumed legacy sequence", string(decoded), err)
	}
	page, err = legacy.List(t.Context(), store.Filter{}, 1, *page.NextCursor)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != legacyTask.ID || page.NextCursor != nil {
		t.Fatal("legacy cursor did not traverse unaffected records", page, err)
	}

	t.Run("private Provider owner", func(t *testing.T) {
		owner := "provider:" + workspace + ":27"
		bind, key := uuid.NewString(), uuid.NewString()
		payload := strings.Replace(create("private prompt"), "Owner@example.com", owner, 1)
		assert("POST", "", strings.Replace(payload, workspace, uuid.NewString(), 1), key, "", workspace, agent, bind, 422)
		body, revision := assert("POST", "", payload, key, "", workspace, agent, bind, 201)
		created := readTask(t, body)
		if created.OwnerEmail == nil || *created.OwnerEmail != owner {
			t.Fatal("creator identity changed")
		}
		assert("POST", "/create-receipt", payload, key, "", workspace, agent, bind, 200)
		replayed, _ := assert("POST", "", payload, key, "", workspace, agent, bind, 201)
		if readTask(t, replayed).ID != created.ID {
			t.Fatal("replayed private create produced a duplicate")
		}
		path := "/" + created.ID.String()
		assert("PATCH", path, `{"owner_email":"new@example.com"}`, uuid.NewString(), revision, workspace, agent, bind, 422)
		edited, _ := assert("PATCH", path, `{"name":"new schedule name"}`, uuid.NewString(), revision, workspace, agent, bind, 200)
		if got := readTask(t, edited); got.OwnerEmail == nil || *got.OwnerEmail != owner {
			t.Fatal("a private edit changed the creator")
		}
	})

	var legacyLogin, schema string
	if err := legacyDB.QueryRow(t.Context(), "SELECT current_user::text, current_schema()").Scan(&legacyLogin, &schema); err != nil {
		t.Fatal(err)
	}
	grantTarget := pgx.Identifier{schema, "schedules"}.Sanitize() + " TO " + pgx.Identifier{legacyLogin}.Sanitize()
	if _, err := admin.Exec(t.Context(), "GRANT TRUNCATE ON "+grantTarget); err != nil {
		t.Fatal(err)
	}
	if err := legacy.CheckRole(t.Context(), ""); err == nil {
		t.Fatal("TRUNCATE holder certified as fenced runtime")
	}

	otherScope := store.PrivateScope{Workspace: "workspace:b", Agent: agent, Binding: uuid.MustParse(otherBinding)}
	testUncertainPrivateDispatch(t, storage, wrk, other, otherScope, otherRev, epoch, at)
	// A later edit and a worker dispatch cannot release an older edit key.
	var storedKey uuid.UUID
	if err := apiDB.QueryRow(t.Context(), "SELECT key FROM private_schedule_receipts WHERE schedule_id=$1 AND operation='edit' AND applied_revision=1", row.ID).Scan(&storedKey); err != nil || storedKey != winnerKey {
		t.Fatal("original edit receipt missing after dispatch", err)
	}
	assert("DELETE", path, "", storedKey.String(), activeRev, workspace, agent, binding, 409)
	t.Run("conditional delete", func(t *testing.T) {
		assert := assertFor(t)
		binding, createKey, editKey := uuid.NewString(), uuid.NewString(), uuid.NewString()
		scope := store.PrivateScope{Workspace: workspace, Agent: agent, Binding: uuid.MustParse(binding)}
		primary := create("Private deletion fixture")
		raw, beforeEdit := assert("POST", "", primary, createKey, "", workspace, agent, binding, 201)
		row := readTask(t, raw)
		path := "/" + row.ID.String()
		_, edited := assert("PATCH", path, `{"prompt":"New briefing","cron":"* * * * *","timezone":"Europe/Moscow"}`, editKey, beforeEdit, workspace, agent, binding, 200)
		_, current := assert("PATCH", path, `{"status":"active"}`, uuid.NewString(), edited, workspace, agent, binding, 200)
		due := at.Add(time.Minute + 123456*time.Microsecond)
		clock.Store(&due)
		t.Cleanup(func() { clock.Store(&at) })
		if err := wrk.Plan(t.Context(), row.ID, due); err != nil {
			t.Fatal(err)
		}
		var occurrenceID uuid.UUID
		if err := apiDB.QueryRow(t.Context(), "SELECT id FROM schedule_occurrences WHERE schedule_id=$1 AND state='pending'", row.ID).Scan(&occurrenceID); err != nil {
			t.Fatal(err)
		}
		occPath := path + "/occurrences/" + occurrenceID.String()
		deleteKey := uuid.NewString()
		assert("DELETE", path, "", "", current, workspace, agent, binding, 422)
		assert("DELETE", path, "", deleteKey, "", workspace, agent, binding, 422)
		assert("DELETE", path, "{}", deleteKey, current, workspace, agent, binding, 422)
		assert("DELETE", path+"?force=true", "", deleteKey, current, workspace, agent, binding, 422)
		assert("DELETE", path, "", deleteKey, current, "workspace:b", agent, binding, 403)
		assert("DELETE", path, "", deleteKey, current, workspace, thirdAgent, binding, 404)
		assert("DELETE", path, "", deleteKey, current, workspace, agent, thirdBinding, 404)
		assert("DELETE", "/"+legacyTask.ID.String(), "", deleteKey, current, workspace, agent, binding, 404)
		prior, _ := assert("GET", path+"/edit-receipt", "", editKey, "", workspace, agent, binding, 200)
		if !bytes.Contains(prior, []byte(edited)) || bytes.Contains(prior, []byte("deleted_at")) {
			t.Fatal("wrong prior edit receipt", string(prior))
		}
		assert("DELETE", path, "", editKey, beforeEdit, workspace, agent, binding, 409)
		assert("DELETE", path, "", editKey, current, workspace, agent, binding, 409)
		assert("DELETE", path, "", deleteKey, beforeEdit, workspace, agent, binding, 412)
		if code, _, _, err := callWith(reader, "DELETE", path, "", deleteKey, current, workspace, agent, binding); err != nil || code != 403 {
			t.Fatal("receipt reader reached the private writer", code, err)
		}
		// Force the last write to fail. The schedule and its pending occurrence
		// must survive together if the receipt cannot be recorded.
		if _, err := admin.Exec(t.Context(), "REVOKE INSERT ON private_schedule_receipts FROM space_private_api"); err != nil {
			t.Fatal(err)
		}
		assert("DELETE", path, "", uuid.NewString(), current, workspace, agent, binding, 503)
		if _, err := admin.Exec(t.Context(), "GRANT INSERT ON private_schedule_receipts TO space_private_api"); err != nil {
			t.Fatal(err)
		}
		afterFailure, unchanged := assert("GET", path, "", "", "", workspace, agent, binding, 200)
		pending, _ := assert("GET", occPath, "", "", "", workspace, agent, binding, 200)
		if unchanged != current || readTask(t, afterFailure).NextRunAt == nil || !bytes.Contains(pending, []byte(`"state":"pending"`)) {
			t.Fatal("receipt failure committed a partial deletion")
		}
		deleted, final := assert("DELETE", path, "", deleteKey, current, workspace, agent, binding, 200)
		var receipt map[string]string
		if err := json.Unmarshal(deleted, &receipt); err != nil || len(receipt) != 4 || receipt["status"] != "applied" ||
			receipt["schedule_id"] != row.ID.String() || receipt["applied_revision"] != final || len(final) != 43 || final == current ||
			receipt["deleted_at"] != due.Format(time.RFC3339Nano) {
			t.Fatal("invalid deletion receipt", string(deleted), err)
		}
		clock.Store(new(at.Add(time.Hour)))
		replayedDelete, replayRev := assert("DELETE", path, "", deleteKey, current, workspace, agent, binding, 200)
		proof, _ := assert("GET", path+"/edit-receipt", "", deleteKey, "", workspace, agent, binding, 200)
		if !bytes.Equal(deleted, replayedDelete) || !bytes.Equal(deleted, proof) || replayRev != final {
			t.Fatal("deletion proof changed after a lost response")
		}
		assert("DELETE", path, "", deleteKey, final, workspace, agent, binding, 409)
		assert("DELETE", path, "", uuid.NewString(), final, workspace, agent, binding, 404)
		assert("PATCH", path, `{"status":"paused"}`, deleteKey, current, workspace, agent, binding, 409)
		assert("PATCH", path, `{"status":"active"}`, uuid.NewString(), final, workspace, agent, binding, 404)
		assert("POST", "", primary, createKey, "", workspace, agent, binding, 409)
		assert("POST", "", primary, uuid.NewString(), "", workspace, agent, binding, 409)
		for _, suffix := range []string{path, path + "/metadata", path + "/occurrences", occPath, occPath + "/result"} {
			assert("GET", suffix, "", "", "", workspace, agent, binding, 404)
		}
		for _, suffix := range []string{path, occPath} {
			if code, _, _, err := callWith(reader, "GET", suffix, "", "", "", workspace, agent, binding); err != nil || code != 404 {
				t.Fatal("receipt reader saw deleted content", code, err)
			}
		}
		for _, check := range []struct{ suffix, key, agent, binding string }{
			{"/create-receipt", createKey, agent, binding},
			{path + "/edit-receipt", editKey, agent, binding},
			{path + "/edit-receipt", deleteKey, thirdAgent, binding},
			{path + "/edit-receipt", deleteKey, agent, thirdBinding},
			{thirdPath + "/edit-receipt", deleteKey, agent, binding},
		} {
			unknown, _ := assert("GET", check.suffix, "", check.key, "", workspace, check.agent, check.binding, 200)
			if strings.TrimSpace(string(unknown)) != `{"status":"unknown","schedule_id":null,"applied_revision":null}` {
				t.Fatal("unexpected proof of deleted content", string(unknown))
			}
		}
		if got, err := storage.LookupPrivateReceipt(t.Context(), scope, row.ID, uuid.MustParse(deleteKey), uuid.NewString()); err != nil || got != nil {
			t.Fatal("deletion receipt crossed epochs", got, err)
		}
		var persisted string
		if err := apiDB.QueryRow(t.Context(), "SELECT state FROM schedule_occurrences WHERE id=$1 AND schedule_id=$2", occurrenceID, row.ID).Scan(&persisted); err != nil || persisted != "cancelled" {
			t.Fatal("deletion did not retain and cancel pending work", persisted, err)
		}
	})
	migrationDB := stdlib.OpenDBFromPool(admin)
	defer func() { _ = migrationDB.Close() }()
	provider, err := migrate.Provider(migrationDB, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(t.Context(), 16); err == nil {
		t.Fatal("rollback silently discarded the explicit model")
	}
	cleared, _ := assert("PATCH", path, `{"model":null}`, uuid.NewString(), activeRev, workspace, agent, binding, 200)
	if readTask(t, cleared).Model != nil {
		t.Fatal("explicit null did not restore the profile default")
	}
	if _, err := provider.DownTo(t.Context(), 16); err != nil {
		t.Fatal("model rollback after authorized clear failed", err)
	}
	if _, err := provider.DownTo(t.Context(), 14); err == nil {
		t.Fatal("rollback erased privacy manifest while private rows existed")
	}
	if _, err := admin.Exec(t.Context(), "DELETE FROM private_schedule_receipts; DELETE FROM schedule_occurrences; DELETE FROM schedules WHERE private_binding IS NOT NULL"); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(t.Context(), 14); err != nil {
		t.Fatal("empty private rollback failed", err)
	}
	if _, err := provider.Up(t.Context()); err != nil {
		t.Fatal("migration reapply failed", err)
	}
	if legacyRow, err := legacy.Get(t.Context(), legacyTask.ID); err != nil || legacyRow.Prompt != "public" {
		t.Fatal("migration changed public schedule", legacyRow, err)
	}
}

func TestPrivateDeleteStopsDispatch(t *testing.T) {
	admin := testutil.Database(t)
	now := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	epoch := uuid.NewString()
	api := &store.Store{Pool: privateRole(t, admin, "space_private_api", map[string]string{
		"schedules": "SELECT, INSERT, UPDATE", "schedule_occurrences": "SELECT, UPDATE", "private_schedule_receipts": "SELECT, INSERT",
	}), Catalog: testutil.Catalog{}, DefaultProfile: "default", DefaultTemplate: "sandbox", PrivateExecution: true, Now: func() time.Time { return now }}
	scheduler := &store.Store{Pool: privateRole(t, admin, "space_private_worker", map[string]string{
		"schedules": "SELECT, UPDATE", "schedule_occurrences": "SELECT, INSERT, UPDATE",
	}), PrivateExecution: true, PrivateEpoch: epoch}
	scope := store.PrivateScope{Workspace: "workspace:fixture", Agent: "agent:fixture.gen1", Binding: uuid.New()}
	input := schedule.Input{Name: "Fixture", Prompt: "Test dispatch", Cron: "* * * * *", Timezone: "UTC", Status: "paused",
		SessionMode: "new", OwnerEmail: new("owner@example.com"), Model: new("fixture/model"), Services: []string{"a"}}
	ctx := t.Context()
	task, revision, err := api.CreatePrivate(ctx, scope, input, uuid.New(), epoch)
	if err != nil {
		t.Fatal(err)
	}
	_, active, err := api.UpdatePrivate(ctx, scope, task.ID, []byte(`{"status":"active"}`), epoch, revision, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	plan := func() uuid.UUID {
		t.Helper()
		if err := scheduler.Plan(ctx, task.ID, now); err != nil {
			t.Fatal(err)
		}
		var id uuid.UUID
		if err := api.Pool.QueryRow(ctx, "SELECT id FROM schedule_occurrences WHERE schedule_id=$1 AND state='pending'", task.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	now = now.Add(time.Minute)
	first := plan()
	testPrivateDispatch(t, scheduler, task.ID, first, scope.Binding.String(), active, epoch, now, input.Prompt, *input.Model)
	accepted, err := api.PrivateOccurrence(ctx, scope, task.ID, first)
	if err != nil || accepted.SessionID == nil || accepted.RunID == nil {
		t.Fatal("missing identifiers for accepted run", err)
	}
	finished := now.Add(10 * time.Second)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected dispatch: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(coreapi.Run{ID: *accepted.RunID, SessionID: *accepted.SessionID, Status: "completed", FinishedAt: &finished})
	}))
	defer fake.Close()
	client, err := core.New(fake.URL, "local-test")
	if err != nil {
		t.Fatal(err)
	}
	w := worker.Worker{Store: scheduler, Core: client, PrivateCore: client, Now: api.Now, Build: worker.Builder(config.Config{RevisionEpoch: epoch})}
	now = now.Add(30 * time.Second)
	if err := w.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	second := plan()
	prepared, err := scheduler.Prepare(ctx, task.ID, second, now, w.Build)
	if err != nil || prepared.State != "dispatching" || prepared.PrivateRevision == nil || *prepared.PrivateRevision != active {
		t.Fatal("expected prepared request", err)
	}
	// A duplicate arriving while the first delete commits must observe the same proof.
	key := uuid.New()
	var wg sync.WaitGroup
	var proofs [2]*store.PrivateReceipt
	var errs [2]error
	for i := range proofs {
		wg.Go(func() { proofs[i], errs[i] = api.DeletePrivate(ctx, scope, task.ID, epoch, active, key) })
	}
	wg.Wait()
	for i, proof := range proofs {
		if errs[i] != nil || proof == nil || proof.DeletedAt == nil || !proof.DeletedAt.Equal(now) || proof.AppliedRevision != store.Revision(epoch, task.ID, 2) {
			t.Fatal("concurrent delete", proof, errs[i])
		}
	}
	now = now.Add(time.Hour)
	if err := scheduler.Plan(ctx, task.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := w.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var kept bool
	err = api.Pool.QueryRow(ctx, `SELECT status='paused' AND deleted_at IS NOT NULL AND next_run_at IS NULL AND edit_revision=2
		AND private_workspace=$2 AND private_agent=$3 AND private_binding=$4 AND owner_email=$5 AND model=$6
		AND profile='default' AND template='sandbox' AND session_mode='new' AND services=$7 AND prompt=$8
		FROM schedules WHERE id=$1`, task.ID, scope.Workspace, scope.Agent, scope.Binding, input.OwnerEmail, input.Model, input.Services, input.Prompt).Scan(&kept)
	if err != nil || !kept {
		t.Fatal("deletion changed execution binding or retained next run", err)
	}
	err = api.Pool.QueryRow(ctx, `SELECT count(*)=2
		AND count(*) FILTER (WHERE id=$2 AND state='accepted' AND run_status='completed')=1
		AND count(*) FILTER (WHERE id=$3 AND state='failed' AND error_code='private_revision_changed' AND attempts=0)=1
		FROM schedule_occurrences WHERE schedule_id=$1`, task.ID, first, second).Scan(&kept)
	if err != nil || !kept {
		t.Fatal("history lost or prepared request admitted after deletion", err)
	}
}

func testPrivateDispatch(t *testing.T, storage *store.Store, scheduleID, occurrenceID uuid.UUID, binding, revision, epoch string, now time.Time, prompt, model string) string {
	t.Helper()
	var calls atomic.Int32
	var sentDigest atomic.Value
	sid, rid := uuid.New(), uuid.New()
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			raw, readErr := io.ReadAll(r.Body)
			var input struct {
				Multiple      bool                    `json:"allow_multiple_runs"`
				Env           map[string]string       `json:"env"`
				Messages      []struct{ Text string } `json:"messages"`
				Configuration struct {
					Agent struct {
						Model *string `json:"model"`
					} `json:"agent"`
				} `json:"configuration"`
			}
			var env map[string]any
			if readErr != nil || json.Unmarshal(raw, &input) != nil || input.Configuration.Agent.Model == nil || *input.Configuration.Agent.Model != model || len(input.Messages) != 1 || !strings.HasSuffix(input.Messages[0].Text, prompt) || input.Multiple || r.URL.Path != "/api/v1/sessions" || r.Header.Get("Idempotency-Key") == "" || json.Unmarshal([]byte(input.Env["ORPHEUS_SPACE_CONTEXT"]), &env) != nil || env["binding_id"] != binding || env["schedule_revision"] != revision || env["schedule_id"] != scheduleID.String() || env["occurrence_id"] != occurrenceID.String() {
				w.WriteHeader(422)
				return
			}
			sum := sha256.Sum256(raw)
			sentDigest.Store(hex.EncodeToString(sum[:]))
			calls.Add(1)
			w.WriteHeader(202)
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": sid, "run_id": rid})
		default:
			_, _ = io.WriteString(w, `{"status":"running"}`)
		}
	}))
	defer h.Close()
	coreClient, err := core.New(h.URL, "local-test")
	if err != nil {
		t.Fatal(err)
	}
	var privateKey uuid.UUID
	if err := storage.Pool.QueryRow(t.Context(), "SELECT request_key FROM schedule_occurrences WHERE id=$1", occurrenceID).Scan(&privateKey); err != nil {
		t.Fatal(err)
	}
	ordinaryCalls := new(atomic.Int32)
	ordinaryPrivate := new(atomic.Int32)
	ordinary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("Idempotency-Key") == privateKey.String() || bytes.Contains(raw, []byte(occurrenceID.String())) {
			ordinaryPrivate.Add(1)
		}
		ordinaryCalls.Add(1)
		w.WriteHeader(503)
	}))
	defer ordinary.Close()
	ordinaryClient, err := core.New(ordinary.URL, "unexpected-legacy")
	if err != nil {
		t.Fatal(err)
	}
	w := &worker.Worker{Store: storage, Core: ordinaryClient, PrivateCore: coreClient, Now: func() time.Time { return now }, Build: worker.Builder(config.Config{RevisionEpoch: epoch})}
	if err := w.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := storage.Pool.QueryRow(t.Context(), "SELECT state FROM schedule_occurrences WHERE id=$1", occurrenceID).Scan(&state); err != nil || state != "accepted" || calls.Load() != 1 || ordinaryPrivate.Load() != 0 {
		t.Fatal("private occurrence not accepted on old Core contract", state, calls.Load(), ordinaryCalls.Load(), err)
	}
	digest, _ := sentDigest.Load().(string)
	return digest
}

func testUncertainPrivateDispatch(t *testing.T, gateway, scheduler *store.Store, task scheduleView, scope store.PrivateScope, revision, epoch string, now time.Time) {
	t.Helper()
	// Model a Core acceptance with a lost network response and no read-only
	// lookup for the receipt. The worker must not reissue against a new revision
	// or free the schedule for a later slot on this ambiguous history.
	const activate = `{"status":"active"}`
	const pause = `{"status":"paused"}`
	change := func(patch, before string) string {
		t.Helper()
		_, after, err := gateway.UpdatePrivate(t.Context(), scope, task.ID, []byte(patch), epoch, before, uuid.New())
		if err != nil {
			t.Fatal(err)
		}
		return after
	}
	revision = change(activate, revision)
	next := now.Add(time.Minute)
	if err := scheduler.Plan(t.Context(), task.ID, next); err != nil {
		t.Fatal(err)
	}
	var occurrenceID uuid.UUID
	if err := scheduler.Pool.QueryRow(t.Context(), "SELECT id FROM schedule_occurrences WHERE schedule_id=$1", task.ID).Scan(&occurrenceID); err != nil {
		t.Fatal(err)
	}
	var sends atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var input struct {
				ExternalKey   string `json:"external_key"`
				Configuration struct {
					Agent struct {
						Model *string `json:"model"`
					} `json:"agent"`
				} `json:"configuration"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.ExternalKey != task.ID.String() || input.Configuration.Agent.Model != nil {
				w.WriteHeader(422)
				return
			}
			sends.Add(1)
			c, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = c.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"running"}`)
	}))
	defer h.Close()
	client, err := core.New(h.URL, "local-test")
	if err != nil {
		t.Fatal(err)
	}
	var privateKey uuid.UUID
	if err := scheduler.Pool.QueryRow(t.Context(), "SELECT request_key FROM schedule_occurrences WHERE id=$1", occurrenceID).Scan(&privateKey); err != nil {
		t.Fatal(err)
	}
	ordinaryCalls := new(atomic.Int32)
	ordinaryPrivate := new(atomic.Int32)
	ordinary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("Idempotency-Key") == privateKey.String() || bytes.Contains(raw, []byte(occurrenceID.String())) {
			ordinaryPrivate.Add(1)
		}
		ordinaryCalls.Add(1)
		w.WriteHeader(503)
	}))
	defer ordinary.Close()
	ordinaryClient, err := core.New(ordinary.URL, "unexpected-legacy")
	if err != nil {
		t.Fatal(err)
	}
	w := &worker.Worker{Store: scheduler, Core: ordinaryClient, PrivateCore: client, Now: func() time.Time { return next }, Build: worker.Builder(config.Config{RevisionEpoch: epoch})}
	if err := w.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	var uncertain bool
	if err := scheduler.Pool.QueryRow(t.Context(), "SELECT uncertain FROM schedule_occurrences WHERE id=$1", occurrenceID).Scan(&uncertain); err != nil || !uncertain || sends.Load() != 1 || ordinaryPrivate.Load() != 0 {
		t.Fatal("missing ambiguous acceptance", uncertain, sends.Load(), ordinaryCalls.Load(), err)
	}
	revision = change(pause, revision)
	revision = change(`{"name":"new revision"}`, revision)
	_ = change(activate, revision)
	for range 3 {
		next = next.Add(time.Minute)
		if err := w.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var state, code string
	var completed *time.Time
	if err := scheduler.Pool.QueryRow(t.Context(), "SELECT state, error_code, completed_at FROM schedule_occurrences WHERE id=$1", occurrenceID).Scan(&state, &code, &completed); err != nil || state != "dispatching" || code != "private_revision_changed_outcome_unknown" || completed != nil || sends.Load() != 1 {
		t.Fatal("uncertain occurrence did not remain fenced and active", state, code, completed, sends.Load(), err)
	}
	var count int
	if err := scheduler.Pool.QueryRow(t.Context(), "SELECT count(*) FROM schedule_occurrences WHERE schedule_id=$1", task.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("overlapping schedule occurred", count, err)
	}
}
