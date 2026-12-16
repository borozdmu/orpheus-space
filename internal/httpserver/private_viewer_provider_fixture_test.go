//go:build integration && providerfixture

package httpserver

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
)

func TestPrivateViewerProviderInterop(t *testing.T) {
	providerRoot := os.Getenv("TEST_PROVIDER_VIEWER_ROOT")
	if !filepath.IsAbs(providerRoot) {
		t.Fatal("an absolute Provider fixture worktree is required")
	}
	const frozenProvider = "0f85b5a9c888980b1aaf0748440809c0728fa268"
	git := exec.CommandContext(t.Context(), "git", "-C", providerRoot, "rev-parse", "HEAD")
	revisionBytes, err := git.Output()
	if err != nil || string(bytes.TrimSpace(revisionBytes)) != frozenProvider {
		t.Fatal("Provider fixture checkout does not have the pinned revision", err)
	}
	git = exec.CommandContext(t.Context(), "git", "-C", providerRoot, "diff", "--quiet", "HEAD", "--", "src", "tests/private_viewer_space_driver.py")
	if err := git.Run(); err != nil {
		t.Fatal("Provider fixture source differs from the pinned revision", err)
	}
	admin := testutil.Database(t)
	mgmt := store.Store{Pool: privateRole(t, admin, "space_private_api", map[string]string{
		"schedules": "SELECT, INSERT, UPDATE", "private_schedule_receipts": "SELECT, INSERT",
	}), Catalog: testutil.Catalog{}, DefaultProfile: "default", DefaultTemplate: "sandbox"}
	view := store.Store{Pool: privateRole(t, admin, store.PrivateViewerRole, map[string]string{
		"schedules":                 "SELECT (id, name, prompt, cron, timezone, status, next_run_at, model, owner_email, edit_revision, private_binding, private_workspace, private_agent, deleted_at), UPDATE (id)",
		"private_schedule_receipts": "SELECT",
	})}
	if err := view.CheckPrivateViewerRole(t.Context()); err != nil {
		t.Fatal(err)
	}
	scope := store.PrivateScope{Workspace: uuid.NewString(), Agent: "test.gen7", Binding: uuid.New()}
	spaceEpoch, providerEpoch := uuid.NewString(), uuid.NewString()
	prompt := " \n  Привет, 世界 · cafe\u0301 🦀\n\t"
	const model = "provider/approved-model.fixture"
	s, revision, err := mgmt.CreatePrivate(t.Context(), scope, schedule.Input{
		Name: "Synthetic private fixture", Prompt: prompt, Status: "paused", SessionMode: "new", Timezone: "UTC", Cron: "* * * * *", OwnerEmail: new("fixture@example.com"), Model: new(model),
	}, uuid.New(), spaceEpoch)
	if err != nil {
		t.Fatal(err)
	}
	const dns = "space-viewer.fixture.test"
	ca, caKey := interopCert(t, 501, "", nil, nil, nil)
	server, serverKey := interopCert(t, 502, dns, new(x509.ExtKeyUsageServerAuth), ca, caKey)
	observer, observerKey := interopCert(t, 503, "", new(x509.ExtKeyUsageClientAuth), ca, caKey)
	reader, readerKey := interopCert(t, 504, "", new(x509.ExtKeyUsageClientAuth), ca, caKey)
	signerPub, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki := func(c *x509.Certificate) string {
		h := sha256.Sum256(c.RawSubjectPublicKeyInfo)
		return hex.EncodeToString(h[:])
	}
	config, err := json.Marshal(map[string]any{
		"providers": map[string]any{scope.Workspace: map[string]string{"epoch": providerEpoch, "publicKey": hex.EncodeToString(signerPub)}},
		"peers": map[string]viewerPeer{
			spki(observer): {Role: "observer", WorkspaceID: scope.Workspace},
			spki(reader):   {Role: "reader", WorkspaceID: scope.Workspace, Recipient: "schedule-content-viewer-cabinet"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	peers, err := PrivateViewerTLS(tls.Certificate{Certificate: [][]byte{server.Raw}, PrivateKey: serverKey, Leaf: server}, string(config), "")
	if err != nil {
		t.Fatal(err)
	}
	actual := httptest.NewUnstartedServer(PrivateViewerHandler(&view, spaceEpoch, peers))
	actual.TLS = peers.TLS
	actual.StartTLS()
	t.Cleanup(actual.Close)
	u, err := url.Parse(actual.URL)
	if err != nil {
		t.Fatal(err)
	}
	pemDir := t.TempDir()
	writePem := func(name, kind string, raw []byte) string {
		t.Helper()
		path := filepath.Join(pemDir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: raw}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(observerKey)
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]any{
		"workspaceId": scope.Workspace, "agentGeneration": scope.Agent, "spaceBindingId": scope.Binding.String(), "scheduleId": s.ID.String(),
		"spaceEpoch": spaceEpoch, "providerEpoch": providerEpoch, "providerSigningSeed": hex.EncodeToString(signer.Seed()), "url": "https://" + dns + ":" + u.Port(), "connectHost": "127.0.0.1",
		"caFile": writePem("ca.pem", "CERTIFICATE", ca.Raw), "certFile": writePem("observer.pem", "CERTIFICATE", observer.Raw),
		"keyFile": writePem("observer-key.pem", "PRIVATE KEY", keyBytes), "serverSpkiSha256": spki(server), "debugTLS": os.Getenv("TEST_PROVIDER_VIEWER_DEBUG") == "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), filepath.Join(providerRoot, ".venv", "bin", "python"), filepath.Join(providerRoot, "tests", "private_viewer_space_driver.py"))
	cmd.Env = []string{"TZ=UTC", "PYTHONDONTWRITEBYTECODE=1", "PYTHONPATH=" + filepath.Join(providerRoot, "src")}
	cmd.Stdin = bytes.NewReader(append(args, '\n'))
	raw, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Fatalf("Provider fixture failed: %v\n%s", err, exit.Stderr)
		}
		t.Fatal(err)
	}
	var approved struct{ Permit, AudienceDigest, Revision, PromptDigest string }
	if err := json.Unmarshal(raw, &approved); err != nil || approved.Revision != revision || approved.Permit == "" {
		t.Fatal("invalid issued Provider fixture permit", err)
	}
	read, err := json.Marshal(map[string]string{"permit": approved.Permit, "audienceDigest": approved.AudienceDigest})
	if err != nil {
		t.Fatal(err)
	}
	trust := x509.NewCertPool()
	trust.AddCert(ca)
	transport := &http.Transport{TLSClientConfig: &tls.Config{ServerName: dns, RootCAs: trust, MinVersion: tls.VersionTLS13,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || spki(state.PeerCertificates[0]) != spki(server) {
				return errors.New("fixture server pin did not match")
			}
			return nil
		},
		Certificates: []tls.Certificate{{Certificate: [][]byte{reader.Raw}, PrivateKey: readerKey, Leaf: reader}}}}
	defer transport.CloseIdleConnections()
	client := http.Client{Timeout: 5 * time.Second, Transport: transport}
	for _, includeModel := range []bool{false, true} {
		request, err := http.NewRequestWithContext(t.Context(), "POST", actual.URL+viewerPath+s.ID.String()+"/read", bytes.NewReader(read))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Schedule-Workspace", scope.Workspace)
		request.Header.Set("Schedule-Agent", scope.Agent)
		request.Header.Set("Schedule-Binding", scope.Binding.String())
		if includeModel {
			request.Header.Set("Schedule-Include-Model", "1")
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		decodeErr := json.NewDecoder(response.Body).Decode(&reply)
		_ = response.Body.Close()
		if decodeErr != nil || response.StatusCode != 200 || reply["schema"] != "space-private-viewer-read.v1" || reply["scheduleId"] != s.ID.String() || reply["revision"] != approved.Revision || reply["promptDigest"] != approved.PromptDigest || reply["prompt"] != prompt {
			t.Fatal("Space failed to disclose exact prompt on Provider-signed native token", response.StatusCode, decodeErr)
		}
		value, present := reply["model"]
		if includeModel != present || (present && value != model) {
			t.Fatal("unexpected model field under authorization", includeModel, value, present)
		}
	}

}

func interopCert(t *testing.T, serial int64, dns string, usage *x509.ExtKeyUsage, issuer *x509.Certificate, issuerKey ed25519.PrivateKey) (*x509.Certificate, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "Viewer synthetic fixture " + big.NewInt(serial).String()},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	if issuer == nil {
		cert.IsCA, cert.BasicConstraintsValid = true, true
		cert.KeyUsage |= x509.KeyUsageCertSign
		issuer, issuerKey = &cert, private
	}
	if usage != nil {
		cert.ExtKeyUsage = []x509.ExtKeyUsage{*usage}
	}
	if dns != "" {
		cert.DNSNames = []string{dns}
	}
	der, err := x509.CreateCertificate(rand.Reader, &cert, issuer, public, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	result, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return result, private
}
