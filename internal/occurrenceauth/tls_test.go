package occurrenceauth

import (
	"bytes"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-space/internal/testutil/occurrencetls"
)

func transportFixture(t *testing.T, name string) (string, *occurrencetls.Fixture, tlsFiles) {
	t.Helper()
	root, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, "ot-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := occurrencetls.New(t, dir, name)
	return dir, f, tlsFiles{ServerName: f.ServerName, ClientName: f.ClientName, CAFile: f.CAFile, ServerCertFile: f.ServerCertFile, ClientCertFile: f.ClientCertFile, ClientKeyFile: f.ClientKeyFile}
}

func bindSocket(t *testing.T, dir string) (string, net.Listener) {
	t.Helper()
	path := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	return path, l
}

func servePinned(t *testing.T, l net.Listener, c *tls.Config, received *atomic.Int32) {
	t.Helper()
	s := &http.Server{ReadHeaderTimeout: 2 * time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1024))
		if !bytes.Equal(raw, []byte("synthetic private task")) {
			t.Error("unexpected fixture body")
		}
		received.Add(1)
		w.Header().Set(responseHeader, strings.Repeat("a", 64))
		_, _ = w.Write([]byte("{}"))
	})}
	t.Cleanup(func() { _ = s.Close() })
	go func() { _ = s.Serve(tls.NewListener(l, c)) }()
}

func sendTest(t *testing.T, path string, c *tls.Config, endpoint string) error {
	t.Helper()
	_, _, err := exchange(t.Context(), tenant{serverName: c.ServerName, client: privateClient(path, c)}, endpoint, []byte("synthetic private task"))
	return err
}

func TestPrivateSocketPinsBothPeersBeforeHTTP(t *testing.T) {
	for _, kind := range []string{"exact", "same CA wrong leaf", "wrong client from correct CA", "wrong tenant", "without ALPN", "wrong SNI", "TLS 1.2"} {
		t.Run(kind, func(t *testing.T) {
			dir, local, files := transportFixture(t, "tenant-a")
			client, _, err := loadClientTLS(files)
			if err != nil {
				t.Fatal(err)
			}
			peer := local.ServerTLS.Clone()
			switch kind {
			case "same CA wrong leaf":
				wrong, _ := local.OtherServer(t)
				peer.Certificates = []tls.Certificate{wrong}
			case "wrong client from correct CA":
				wrong, _, _ := local.OtherClient(t)
				client.Certificates = []tls.Certificate{wrong}
			case "wrong tenant":
				_, foreign, _ := transportFixture(t, "tenant-b")
				peer = foreign.ServerTLS.Clone()
			case "without ALPN":
				peer.NextProtos = nil
			case "wrong SNI":
				client.ServerName = "unexpected.occurrence.test"
			case "TLS 1.2":
				peer.MinVersion, peer.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
			}
			path, l := bindSocket(t, dir)
			reads := new(atomic.Int32)
			servePinned(t, l, peer, reads)
			operations := []string{dispatchPath, reconcilePath, statusPath, "/internal/v1/schedule-occurrences/cancel"}
			for _, operation := range operations {
				err = sendTest(t, path, client, operation)
				if (err == nil) != (kind == "exact") {
					t.Fatalf("unexpected handshake outcome: accepted=%t", err == nil)
				}
			}
			expected := int32(0)
			if kind == "exact" {
				expected = int32(len(operations))
			}
			if reads.Load() != expected {
				t.Fatalf("HTTP bodies=%d, want %d", reads.Load(), expected)
			}
		})
	}
}

func TestPlaintextSocketReceivesNoCoreBody(t *testing.T) {
	dir, _, files := transportFixture(t, "plaintext")
	client, _, err := loadClientTLS(files)
	if err != nil {
		t.Fatal(err)
	}
	path, l := bindSocket(t, dir)
	captured := make(chan []byte, 1)
	go func() {
		conn, e := l.Accept()
		if e != nil {
			captured <- nil
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 16*1024)
		n, _ := conn.Read(buf)
		captured <- buf[:n]
	}()
	if err = sendTest(t, path, client, dispatchPath); err == nil {
		t.Fatal("plaintext socket accepted")
	}
	raw := <-captured
	if len(raw) == 0 || raw[0] != 22 || bytes.Contains(raw, []byte("synthetic private task")) || bytes.Contains(raw, []byte("POST /")) {
		t.Fatal("plaintext socket did not receive only TLS handshake data")
	}
}

func TestServerPinRotationRequiresReload(t *testing.T) {
	dir, fixture, files := transportFixture(t, "rotation")
	stale, _, err := loadClientTLS(files)
	if err != nil {
		t.Fatal(err)
	}
	renewed, renewedPEM := fixture.OtherServer(t)
	if err = os.WriteFile(files.ServerCertFile, renewedPEM, 0600); err != nil {
		t.Fatal(err)
	}
	current, _, err := loadClientTLS(files)
	if err != nil {
		t.Fatal(err)
	}
	peer := fixture.ServerTLS.Clone()
	peer.Certificates = []tls.Certificate{renewed}
	path, l := bindSocket(t, dir)
	reads := new(atomic.Int32)
	servePinned(t, l, peer, reads)
	if err = sendTest(t, path, stale, dispatchPath); err == nil || reads.Load() != 0 {
		t.Fatal("stale pin authorized rotation automatically")
	}
	if err = sendTest(t, path, current, reconcilePath); err != nil || reads.Load() != 1 {
		t.Fatal("configured rotation did not authorize read-only reconcile")
	}
}

func TestClientKeyRejectsInsecureFilesAndWrongUID(t *testing.T) {
	dir, _, files := transportFixture(t, "ownership")
	for _, test := range []struct {
		uid, gid uint32
		mode     os.FileMode
		allowed  bool
	}{
		{1042, 2042, 0600, true}, {0, 2042, 0440, true}, {0, 0, 0440, false}, {1043, 2042, 0600, false}, {1042, 2042, 0640, false}, {0, 2043, 0440, false},
	} {
		if got := tlsKeyOwnerMode(test.uid, test.gid, test.mode, 1042, 2042); got != test.allowed {
			t.Errorf("unexpected ownership decision: uid=%d gid=%d mode=%o", test.uid, test.gid, test.mode)
		}
	}
	if err := os.Chmod(files.ClientKeyFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadClientTLS(files); err == nil {
		t.Fatal("public private key allowed")
	}
	if err := os.Chmod(files.ClientKeyFile, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "key-link.pem")
	if err := os.Symlink(files.ClientKeyFile, link); err != nil {
		t.Fatal(err)
	}
	files.ClientKeyFile = link
	if _, _, err := loadClientTLS(files); err == nil {
		t.Fatal("symlink private key allowed")
	}
}
