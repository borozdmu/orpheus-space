package store

import (
	"testing"

	"github.com/google/uuid"
)

func TestCanonicalUpdateFingerprint(t *testing.T) {
	id := uuid.MustParse("9e5e9fbb-2aa4-46f1-a617-326908986cf6")
	first, err := canonicalUpdate(id, "epoch", "revision", []byte(`{"name":"Test","prompt":"Spec"}`))
	if err != nil {
		t.Fatal(err)
	}
	same, err := canonicalUpdate(id, "epoch", "revision", []byte(`{ "prompt":"\u0053pec", "name":"Test" }`))
	if err != nil || same != first {
		t.Fatal(same, err)
	}
	for _, tc := range []struct {
		id                     uuid.UUID
		epoch, revision, patch string
	}{
		{uuid.New(), "epoch", "revision", `{"name":"Test","prompt":"Spec"}`},
		{id, "next", "revision", `{"name":"Test","prompt":"Spec"}`},
		{id, "epoch", "next", `{"name":"Test","prompt":"Spec"}`},
		{id, "epoch", "revision", `{"name":"Other","prompt":"Spec"}`},
	} {
		got, err := canonicalUpdate(tc.id, tc.epoch, tc.revision, []byte(tc.patch))
		if err != nil || got == first {
			t.Fatal(got, err)
		}
	}
	for _, raw := range []string{`{"name":"x","name":"y"}`, `{"name":"x","\u006eame":"y"}`, `null`, `[]`, `{"unknown":"x"}`, `{"name":42}`, `{} {}`} {
		if _, err := canonicalUpdate(id, "epoch", "revision", []byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}
