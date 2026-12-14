// Package occurrenceauth implements the private Space-to-Core occurrence protocol.
package occurrenceauth

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	dispatchPath   = "/internal/v1/schedule-occurrences/dispatch"
	reconcilePath  = "/internal/v1/schedule-occurrences/reconcile"
	statusPath     = "/internal/v1/schedule-occurrences/status"
	requestHeader  = "X-Orpheus-Scheduled-Occurrence-Request-MAC"
	responseHeader = "X-Orpheus-Scheduled-Occurrence-Response-MAC"
	intentDomain   = "orpheus.scheduled-occurrence.intent.v1\n"
	requestDomain  = "orpheus.scheduled-occurrence.request.v1\n"
	responseDomain = "orpheus.scheduled-occurrence.response.v1\n"
	timeFormat     = "2006-01-02T15:04:05.000000Z"
	maxIntent      = 4096
	maxResponse    = 4096
	// Use Core's default request limit, below the protocol's 2 MiB hard cap.
	maxCoreBody = 1024 * 1024
)

var (
	atom           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@-]{0,127}$`)
	policy         = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	digest         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errInvalid     = errors.New("occurrence_admission_invalid")
	ErrUnavailable = errors.New("occurrence_admission_unavailable")
)

type Binding struct {
	ScheduleID         uuid.UUID `json:"schedule_id"`
	OwnerID            string    `json:"owner_id"`
	OwnerGeneration    int64     `json:"owner_generation"`
	WorkspaceID        uuid.UUID `json:"workspace_id"`
	InstanceID         uuid.UUID `json:"instance_id"`
	RuntimeAgentID     string    `json:"runtime_agent_id"`
	GenerationID       uuid.UUID `json:"generation_id"`
	PolicyAgent        string    `json:"policy_agent"`
	DeploymentID       uuid.UUID `json:"deployment_id"`
	OperatorBindingID  uuid.UUID `json:"operator_binding_id"`
	RegistrationID     uuid.UUID `json:"registration_id"`
	RegistrationDigest string    `json:"registration_digest"`
	TargetDigest       string    `json:"target_digest"`
}

func (b Binding) valid() bool {
	return b.ScheduleID != uuid.Nil && b.WorkspaceID != uuid.Nil && b.RegistrationID != uuid.Nil &&
		b.OwnerGeneration >= 0 && atom.MatchString(b.OwnerID) && atom.MatchString(b.RuntimeAgentID) && policy.MatchString(b.PolicyAgent) &&
		v4(b.InstanceID) && v4(b.GenerationID) && b.InstanceID != b.GenerationID && v4(b.DeploymentID) && v4(b.OperatorBindingID) &&
		digest.MatchString(b.RegistrationDigest) && digest.MatchString(b.TargetDigest)
}

type Intent struct {
	Schema            string    `json:"schema"`
	KeyID             string    `json:"key_id"`
	TenantID          string    `json:"tenant_id"`
	SpaceDeploymentID uuid.UUID `json:"space_deployment_id"`
	DispatchEpoch     uuid.UUID `json:"dispatch_epoch"`
	Binding
	OccurrenceID     uuid.UUID `json:"occurrence_id"`
	ScheduledAt      string    `json:"scheduled_at"`
	DispatchRevision int64     `json:"dispatch_revision"`
	Nonce            uuid.UUID `json:"nonce"`
	DispatchNotAfter string    `json:"dispatch_not_after"`
	RequestPath      string    `json:"request_path"`
	RequestKey       uuid.UUID `json:"request_key"`
	RequestSHA256    string    `json:"request_sha256"`
}

type SignedIntent struct {
	Raw []byte
	MAC string
}

type Accepted struct {
	SessionID uuid.UUID
	RunID     uuid.UUID
	Raw       []byte
	MAC       string
}

type wrapper struct {
	Schema          string `json:"schema"`
	RequestID       string `json:"request_id"`
	Challenge       string `json:"challenge"`
	Intent          string `json:"intent"`
	IntentSignature string `json:"intent_signature"`
	RequestBody     string `json:"request_body,omitempty"`
}

type response struct {
	Schema       string `json:"schema"`
	RequestID    string `json:"request_id"`
	Challenge    string `json:"challenge"`
	IntentSHA256 string `json:"intent_sha256"`
	SessionID    string `json:"session_id"`
	RunID        string `json:"run_id"`
	AcceptedAt   string `json:"accepted_at"`
}

func canonicalUUID(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil || id.String() != s {
		return uuid.Nil
	}
	return id
}

func v4(id uuid.UUID) bool { return id.Version() == 4 && id.Variant() == uuid.RFC4122 }

func validPath(path string) (uuid.UUID, bool) {
	if path == "/api/v1/sessions" {
		return uuid.Nil, true
	}
	raw, ok := strings.CutPrefix(path, "/api/v1/sessions/")
	id, suffix := strings.CutSuffix(raw, "/runs")
	sid := canonicalUUID(id)
	return sid, ok && suffix && sid != uuid.Nil
}

func hash(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }

func sign(key [32]byte, domain string, raw []byte) string {
	mac := hmac.New(sha256.New, key[:])
	_, _ = io.WriteString(mac, domain)
	_, _ = mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func equalMAC(actual, expected string) bool { return hmac.Equal([]byte(actual), []byte(expected)) }

func formatTime(value time.Time) string {
	return value.UTC().Truncate(time.Microsecond).Format(timeFormat)
}

func parseTime(value string) (time.Time, bool) {
	out, err := time.Parse(timeFormat, value)
	return out, err == nil && value == formatTime(out)
}

func freshChallenge() string { var b [32]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

// decodeExact rejects unknown, duplicate, case-variant, missing and null fields.
// Transport envelopes are flat; verify the MAC over the untouched raw bytes first.
func decodeExact(raw []byte, out any, fields ...string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return errInvalid
	}
	allowed := make(map[string]bool, len(fields))
	for _, field := range fields {
		allowed[field] = true
	}
	for dec.More() {
		token, e := dec.Token()
		field, ok := token.(string)
		if e != nil || !ok || !allowed[field] {
			return errInvalid
		}
		delete(allowed, field)
		var value json.RawMessage
		if dec.Decode(&value) != nil || (bytes.Equal(value, []byte("null")) && field != "execution_started_at" && field != "finished_at") {
			return errInvalid
		}
	}
	if _, err = dec.Token(); err != nil || len(allowed) != 0 {
		return errInvalid
	}
	if dec.Decode(new(any)) != io.EOF {
		return errInvalid
	}
	if json.Unmarshal(raw, out) != nil {
		return errInvalid
	}
	return nil
}

func mint(t tenant, b Binding, occurrence, requestKey uuid.UUID, path string, body []byte, revision int64, scheduledAt, now time.Time) (SignedIntent, error) {
	_, pathOK := validPath(path)
	if !b.valid() || occurrence == uuid.Nil || requestKey == uuid.Nil || !pathOK || len(body) == 0 || len(body) > maxCoreBody || revision < 0 || scheduledAt.After(now) || scheduledAt.IsZero() {
		return SignedIntent{}, errInvalid
	}
	intent := Intent{Schema: "scheduled_occurrence_intent.v1", KeyID: t.KeyID, TenantID: t.TenantID, SpaceDeploymentID: t.SpaceDeploymentID, DispatchEpoch: t.DispatchEpoch, Binding: b, OccurrenceID: occurrence, ScheduledAt: formatTime(scheduledAt), DispatchRevision: revision, Nonce: uuid.New(), DispatchNotAfter: formatTime(now.Add(time.Minute)), RequestPath: path, RequestKey: requestKey, RequestSHA256: hash(body)}
	raw, err := json.Marshal(intent)
	if err != nil || len(raw) > maxIntent {
		return SignedIntent{}, errInvalid
	}
	return SignedIntent{Raw: raw, MAC: sign(t.intentKey, intentDomain, raw)}, nil
}

func makeRequest(receipt SignedIntent, body []byte, dispatch bool) (wrapper, string, []byte, error) {
	out := wrapper{Schema: "scheduled_occurrence_request.v1", RequestID: uuid.NewString(), Challenge: freshChallenge(), Intent: base64.RawURLEncoding.EncodeToString(receipt.Raw), IntentSignature: receipt.MAC}
	path := reconcilePath
	if dispatch {
		path = dispatchPath
		out.RequestBody = base64.RawURLEncoding.EncodeToString(body)
	}
	raw, err := json.Marshal(out)
	return out, path, raw, err
}

func verifyAccepted(t tenant, intent Intent, req wrapper, receipt SignedIntent, raw []byte, mac string) (Accepted, error) {
	if !equalMAC(mac, sign(t.responseKey, responseDomain, raw)) {
		return Accepted{}, errInvalid
	}
	var out response
	if err := decodeExact(raw, &out, "schema", "request_id", "challenge", "intent_sha256", "session_id", "run_id", "accepted_at"); err != nil {
		return Accepted{}, err
	}
	sid, rid := canonicalUUID(out.SessionID), canonicalUUID(out.RunID)
	expectedSession, _ := validPath(intent.RequestPath)
	acceptedAt, ok := parseTime(out.AcceptedAt)
	scheduledAt, _ := parseTime(intent.ScheduledAt)
	deadline, _ := parseTime(intent.DispatchNotAfter)
	if out.Schema != "scheduled_occurrence_accepted.v1" || out.RequestID != req.RequestID || out.Challenge != req.Challenge || out.IntentSHA256 != hash(receipt.Raw) || sid == uuid.Nil || rid == uuid.Nil || expectedSession != uuid.Nil && sid != expectedSession || !ok || acceptedAt.Before(scheduledAt) || acceptedAt.After(deadline) {
		return Accepted{}, errInvalid
	}
	return Accepted{SessionID: sid, RunID: rid, Raw: raw, MAC: mac}, nil
}
