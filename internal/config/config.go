// Package config loads process environment and the base execution settings.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/pelletier/go-toml/v2"
)

type Execution struct {
	Bindings map[string]ExecutionBinding `toml:"bindings"`
	Agent    struct {
		Profile          string  `toml:"profile"`
		Instructions     *string `toml:"instructions"`
		InstructionsFile string  `toml:"instructions_file"`
	} `toml:"agent"`
	Sandbox struct {
		Template string `toml:"template"`
	} `toml:"sandbox"`
	Limits struct {
		RunTimeoutSeconds int    `toml:"run_timeout_seconds"`
		MaxSessionTokens  *int64 `toml:"max_session_tokens"`
	} `toml:"limits"`
}
type Config struct {
	CoreURL             string
	CoreAPIKey          string
	PrivateWorkerURL    string
	PrivateWorkerAPIKey string
	DatabaseURL         string
	MigrationsDir       string
	APIAddress          string
	SystemAddress       string
	Auth                BrowserAuth
	PublicAPIKeys       []string
	MaxRequestBytes     int64
	RevisionEpoch       string
	WorkerPoll          time.Duration
	Execution           Execution
	Access              Access
}

type Access struct {
	AdminEmails []string `toml:"admin_emails"`
}

func env(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

// FilePath returns the execution TOML path without loading configuration.
func FilePath() string { return env("ORPHEUS_CONFIG_FILE", "orpheus-space.toml") }

func Load() (Config, error)       { return load(true) }
func LoadWorker() (Config, error) { return load(false) }

// ValidatePrivateWorkerEndpoint accepts only an explicit loopback endpoint in
// the worker's network namespace. Error strings never include configured values.
func ValidatePrivateWorkerEndpoint(rawURL, key, coreKey string) error {
	const invalid = "ORPHEUS_PRIVATE_WORKER_URL must be http://127.0.0.1:<1024..65535>"
	if rawURL == "" || key == "" {
		return errors.New("ORPHEUS_PRIVATE_WORKER_URL and ORPHEUS_PRIVATE_WORKER_API_KEY are required for private execution")
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("ORPHEUS_PRIVATE_WORKER_API_KEY must not be empty")
	}
	if key == coreKey {
		return errors.New("ORPHEUS_PRIVATE_WORKER_API_KEY must differ from ORPHEUS_API_KEY")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.Host == "" ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New(invalid)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host != "127.0.0.1" {
		return errors.New(invalid)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1024 || n > 65535 || rawURL != "http://127.0.0.1:"+strconv.Itoa(n) {
		return errors.New(invalid)
	}
	return nil
}

func load(browser bool) (Config, error) {
	c := Config{CoreURL: os.Getenv("ORPHEUS_BASE_URL"), CoreAPIKey: os.Getenv("ORPHEUS_API_KEY"), MigrationsDir: env("ORPHEUS_MIGRATIONS_DIR", "migrations"), DatabaseURL: os.Getenv("DATABASE_URL"), MaxRequestBytes: 1048576}
	c.Auth = BrowserAuth{Mode: env("ORPHEUS_BROWSER_AUTH", "api_only"), PublicURL: os.Getenv("ORPHEUS_PUBLIC_URL")}
	privateExecution := os.Getenv("ORPHEUS_PRIVATE_EXECUTION_VERIFIED") == "true"
	if browser || privateExecution {
		c.RevisionEpoch = os.Getenv("ORPHEUS_SCHEDULE_REVISION_EPOCH")
		if c.RevisionEpoch != "" {
			epoch, err := uuid.Parse(c.RevisionEpoch)
			if err != nil || epoch == uuid.Nil || epoch.String() != c.RevisionEpoch {
				return c, errors.New("ORPHEUS_SCHEDULE_REVISION_EPOCH must be a nonzero canonical UUID")
			}
		}
	}
	poll, err := time.ParseDuration(env("WORKER_POLL_SECONDS", "1") + "s")
	if err != nil || poll <= 0 {
		return c, errors.New("invalid WORKER_POLL_SECONDS")
	}
	c.WorkerPoll = poll
	if c.CoreURL != "" {
		u, err := url.Parse(c.CoreURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
			return c, errors.New("invalid ORPHEUS_BASE_URL")
		}
	}
	if !browser && (c.CoreURL == "" || c.CoreAPIKey == "") {
		return c, errors.New("ORPHEUS_BASE_URL and ORPHEUS_API_KEY are required for worker")
	}
	if !browser && privateExecution {
		c.PrivateWorkerURL = os.Getenv("ORPHEUS_PRIVATE_WORKER_URL")
		c.PrivateWorkerAPIKey = os.Getenv("ORPHEUS_PRIVATE_WORKER_API_KEY")
		if err := ValidatePrivateWorkerEndpoint(c.PrivateWorkerURL, c.PrivateWorkerAPIKey, c.CoreAPIKey); err != nil {
			return c, err
		}
	}
	if c.DatabaseURL == "" {
		return c, errors.New("DATABASE_URL is required")
	}
	if _, err := DatabasePoolConfig(c.DatabaseURL); err != nil {
		return c, errors.New("invalid DATABASE_URL")
	}
	for _, entry := range []struct {
		host, port string
		dest       *string
	}{{"ORPHEUS_HOST", "ORPHEUS_PORT", &c.APIAddress}, {"ORPHEUS_SYSTEM_HOST", "ORPHEUS_SYSTEM_PORT", &c.SystemAddress}} {
		fallback := "8000"
		if entry.port == "ORPHEUS_SYSTEM_PORT" {
			fallback = "9100"
		}
		port := env(entry.port, fallback)
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return c, fmt.Errorf("invalid %s", entry.port)
		}
		*entry.dest = net.JoinHostPort(env(entry.host, "0.0.0.0"), port)
	}
	if err := json.Unmarshal([]byte(env("PUBLIC_API_KEYS", "[]")), &c.PublicAPIKeys); err != nil || c.PublicAPIKeys == nil {
		return c, errors.New("PUBLIC_API_KEYS must be a JSON array")
	}
	for _, key := range c.PublicAPIKeys {
		if strings.TrimSpace(key) == "" {
			return c, errors.New("PUBLIC_API_KEYS contains an empty key")
		}
	}
	if err := c.Auth.validMode(); err != nil {
		return c, err
	}
	// Only serve reads SAML files and session settings; the worker needs the mode alone.
	if browser {
		c.Auth.EntityID, c.Auth.MetadataFile, c.Auth.CertFile, c.Auth.KeyFile = os.Getenv("SAML_SP_ENTITY_ID"), os.Getenv("SAML_IDP_METADATA_FILE"), os.Getenv("SAML_SP_CERT_FILE"), os.Getenv("SAML_SP_KEY_FILE")
		c.Auth.ttlSeconds = os.Getenv("BROWSER_SESSION_TTL_SECONDS")
		c.Auth, err = c.Auth.Validated()
		if err != nil {
			return c, err
		}
		if c.Auth.Mode == "api_only" && len(c.PublicAPIKeys) == 0 {
			return c, errors.New("PUBLIC_API_KEYS is required in api_only mode")
		}
		if c.Auth.Mode == "anonymous" && c.Auth.PublicURL == "" {
			return c, errors.New("ORPHEUS_PUBLIC_URL is required in anonymous mode")
		}
	}
	n, err := strconv.ParseInt(env("MAX_REQUEST_BYTES", "1048576"), 10, 64)
	if err != nil || n < 4096 || n > 1048576 {
		return c, errors.New("MAX_REQUEST_BYTES must be 4096..1048576")
	}
	c.MaxRequestBytes = n
	file, err := os.Open(FilePath())
	if err != nil {
		return c, errors.New("cannot open ORPHEUS_CONFIG_FILE")
	}
	defer func() { _ = file.Close() }()
	var cfg struct {
		Execution Execution `toml:"execution"`
		Access    Access    `toml:"access"`
	}
	cfg.Execution.Limits.RunTimeoutSeconds = 3600
	if err := toml.NewDecoder(file).DisallowUnknownFields().Decode(&cfg); err != nil {
		if decoded, ok := errors.AsType[*toml.DecodeError](err); ok {
			row, column := decoded.Position()
			return c, fmt.Errorf("invalid execution TOML at line %d, column %d", row, column)
		}
		return c, errors.New("invalid execution TOML")
	}
	c.Execution = cfg.Execution
	if err := validateBindings(c.Execution.Bindings); err != nil {
		return c, err
	}
	c.Access = cfg.Access
	seen := make(map[string]bool, len(c.Access.AdminEmails))
	for i, email := range c.Access.AdminEmails {
		normalized, err := schedule.Email(email)
		if err != nil || seen[normalized] {
			return c, errors.New("access.admin_emails must contain distinct valid email addresses")
		}
		seen[normalized] = true
		c.Access.AdminEmails[i] = normalized
	}
	if strings.TrimSpace(c.Execution.Agent.Profile) == "" || strings.TrimSpace(c.Execution.Sandbox.Template) == "" {
		return c, errors.New("execution profile and sandbox template are required")
	}
	if c.Execution.Limits.RunTimeoutSeconds < 1 || c.Execution.Limits.MaxSessionTokens != nil && *c.Execution.Limits.MaxSessionTokens < 1 {
		return c, errors.New("invalid execution limits")
	}
	if c.Execution.Agent.InstructionsFile != "" {
		if c.Execution.Agent.Instructions != nil {
			return c, errors.New("choose instructions or instructions_file")
		}
		raw, err := os.ReadFile(c.Execution.Agent.InstructionsFile)
		if err != nil {
			return c, errors.New("cannot read execution instructions_file")
		}
		c.Execution.Agent.Instructions = new(string(raw))
	}
	slices.Sort(c.PublicAPIKeys)
	return c, nil
}
