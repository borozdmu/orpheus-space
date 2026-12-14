package occurrenceauth

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
)

// Registry is an immutable, separately provisioned worker-only authority. The
// DB owner email is only a comparison to an already enrolled schedule UUID.
type Registry struct{ schedules map[uuid.UUID]enrollment }

type enrollmentSpec struct {
	Binding
	OwnerEmail string `json:"owner_email"`
}

func (e *enrollmentSpec) UnmarshalJSON(raw []byte) error {
	type alias enrollmentSpec
	return decodeExact(raw, (*alias)(e), "schedule_id", "owner_email", "owner_id", "owner_generation", "workspace_id", "instance_id", "runtime_agent_id", "generation_id", "policy_agent", "deployment_id", "operator_binding_id", "registration_id", "registration_digest", "target_digest")
}

type tenantSpec struct {
	tlsFiles
	TenantID          string           `json:"tenant_id"`
	KeyID             string           `json:"key_id"`
	SpaceDeploymentID uuid.UUID        `json:"space_deployment_id"`
	DispatchEpoch     uuid.UUID        `json:"dispatch_epoch"`
	SocketPath        string           `json:"socket_path"`
	IntentKeyFile     string           `json:"intent_key_file"`
	RequestKeyFile    string           `json:"request_key_file"`
	ResponseKeyFile   string           `json:"response_key_file"`
	Schedules         []enrollmentSpec `json:"schedules"`
}

type tenant struct {
	TenantID, KeyID                    string
	SpaceDeploymentID, DispatchEpoch   uuid.UUID
	intentKey, requestKey, responseKey [32]byte
	client                             *http.Client
	serverName                         string
}

type enrollment struct {
	spec   enrollmentSpec
	tenant tenant
}

func protectedDirectory(path string) bool {
	for dir := path; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || !trustedOwner(info) {
			return false
		}
		if info.Mode().Perm()&0022 != 0 && (dir == path || info.Mode()&os.ModeSticky == 0) {
			return false
		}
		if dir == filepath.Dir(dir) {
			return true
		}
	}
}

func trustedOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || stat.Uid == uint32(os.Geteuid()))
}

func absoluteCanonicalPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

func ownerOnlyCredential(info os.FileInfo) bool {
	return trustedOwner(info) && (info.Mode().Perm() == 0400 || info.Mode().Perm() == 0600)
}

func tlsKeyOwnerMode(uid, gid uint32, mode os.FileMode, workerUID, workerGID uint32) bool {
	return ((uid == 0 || uid == workerUID) && (mode == 0400 || mode == 0600)) || (uid == 0 && workerGID != 0 && gid == workerGID && mode == 0440)
}

func readProtected(path string, limit int64) ([]byte, error) {
	return readCredential(path, limit, func(_ *os.File, info os.FileInfo) bool { return ownerOnlyCredential(info) })
}

func readTLSKey(path string) ([]byte, error) { return readCredential(path, 64*1024, protectedTLSKey) }

func readCredential(path string, limit int64, permission func(*os.File, os.FileInfo) bool) ([]byte, error) {
	if !absoluteCanonicalPath(path) || !protectedDirectory(filepath.Dir(path)) {
		return nil, errInvalid
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errInvalid
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !permission(f, info) || info.Size() > limit {
		return nil, errInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errInvalid
	}
	return raw, nil
}

// Decode the operator inventory without accepting ambiguous duplicate JSON keys.
func protectedJSON(raw []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 12 {
			return errInvalid
		}
		token, err := d.Token()
		if err != nil {
			return errInvalid
		}
		if token != json.Delim('{') && token != json.Delim('[') {
			return nil
		}
		seen := map[string]bool{}
		for d.More() {
			if token == json.Delim('{') {
				key, e := d.Token()
				name, ok := key.(string)
				if e != nil || !ok || seen[strings.ToLower(name)] {
					return errInvalid
				}
				seen[strings.ToLower(name)] = true
			}
			if err := walk(depth + 1); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	if walk(0) != nil || d.Decode(new(any)) != io.EOF {
		return errInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(target)
}

// LoadRegistry fails closed. Each tenant has a private socket and three
// independent 32-byte random secrets in lower-hex files (optional final LF).
func LoadRegistry(path string) (*Registry, error) {
	invalid := errors.New("invalid private occurrence provisioning")
	raw, err := readProtected(path, 1024*1024)
	if err != nil {
		return nil, invalid
	}
	var inventory struct {
		Tenants []tenantSpec `json:"tenants"`
	}
	if protectedJSON(raw, &inventory) != nil || len(inventory.Tenants) == 0 {
		return nil, invalid
	}
	r := &Registry{schedules: map[uuid.UUID]enrollment{}}
	usedSockets, usedIDs := map[string]bool{}, map[string]bool{}
	usedSecrets, usedTLSKeys := map[[32]byte]bool{}, map[[32]byte]bool{}
	usedTLSNames := map[string]bool{}
	for _, spec := range inventory.Tenants {
		if !atom.MatchString(spec.TenantID) || !atom.MatchString(spec.KeyID) || !v4(spec.SpaceDeploymentID) || spec.DispatchEpoch == uuid.Nil || !absoluteCanonicalPath(spec.SocketPath) || !protectedDirectory(filepath.Dir(spec.SocketPath)) || usedSockets[spec.SocketPath] || usedIDs[spec.TenantID] || len(spec.Schedules) == 0 {
			return nil, invalid
		}
		usedIDs[spec.TenantID], usedSockets[spec.SocketPath] = true, true
		tlsConfig, keys, e := loadClientTLS(spec.tlsFiles)
		if e != nil || usedTLSNames[spec.ServerName] || usedTLSNames[spec.ClientName] {
			return nil, invalid
		}
		usedTLSNames[spec.ServerName], usedTLSNames[spec.ClientName] = true, true
		for _, key := range keys {
			if usedTLSKeys[key] {
				return nil, invalid
			}
			usedTLSKeys[key] = true
		}
		t := tenant{TenantID: spec.TenantID, KeyID: spec.KeyID, SpaceDeploymentID: spec.SpaceDeploymentID, DispatchEpoch: spec.DispatchEpoch, client: privateClient(spec.SocketPath, tlsConfig), serverName: spec.ServerName}
		for _, key := range []struct {
			file string
			dest *[32]byte
		}{{spec.IntentKeyFile, &t.intentKey}, {spec.RequestKeyFile, &t.requestKey}, {spec.ResponseKeyFile, &t.responseKey}} {
			value, e := readProtected(key.file, 65)
			encoded := strings.TrimSuffix(string(value), "\n")
			if e != nil || !digest.MatchString(encoded) {
				return nil, invalid
			}
			_, _ = hex.Decode(key.dest[:], []byte(encoded))
			if *key.dest == ([32]byte{}) || usedSecrets[*key.dest] {
				return nil, invalid
			}
			usedSecrets[*key.dest] = true
		}
		for _, b := range spec.Schedules {
			email, e := schedule.Email(b.OwnerEmail)
			if e != nil || email != b.OwnerEmail || !b.valid() {
				return nil, invalid
			}
			if _, collision := r.schedules[b.ScheduleID]; collision {
				return nil, invalid
			}
			r.schedules[b.ScheduleID] = enrollment{spec: b, tenant: t}
		}
	}
	return r, nil
}

func (r *Registry) lookup(scheduleID uuid.UUID) (enrollment, bool) {
	if r == nil {
		return enrollment{}, false
	}
	e, ok := r.schedules[scheduleID]
	return e, ok
}

func (r *Registry) Contains(scheduleID uuid.UUID) bool {
	_, ok := r.lookup(scheduleID)
	return ok
}
