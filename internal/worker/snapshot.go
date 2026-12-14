package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/orpheus-agents/orpheus-space/internal/config"
	"github.com/orpheus-agents/orpheus-space/internal/occurrenceauth"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
	coreapi "github.com/orpheus-agents/orpheus/client"
)

type messageFrontMatter struct {
	Source            string              `json:"source" yaml:"source"`
	ScheduleID        uuid.UUID           `json:"schedule_id" yaml:"schedule_id"`
	OccurrenceID      uuid.UUID           `json:"occurrence_id" yaml:"occurrence_id"`
	OwnerEmail        *string             `json:"owner_email,omitzero" yaml:"owner_email,omitempty"`
	ScheduledAt       time.Time           `json:"scheduled_at" yaml:"scheduled_at"`
	DispatchedAt      time.Time           `json:"-" yaml:"dispatched_at"`
	Timezone          string              `json:"timezone" yaml:"timezone"`
	LastSuccessfulRun *successfulRunTimes `json:"last_successful_run,omitzero" yaml:"last_successful_run,omitempty"`
}

// successfulRunTimes describes a previous completed run, not a data coverage guarantee.
type successfulRunTimes struct {
	ScheduledAt        time.Time  `json:"scheduled_at" yaml:"scheduled_at"`
	ExecutionStartedAt *time.Time `json:"execution_started_at,omitzero" yaml:"execution_started_at,omitempty"`
	FinishedAt         time.Time  `json:"finished_at" yaml:"finished_at"`
}

func successTimes(occ *db.ScheduleOccurrence, location *time.Location) successfulRunTimes {
	result := successfulRunTimes{ScheduledAt: occ.ScheduledAt.In(location), FinishedAt: occ.FinishedAt.In(location)}
	if occ.ExecutionStartedAt != nil {
		result.ExecutionStartedAt = new(occ.ExecutionStartedAt.In(location))
	}
	return result
}

func Builder(cfg config.Config) store.BuildSnapshot { return buildSnapshot(cfg, "") }

// AuthenticatedBuilder uses operator enrollment keyed by exact schedule ID,
// never model metadata, mutable service names or the legacy hook authority.
func AuthenticatedBuilder(cfg config.Config, registry *occurrenceauth.Registry) store.BuildSnapshot {
	cfg.Execution.Bindings = nil
	cfg.Execution.Agent.Instructions = nil
	return func(row db.Schedule, occ db.ScheduleOccurrence, last *db.ScheduleOccurrence, now time.Time) (store.Snapshot, error) {
		key, ok := registry.ContextKey(row.ID, row.OwnerEmail, row.OwnerRevision)
		if !ok {
			return store.Snapshot{}, schedule.Fail(503, "occurrence_admission_unavailable", "Scheduled occurrence admission is unavailable.")
		}
		if row.Model != nil {
			return store.Snapshot{}, schedule.Fail(422, "protected_model_override", "Protected schedules use the provisioned Core profile model.")
		}
		owner := row.OwnerEmail
		row.OwnerEmail = nil // do not send owner email in model text or metadata
		snapshot, err := buildSnapshot(cfg, key)(row, occ, last, now)
		if err != nil {
			return store.Snapshot{}, err
		}
		receipt, err := registry.Mint(row.ID, occ.ID, occ.RequestKey, owner, row.OwnerRevision, row.EditRevision, snapshot.Path, snapshot.Body, occ.ScheduledAt, now)
		if err != nil {
			return store.Snapshot{}, schedule.Fail(503, "occurrence_admission_unavailable", "Scheduled occurrence admission is unavailable.")
		}
		snapshot.Receipt, snapshot.BindingKey = &receipt, key
		return snapshot, nil
	}
}

func buildSnapshot(cfg config.Config, bindingKey string) store.BuildSnapshot {
	return func(row db.Schedule, occ db.ScheduleOccurrence, lastSuccess *db.ScheduleOccurrence, now time.Time) (store.Snapshot, error) {
		location, err := time.LoadLocation(row.Timezone)
		if err != nil {
			return store.Snapshot{}, schedule.Invalid("timezone")
		}
		services, err := schedule.ServiceCodes(row.Services)
		if err != nil {
			return store.Snapshot{}, err
		}
		binding, scope, err := selectBinding(cfg, row, services)
		if err != nil {
			return store.Snapshot{}, err
		}
		configuration := coreapi.ConfigurationInput{Agent: coreapi.AgentInput{Profile: row.Profile, Model: row.Model, Instructions: cfg.Execution.Agent.Instructions}, Sandbox: coreapi.SandboxInput{Template: row.Template, Services: &services}, Limits: &coreapi.LimitsInput{RunTimeoutSeconds: new(cfg.Execution.Limits.RunTimeoutSeconds), MaxSessionTokens: cfg.Execution.Limits.MaxSessionTokens}}
		if binding != nil {
			if binding.Instructions != nil {
				configuration.Agent.Instructions = binding.Instructions
			}
			configuration.Hooks = &coreapi.HooksInput{BeforeRun: binding.BeforeRun, AfterRun: binding.AfterRun}
		}
		fingerprintInput, _ := json.Marshal(struct {
			Configuration coreapi.ConfigurationInput
			Mode          string
			BindingKey    string `json:",omitempty"`
		}{configuration, row.SessionMode, bindingKey})
		if binding != nil {
			fingerprintInput, _ = json.Marshal(struct {
				Base         json.RawMessage
				Scope        map[string]any
				Namespace    string
				Owner        *string
				HookServices []string
			}{fingerprintInput, scope, binding.AuthorityNamespace, row.OwnerEmail, binding.HookServices})
		}
		hash := sha256.Sum256(fingerprintInput)
		fingerprint := hex.EncodeToString(hash[:])
		fields := messageFrontMatter{
			Source: "orpheus_space", ScheduleID: row.ID, OccurrenceID: occ.ID, OwnerEmail: row.OwnerEmail,
			ScheduledAt: occ.ScheduledAt.In(location), DispatchedAt: now.In(location),
			Timezone: row.Timezone,
		}
		if lastSuccess != nil {
			fields.LastSuccessfulRun = new(successTimes(lastSuccess, location))
		}
		frontMatter, err := yaml.Marshal(fields)
		if err != nil {
			return store.Snapshot{}, err
		}
		text := "---\n" + string(frontMatter) + "---\n\n" + row.Prompt
		fields.ScheduledAt = occ.ScheduledAt.UTC()
		if lastSuccess != nil {
			fields.LastSuccessfulRun = new(successTimes(lastSuccess, time.UTC))
		}
		metadata, err := json.Marshal(fields)
		if err != nil {
			return store.Snapshot{}, err
		}
		messages := []coreapi.TextMessage{{Text: text, Metadata: new(json.RawMessage(metadata))}}
		snapshot := store.Snapshot{Path: "/api/v1/sessions", Fingerprint: fingerprint, Reusable: row.SessionMode == "reuse"}
		var body any = coreapi.CreateSession{AllowMultipleRuns: &snapshot.Reusable, Configuration: configuration, Namespace: new("schedule"), ExternalKey: new(row.ID.String()), Messages: messages}
		if snapshot.Reusable && row.ReusableSessionID != nil && row.ReusableFingerprint != nil && *row.ReusableFingerprint == fingerprint {
			snapshot.Path = "/api/v1/sessions/" + row.ReusableSessionID.String() + "/runs"
			body = coreapi.CreateRun{Messages: messages}
		}
		raw, err := json.Marshal(body)
		if err == nil {
			raw, err = bindRequest(raw, binding, scope, row, occ, now)
		}
		snapshot.Body = raw
		return snapshot, err
	}
}
