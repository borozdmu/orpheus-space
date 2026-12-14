package httpserver

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/store"
)

const (
	privateRequirementsPath     = "/internal/v1/private-schedule-requirements"
	privateRequirementsDomain   = "kord.schedule.content.private-write-requirements.v1\n"
	privateRequirementsTokenMax = 196608
	privateRequirementsJSONMax  = 1 << 20
)

type PrivateRequirementsSigners map[string]viewerProvider

func ParsePrivateRequirementsSigners(raw string) (PrivateRequirementsSigners, error) {
	if raw == "" {
		return nil, nil
	}
	var input map[string]struct {
		Epoch     string `json:"epoch"`
		PublicKey string `json:"publicKey"`
	}
	if len(raw) > 1<<20 || json.Unmarshal([]byte(raw), &input, json.RejectUnknownMembers(true)) != nil || len(input) == 0 {
		return nil, errors.New("invalid private requirements Provider enrollment")
	}
	out := make(PrivateRequirementsSigners, len(input))
	seen := make(map[string]bool, len(input))
	for workspace, cfg := range input {
		if !store.ValidPrivateComponent(workspace) || canonicalUUID(cfg.Epoch) == uuid.Nil || !viewerHex(cfg.PublicKey) || seen[cfg.PublicKey] {
			return nil, errors.New("invalid private requirements Provider enrollment")
		}
		key, _ := hex.DecodeString(cfg.PublicKey)
		out[workspace] = viewerProvider{epoch: cfg.Epoch, key: ed25519.PublicKey(key)}
		seen[cfg.PublicKey] = true
	}
	return out, nil
}

type privateRequirementsClaims struct {
	Schema                  string  `json:"schema"`
	Action                  string  `json:"action"`
	WorkspaceID             string  `json:"workspaceId"`
	AgentGeneration         string  `json:"agentGeneration"`
	SpaceBindingID          string  `json:"spaceBindingId"`
	OperationID             string  `json:"operationId"`
	ScheduleID              *string `json:"scheduleId"`
	PriorRevision           *string `json:"priorRevision"`
	PriorRequirementsDigest *string `json:"priorRequirementsDigest"`
	BodyDigest              string  `json:"bodyDigest"`
	PromptDigest            string  `json:"promptDigest"`
	OwnerDigest             string  `json:"ownerDigest"`
	WriterSPKISHA256        string  `json:"writerSpkiSha256"`
	SpaceEpoch              string  `json:"spaceEpoch"`
	ProviderEpoch           string  `json:"providerEpoch"`
	ExpiresAtMs             int64   `json:"expiresAtMs"`
}

func parsePrivateRequirements(token string, signer viewerProvider) (privateRequirementsClaims, bool) {
	var out privateRequirementsClaims
	if len(signer.key) != ed25519.PublicKeySize {
		return out, false
	}
	meta, rest, ok := strings.Cut(token, ".")
	enc, sig, found := strings.Cut(rest, ".")
	m, validMeta := decodeViewerSegment(meta)
	ciphertext, validCipher := decodeViewerSegment(enc)
	signature, validSig := decodeViewerSegment(sig)
	if !ok || !found || !validMeta || !validCipher || !validSig || len(ciphertext) < 12+16+1 ||
		!ed25519.Verify(signer.key, []byte(privateRequirementsDomain+meta+"."+enc), signature) {
		return out, false
	}
	var names map[string]jsontext.Value
	if json.Unmarshal(m, &names) != nil || len(names) != 16 || json.Unmarshal(m, &out, json.RejectUnknownMembers(true)) != nil {
		return out, false
	}
	now := time.Now().UnixMilli()
	return out, out.Schema == "space-private-requirements-attachment.v1" && out.ProviderEpoch == signer.epoch &&
		out.ExpiresAtMs > now && out.ExpiresAtMs <= now+10000 && viewerHex(out.PromptDigest) && viewerHex(out.OwnerDigest)
}

func requirementsHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (p privateHTTP) protectedMutation(w http.ResponseWriter, r *http.Request, a privateRequest) error {
	signer, enrolled := p.requirements[a.scope.Workspace]
	if !enrolled || r.URL.RawQuery != "" || singleHeader(r, "Content-Type") != "application/octet-stream" || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return store.RequirementsDenied()
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4+privateRequirementsTokenMax+privateRequirementsJSONMax))
	if err != nil || len(raw) < 5 {
		return store.RequirementsDenied()
	}
	length := binary.BigEndian.Uint32(raw[:4])
	if length == 0 || length > privateRequirementsTokenMax || int(length)+4 >= len(raw) {
		return store.RequirementsDenied()
	}
	token, body := string(raw[4:4+length]), raw[4+length:]
	if len(body) > privateRequirementsJSONMax || !jsontext.Value(body).IsValid() {
		return store.RequirementsDenied()
	}
	c, valid := parsePrivateRequirements(token, signer)
	if !valid || c.WorkspaceID != a.scope.Workspace || c.AgentGeneration != a.scope.Agent || c.SpaceBindingID != a.scope.Binding.String() ||
		c.OperationID != a.key.String() || c.BodyDigest != requirementsHash(body) || c.SpaceEpoch != p.epoch ||
		c.WriterSPKISHA256 != requirementsHash(r.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo) {
		return store.RequirementsDenied()
	}
	proof := &store.PrivateRequirements{OpaqueReceipt: token, PromptDigest: c.PromptDigest, OwnerDigest: c.OwnerDigest, ExpiresAtMs: c.ExpiresAtMs}
	if r.Method == http.MethodPost {
		if c.Action != "create" || c.ScheduleID != nil || c.PriorRevision != nil || c.PriorRequirementsDigest != nil || len(r.Header.Values("If-Schedule-Revision")) != 0 {
			return store.RequirementsDenied()
		}
		return p.createPrivateBody(w, r, a, body, proof)
	}
	revision := singleHeader(r, "If-Schedule-Revision")
	if c.Action != "edit" || c.ScheduleID == nil || *c.ScheduleID != a.id.String() || c.PriorRevision == nil || *c.PriorRevision != revision || len(revision) != 43 ||
		c.PriorRequirementsDigest == nil || !viewerHex(*c.PriorRequirementsDigest) {
		return store.RequirementsDenied()
	}
	proof.PriorDigest = *c.PriorRequirementsDigest
	out, applied, err := p.store.UpdatePrivateWithRequirements(r.Context(), a.scope, a.id, body, p.epoch, revision, a.key, proof)
	return replyPrivateCard(w, http.StatusOK, out, applied, err)
}
