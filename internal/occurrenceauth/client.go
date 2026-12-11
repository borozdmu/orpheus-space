package occurrenceauth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
)

func privateClient(path string) *http.Client {
	transport := &http.Transport{
		MaxConnsPerHost: 8,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			info, err := os.Lstat(path)
			if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0007 != 0 {
				return nil, ErrUnavailable
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}
	return &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// ContextKey gates execution and invalidates reusable sessions when any frozen
// binding changes. The boolean never follows a mutable service/model selection.
func (r *Registry) ContextKey(scheduleID uuid.UUID, ownerEmail *string, generation int64) (string, bool) {
	e, ok := r.lookup(scheduleID)
	if !ok || ownerEmail == nil || *ownerEmail != e.spec.OwnerEmail || generation != e.spec.OwnerGeneration {
		return "", false
	}
	raw, err := json.Marshal(e.spec.Binding)
	if err != nil {
		return "", false
	}
	return hash(append([]byte("orpheus.space.reuse.v1\n"+e.tenant.TenantID+"\n"+e.tenant.SpaceDeploymentID.String()+"\n"+e.tenant.DispatchEpoch.String()+"\n"), raw...)), true
}

func (r *Registry) Mint(scheduleID, occurrenceID, requestKey uuid.UUID, ownerEmail *string, generation, revision int64, path string, body []byte, scheduledAt, now time.Time) (SignedIntent, error) {
	if _, ok := r.ContextKey(scheduleID, ownerEmail, generation); !ok {
		return SignedIntent{}, ErrUnavailable
	}
	e, _ := r.lookup(scheduleID)
	return mint(e.tenant, e.spec.Binding, occurrenceID, requestKey, path, body, revision, scheduledAt, now)
}

// VerifyStored binds a persisted receipt to its exact occurrence tuple and the
// current provisioned epoch. Rotation/lost continuity is never a new intent.
func (r *Registry) VerifyStored(scheduleID, occurrenceID, requestKey uuid.UUID, ownerGeneration int64, path string, body []byte, scheduledAt time.Time, receipt SignedIntent) (Intent, error) {
	e, ok := r.lookup(scheduleID)
	if !ok || len(receipt.Raw) > maxIntent || !equalMAC(receipt.MAC, sign(e.tenant.intentKey, intentDomain, receipt.Raw)) {
		return Intent{}, ErrUnavailable
	}
	t := e.tenant
	var in Intent
	if json.Unmarshal(receipt.Raw, &in) != nil || in.Schema != "scheduled_occurrence_intent.v1" || in.KeyID != t.KeyID || in.TenantID != t.TenantID || in.SpaceDeploymentID != t.SpaceDeploymentID || in.DispatchEpoch != t.DispatchEpoch || in.Binding != e.spec.Binding || in.OccurrenceID != occurrenceID || in.RequestKey != requestKey || in.OwnerGeneration != ownerGeneration || in.RequestPath != path || in.RequestSHA256 != hash(body) || in.ScheduledAt != formatTime(scheduledAt) {
		return Intent{}, ErrUnavailable
	}
	return in, nil
}

func (r *Registry) Send(ctx context.Context, in Intent, receipt SignedIntent, body []byte, dispatch bool) (Accepted, error) {
	e, ok := r.lookup(in.ScheduleID)
	if !ok {
		return Accepted{}, ErrUnavailable
	}
	t := e.tenant
	outer, path, raw, err := makeRequest(receipt, body, dispatch)
	if err != nil {
		return Accepted{}, ErrUnavailable
	}
	signed, mac, err := exchange(ctx, t, path, raw)
	if err != nil {
		return Accepted{}, err
	}
	return verifyAccepted(t, in, outer, receipt, signed, mac)
}

func exchange(ctx context.Context, t tenant, path string, raw []byte) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://occurrence-core"+path, bytes.NewReader(raw))
	if err != nil {
		return nil, "", ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(requestHeader, sign(t.requestKey, requestDomain+path+"\n", raw))
	res, err := t.client.Do(req)
	if err != nil {
		return nil, "", ErrUnavailable
	}
	defer func() { _ = res.Body.Close() }()
	headers := res.Header.Values(responseHeader)
	if res.StatusCode != http.StatusOK || len(headers) != 1 {
		return nil, "", ErrUnavailable
	}
	signed, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(signed) > maxResponse {
		return nil, "", ErrUnavailable
	}
	return signed, headers[0], nil
}

func DispatchAllowed(in Intent, now time.Time) bool {
	deadline, ok := parseTime(in.DispatchNotAfter)
	return ok && now.Before(deadline)
}
