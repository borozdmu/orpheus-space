package store

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

var scopeComponent = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)

type PrivateScope struct {
	Workspace, Agent string
	Binding          uuid.UUID
}

func (s PrivateScope) Valid() bool {
	return s.Binding != uuid.Nil && ValidPrivateComponent(s.Workspace) && ValidPrivateComponent(s.Agent)
}

func ValidPrivateComponent(s string) bool { return scopeComponent.MatchString(s) }

const (
	privateCreate = "create"
	privateEdit   = "edit"
)

func privateConflict() error {
	return schedule.Fail(409, "idempotency_conflict", "Operation key or binding already used.")
}

func privateUnavailable() error {
	return schedule.Fail(503, "private_execution_unavailable", "Private execution is unavailable.")
}

func privateInputOK(in schedule.Input) bool {
	return in.OwnerEmail != nil && in.Status == "paused" && in.SessionMode == "new" && !strings.ContainsRune(in.Prompt, 0) && !strings.ContainsRune(in.Name, 0)
}

func validPrivateModel(model *string) bool {
	return model == nil || !strings.ContainsRune(*model, 0)
}

func lookupPrivate(ctx context.Context, q *db.Queries, scope PrivateScope, key uuid.UUID, op string) (db.GetPrivateReceiptRow, error) {
	return q.GetPrivateReceipt(ctx, db.GetPrivateReceiptParams{
		Operation: op, BindingID: scope.Binding, Key: key, Workspace: &scope.Workspace, Agent: &scope.Agent,
	})
}

func privateReceipt(ctx context.Context, q *db.Queries, scope PrivateScope, id, key uuid.UUID, op, epoch, fingerprint string, version int64) error {
	_, err := q.InsertPrivateReceipt(ctx, db.InsertPrivateReceiptParams{
		Operation: op, BindingID: scope.Binding, Key: key, ScheduleID: id, Fingerprint: fingerprint,
		EpochBinding: receiptEpochBinding(epoch), AppliedRevision: version,
	})
	return err
}

// PrivateReceipt has no historical prompt or card. A nil receipt never licenses
// another write, including a retry of the same key after a restart.
type PrivateReceipt struct {
	ScheduleID      uuid.UUID
	AppliedRevision string
	DeletedAt       *time.Time
}

func (s *Store) LookupPrivateReceipt(ctx context.Context, scope PrivateScope, id, key uuid.UUID, epoch string) (*PrivateReceipt, error) {
	op := privateEdit
	if id == uuid.Nil {
		op = privateCreate
	}
	r, err := lookupPrivate(ctx, db.New(s.Pool), scope, key, op)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.EpochBinding != receiptEpochBinding(epoch) || (id != uuid.Nil && r.ScheduleID != id) {
		return nil, nil
	}
	return &PrivateReceipt{ScheduleID: r.ScheduleID, AppliedRevision: Revision(epoch, r.ScheduleID, r.AppliedRevision), DeletedAt: r.DeletedAt}, nil
}

// VerifyPrivateCreateReceipt compares the submitted normalized input with the
// immutable create receipt. Unknown and mismatch never authorize a retry.
func (s *Store) VerifyPrivateCreateReceipt(ctx context.Context, scope PrivateScope, key uuid.UUID, epoch string, in schedule.Input) (*PrivateReceipt, error) {
	_, fingerprint, err := s.privateCreateInput(in, s.now(), scope.Workspace)
	if err != nil {
		return nil, err
	}
	r, err := lookupPrivate(ctx, db.New(s.Pool), scope, key, privateCreate)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.EpochBinding != receiptEpochBinding(epoch) || r.Fingerprint != fingerprint {
		return nil, nil
	}
	return &PrivateReceipt{ScheduleID: r.ScheduleID, AppliedRevision: Revision(epoch, r.ScheduleID, r.AppliedRevision)}, nil
}

func (s *Store) GetPrivate(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch string) (schedule.Schedule, string, error) {
	q := db.New(s.Pool)
	r, err := q.GetPrivateSchedule(ctx, db.GetPrivateScheduleParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent})
	if err != nil {
		return schedule.Schedule{}, "", missing(err)
	}
	return privateCard(ctx, q, r, epoch)
}

// GetPrivateReceiptReaderCard does not read occurrence history. The caller must
// separately check the immutable create receipt and the current revision.
func (s *Store) GetPrivateReceiptReaderCard(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch string) (schedule.Schedule, string, error) {
	r, err := db.New(s.Pool).GetPrivateSchedule(ctx, db.GetPrivateScheduleParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent})
	if err != nil {
		return schedule.Schedule{}, "", missing(err)
	}
	return record(r), Revision(epoch, r.ID, r.EditRevision), nil
}

func privateCard(ctx context.Context, q *db.Queries, r db.Schedule, epoch string) (schedule.Schedule, string, error) {
	card := record(r)
	if err := summary(ctx, q, &card); err != nil {
		return schedule.Schedule{}, "", err
	}
	return card, Revision(epoch, r.ID, r.EditRevision), nil
}

func (s *Store) privateCreateInput(in schedule.Input, now time.Time, workspace string) (schedule.Input, string, error) {
	if !privateInputOK(in) {
		return in, "", schedule.Invalid("body")
	}
	in, err := schedule.NormalizePrivate(in, now, workspace)
	if err != nil {
		return in, "", err
	}
	if !validPrivateModel(in.Model) {
		return in, "", schedule.Invalid("model")
	}
	if in.Profile == "" {
		in.Profile = s.DefaultProfile
	}
	if in.Template == "" {
		in.Template = s.DefaultTemplate
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return in, "", err
	}
	sum := sha256.Sum256(raw)
	return in, hex.EncodeToString(sum[:]), nil
}

func (s *Store) CreatePrivate(ctx context.Context, scope PrivateScope, in schedule.Input, key uuid.UUID, epoch string) (schedule.Schedule, string, error) {
	var empty schedule.Schedule
	now := s.now()
	in, fingerprint, err := s.privateCreateInput(in, now, scope.Workspace)
	if err != nil {
		return empty, "", err
	}
	// Verify the immutable execution selection only on new creation. Never
	// validate a replay against a changing catalog or return a historical card.
	if r, e := lookupPrivate(ctx, db.New(s.Pool), scope, key, privateCreate); e == nil {
		return replayPrivateCreate(ctx, db.New(s.Pool), r, scope, epoch, fingerprint)
	} else if !errors.Is(e, pgx.ErrNoRows) {
		return empty, "", e
	}
	if err = s.validateSelection(ctx, in.Profile, in.Template, in.Services); err != nil {
		return empty, "", err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return empty, "", err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	id := uuid.New()
	if err = privateReceipt(ctx, q, scope, id, key, privateCreate, epoch, fingerprint, 0); errors.Is(err, pgx.ErrNoRows) {
		r, err := lookupPrivate(ctx, q, scope, key, privateCreate)
		if errors.Is(err, pgx.ErrNoRows) {
			return empty, "", privateConflict()
		}
		if err != nil {
			return empty, "", err
		}
		return replayPrivateCreate(ctx, q, r, scope, epoch, fingerprint)
	} else if err != nil {
		return empty, "", err
	}
	r, err := q.CreatePrivateSchedule(ctx, db.CreatePrivateScheduleParams{
		ID: id, Name: in.Name, Prompt: in.Prompt, Cron: in.Cron, Timezone: in.Timezone, Model: in.Model, OwnerEmail: in.OwnerEmail, Services: in.Services,
		Now: now, Profile: in.Profile, Template: in.Template, Workspace: &scope.Workspace, Agent: &scope.Agent, Binding: &scope.Binding,
	})
	if e, ok := errors.AsType[*pgconn.PgError](err); ok && e.Code == "23505" {
		return empty, "", privateConflict()
	}
	if err != nil {
		return empty, "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return empty, "", err
	}
	return record(r), Revision(epoch, id, r.EditRevision), nil
}

func replayPrivateCreate(ctx context.Context, q *db.Queries, r db.GetPrivateReceiptRow, scope PrivateScope, epoch, fingerprint string) (schedule.Schedule, string, error) {
	if r.EpochBinding != receiptEpochBinding(epoch) || r.Fingerprint != fingerprint {
		return schedule.Schedule{}, "", privateConflict()
	}
	row, err := q.GetPrivateSchedule(ctx, db.GetPrivateScheduleParams{ID: r.ScheduleID, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent})
	if err != nil {
		return schedule.Schedule{}, "", missing(err)
	}
	if row.EditRevision != r.AppliedRevision {
		return schedule.Schedule{}, "", privateAlreadyApplied()
	}
	return privateCard(ctx, q, row, epoch)
}

func privateAlreadyApplied() error {
	return schedule.Fail(409, "already_applied_current_changed", "Operation applied; the current schedule changed.")
}

func (s *Store) UpdatePrivate(ctx context.Context, scope PrivateScope, id uuid.UUID, patch []byte, epoch, revision string, key uuid.UUID) (schedule.Schedule, string, error) {
	var empty schedule.Schedule
	fingerprint, err := canonicalUpdate(id, epoch, revision, patch)
	if err != nil {
		return empty, "", err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(patch, &fields); err != nil || len(fields) == 0 {
		return empty, "", schedule.Invalid("body")
	}
	for name := range fields {
		switch name {
		case "name", "prompt", "cron", "timezone", "status", "model":
		default:
			return empty, "", schedule.Invalid(name)
		}
	}
	return s.mutatePrivate(ctx, scope, id, epoch, revision, key, privateChange{fingerprint: fingerprint, patch: patch})
}

// DeletePrivate is a terminal edit. The request has no patch and its fingerprint
// cannot be confused with a pause under the same edit key.
func (s *Store) DeletePrivate(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch, revision string, key uuid.UUID) (*PrivateReceipt, error) {
	sum := sha256.Sum256(fmt.Appendf(nil, "space.private.delete.v1:%s:%s:%s", id, epoch, revision))
	change := privateChange{fingerprint: hex.EncodeToString(sum[:]), deleting: true}
	out, applied, err := s.mutatePrivate(ctx, scope, id, epoch, revision, key, change)
	if err != nil {
		return nil, err
	}
	return &PrivateReceipt{ScheduleID: id, AppliedRevision: applied, DeletedAt: out.DeletedAt}, nil
}

type privateChange struct {
	fingerprint string
	patch       []byte
	deleting    bool
}

func (s *Store) mutatePrivate(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch, revision string, key uuid.UUID, change privateChange) (schedule.Schedule, string, error) {
	var empty schedule.Schedule
	if !scope.Valid() {
		return empty, "", schedule.InvalidAt("header", "schedule_scope")
	}
	if key == uuid.Nil {
		return empty, "", schedule.InvalidAt("header", "Idempotency-Key")
	}
	if epoch == "" || revision == "" {
		return empty, "", schedule.InvalidAt("header", "If-Schedule-Revision")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return empty, "", err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	current, err := q.LockPrivateSchedule(ctx, db.LockPrivateScheduleParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent})
	if err != nil {
		return empty, "", missing(err)
	}
	r, err := lookupPrivate(ctx, q, scope, key, privateEdit)
	if err == nil {
		if r.ScheduleID != id || r.Fingerprint != change.fingerprint || r.EpochBinding != receiptEpochBinding(epoch) ||
			change.deleting != (current.DeletedAt != nil) {
			return empty, "", privateConflict()
		}
		if current.EditRevision != r.AppliedRevision {
			return empty, "", privateAlreadyApplied()
		}
		if change.deleting {
			return schedule.Schedule{DeletedAt: current.DeletedAt}, Revision(epoch, id, current.EditRevision), nil
		}
		return privateCard(ctx, q, current, epoch)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return empty, "", err
	}
	if current.DeletedAt != nil {
		return empty, "", missing(pgx.ErrNoRows)
	}
	if revision != Revision(epoch, id, current.EditRevision) {
		return empty, "", schedule.Fail(412, "schedule_revision_mismatch", "Schedule revision no longer matches.")
	}
	now := s.now()
	commit := func(out schedule.Schedule, version int64) (schedule.Schedule, string, error) {
		if change.deleting || out.Status == "paused" {
			if err := q.CancelPending(ctx, db.CancelPendingParams{ScheduleID: id, CompletedAt: &now}); err != nil {
				return empty, "", err
			}
		}
		if err := privateReceipt(ctx, q, scope, id, key, privateEdit, epoch, change.fingerprint, version); errors.Is(err, pgx.ErrNoRows) {
			return empty, "", privateConflict()
		} else if err != nil {
			return empty, "", err
		}
		if !change.deleting {
			if err := summary(ctx, q, &out); err != nil {
				return empty, "", err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return empty, "", err
		}
		return out, Revision(epoch, id, version), nil
	}
	if change.deleting {
		deleted, err := q.DeletePrivateSchedule(ctx, db.DeletePrivateScheduleParams{
			ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent, Now: &now,
		})
		if err != nil {
			return empty, "", missing(err)
		}
		return commit(schedule.Schedule{DeletedAt: deleted.DeletedAt}, deleted.EditRevision)
	}

	in, err := schedule.Patch(record(current).Input, change.patch)
	if err != nil {
		return empty, "", err
	}
	in, err = schedule.NormalizePrivate(in, now, scope.Workspace)
	if err != nil {
		return empty, "", err
	}
	if !validPrivateModel(in.Model) {
		return empty, "", schedule.Invalid("model")
	}
	if strings.ContainsRune(in.Prompt, 0) || strings.ContainsRune(in.Name, 0) {
		return empty, "", schedule.Invalid("body")
	}
	if in.Status == "active" && !s.PrivateExecution {
		return empty, "", privateUnavailable()
	}
	cronStart := current.CronStartedAt
	next := current.NextRunAt
	if in.Status == "paused" {
		next = nil
	} else if current.Status != "active" || in.Cron != current.Cron || in.Timezone != current.Timezone {
		value, err := schedule.Next(in.Cron, in.Timezone, now)
		if err != nil {
			return empty, "", err
		}
		next, cronStart = &value, now
	}
	updated, err := q.WritePrivateSchedule(ctx, db.WritePrivateScheduleParams{
		ID: id, Name: in.Name, Prompt: in.Prompt, Cron: in.Cron, Timezone: in.Timezone, Status: in.Status, Model: in.Model,
		UpdatedAt: now, NextRunAt: next, CronStartedAt: cronStart,
	})
	if err != nil {
		return empty, "", err
	}
	return commit(record(updated), updated.EditRevision)
}

// CheckRole rejects unsafe runtime identities. It cannot certify disconnected
// old processes or provision database grants; those are rollout requirements.
func (s *Store) CheckRole(ctx context.Context, expected string) error {
	return checkRole(ctx, s.Pool, expected)
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func checkRole(ctx context.Context, q rowQuerier, expected string) error {
	const check = `WITH protected AS (
	  SELECT c.oid, c.relowner, c.relrowsecurity, c.relforcerowsecurity, c.relname
	  FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
	  WHERE n.nspname=current_schema() AND c.relname IN ('schedules','schedule_occurrences','private_schedule_receipts')
	)
	SELECT current_user::text, current_user = session_user AND NOT r.rolsuper AND NOT r.rolbypassrls
	 AND NOT r.rolcreaterole AND NOT r.rolcreatedb AND NOT r.rolreplication
	 AND NOT EXISTS (SELECT 1 FROM pg_roles p WHERE p.oid <> r.oid AND pg_has_role(r.oid,p.oid,'MEMBER'))
	 AND NOT has_schema_privilege(current_user,current_schema(),'CREATE')
	 AND NOT has_database_privilege(current_user,current_database(),'CREATE')
	 AND (SELECT count(*) FROM protected) = 3
	 AND NOT EXISTS (SELECT 1 FROM protected c WHERE c.relowner=r.oid OR NOT c.relrowsecurity OR NOT c.relforcerowsecurity
	   OR has_table_privilege(r.oid,c.oid,'TRUNCATE,TRIGGER') OR has_any_column_privilege(r.oid,c.oid,'REFERENCES'))
	 AND (SELECT count(*) FROM protected c JOIN pg_policy p ON p.polrelid=c.oid) = 3
	 AND NOT EXISTS (SELECT 1 FROM pg_proc f JOIN pg_namespace n ON n.oid=f.pronamespace
	   WHERE n.nspname=current_schema() AND f.prosecdef AND has_function_privilege(r.oid,f.oid,'EXECUTE'))
	 FROM pg_roles r WHERE r.rolname=current_user`
	var actual string
	var safe bool
	if err := q.QueryRow(ctx, check).Scan(&actual, &safe); err != nil {
		return err
	}
	if !safe || (expected != "" && expected != actual) || (expected == "" && (actual == "space_private_worker" || actual == "space_private_api" || actual == PrivateViewerRole || actual == PrivateReceiptReaderRole || actual == LegacyViewerRole || actual == LegacyRegistrarRole)) {
		return fmt.Errorf("database role does not meet the private schedule fence")
	}
	return nil
}

const PrivateReceiptReaderRole = "space_private_receipt_reader"

// CheckPrivateReceiptReaderRole fails closed unless all protected tables are
// non-mutating and this identity cannot read occurrence history.
func (s *Store) CheckPrivateReceiptReaderRole(ctx context.Context) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := checkPrivateReceiptReader(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const privateReceiptReaderDigestViewDefinition = "SELECT o.id, o.schedule_id, encode(sha256(o.request_body), 'hex'::text) AS request_body_sha256 FROM (schedule_occurrences o JOIN schedules s ON ((s.id = o.schedule_id))) WHERE ((s.private_binding IS NOT NULL) AND (s.deleted_at IS NULL))"

var viewDefinitionSpace = regexp.MustCompile(`\s+`)

func normalizeViewDefinition(def string) string {
	def = strings.TrimSpace(def)
	def = strings.TrimSuffix(def, ";")
	return viewDefinitionSpace.ReplaceAllString(def, " ")
}

// lockPrivateReceiptReaderDigestView acquires ACCESS SHARE on the view without
// reading any rows. The lock is held until the surrounding transaction ends,
// blocking concurrent DDL between the catalog fence and the verified read.
func lockPrivateReceiptReaderDigestView(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT id, schedule_id, request_body_sha256 FROM private_receipt_reader_occurrence_digests LIMIT 0")
	return err
}

func checkPrivateReceiptReader(ctx context.Context, tx pgx.Tx) error {
	if err := lockPrivateReceiptReaderDigestView(ctx, tx); err != nil {
		return err
	}
	if err := checkRole(ctx, tx, PrivateReceiptReaderRole); err != nil {
		return err
	}
	const check = `SELECT
	  has_table_privilege(current_user, 'schedules', 'SELECT')
	  AND has_table_privilege(current_user, 'private_schedule_receipts', 'SELECT')
	  AND NOT has_any_column_privilege(current_user, 'schedules', 'INSERT,UPDATE')
	  AND NOT has_table_privilege(current_user, 'schedules', 'DELETE')
	  AND NOT has_any_column_privilege(current_user, 'private_schedule_receipts', 'INSERT,UPDATE')
	  AND NOT has_table_privilege(current_user, 'private_schedule_receipts', 'DELETE')
	  AND (SELECT count(*) FROM pg_attribute WHERE attrelid='schedule_occurrences'::regclass AND attnum > 0 AND NOT attisdropped
	       AND attname IN ('id','schedule_id','scheduled_at','state','session_id','run_id','private_revision','request_key','fingerprint')
	       AND has_column_privilege(current_user,'schedule_occurrences',attname,'SELECT')) = 9
	  AND NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid='schedule_occurrences'::regclass AND attnum > 0 AND NOT attisdropped
	       AND attname NOT IN ('id','schedule_id','scheduled_at','state','session_id','run_id','private_revision','request_key','fingerprint')
	       AND has_column_privilege(current_user,'schedule_occurrences',attname,'SELECT'))
	  AND NOT has_any_column_privilege(current_user, 'schedule_occurrences', 'INSERT,UPDATE')
	  AND NOT has_table_privilege(current_user, 'schedule_occurrences', 'DELETE')
	  AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
	    WHERE n.nspname=current_schema() AND c.relkind='S'
	      AND has_sequence_privilege(current_user, c.oid, 'USAGE,UPDATE,SELECT'))
	  AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
	    WHERE n.nspname=current_schema() AND c.relkind IN ('r','p','v','m','f')
	      AND (has_table_privilege(current_user, c.oid, 'INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER,REFERENCES')
	        OR has_any_column_privilege(current_user, c.oid, 'INSERT,UPDATE,REFERENCES')
	        OR (c.relname NOT IN ('schedules','private_schedule_receipts','schedule_occurrences','private_receipt_reader_occurrence_digests') AND
	           (has_table_privilege(current_user, c.oid, 'SELECT') OR has_any_column_privilege(current_user, c.oid, 'SELECT')))))`
	var safe bool
	if err := tx.QueryRow(ctx, check).Scan(&safe); err != nil {
		return err
	}
	if !safe {
		return errors.New("private receipt reader role is not read-only")
	}
	const viewCheck = `SELECT
	  (SELECT count(*) FROM pg_class v JOIN pg_namespace n ON n.oid=v.relnamespace JOIN pg_roles o ON o.oid=v.relowner
	   WHERE n.nspname=current_schema() AND v.relname='private_receipt_reader_occurrence_digests'
	     AND v.relkind='v'
	     AND o.rolname='space_private_api'
	     AND NOT o.rolsuper AND NOT o.rolbypassrls AND NOT o.rolcreaterole AND NOT o.rolcreatedb AND NOT o.rolreplication
	     AND NOT EXISTS (SELECT 1 FROM pg_roles p WHERE p.oid<>o.oid AND pg_has_role(o.oid,p.oid,'MEMBER'))
	     AND NOT has_schema_privilege(o.oid, n.oid, 'CREATE')
	     AND NOT has_database_privilege(o.oid, current_database(), 'CREATE')
	     AND COALESCE(v.reloptions, ARRAY[]::text[]) = ARRAY['security_barrier=true']::text[]
	     AND (SELECT count(*) FROM pg_attribute a WHERE a.attrelid=v.oid AND a.attnum>0 AND NOT a.attisdropped)=3
	     AND (SELECT count(*) FROM pg_attribute a WHERE a.attrelid=v.oid AND a.attnum>0 AND NOT a.attisdropped
	          AND ((a.attname='id' AND a.atttypid='uuid'::regtype)
	            OR (a.attname='schedule_id' AND a.atttypid='uuid'::regtype)
	            OR (a.attname='request_body_sha256' AND a.atttypid='text'::regtype)))=3
	     AND NOT EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid=v.oid AND a.attnum>0 AND NOT a.attisdropped AND a.attacl IS NOT NULL)
	     AND has_table_privilege(current_user, v.oid, 'SELECT')
	     AND NOT has_table_privilege(current_user, v.oid, 'INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER,REFERENCES')
	     AND NOT has_any_column_privilege(current_user, v.oid, 'INSERT,UPDATE,REFERENCES')
	     AND NOT EXISTS (SELECT 1 FROM pg_catalog.aclexplode(COALESCE(v.relacl, pg_catalog.acldefault('r', v.relowner))) x
	        WHERE x.grantee <> v.relowner
	          AND (x.grantee <> (SELECT r.oid FROM pg_roles r WHERE r.rolname=current_user)
	               OR x.privilege_type <> 'SELECT' OR x.is_grantable))
	  ) = 1`
	if err := tx.QueryRow(ctx, viewCheck).Scan(&safe); err != nil {
		return err
	}
	if !safe {
		return errors.New("private receipt reader digest view does not meet the read-only fence")
	}
	var definition string
	const viewDefinition = `SELECT pg_get_viewdef(v.oid, false)
	  FROM pg_class v JOIN pg_namespace n ON n.oid=v.relnamespace
	  WHERE n.nspname=current_schema() AND v.relname='private_receipt_reader_occurrence_digests' AND v.relkind='v'`
	if err := tx.QueryRow(ctx, viewDefinition).Scan(&definition); err != nil {
		return err
	}
	if normalizeViewDefinition(definition) != privateReceiptReaderDigestViewDefinition {
		return errors.New("private receipt reader digest view does not meet the read-only fence")
	}
	return nil
}

type PrivateReceiptReaderOccurrence struct {
	ID                uuid.UUID  `json:"id"`
	ScheduleID        uuid.UUID  `json:"schedule_id"`
	ScheduledAt       time.Time  `json:"scheduled_at"`
	State             string     `json:"state"`
	SessionID         *uuid.UUID `json:"session_id"`
	RunID             *uuid.UUID `json:"run_id"`
	PrivateRevision   *string    `json:"private_revision"`
	RequestKey        uuid.UUID  `json:"request_key"`
	Fingerprint       *string    `json:"fingerprint"`
	RequestBodySHA256 *string    `json:"request_body_sha256"`
}

// GetPrivateReceiptReaderOccurrence deliberately never selects request_body;
// it returns only the SQL-computed digest from the read-only security barrier view.
// The signed registration, current schedule revision and current audience must
// still be verified independently by the root caller.
func (s *Store) GetPrivateReceiptReaderOccurrence(ctx context.Context, scope PrivateScope, id, occurrenceID uuid.UUID) (PrivateReceiptReaderOccurrence, error) {
	var out PrivateReceiptReaderOccurrence
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := checkPrivateReceiptReader(ctx, tx); err != nil {
		return out, err
	}
	const query = `SELECT o.id,o.schedule_id,o.scheduled_at,o.state,o.session_id,o.run_id,o.private_revision,o.request_key,o.fingerprint,d.request_body_sha256
	 FROM schedule_occurrences o
	 JOIN schedules s ON s.id=o.schedule_id
	 JOIN private_receipt_reader_occurrence_digests d ON d.id=o.id AND d.schedule_id=o.schedule_id
	 WHERE s.id=$1 AND s.private_binding=$2 AND s.private_workspace=$3 AND s.private_agent=$4
	 AND s.deleted_at IS NULL AND o.id=$5`
	err = tx.QueryRow(ctx, query, id, scope.Binding, scope.Workspace, scope.Agent, occurrenceID).Scan(
		&out.ID, &out.ScheduleID, &out.ScheduledAt, &out.State, &out.SessionID, &out.RunID,
		&out.PrivateRevision, &out.RequestKey, &out.Fingerprint, &out.RequestBodySHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, schedule.Fail(404, "occurrence_not_found", "Occurrence not found.")
	}
	if err != nil {
		return out, err
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	return out, nil
}

// SameReceiptDatabase rejects standby, different clusters, databases and
// postmaster instances. This is not an out-of-backup restore fence.
type ReceiptDatabaseIdentity struct {
	system, database, schema, oid, address, port, started string
	recovery                                              bool
}

func ReceiptIdentity(ctx context.Context, source interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (ReceiptDatabaseIdentity, error) {
	const query = `SELECT system_identifier::text, current_database(), current_schema(),
	 (SELECT oid::text FROM pg_database WHERE datname=current_database()),
	 COALESCE(inet_server_addr()::text,'local'), current_setting('port'),
	 pg_postmaster_start_time()::text, pg_is_in_recovery() FROM pg_control_system()`
	var value ReceiptDatabaseIdentity
	err := source.QueryRow(ctx, query).Scan(&value.system, &value.database, &value.schema, &value.oid,
		&value.address, &value.port, &value.started, &value.recovery)
	if err != nil {
		return value, err
	}
	if value.recovery || value.system == "" || value.oid == "" || value.schema == "" {
		return value, errors.New("private receipt database identity unavailable")
	}
	return value, nil
}

// ReceiptReaderAcquireGuard validates every connection as it leaves the pool.
// An out-of-backup restore fence remains an independent release requirement.
func ReceiptReaderAcquireGuard(expected ReceiptDatabaseIdentity) func(context.Context, *pgx.Conn) (bool, error) {
	return func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		identity, err := ReceiptIdentity(ctx, conn)
		// A failed check destroys this connection and retries acquisition, as BeforeAcquire did.
		return err == nil && identity == expected, nil
	}
}

func SameReceiptDatabase(ctx context.Context, writer, reader *Store) error {
	if writer == nil || reader == nil || writer.Pool == nil || reader.Pool == nil {
		return errors.New("private receipt database identity unavailable")
	}
	a, err := ReceiptIdentity(ctx, writer.Pool)
	if err != nil {
		return err
	}
	b, err := ReceiptIdentity(ctx, reader.Pool)
	if err != nil {
		return err
	}
	if a != b {
		return errors.New("private receipt database identity mismatch")
	}
	return nil
}

type PrivateInventoryItem struct {
	ID        uuid.UUID  `json:"id"`
	Binding   uuid.UUID  `json:"binding_id"`
	Name      string     `json:"name"`
	Cron      string     `json:"cron"`
	Timezone  string     `json:"timezone"`
	Status    string     `json:"status"`
	NextRunAt *time.Time `json:"next_run_at"`
	Revision  string     `json:"revision"`
}

func privateInventoryItem(row db.ListPrivateSchedulesRow, epoch string) PrivateInventoryItem {
	return PrivateInventoryItem{ID: row.ID, Binding: *row.PrivateBinding, Name: row.Name, Cron: row.Cron, Timezone: row.Timezone, Status: row.Status, NextRunAt: row.NextRunAt, Revision: Revision(epoch, row.ID, row.EditRevision)}
}

func (s *Store) GetPrivateInventoryItem(ctx context.Context, scope PrivateScope, id uuid.UUID, epoch string) (PrivateInventoryItem, error) {
	row, err := db.New(s.Pool).GetPrivateInventoryItem(ctx, db.GetPrivateInventoryItemParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent})
	if err != nil {
		return PrivateInventoryItem{}, missing(err)
	}
	return privateInventoryItem(db.ListPrivateSchedulesRow(row), epoch), nil
}

func (s *Store) ListPrivate(ctx context.Context, workspace, agent, epoch string, limit int, token, expected string) ([]PrivateInventoryItem, *string, string, error) {
	if limit < 1 || limit > 200 {
		return nil, nil, "", schedule.InvalidAt("query", "limit")
	}
	pos, err := decodePrivateCursor(token, workspace+"/"+agent)
	if err != nil {
		return nil, nil, "", err
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, "", err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	digest, err := q.GetPrivateInventoryRevision(ctx, db.GetPrivateInventoryRevisionParams{Workspace: &workspace, Agent: &agent})
	if err != nil {
		return nil, nil, "", err
	}
	// Epoch and exact scope prevent a token from surviving restores or being
	// confused with an identical empty inventory in a different workspace.
	generation := viewerDigest("space.private.inventory.v1\n" + epoch + "\n" + workspace + "\n" + agent + "\n" + digest)
	if (token != "" && pos.InventoryRevision != generation) || (expected != "" && expected != generation) {
		return nil, nil, "", schedule.Fail(409, "private_inventory_changed", "Private inventory changed; restart from the first page.")
	}
	rows, err := q.ListPrivateSchedules(ctx, db.ListPrivateSchedulesParams{Workspace: &workspace, Agent: &agent, HasPosition: token != "", Position: pos.ID, PageLimit: limit + 1})
	if err != nil {
		return nil, nil, "", err
	}
	items := make([]PrivateInventoryItem, 0, min(len(rows), limit))
	var next *string
	if len(rows) > limit {
		rows = rows[:limit]
		pos.ID, pos.InventoryRevision = rows[limit-1].ID, generation
		next = new(encodePrivateCursor(pos))
	}
	for _, row := range rows {
		items = append(items, privateInventoryItem(row, epoch))
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, "", err
	}
	return items, next, generation, nil
}

func decodePrivateCursor(token, filter string) (cursor, error) {
	pos := cursor{Version: 1, Filter: filter}
	if token == "" {
		return pos, nil
	}
	if len(token) > 1024 {
		return pos, invalidCursor()
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || json.Unmarshal(raw, &pos) != nil || pos.Version != 1 || pos.Filter != filter || pos.ID == uuid.Nil {
		return pos, invalidCursor()
	}
	return pos, nil
}

func encodePrivateCursor(pos cursor) string {
	raw, _ := json.Marshal(pos)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (s *Store) PrivateHistory(ctx context.Context, scope PrivateScope, id uuid.UUID, limit int, token string) (schedule.OccurrencePage, error) {
	out := schedule.OccurrencePage{Items: []schedule.Occurrence{}}
	if limit < 1 || limit > 200 {
		return out, schedule.InvalidAt("query", "limit")
	}
	q := db.New(s.Pool)
	if _, err := q.GetPrivateSchedule(ctx, db.GetPrivateScheduleParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent}); err != nil {
		return out, missing(err)
	}
	pos, err := decodePrivateCursor(token, scope.Workspace+"/"+scope.Agent+"/"+scope.Binding.String()+"/"+id.String())
	if err != nil || (token != "" && pos.Position.IsZero()) {
		return out, invalidCursor()
	}
	rows, err := q.ListPrivateOccurrences(ctx, db.ListPrivateOccurrencesParams{ScheduleID: id, HasPosition: token != "", PositionTime: pos.Position, PositionID: pos.ID, PageLimit: limit + 1})
	if err != nil {
		return out, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		pos.ID, pos.Position = last.ID, last.ScheduledAt
		out.NextCursor = new(encodePrivateCursor(pos))
	}
	for _, row := range rows {
		out.Items = append(out.Items, occurrence(row))
	}
	return out, nil
}

func (s *Store) PrivateOccurrence(ctx context.Context, scope PrivateScope, id, occurrenceID uuid.UUID) (schedule.Occurrence, error) {
	q := db.New(s.Pool)
	if _, err := q.GetPrivateSchedule(ctx, db.GetPrivateScheduleParams{ID: id, Binding: &scope.Binding, Workspace: &scope.Workspace, Agent: &scope.Agent}); err != nil {
		return schedule.Occurrence{}, missing(err)
	}
	row, err := q.GetOccurrence(ctx, db.GetOccurrenceParams{ScheduleID: id, ID: occurrenceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return schedule.Occurrence{}, schedule.Fail(404, "occurrence_not_found", "Occurrence not found.")
	}
	return occurrence(row), err
}
