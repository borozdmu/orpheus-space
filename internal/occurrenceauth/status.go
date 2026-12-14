package occurrenceauth

import (
	"context"
	"time"

	coreapi "github.com/orpheus-agents/orpheus/client"
)

type statusResponse struct {
	Schema       string            `json:"schema"`
	RequestID    string            `json:"request_id"`
	Challenge    string            `json:"challenge"`
	IntentSHA256 string            `json:"intent_sha256"`
	SessionID    string            `json:"session_id"`
	RunID        string            `json:"run_id"`
	Status       coreapi.RunStatus `json:"run_status"`
	StartedAt    *string           `json:"execution_started_at"`
	FinishedAt   *string           `json:"finished_at"`
}

// Status obtains only signed lifecycle metadata. It neither requests nor
// unmarshals a Core Run document, which may contain the private result.
func (r *Registry) Status(ctx context.Context, in Intent, intent SignedIntent, accepted Accepted) (coreapi.Run, error) {
	e, ok := r.lookup(in.ScheduleID)
	if !ok {
		return coreapi.Run{}, ErrUnavailable
	}
	t := e.tenant
	// Authenticate the stored original acceptance, including its pair/digest,
	// before doing a fresh tenant-bound read-only lookup.
	if !equalMAC(accepted.MAC, sign(t.responseKey, responseDomain, accepted.Raw)) {
		return coreapi.Run{}, ErrUnavailable
	}
	var a response
	if err := decodeExact(accepted.Raw, &a, "schema", "request_id", "challenge", "intent_sha256", "session_id", "run_id", "accepted_at"); err != nil {
		return coreapi.Run{}, err
	}
	if _, err := verifyAccepted(t, in, wrapper{RequestID: a.RequestID, Challenge: a.Challenge}, intent, accepted.Raw, accepted.MAC); err != nil || canonicalUUID(a.SessionID) != accepted.SessionID || canonicalUUID(a.RunID) != accepted.RunID {
		return coreapi.Run{}, errInvalid
	}
	auth, _, request, err := makeRequest(intent, nil, false)
	if err != nil {
		return coreapi.Run{}, ErrUnavailable
	}
	raw, mac, err := exchange(ctx, t, statusPath, request)
	if err != nil || !equalMAC(mac, sign(t.responseKey, responseDomain, raw)) {
		return coreapi.Run{}, ErrUnavailable
	}
	var out statusResponse
	if err = decodeExact(raw, &out, "schema", "request_id", "challenge", "intent_sha256", "session_id", "run_id", "run_status", "execution_started_at", "finished_at"); err != nil {
		return coreapi.Run{}, err
	}
	if out.Schema != "scheduled_occurrence_status.v1" || out.RequestID != auth.RequestID || out.Challenge != auth.Challenge || out.IntentSHA256 != hash(intent.Raw) || canonicalUUID(out.SessionID) != accepted.SessionID || canonicalUUID(out.RunID) != accepted.RunID || !out.Status.Valid() {
		return coreapi.Run{}, errInvalid
	}
	run := coreapi.Run{ID: accepted.RunID, SessionID: accepted.SessionID, Status: out.Status}
	for _, ts := range []struct {
		raw  *string
		dest **time.Time
	}{{out.StartedAt, &run.ExecutionStartedAt}, {out.FinishedAt, &run.FinishedAt}} {
		if ts.raw == nil {
			continue
		}
		value, ok := parseTime(*ts.raw)
		if !ok {
			return coreapi.Run{}, errInvalid
		}
		*ts.dest = &value
	}
	terminal := out.Status == coreapi.RunStatusCompleted || out.Status == coreapi.RunStatusFailed || out.Status == coreapi.RunStatusCancelled
	if terminal != (run.FinishedAt != nil) || run.FinishedAt != nil && run.ExecutionStartedAt != nil && run.FinishedAt.Before(*run.ExecutionStartedAt) {
		return coreapi.Run{}, errInvalid
	}
	return run, nil
}
