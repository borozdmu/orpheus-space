package occurrenceauth

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAcceptanceRequiresExactRawMACAndChallenge(t *testing.T) {
	tenant := tenant{responseKey: [32]byte{1}}
	sid, rid := uuid.New(), uuid.New()
	intent := Intent{RequestPath: "/api/v1/sessions/" + sid.String() + "/runs", ScheduledAt: "2026-12-01T10:00:00.000000Z", DispatchNotAfter: "2026-12-01T10:01:00.000000Z"}
	receipt := SignedIntent{Raw: []byte(`{"frozen":true}`), MAC: strings.Repeat("a", 64)}
	challenge, path, _, err := makeRequest(receipt, []byte(`{ }`), true)
	if err != nil || path != dispatchPath || challenge.RequestBody != "eyB9" {
		t.Fatal("wrong request bytes")
	}
	lookup, lookupPath, _, err := makeRequest(receipt, nil, false)
	if err != nil || lookupPath != reconcilePath || lookup.RequestBody != "" || lookup.Challenge == challenge.Challenge || lookup.RequestID == challenge.RequestID || lookup.Intent != challenge.Intent {
		t.Fatal("bad challenge or lookup")
	}
	response := response{Schema: "scheduled_occurrence_accepted.v1", RequestID: challenge.RequestID, Challenge: challenge.Challenge, IntentSHA256: hash(receipt.Raw), SessionID: sid.String(), RunID: rid.String(), AcceptedAt: intent.ScheduledAt}
	raw, _ := json.Marshal(response)
	mac := sign(tenant.responseKey, responseDomain, raw)
	if got, err := verifyAccepted(tenant, intent, challenge, receipt, raw, mac); err != nil || got.RunID != rid {
		t.Fatalf("valid proof failed: %v", err)
	}
	if _, err := verifyAccepted(tenant, intent, lookup, receipt, raw, mac); err == nil {
		t.Fatal("old challenge accepted")
	}
	if _, err := verifyAccepted(tenant, intent, challenge, receipt, append(raw, '\n'), mac); err == nil {
		t.Fatal("tampered raw proof accepted")
	}
	for _, mutate := range []func(*string){
		func(s *string) { *s = strings.Replace(*s, `"schema":`, `"challenge":"repeat","schema":`, 1) },
		func(s *string) { *s = strings.Replace(*s, `"schema":`, `"Schema":`, 1) },
		func(s *string) { *s = strings.Replace(*s, sid.String(), uuid.NewString(), 1) },
		func(s *string) { *s = strings.Replace(*s, "00.000000Z", "00.000Z", 1) },
		func(s *string) { *s = strings.Replace(*s, "10:00:00", "10:01:01", 1) },
	} {
		changed := string(raw)
		mutate(&changed)
		if _, err := verifyAccepted(tenant, intent, challenge, receipt, []byte(changed), sign(tenant.responseKey, responseDomain, []byte(changed))); err == nil {
			t.Fatal("invalid signed acceptance passed")
		}
	}
}

func TestWireCanonicalTimeAndPath(t *testing.T) {
	when := time.Date(2026, 12, 1, 13, 00, 00, 1009, time.FixedZone("local", 3*3600))
	if when := formatTime(when); when != "2026-12-01T10:00:00.000001Z" {
		t.Fatal(when)
	}
	id := uuid.NewString()
	for _, bad := range []string{"https://core/api/v1/sessions", "/api/v1/sessions?x=1", "/api/v1/sessions/" + strings.ToUpper(id) + "/runs", "/api/v1/sessions/" + id + "/runs/"} {
		if _, ok := validPath(bad); ok {
			t.Fatalf("noncanonical Core path: %s", bad)
		}
	}
}
