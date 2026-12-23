package httpserver

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
)

// PrivatePeers binds each operator-pinned gateway key to one workspace.
// A key cannot select a different workspace using request headers.
type PrivatePeers struct {
	TLS            *tls.Config
	workspaceByPin map[[sha256.Size]byte]string
	readerByPin    map[[sha256.Size]byte]string
}

// PrivateTLSWithReaders leaves existing gateway pins unchanged and gives the
// separate receipt-reader pins a strictly read-only server-side role.
func PrivateTLSWithReaders(cert tls.Certificate, rawPins, rawReaderPins string) (*PrivatePeers, error) {
	var input map[string]string
	if !jsontext.Value(rawPins).IsValid() || json.Unmarshal([]byte(rawPins), &input) != nil || len(input) == 0 {
		return nil, errors.New("invalid private gateway key map")
	}
	p := &PrivatePeers{workspaceByPin: make(map[[sha256.Size]byte]string, len(input)), readerByPin: make(map[[sha256.Size]byte]string)}
	for key, workspace := range input {
		pin, err := hex.DecodeString(key)
		if err != nil || len(pin) != sha256.Size || key != hex.EncodeToString(pin) || !store.ValidPrivateComponent(workspace) {
			return nil, errors.New("invalid key or workspace in private gateway key map")
		}
		p.workspaceByPin[[sha256.Size]byte(pin)] = workspace
	}
	if rawReaderPins != "" {
		var readers map[string]string
		if !jsontext.Value(rawReaderPins).IsValid() || json.Unmarshal([]byte(rawReaderPins), &readers) != nil || len(readers) == 0 {
			return nil, errors.New("invalid private receipt reader key map")
		}
		for key, workspace := range readers {
			pin, err := hex.DecodeString(key)
			if err != nil || len(pin) != sha256.Size || key != hex.EncodeToString(pin) || !store.ValidPrivateComponent(workspace) {
				return nil, errors.New("invalid private receipt reader key or workspace")
			}
			id := [sha256.Size]byte(pin)
			if _, exists := p.workspaceByPin[id]; exists {
				return nil, errors.New("private receipt reader key overlaps gateway key")
			}
			p.readerByPin[id] = workspace
		}
	}
	p.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if p.workspace(state) == "" {
				return errors.New("private gateway TLS identity rejected")
			}
			return nil
		},
	}
	return p, nil
}

func (p *PrivatePeers) workspace(state tls.ConnectionState) string {
	if p == nil || state.Version != tls.VersionTLS13 || len(state.PeerCertificates) == 0 {
		return ""
	}
	peer := state.PeerCertificates[0]
	now := time.Now()
	if now.Before(peer.NotBefore) || now.After(peer.NotAfter) || !slices.Contains(peer.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return ""
	}
	key := sha256.Sum256(peer.RawSubjectPublicKeyInfo)
	if workspace := p.workspaceByPin[key]; workspace != "" {
		return workspace
	}
	return p.readerByPin[key]
}

func (p *PrivatePeers) reader(state tls.ConnectionState) bool {
	return len(state.PeerCertificates) != 0 && p.readerByPin[sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)] != ""
}

const privatePath = "/internal/v1/private-schedules"

type privateHTTP struct {
	store *store.Store
	core  CoreReader
	epoch string
}

type privateRequest struct {
	scope store.PrivateScope
	key   uuid.UUID
	id    uuid.UUID
}

func singleHeader(r *http.Request, name string) string {
	values := r.Header.Values(name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func canonicalUUID(raw string) uuid.UUID {
	id, err := uuid.Parse(raw)
	if err != nil || id.String() != raw {
		return uuid.Nil
	}
	return id
}

// PrivateHandlerWithReader must only be served on the dedicated TLS listener.
// It rechecks the TLS peer even if accidentally mounted by an HTTP caller.
// It never routes a receipt-reader request to the write-capable pool. Both the
// HTTP role and DB role must be configured.
func PrivateHandlerWithReader(storage, reader *store.Store, epoch string, peers *PrivatePeers, core CoreReader) http.Handler {
	p := privateHTTP{store: storage, epoch: epoch, core: core}
	ro := privateHTTP{store: reader, epoch: epoch}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+privatePath, p.list)
	mux.HandleFunc("POST "+privatePath, p.route(p.create, true))
	mux.HandleFunc("GET "+privatePath+"/create-receipt", p.route(p.receipt, true))
	mux.HandleFunc("POST "+privatePath+"/create-receipt", p.route(p.verifyCreateReceipt, true))
	mux.HandleFunc("GET "+privatePath+"/{id}", p.route(p.read, false))
	mux.HandleFunc("GET "+privatePath+"/{id}/metadata", p.route(p.metadata, false))
	mux.HandleFunc("PATCH "+privatePath+"/{id}", p.route(p.edit, true))
	mux.HandleFunc("DELETE "+privatePath+"/{id}", p.route(p.edit, true))
	mux.HandleFunc("GET "+privatePath+"/{id}/edit-receipt", p.route(p.receipt, true))
	mux.HandleFunc("GET "+privatePath+"/{id}/occurrences", p.route(p.history, false))
	mux.HandleFunc("GET "+privatePath+"/{id}/occurrences/{occurrence}", p.route(p.occurrence, false))
	mux.HandleFunc("GET "+privatePath+"/{id}/occurrences/{occurrence}/result", p.route(p.result, false))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.TLS == nil || !r.TLS.HandshakeComplete {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		workspace := peers.workspace(*r.TLS)
		if workspace == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if workspace != singleHeader(r, "Schedule-Workspace") {
			privateError(w, schedule.Fail(403, "private_workspace_forbidden", "Gateway is not authorized for this workspace."))
			return
		}
		if canonicalUUID(epoch) == uuid.Nil {
			privateError(w, schedule.Fail(503, "schedule_revision_unavailable", "Private schedules are unavailable."))
			return
		}
		if peers.reader(*r.TLS) {
			if reader == nil || r.URL.RawQuery != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			err := store.SameReceiptDatabase(ctx, storage, reader)
			if err == nil {
				err = reader.CheckPrivateReceiptReaderRole(ctx)
			}
			cancel()
			if err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == privatePath+"/receipt-reader-capabilities" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"schema":"space-private-receipt-reader.v3","writable":false,"occurrence":"exact-v2"}`)
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == privatePath+"/create-receipt" {
				ro.route(ro.verifyCreateReceipt, true)(w, r)
				return
			}
			id := strings.TrimPrefix(r.URL.Path, privatePath+"/")
			parts := strings.Split(id, "/")
			if r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "occurrences" &&
				canonicalUUID(parts[0]) != uuid.Nil && canonicalUUID(parts[2]) != uuid.Nil {
				r.SetPathValue("id", parts[0])
				r.SetPathValue("occurrence", parts[2])
				ro.route(ro.receiptReaderOccurrence, false)(w, r)
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == privatePath+"/"+id && canonicalUUID(id) != uuid.Nil {
				r.SetPathValue("id", id)
				ro.route(ro.readReceiptCard, false)(w, r)
				return
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (p privateHTTP) route(handle func(http.ResponseWriter, *http.Request, privateRequest) error, requireKey bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// HEAD and query parameters are not part of this credentialed contract.
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		a := privateRequest{scope: store.PrivateScope{
			Workspace: singleHeader(r, "Schedule-Workspace"), Agent: singleHeader(r, "Schedule-Agent"),
			Binding: canonicalUUID(singleHeader(r, "Schedule-Binding")),
		}}
		if !a.scope.Valid() {
			privateError(w, schedule.InvalidAt("header", "schedule_scope"))
			return
		}
		if raw := r.PathValue("id"); raw != "" {
			a.id = canonicalUUID(raw)
			if a.id == uuid.Nil {
				privateError(w, schedule.Fail(404, "schedule_not_found", "Schedule not found."))
				return
			}
		}
		if requireKey {
			a.key = canonicalUUID(singleHeader(r, "Idempotency-Key"))
			if a.key == uuid.Nil {
				privateError(w, schedule.InvalidAt("header", "Idempotency-Key"))
				return
			}
		}
		if err := handle(w, r, a); err != nil {
			privateError(w, err)
		}
	}
}

func privateError(w http.ResponseWriter, err error) {
	if problem, ok := errors.AsType[*schedule.Error](err); ok {
		privateJSON(w, problem.Status, problem.Problem)
		return
	}
	// Never serialize underlying DB errors (they may include prompt text).
	privateError(w, schedule.Fail(503, "private_outcome_unknown", "Private schedule outcome is unknown."))
}

func privateJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func privateBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if singleHeader(r, "Content-Type") != "application/json" {
		return nil, schedule.Fail(415, "unsupported_media_type", "Expected application/json.")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return nil, schedule.Fail(413, "body_too_large", "Request body is too large.")
	}
	if err != nil || !jsontext.Value(body).IsValid() {
		return nil, schedule.Invalid("body")
	}
	return body, nil
}

func (p privateHTTP) create(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	body, err := privateBody(w, r)
	if err != nil {
		return err
	}
	defaults := schedule.Defaults()
	defaults.Status = "paused"
	in, err := schedule.Patch(defaults, body)
	if err != nil {
		return err
	}
	out, revision, err := p.store.CreatePrivate(r.Context(), a.scope, in, a.key, p.epoch)
	return replyPrivateCard(w, http.StatusCreated, out, revision, err)
}

func (p privateHTTP) read(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	out, revision, err := p.store.GetPrivate(r.Context(), a.scope, a.id, p.epoch)
	return replyPrivateCard(w, http.StatusOK, out, revision, err)
}

func (p privateHTTP) readReceiptCard(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	out, revision, err := p.store.GetPrivateReceiptReaderCard(r.Context(), a.scope, a.id, p.epoch)
	return replyPrivateCard(w, http.StatusOK, out, revision, err)
}

func (p privateHTTP) edit(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	revision := singleHeader(r, "If-Schedule-Revision")
	if len(revision) != 43 {
		return schedule.InvalidAt("header", "If-Schedule-Revision")
	}
	if r.Method == http.MethodDelete {
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			return schedule.InvalidAt("query", "delete")
		}
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			return schedule.Invalid("body")
		}
		receipt, err := p.store.DeletePrivate(r.Context(), a.scope, a.id, p.epoch, revision, a.key)
		if err != nil {
			return err
		}
		w.Header().Set("Schedule-Revision", receipt.AppliedRevision)
		return replyReceipt(w, receipt)
	}
	body, err := privateBody(w, r)
	if err != nil {
		return err
	}
	out, applied, err := p.store.UpdatePrivate(r.Context(), a.scope, a.id, body, p.epoch, revision, a.key)
	return replyPrivateCard(w, http.StatusOK, out, applied, err)
}

func replyPrivateCard(w http.ResponseWriter, code int, out schedule.Schedule, revision string, err error) error {
	if err != nil {
		return err
	}
	w.Header().Set("Schedule-Revision", revision)
	privateJSON(w, code, scheduleView{Schedule: out, CanEdit: true})
	return nil
}

func (p privateHTTP) receipt(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	out, err := p.store.LookupPrivateReceipt(ctx, a.scope, a.id, a.key, p.epoch)
	if err != nil {
		return err
	}
	return replyReceipt(w, out)
}

func (p privateHTTP) verifyCreateReceipt(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	body, err := privateBody(w, r)
	if err != nil {
		return err
	}
	defaults := schedule.Defaults()
	defaults.Status = "paused"
	in, err := schedule.Patch(defaults, body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	out, err := p.store.VerifyPrivateCreateReceipt(ctx, a.scope, a.key, p.epoch, in)
	if err != nil {
		return err
	}
	return replyReceipt(w, out)
}

func replyReceipt(w http.ResponseWriter, out *store.PrivateReceipt) error {
	result := struct {
		Status          string     `json:"status"`
		ScheduleID      *uuid.UUID `json:"schedule_id"`
		AppliedRevision *string    `json:"applied_revision"`
		DeletedAt       *time.Time `json:"deleted_at,omitempty"`
	}{Status: "unknown"}
	if out != nil {
		result.Status = "applied"
		result.ScheduleID = &out.ScheduleID
		result.AppliedRevision = &out.AppliedRevision
		if out.DeletedAt != nil {
			result.DeletedAt = new(out.DeletedAt.UTC())
		}
	}
	privateJSON(w, http.StatusOK, result)
	return nil
}

func privatePage(r *http.Request) (int, string, error) {
	query := r.URL.Query()
	limit := 50
	if raw, exists := query["limit"]; exists {
		var err error
		if len(raw) != 1 {
			return 0, "", schedule.InvalidAt("query", "limit")
		}
		limit, err = strconv.Atoi(raw[0])
		if err != nil {
			return 0, "", schedule.InvalidAt("query", "limit")
		}
	}
	if len(query["cursor"]) > 1 {
		return 0, "", schedule.InvalidAt("query", "cursor")
	}
	return limit, query.Get("cursor"), nil
}

func (p privateHTTP) list(w http.ResponseWriter, r *http.Request) {
	agent := singleHeader(r, "Schedule-Agent")
	if r.Method == http.MethodHead || !store.ValidPrivateComponent(agent) {
		privateError(w, schedule.InvalidAt("header", "Schedule-Agent"))
		return
	}
	limit, cursor, err := privatePage(r)
	if err != nil {
		privateError(w, err)
		return
	}
	expected := singleHeader(r, "If-Schedule-Inventory-Revision")
	if len(r.Header.Values("If-Schedule-Inventory-Revision")) > 0 && !viewerHex(expected) {
		privateError(w, schedule.InvalidAt("header", "If-Schedule-Inventory-Revision"))
		return
	}
	items, next, generation, err := p.store.ListPrivate(r.Context(), singleHeader(r, "Schedule-Workspace"), agent, p.epoch, limit, cursor, expected)
	if err != nil {
		privateError(w, err)
		return
	}
	w.Header().Set("Schedule-Inventory-Revision", generation)
	privateJSON(w, http.StatusOK, struct {
		Items []store.PrivateInventoryItem `json:"items"`
		Next  *string                      `json:"next_cursor"`
	}{items, next})
}

func (p privateHTTP) history(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	limit, cursor, err := privatePage(r)
	if err != nil {
		return err
	}
	out, err := p.store.PrivateHistory(r.Context(), a.scope, a.id, limit, cursor)
	if err == nil {
		privateJSON(w, http.StatusOK, out)
	}
	return err
}

func (p privateHTTP) occurrence(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	out, err := p.store.PrivateOccurrence(r.Context(), a.scope, a.id, canonicalUUID(r.PathValue("occurrence")))
	if err == nil {
		privateJSON(w, http.StatusOK, out)
	}
	return err
}

func (p privateHTTP) receiptReaderOccurrence(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	out, err := p.store.GetPrivateReceiptReaderOccurrence(r.Context(), a.scope, a.id, canonicalUUID(r.PathValue("occurrence")))
	if err == nil {
		privateJSON(w, http.StatusOK, out)
	}
	return err
}

func (p privateHTTP) result(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	occ, err := p.store.PrivateOccurrence(r.Context(), a.scope, a.id, canonicalUUID(r.PathValue("occurrence")))
	if err != nil {
		return err
	}
	out, err := occurrenceResult(r.Context(), p.core, occ)
	if err == nil {
		privateJSON(w, http.StatusOK, out)
	}
	return err
}

func (p privateHTTP) metadata(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	out, err := p.store.GetPrivateInventoryItem(r.Context(), a.scope, a.id, p.epoch)
	if err == nil {
		privateJSON(w, http.StatusOK, out)
	}
	return err
}
