package httpserver

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store"
)

const (
	viewerPath      = "/internal/v1/private-schedule-viewer/"
	viewerDomain    = "kord.schedule.content.private-viewer-read.v1\n"
	viewerObserver  = "observer"
	viewerReader    = "reader"
	viewerMaxBytes  = 16 << 10
	viewerMaxMillis = 5000
)

type viewerPeer struct {
	WorkspaceID string `json:"workspaceId"`
	Role        string `json:"role"`
	Recipient   string `json:"recipient"`
}

type viewerProvider struct {
	epoch string
	key   ed25519.PublicKey
}

type PrivateViewerPeers struct {
	TLS       *tls.Config
	peers     map[[sha256.Size]byte]viewerPeer
	providers map[string]viewerProvider
}

// PrivateViewerTLS configures a separate operator enrollment. A workspace pin
// for the private management API is not a viewer credential.
func PrivateViewerTLS(cert tls.Certificate, raw, managementPins string) (*PrivateViewerPeers, error) {
	var input struct {
		Peers     map[string]viewerPeer `json:"peers"`
		Providers map[string]struct {
			Epoch     string `json:"epoch"`
			PublicKey string `json:"publicKey"`
		} `json:"providers"`
	}
	if len(raw) > 1<<20 || json.Unmarshal([]byte(raw), &input, json.RejectUnknownMembers(true)) != nil || len(input.Peers) == 0 || len(input.Providers) == 0 {
		return nil, errors.New("invalid private viewer enrollment")
	}
	management := map[string]string{}
	if managementPins != "" && json.Unmarshal([]byte(managementPins), &management, json.RejectUnknownMembers(true)) != nil {
		return nil, errors.New("invalid private management pins alongside viewer enrollment")
	}
	providerKeys := make(map[string]bool, len(input.Providers))
	out := &PrivateViewerPeers{peers: make(map[[sha256.Size]byte]viewerPeer, len(input.Peers)), providers: make(map[string]viewerProvider, len(input.Providers))}
	for workspace, cfg := range input.Providers {
		key, err := hex.DecodeString(cfg.PublicKey)
		if err != nil || providerKeys[cfg.PublicKey] || !viewerHex(cfg.PublicKey) || canonicalUUID(cfg.Epoch) == uuid.Nil || !store.ValidPrivateComponent(workspace) {
			return nil, errors.New("invalid private viewer Provider enrollment")
		}
		providerKeys[cfg.PublicKey] = true
		out.providers[workspace] = viewerProvider{epoch: cfg.Epoch, key: ed25519.PublicKey(key)}
	}
	for pinHex, peer := range input.Peers {
		if _, reused := management[pinHex]; reused || !viewerHex(pinHex) || out.providers[peer.WorkspaceID].key == nil || !validViewerPeer(peer) {
			return nil, errors.New("invalid private viewer peer enrollment")
		}
		pin, _ := hex.DecodeString(pinHex)
		out.peers[[sha256.Size]byte(pin)] = peer
	}
	out.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"},
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if out.peer(state).Role == "" {
				return errors.New("private viewer TLS identity rejected")
			}
			return nil
		},
	}
	return out, nil
}

func validViewerPeer(peer viewerPeer) bool {
	return (peer.Role == viewerObserver && peer.Recipient == "") || (peer.Role == viewerReader && store.ValidPrivateComponent(peer.Recipient))
}

func (p *PrivateViewerPeers) peer(state tls.ConnectionState) viewerPeer {
	if p == nil || state.Version != tls.VersionTLS13 || len(state.PeerCertificates) == 0 {
		return viewerPeer{}
	}
	leaf, now := state.PeerCertificates[0], time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return viewerPeer{}
	}
	return p.peers[sha256.Sum256(leaf.RawSubjectPublicKeyInfo)]
}

type viewerPermit struct {
	Schema               string `json:"schema"`
	Action               string `json:"action"`
	WorkspaceID          string `json:"workspaceId"`
	AgentGeneration      string `json:"agentGeneration"`
	SpaceBindingID       string `json:"spaceBindingId"`
	ScheduleID           string `json:"scheduleId"`
	Revision             string `json:"revision"`
	PromptDigest         string `json:"promptDigest"`
	OwnerDigest          string `json:"ownerDigest"`
	SpaceEpoch           string `json:"spaceEpoch"`
	CommitEvidenceDigest string `json:"commitEvidenceDigest"`
	BindingID            string `json:"bindingId"`
	ProviderEpoch        string `json:"providerEpoch"`
	ProvenanceDigest     string `json:"provenanceDigest"`
	OperationID          string `json:"operationId"`
	ViewerSubject        string `json:"viewerSubject"`
	AccountEpoch         string `json:"accountEpoch"`
	Recipient            string `json:"recipient"`
	AudienceDigest       string `json:"audienceDigest"`
	ViewerProofDigest    string `json:"viewerProofDigest"`
	ExpiresAtMs          int64  `json:"expiresAtMs"`
}

func viewerHex(raw string) bool {
	if len(raw) != 64 {
		return false
	}
	for _, c := range raw {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func viewerFresh(expires int64) bool {
	now := time.Now().UnixMilli()
	return expires > now && expires <= now+viewerMaxMillis
}

func decodeViewerSegment(raw string) ([]byte, bool) {
	data, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	return data, err == nil && len(data) != 0 && base64.RawURLEncoding.EncodeToString(data) == raw
}

func parseSignedViewerClaims(raw, domain string, provider viewerProvider, out any) bool {
	payload, signature, ok := strings.Cut(raw, ".")
	claims, claimsOK := decodeViewerSegment(payload)
	signatureBytes, signatureOK := decodeViewerSegment(signature)
	return ok && claimsOK && signatureOK && len(provider.key) == ed25519.PublicKeySize &&
		ed25519.Verify(provider.key, append([]byte(domain), claims...), signatureBytes) &&
		json.Unmarshal(claims, out, json.RejectUnknownMembers(true)) == nil
}

func validViewerPermit(out viewerPermit, schema string, provider viewerProvider) bool {
	return out.Schema == schema && out.Action == "viewer_read" && out.ProviderEpoch == provider.epoch &&
		viewerFresh(out.ExpiresAtMs) && canonicalUUID(out.BindingID).Version() == 4 && canonicalUUID(out.OperationID).Version() == 4 &&
		strings.TrimSpace(out.ViewerSubject) != "" && len(out.ViewerSubject) <= 512 &&
		viewerHex(out.AccountEpoch) && viewerHex(out.AudienceDigest) && viewerHex(out.ViewerProofDigest) && viewerHex(out.ProvenanceDigest) &&
		viewerHex(out.PromptDigest) && viewerHex(out.OwnerDigest) && viewerHex(out.CommitEvidenceDigest)
}

func parseViewerPermit(raw string, provider viewerProvider) (viewerPermit, bool) {
	var out viewerPermit
	ok := parseSignedViewerClaims(raw, viewerDomain, provider, &out) && validViewerPermit(out, "space-private-viewer-read-permit.v1", provider)
	return out, ok
}

func (p viewerPermit) matches(current store.PrivateViewerObservation) bool {
	return viewerFresh(p.ExpiresAtMs) && p.WorkspaceID == current.WorkspaceID && p.AgentGeneration == current.AgentGeneration &&
		p.SpaceBindingID == current.SpaceBindingID.String() && p.ScheduleID == current.ScheduleID.String() && p.Revision == current.Revision &&
		p.PromptDigest == current.PromptDigest && p.OwnerDigest == current.OwnerDigest && p.SpaceEpoch == current.SpaceEpoch && p.CommitEvidenceDigest == current.CommitEvidenceDigest
}

type privateViewerHTTP struct {
	storage *store.Store
	legacy  *store.Store
	epoch   string
	peers   *PrivateViewerPeers
}

func PrivateViewerHandler(storage *store.Store, epoch string, peers *PrivateViewerPeers) http.Handler {
	return PrivateViewerHandlerWithLegacy(storage, nil, epoch, peers)
}

func PrivateViewerHandlerWithLegacy(storage, legacy *store.Store, epoch string, peers *PrivateViewerPeers) http.Handler {
	viewer := privateViewerHTTP{storage: storage, legacy: legacy, epoch: epoch, peers: peers}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+viewerPath+"{id}/observe", viewer.serve(viewerObserver))
	mux.HandleFunc("POST "+viewerPath+"{id}/read", viewer.serve(viewerReader))
	if legacy != nil {
		mux.HandleFunc("GET "+legacyViewerPath+"{id}/observe", viewer.scopedViewer(viewerObserver, viewer.observeLegacy))
		mux.HandleFunc("POST "+legacyViewerPath+"{id}/read", viewer.scopedViewer(viewerReader, viewer.readLegacy))
	}
	return mux
}

func viewerDenied() error {
	return schedule.Fail(403, "private_viewer_forbidden", "Private schedule disclosure is not authorized.")
}

func (v privateViewerHTTP) serve(purpose string) http.HandlerFunc {
	return v.scopedViewer(purpose, func(w http.ResponseWriter, r *http.Request, peer viewerPeer, scope store.PrivateScope, id uuid.UUID) {
		if purpose == viewerObserver {
			v.observe(w, r, scope, id)
			return
		}
		v.read(w, r, peer, scope, id)
	})
}

func (v privateViewerHTTP) scopedViewer(purpose string, action func(http.ResponseWriter, *http.Request, viewerPeer, store.PrivateScope, uuid.UUID)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.TLS == nil || !r.TLS.HandshakeComplete {
			privateError(w, viewerDenied())
			return
		}
		peer := v.peers.peer(*r.TLS)
		scope := store.PrivateScope{Workspace: singleHeader(r, "Schedule-Workspace"), Agent: singleHeader(r, "Schedule-Agent"), Binding: canonicalUUID(singleHeader(r, "Schedule-Binding"))}
		id := canonicalUUID(r.PathValue("id"))
		if peer.Role != purpose || peer.WorkspaceID != scope.Workspace || !scope.Valid() || id == uuid.Nil || r.URL.RawQuery != "" || r.Method == http.MethodHead || canonicalUUID(v.epoch) == uuid.Nil {
			privateError(w, viewerDenied())
			return
		}
		action(w, r, peer, scope, id)
	}
}

func (v privateViewerHTTP) observe(w http.ResponseWriter, r *http.Request, scope store.PrivateScope, id uuid.UUID) {
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		privateError(w, viewerDenied())
		return
	}
	var observation store.PrivateViewerObservation
	if err := v.storage.InspectPrivateViewer(r.Context(), scope, id, v.epoch, false, func(current store.PrivateViewerObservation, _ store.PrivateViewerCard) error {
		observation = current
		return nil
	}); err != nil {
		privateError(w, err)
		return
	}
	privateJSON(w, http.StatusOK, observation)
}

func (v privateViewerHTTP) read(w http.ResponseWriter, r *http.Request, peer viewerPeer, scope store.PrivateScope, id uuid.UUID) {
	if singleHeader(r, "Content-Type") != "application/json" {
		privateError(w, viewerDenied())
		return
	}
	includeModel := r.Header.Values("Schedule-Include-Model")
	if len(includeModel) != 0 && (len(includeModel) != 1 || includeModel[0] != "1") {
		privateError(w, viewerDenied())
		return
	}
	var input struct {
		Permit         string `json:"permit"`
		AudienceDigest string `json:"audienceDigest"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, viewerMaxBytes))
	if err != nil || json.Unmarshal(raw, &input, json.RejectUnknownMembers(true)) != nil || !viewerHex(input.AudienceDigest) {
		privateError(w, viewerDenied())
		return
	}
	props, ok := parseViewerPermit(input.Permit, v.peers.providers[peer.WorkspaceID])
	if !ok || props.Recipient != peer.Recipient || props.AudienceDigest != input.AudienceDigest ||
		props.WorkspaceID != scope.Workspace || props.AgentGeneration != scope.Agent || props.SpaceBindingID != scope.Binding.String() ||
		props.ScheduleID != id.String() || props.SpaceEpoch != v.epoch {
		privateError(w, viewerDenied())
		return
	}
	out := struct {
		Schema       string    `json:"schema"`
		ScheduleID   uuid.UUID `json:"scheduleId"`
		Revision     string    `json:"revision"`
		PromptDigest string    `json:"promptDigest"`
		store.PrivateViewerCard
	}{Schema: "space-private-viewer-read.v1"}
	if err := v.storage.InspectPrivateViewer(r.Context(), scope, id, v.epoch, len(includeModel) == 1, func(current store.PrivateViewerObservation, card store.PrivateViewerCard) error {
		if !props.matches(current) {
			return viewerDenied()
		}
		out.ScheduleID, out.Revision, out.PromptDigest, out.PrivateViewerCard = id, current.Revision, current.PromptDigest, card
		return nil
	}); err != nil {
		// No existence or receipt lookup oracle for a reader's rejected permit.
		privateError(w, viewerDenied())
		return
	}
	if !viewerFresh(props.ExpiresAtMs) {
		privateError(w, viewerDenied())
		return
	}
	privateJSON(w, http.StatusOK, out)
}
