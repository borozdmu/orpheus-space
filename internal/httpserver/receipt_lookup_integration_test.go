//go:build integration

package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestEditReceiptHTTPOwnerTransferredInConditionalEdit(t *testing.T) {
	h, server, login := accessFixture(t)
	server.Config.RevisionEpoch = "2d012e19-8f78-4ad0-8271-935b383a80de"
	alice := login(new("alice@example.com"))
	bob := login(new("bob@example.com"))
	admin := login(new("admin@example.com"))
	create := strings.Replace(createBody, `" ALICE@example.com "`, `"alice@example.com"`, 1)
	task := readTask(t, request(t, h, "POST", "/api/v1/schedules", create, admin, 201).Body.Bytes())
	path := "/api/v2/schedules/" + task.ID.String()
	revision := request(t, h, "GET", path, "", admin, 200).Header().Get("Schedule-Revision")
	key := uuid.NewString()
	admin["If-Schedule-Revision"], admin["Idempotency-Key"] = revision, key
	request(t, h, "PATCH", path, `{"owner_email":"bob@example.com","prompt":"Private transferred task"}`, admin, 200)
	alice["Idempotency-Key"], bob["Idempotency-Key"] = key, key
	lookup := path + "/edit-receipt"
	if got := request(t, h, "GET", lookup, "", alice, 200).Body.String(); got != `{"status":"unknown"}`+"\n" {
		t.Fatalf("old owner must receive unknown: %q", got)
	}
	result := request(t, h, "GET", lookup, "", bob, 200)
	var receipt map[string]any
	if err := json.Unmarshal(result.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	appliedRevision, ok := receipt["applied_revision"].(string)
	if len(receipt) != 2 || receipt["status"] != "applied" || !ok || appliedRevision == "" {
		t.Fatalf("new owner did not receive the receipt: %s", result.Body.String())
	}
	for _, forbidden := range []string{"Private transferred task", "alice@example.com", "bob@example.com", "admin@example.com"} {
		if strings.Contains(result.Body.String(), forbidden) {
			t.Fatalf("receipt exposed sensitive field: %q", forbidden)
		}
	}
}

func TestEditReceiptHTTPRequiresCurrentManagementAndDoesNotExposeContent(t *testing.T) {
	h, server, login := accessFixture(t)
	server.Config.RevisionEpoch = "2d012e19-8f78-4ad0-8271-935b383a80de"
	alice := login(new("alice@example.com"))
	bob := login(new("bob@example.com"))
	admin := login(new("admin@example.com"))
	create := strings.Replace(createBody, `" ALICE@example.com "`, `"alice@example.com"`, 1)
	task := readTask(t, request(t, h, "POST", "/api/v1/schedules", create, admin, 201).Body.Bytes())
	path := "/api/v2/schedules/" + task.ID.String()
	revision := request(t, h, "GET", path, "", alice, 200).Header().Get("Schedule-Revision")
	key := uuid.NewString()
	alice["If-Schedule-Revision"], alice["Idempotency-Key"] = revision, key
	request(t, h, "PATCH", path, `{"prompt":"Secret receipt prompt"}`, alice, 200)
	lookup := path + "/edit-receipt"
	result := request(t, h, "GET", lookup, "", alice, 200)
	var receipt map[string]any
	if err := json.Unmarshal(result.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	appliedRevision, ok := receipt["applied_revision"].(string)
	if len(receipt) != 2 || receipt["status"] != "applied" || !ok || appliedRevision == "" || strings.Contains(result.Body.String(), "Secret") {
		t.Fatalf("unexpected receipt: %s", result.Body.String())
	}
	if result.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("receipt can be cached")
	}
	bob["Idempotency-Key"] = key
	unknown := request(t, h, "GET", lookup, "", bob, 200).Body.String()
	if unknown != `{"status":"unknown"}`+"\n" {
		t.Fatalf("unexpected unknown response: %q", unknown)
	}
	missing := "/api/v2/schedules/" + uuid.NewString() + "/edit-receipt"
	if got := request(t, h, "GET", missing, "", bob, 200).Body.String(); got != unknown {
		t.Fatalf("missing schedule distinguished: %q", got)
	}
	request(t, h, "GET", lookup, "", nil, 401)
	request(t, h, "GET", lookup, "", map[string]string{"Authorization": "Bearer key"}, 422)
	request(t, h, "GET", lookup, "", map[string]string{"Authorization": "Bearer key", "Idempotency-Key": uuid.Nil.String()}, 422)
	r := httptest.NewRequest(http.MethodGet, lookup, nil)
	r.Header.Set("Authorization", "Bearer key")
	r.Header.Add("Idempotency-Key", key)
	r.Header.Add("Idempotency-Key", key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 422 {
		t.Fatalf("duplicate idempotency header: %d", w.Code)
	}
	// Administrative reassignment, including an eventual return to the same
	// owner, makes the old receipt unknown rather than exposing prior data.
	request(t, h, "PATCH", "/api/v1/schedules/"+task.ID.String(), `{"owner_email":"bob@example.com"}`, admin, 200)
	if got := request(t, h, "GET", lookup, "", bob, 200).Body.String(); got != unknown {
		t.Fatalf("owner generation leaked receipt: %q", got)
	}
	request(t, h, "PATCH", "/api/v1/schedules/"+task.ID.String(), `{"owner_email":"alice@example.com"}`, admin, 200)
	if got := request(t, h, "GET", lookup, "", alice, 200).Body.String(); got != unknown {
		t.Fatalf("owner ABA leaked receipt: %q", got)
	}
	request(t, h, "DELETE", "/api/v1/schedules/"+task.ID.String(), "", admin, 204)
	admin["Idempotency-Key"] = key
	if got := request(t, h, "GET", lookup, "", admin, 200).Body.String(); got != unknown {
		t.Fatalf("deleted schedule leaked receipt: %q", got)
	}
}
