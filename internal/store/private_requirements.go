package store

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

// PrivateRequirements is transport-verified by the pinned private writer path.
// Space authenticates its envelope and commits it; it never opens or interprets
// the encrypted Provider policy or decides whether any source is restricted.
type PrivateRequirements struct {
	OpaqueReceipt string
	PriorDigest   string
	PromptDigest  string
	OwnerDigest   string
	ExpiresAtMs   int64
}

func RequirementsDenied() error {
	return schedule.Fail(403, "private_requirements_forbidden", "Private schedule requirements were not accepted.")
}

func requirementsNeeded() error {
	return schedule.Fail(409, "private_requirements_required", "This private schedule requires a signed requirements attachment.")
}

func requirementsFingerprint(base string, proof *PrivateRequirements) string {
	if proof == nil {
		return base
	}
	return viewerDigest("space.private.requirements-fingerprint.v1\n" + base + "\n" + viewerDigest(proof.OpaqueReceipt))
}

func requirementsFresh(proof *PrivateRequirements) bool {
	now := time.Now().UnixMilli()
	return proof.ExpiresAtMs > now && proof.ExpiresAtMs <= now+10000
}

func validateRequirementsContent(in schedule.Input, proof *PrivateRequirements) error {
	if proof != nil && (!requirementsFresh(proof) || in.OwnerEmail == nil || viewerDigest(*in.OwnerEmail) != proof.OwnerDigest || viewerDigest(in.Prompt) != proof.PromptDigest) {
		return RequirementsDenied()
	}
	return nil
}

func matchPriorRequirements(ctx context.Context, q *db.Queries, current db.Schedule, proof *PrivateRequirements) error {
	if proof == nil {
		return nil
	}
	if current.PrivateRequirementsRevision == nil || *current.PrivateRequirementsRevision != current.EditRevision || !requirementsFresh(proof) {
		return RequirementsDenied()
	}
	prior, err := q.GetPrivateRequirements(ctx, db.GetPrivateRequirementsParams{ID: current.ID, Revision: current.EditRevision})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && viewerDigest(prior) != proof.PriorDigest) {
		return RequirementsDenied()
	}
	return err
}

func writeRequirements(ctx context.Context, q *db.Queries, id uuid.UUID, revision int64, proof *PrivateRequirements) error {
	if proof == nil {
		return nil
	}
	if !requirementsFresh(proof) {
		return RequirementsDenied()
	}
	return q.InsertPrivateRequirements(ctx, db.InsertPrivateRequirementsParams{ID: id, Revision: revision, OpaqueReceipt: proof.OpaqueReceipt})
}

type PrivateRequirementsObservation struct {
	Revision             string `json:"revision"`
	CommitEvidenceDigest string `json:"commitEvidenceDigest"`
	RequirementsDigest   string `json:"requirementsDigest"`
	OpaqueReceipt        string `json:"opaqueReceipt"`
}

// CheckPrivateRequirementsRole checks the dedicated writer grant alongside the
// existing role fence. The viewer grant is opt-in and read-only.
func (s *Store) CheckPrivateRequirementsRole(ctx context.Context) error {
	const check = `SELECT c.relrowsecurity AND c.relforcerowsecurity AND c.relowner <> r.oid
	 AND has_table_privilege(r.oid,c.oid,'SELECT') AND has_table_privilege(r.oid,c.oid,'INSERT')
	 AND NOT has_table_privilege(r.oid,c.oid,'UPDATE,DELETE,TRUNCATE,TRIGGER,REFERENCES')
	 AND NOT has_any_column_privilege(r.oid,c.oid,'UPDATE,REFERENCES')
	 FROM pg_class c CROSS JOIN pg_roles r WHERE c.oid=to_regclass('private_schedule_requirements') AND r.rolname=current_user AND r.rolname='space_private_api'`
	var safe bool
	if err := s.Pool.QueryRow(ctx, check).Scan(&safe); err != nil {
		return err
	}
	if !safe {
		return errors.New("private requirements role does not meet the writer fence")
	}
	return nil
}

// VerifySameDatabase uses PostgreSQL's database-local advisory lock namespace
// rather than comparing DSNs (which may contain unrelated secrets or aliases).
// Holding both transactions forces distinct backend sessions even through a pool.
func (s *Store) VerifySameDatabase(ctx context.Context, other *Store) error {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	key := int64(binary.BigEndian.Uint64(raw[:]))
	public, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = public.Rollback(context.Background()) }()
	var publicSchema string
	if err := public.QueryRow(ctx, "SELECT current_schema()").Scan(&publicSchema); err != nil {
		return err
	}
	if _, err := public.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
		return err
	}
	private, err := other.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = private.Rollback(context.Background()) }()
	var privateSchema string
	var acquired bool
	if err := private.QueryRow(ctx, "SELECT current_schema(), pg_try_advisory_xact_lock($1)", key).Scan(&privateSchema, &acquired); err != nil {
		return err
	}
	if acquired || privateSchema != publicSchema {
		return errors.New("private and public connections must use the same PostgreSQL database and schema")
	}
	return nil
}
