package httpserver

import (
	"encoding/json/v2"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/store"
)

const legacyViewerPath = "/internal/v1/legacy-schedule-viewer/"
const legacyViewerDomain = "kord.schedule.content.legacy-viewer-read.v1\n"

type legacyViewerPermit struct {
	viewerPermit
	RouteEvidenceDigest string `json:"routeEvidenceDigest"`
	RouteStateDigest    string `json:"routeStateDigest"`
}

func (v privateViewerHTTP) observeLegacy(w http.ResponseWriter, r *http.Request, _ viewerPeer, scope store.PrivateScope, id uuid.UUID) {
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		privateError(w, viewerDenied())
		return
	}
	var observation store.LegacyViewerObservation
	if err := v.legacy.InspectLegacyViewer(r.Context(), scope, id, v.epoch, false, func(current store.LegacyViewerObservation, _ store.PrivateViewerCard) error {
		observation = current
		return nil
	}); err != nil {
		privateError(w, err)
		return
	}
	privateJSON(w, http.StatusOK, observation)
}

func (v privateViewerHTTP) readLegacy(w http.ResponseWriter, r *http.Request, peer viewerPeer, scope store.PrivateScope, id uuid.UUID) {
	optIn := r.Header.Values("Schedule-Include-Model")
	if singleHeader(r, "Content-Type") != "application/json" || (len(optIn) != 0 && (len(optIn) != 1 || optIn[0] != "1")) {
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
	var props legacyViewerPermit
	provider := v.peers.providers[peer.WorkspaceID]
	if !parseSignedViewerClaims(input.Permit, legacyViewerDomain, provider, &props) ||
		!validViewerPermit(props.viewerPermit, "space-legacy-viewer-read-permit.v1", provider) ||
		!viewerHex(props.RouteEvidenceDigest) || !viewerHex(props.RouteStateDigest) ||
		props.Recipient != peer.Recipient || props.AudienceDigest != input.AudienceDigest ||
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
	}{Schema: "space-legacy-viewer-read.v1"}
	if err := v.legacy.InspectLegacyViewer(r.Context(), scope, id, v.epoch, len(optIn) != 0, func(current store.LegacyViewerObservation, card store.PrivateViewerCard) error {
		if !props.matches(current.PrivateViewerObservation) || props.RouteEvidenceDigest != current.RouteEvidenceDigest || props.RouteStateDigest != current.RouteStateDigest {
			return viewerDenied()
		}
		out.ScheduleID, out.Revision, out.PromptDigest, out.PrivateViewerCard = id, current.Revision, current.PromptDigest, card
		return nil
	}); err != nil || !viewerFresh(props.ExpiresAtMs) {
		privateError(w, viewerDenied())
		return
	}
	privateJSON(w, http.StatusOK, out)
}
