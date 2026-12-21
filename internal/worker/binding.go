package worker

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/config"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

func selectBinding(cfg config.Config, row db.Schedule, services []string) (*config.ExecutionBinding, map[string]any, error) {
	if row.OwnerEmail != nil && strings.HasPrefix(*row.OwnerEmail, "provider:") {
		// The private dispatch service authenticates each occurrence. A
		// Provider principal cannot borrow a legacy owner's scope or hooks.
		if row.PrivateBinding == nil || *row.PrivateBinding == uuid.Nil || row.PrivateWorkspace == nil ||
			!schedule.ValidProviderOwner(*row.OwnerEmail, *row.PrivateWorkspace) {
			return nil, nil, schedule.Invalid("owner_email")
		}
		return nil, nil, nil
	}
	var selected *config.ExecutionBinding
	for _, service := range services {
		binding, ok := cfg.Execution.Bindings[service]
		if !ok {
			continue
		}
		if selected != nil || row.OwnerEmail == nil || row.Profile != binding.Profile || row.Template != binding.Template {
			return nil, nil, schedule.Invalid("services")
		}
		selected = new(binding)
	}
	if selected == nil {
		return nil, nil, nil
	}
	owner, ok := selected.Owners[*row.OwnerEmail]
	if !ok {
		return nil, nil, schedule.Invalid("owner_email")
	}
	return selected, owner.ScopeContext, nil
}

// bindRequest adds the explicit, operator-configured source authority accepted
// by a compatible core. Hook credentials remain in run-only services.
func bindRequest(raw []byte, binding *config.ExecutionBinding, scope map[string]any, row db.Schedule, occ db.ScheduleOccurrence, now time.Time, epoch string) ([]byte, error) {
	if binding == nil && row.PrivateBinding == nil {
		return raw, nil
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	if binding != nil {
		subject := map[string]string{"namespace": binding.AuthorityNamespace, "id": row.ID.String()}
		access, err := json.Marshal(map[string]any{
			"invocation_id": occ.ID, "subject": subject, "scope_context": scope,
			"allowed_input_subjects": []map[string]string{subject}, "context_observed_at": now.UTC(),
		})
		if err != nil {
			return nil, err
		}
		body["access_context"] = access
		if len(binding.HookServices) > 0 {
			hookServices, err := json.Marshal(binding.HookServices)
			if err != nil {
				return nil, err
			}
			body["services"] = hookServices
		}
	}
	fields := map[string]any{
		"schedule_id": row.ID, "occurrence_id": occ.ID,
		"owner_email": row.OwnerEmail, "scheduled_at": occ.ScheduledAt,
	}
	if row.PrivateBinding != nil {
		if epoch == "" {
			return nil, schedule.Fail(503, "private_execution_unavailable", "Private execution is unavailable.")
		}
		fields["workspace"] = row.PrivateWorkspace
		fields["agent"] = row.PrivateAgent
		fields["binding_id"] = row.PrivateBinding
		fields["schedule_revision"] = store.Revision(epoch, row.ID, row.EditRevision)
		fields["version"] = "private-v1"
	}
	context, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	env, err := json.Marshal(map[string]string{"ORPHEUS_SPACE_CONTEXT": string(context)})
	if err != nil {
		return nil, err
	}
	body["env"] = env
	return json.Marshal(body)
}
