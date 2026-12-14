//go:build integration && legacyfixture

package httpserver

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
)

const legacySpaceRevision = "2bdf9d71b90530c03fcdeb0029e26464341a6dd3"

func TestLegacySpaceRuntimeRollback(t *testing.T) {
	binary, root := os.Getenv("TEST_LEGACY_SPACE_BINARY"), os.Getenv("TEST_LEGACY_SPACE_SOURCE")
	if binary == "" || root == "" {
		t.Fatal("an exact, locally built v0.10.2 fixture is required")
	}
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]string{}
	for _, v := range info.Settings {
		settings[v.Key] = v.Value
	}
	if settings["vcs.revision"] != legacySpaceRevision || settings["vcs.modified"] != "false" {
		t.Fatal("legacy fixture binary is unpinned or dirty")
	}
	admin := testutil.Database(t)
	legacy := privateRole(t, admin, "space_legacy_rollback_fixture", map[string]string{
		"schedules": "SELECT, INSERT, UPDATE", "schedule_occurrences": "SELECT, INSERT, UPDATE", "goose_db_version": "SELECT",
	})
	privateDB := privateRole(t, admin, "space_private_api", map[string]string{
		"schedules": "SELECT, INSERT, UPDATE", "schedule_occurrences": "SELECT, UPDATE", "private_schedule_receipts": "SELECT, INSERT",
	})
	now := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Minute)
	dbStore := func(poolRole bool) *store.Store {
		connection := legacy
		if poolRole {
			connection = privateDB
		}
		return &store.Store{Pool: connection, DefaultProfile: "default", DefaultTemplate: "sandbox", Catalog: testutil.Catalog{}, Now: func() time.Time { return now }, PrivateExecution: poolRole}
	}
	legacyStore, privateStore := dbStore(false), dbStore(true)
	if err := legacyStore.CheckRole(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if err := privateStore.CheckRole(t.Context(), "space_private_api"); err != nil {
		t.Fatal(err)
	}
	input := schedule.Input{Name: "Public fixture", Prompt: "unique public legacy fixture", Cron: "* * * * *", Timezone: "UTC", Status: "active", SessionMode: "new", OwnerEmail: new("fixture@example.com")}
	public, err := legacyStore.Create(t.Context(), access.Principal{ManageAll: true}, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	input.Name, input.Prompt, input.Status = "Private fixture", "unique private fixture", "paused"
	binding, epoch := store.PrivateScope{Workspace: "fixture:workspace", Agent: "fixture:agent.gen1", Binding: uuid.New()}, uuid.NewString()
	private, rev, err := privateStore.CreatePrivate(t.Context(), binding, input, uuid.New(), epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = privateStore.UpdatePrivate(t.Context(), binding, private.ID, []byte(`{"status":"active"}`), epoch, rev, uuid.New()); err != nil {
		t.Fatal(err)
	}
	var dispatched sync.Map
	oldCore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions" {
			var input struct {
				ExternalKey string `json:"external_key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				w.WriteHeader(422)
				return
			}
			dispatched.Store(input.ExternalKey, true)
			w.WriteHeader(202)
			_ = json.NewEncoder(w).Encode(map[string]uuid.UUID{"session_id": uuid.New(), "run_id": uuid.New()})
			return
		}
		_, _ = io.WriteString(w, `{"status":"running"}`)
	}))
	t.Cleanup(oldCore.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	t.Cleanup(cancel)
	// Use the runtime identity with the fixture schema as its search path. The
	// migration owner and private role credentials are never passed to v0.10.2.
	cfg := legacy.Config().ConnConfig
	pgURL := fmt.Sprintf("postgresql://%s:%s@%s:%d/%s?search_path=%s&sslmode=disable", cfg.User, cfg.Password, cfg.Host, cfg.Port, cfg.Database, cfg.RuntimeParams["search_path"])
	port := func() string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		result := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		return result
	}
	launch := func(command, apiPort string) {
		t.Helper()
		c := exec.CommandContext(ctx, binary, command)
		c.Env = []string{
			"ORPHEUS_BASE_URL=" + oldCore.URL,
			"ORPHEUS_API_KEY=legacy-fixture-only",
			"DATABASE_URL=" + pgURL,
			"ORPHEUS_CONFIG_FILE=" + filepath.Join(root, "orpheus-space.toml.dist"),
			"ORPHEUS_MIGRATIONS_DIR=" + filepath.Join(root, "migrations"),
			"ORPHEUS_SYSTEM_HOST=127.0.0.1", "ORPHEUS_SYSTEM_PORT=" + port(),
			"ORPHEUS_HOST=127.0.0.1", "ORPHEUS_PORT=" + apiPort,
			`PUBLIC_API_KEYS=["legacy-fixture-key"]`,
			"TZ=UTC",
		}
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = c.Process.Kill()
			_ = c.Wait()
		})
	}
	launch("worker", port())
	apiPort := port()
	launch("serve", apiPort)
	client := http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	code := func(id uuid.UUID) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+apiPort+"/api/v1/schedules/"+id.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer legacy-fixture-key")
		res, err := client.Do(req)
		if err != nil {
			return 0
		}
		defer func() { _ = res.Body.Close() }()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}
	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("exact legacy API/worker never accepted the public fixture")
		case <-timer.C:
			var state string
			if err := admin.QueryRow(ctx, "SELECT state FROM schedule_occurrences WHERE schedule_id=$1", public.ID).Scan(&state); err != nil || state != "accepted" || code(public.ID) != 200 {
				continue
			}
		}
		break
	}
	if privateCode := code(private.ID); privateCode != 404 {
		t.Fatal("exact legacy API reached private row", privateCode)
	}
	if _, ok := dispatched.Load(public.ID.String()); !ok {
		t.Fatal("legacy worker never dispatched public fixture")
	}
	if _, ok := dispatched.Load(private.ID.String()); ok {
		t.Fatal("legacy worker dispatched private fixture")
	}
	var count int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM schedule_occurrences WHERE schedule_id=$1", private.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("legacy worker planned a due private row", count, err)
	}
}
