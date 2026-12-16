package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "space.toml")
	if err := os.WriteFile(path, []byte("[execution.agent]\nprofile='default'\n[execution.sandbox]\ntemplate='codex'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"WORKER_POLL_SECONDS": "1", "ORPHEUS_BASE_URL": "", "ORPHEUS_API_KEY": "", "DATABASE_URL": "postgres://user:pass@localhost/db", "ORPHEUS_CONFIG_FILE": path, "PUBLIC_API_KEYS": "[\"test-key\"]", "ORPHEUS_BROWSER_AUTH": "api_only", "ORPHEUS_PUBLIC_URL": "", "ORPHEUS_SCHEDULE_REVISION_EPOCH": "", "MAX_REQUEST_BYTES": "1048576", "ORPHEUS_PORT": "8000", "ORPHEUS_SYSTEM_PORT": "9100"} {
		t.Setenv(k, v)
	}
	return path
}
func TestRevisionEpoch(t *testing.T) {
	fixture(t)
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"", true},
		{"2d012e19-8f78-4ad0-8271-935b383a80de", true},
		{"00000000-0000-0000-0000-000000000000", false},
		{"2D012E19-8F78-4AD0-8271-935B383A80DE", false},
		{"invalid", false},
	} {
		t.Setenv("ORPHEUS_SCHEDULE_REVISION_EPOCH", tc.value)
		cfg, err := Load()
		if (err == nil) != tc.valid || err == nil && cfg.RevisionEpoch != tc.value {
			t.Fatalf("epoch %q: %#v %v", tc.value, cfg, err)
		}
	}
}

func TestConfigModesAndEnvironment(t *testing.T) {
	fixture(t)
	cfg, err := Load()
	if err != nil || cfg.Auth.Mode != "api_only" || cfg.Execution.Limits.RunTimeoutSeconds != 3600 {
		t.Fatal(cfg, err)
	}
	t.Setenv("PUBLIC_API_KEYS", "[]")
	if _, err := Load(); err == nil {
		t.Fatal("missing keys accepted")
	}
	t.Setenv("ORPHEUS_BROWSER_AUTH", "anonymous")
	t.Setenv("ORPHEUS_PUBLIC_URL", "http://localhost:8010")
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ key, value string }{{"ORPHEUS_BROWSER_AUTH", "saml"}, {"ORPHEUS_BROWSER_AUTH", "typo"}, {"PUBLIC_API_KEYS", "null"}, {"PUBLIC_API_KEYS", "[\"\"]"}, {"ORPHEUS_PUBLIC_URL", "https://user:pass@example.com"}, {"ORPHEUS_PUBLIC_URL", "http://localhost:8010/"}, {"ORPHEUS_PORT", "0"}, {"MAX_REQUEST_BYTES", "0"}, {"DATABASE_URL", ""}} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}
func TestExecutionConfiguration(t *testing.T) {
	path := fixture(t)
	instructions := filepath.Join(t.TempDir(), "instructions.md")
	if err := os.WriteFile(instructions, []byte("Inspect incidents"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{"[execution.agent]\nprofile='default'\ninstructions_file='" + instructions + "'\n[execution.sandbox]\ntemplate='codex'", true},
		{"[execution.agent]\nprofile='default'\ninstructions_file='" + instructions + "'\ninstructions='both'\n[execution.sandbox]\ntemplate='codex'", false},
		{"[execution.agent]\nprofile='default'\nunknown='field'\n[execution.sandbox]\ntemplate='codex'", false},
		{"[execution.agent]\nprofile='default'", false},
		{"[execution.agent]\nprofile='default'\n[execution.sandbox]\ntemplate='codex'\nenv_from=['A']", false},
		{"[execution.agent]\nprofile='default'\n[execution.sandbox]\ntemplate='codex'\nservices=['a']", false},
		{"[execution.agent]\nprofile='default'\n[execution.sandbox]\ntemplate='codex'\n[execution.limits]\nrun_timeout_seconds=0", false},
	} {
		if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load()
		if (err == nil) != tc.valid {
			t.Fatalf("%v %v", cfg, err)
		}
		if tc.valid && (cfg.Execution.Agent.Instructions == nil || *cfg.Execution.Agent.Instructions != "Inspect incidents") {
			t.Fatal("instructions not loaded")
		}
	}
}

func TestTOMLErrorPositionWithoutValues(t *testing.T) {
	path := fixture(t)
	for _, body := range []string{"[execution.agent]\nprofile=secret-value", "[execution.agent]\nunknown='secret-value'"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "line 2, column") || strings.Contains(err.Error(), "secret-value") {
			t.Fatal(err)
		}
	}
}

func TestWorkerConfiguration(t *testing.T) {
	fixture(t)
	t.Setenv("PUBLIC_API_KEYS", "[]")
	if _, err := LoadWorker(); err == nil {
		t.Fatal("worker accepted missing core")
	}
	t.Setenv("ORPHEUS_BASE_URL", "http://core.test")
	t.Setenv("ORPHEUS_API_KEY", "core-key")
	if _, err := LoadWorker(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORPHEUS_BASE_URL", "http://user:secret@core.test")
	if _, err := LoadWorker(); err == nil {
		t.Fatal("embedded credentials accepted")
	}
}

func TestOptionalInstructions(t *testing.T) {
	path := fixture(t)
	cfg, err := Load()
	if err != nil || cfg.Execution.Agent.Instructions != nil {
		t.Fatal(cfg, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), "profile='default'", "profile='default'\ninstructions=''", 1))
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load()
	if err != nil || cfg.Execution.Agent.Instructions == nil || *cfg.Execution.Agent.Instructions != "" {
		t.Fatal(cfg, err)
	}
}

func TestWorkerPollInterval(t *testing.T) {
	fixture(t)
	if err := os.Unsetenv("WORKER_POLL_SECONDS"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil || cfg.WorkerPoll != time.Second {
		t.Fatal(cfg.WorkerPoll, err)
	}
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"0.25", 250 * time.Millisecond}, {"30", 30 * time.Second}, {"0", 0}, {"-1", 0}, {"invalid", 0}, {"", 0}, {"999999999999999999", 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("WORKER_POLL_SECONDS", tc.value)
			cfg, err := Load()
			if tc.want == 0 {
				if err == nil {
					t.Fatal("invalid interval accepted")
				}
				return
			}
			if err != nil || cfg.WorkerPoll != tc.want {
				t.Fatal(cfg.WorkerPoll, err)
			}
		})
	}
}

func TestWorkerDoesNotLoadSAML(t *testing.T) {
	fixture(t)
	t.Setenv("ORPHEUS_BASE_URL", "http://core.test")
	t.Setenv("ORPHEUS_API_KEY", "core-key")
	t.Setenv("ORPHEUS_BROWSER_AUTH", "saml")
	t.Setenv("SAML_SP_KEY_FILE", "/missing/key")
	t.Setenv("SAML_IDP_METADATA_FILE", "/missing/metadata")
	t.Setenv("BROWSER_SESSION_TTL_SECONDS", "invalid")
	if _, err := LoadWorker(); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("serve accepted invalid SAML settings")
	}
	t.Setenv("ORPHEUS_BROWSER_AUTH", "invalid")
	if _, err := LoadWorker(); err == nil {
		t.Fatal("worker accepted unknown mode")
	}
}

func TestPrivateWorkerEndpointConfiguration(t *testing.T) {
	fixture(t)
	t.Setenv("ORPHEUS_BASE_URL", "http://core.test")
	t.Setenv("ORPHEUS_API_KEY", "core-secret")
	t.Setenv("ORPHEUS_PRIVATE_EXECUTION_VERIFIED", "false")
	t.Setenv("ORPHEUS_PRIVATE_WORKER_URL", "https://invalid.example")
	t.Setenv("ORPHEUS_PRIVATE_WORKER_API_KEY", "core-secret")
	cfg, err := LoadWorker()
	if err != nil || cfg.PrivateWorkerURL != "" || cfg.PrivateWorkerAPIKey != "" {
		t.Fatal("disabled private execution changed legacy worker configuration", cfg, err)
	}
	t.Setenv("ORPHEUS_PRIVATE_EXECUTION_VERIFIED", "true")
	for _, tc := range []struct {
		name, rawURL, key string
		valid             bool
	}{
		{"valid-low", "http://127.0.0.1:1024", "private-secret", true},
		{"valid-high", "http://127.0.0.1:65535", "private-secret", true},
		{"missing-url", "", "private-secret", false},
		{"missing-key", "http://127.0.0.1:19447", "", false},
		{"blank-key", "http://127.0.0.1:19447", "   ", false},
		{"shared-key", "http://127.0.0.1:19447", "core-secret", false},
		{"https", "https://127.0.0.1:19447", "private-secret", false},
		{"hostname", "http://localhost:19447", "private-secret", false},
		{"other-loopback", "http://127.0.0.2:19447", "private-secret", false},
		{"ipv6", "http://[::1]:19447", "private-secret", false},
		{"port-low", "http://127.0.0.1:1023", "private-secret", false},
		{"port-high", "http://127.0.0.1:65536", "private-secret", false},
		{"port-zero", "http://127.0.0.1:0", "private-secret", false},
		{"port-leading-zero", "http://127.0.0.1:019447", "private-secret", false},
		{"path", "http://127.0.0.1:19447/api", "private-secret", false},
		{"slash", "http://127.0.0.1:19447/", "private-secret", false},
		{"query", "http://127.0.0.1:19447?x=1", "private-secret", false},
		{"fragment", "http://127.0.0.1:19447#x", "private-secret", false},
		{"userinfo", "http://user@127.0.0.1:19447", "private-secret", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORPHEUS_PRIVATE_WORKER_URL", tc.rawURL)
			t.Setenv("ORPHEUS_PRIVATE_WORKER_API_KEY", tc.key)
			cfg, err := LoadWorker()
			if (err == nil) != tc.valid {
				t.Fatalf("%#v %v", cfg, err)
			}
			if tc.valid && (cfg.PrivateWorkerURL != tc.rawURL || cfg.PrivateWorkerAPIKey != tc.key) {
				t.Fatal(cfg)
			}
			if err != nil && (strings.Contains(err.Error(), "private-secret") || strings.Contains(err.Error(), "core-secret")) {
				t.Fatal("private configuration error leaked the secret")
			}
		})
	}
}
