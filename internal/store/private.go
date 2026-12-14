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

func lookupPrivate(ctx context.Context, q *db.Queries, scope PrivateScope, key uuid.UUID, op string) (db.PrivateScheduleReceipt, error) {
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

func privateCard(ctx context.Context, q *db.Queries, r db.Schedule, epoch string) (schedule.Schedule, string, error) {
	card := record(r)
	if err := summary(ctx, q, &card); err != nil {
		return schedule.Schedule{}, "", err
	}
	return card, Revision(epoch, r.ID, r.EditRevision), nil
}

func (s *Store) CreatePrivate(ctx context.Context, scope PrivateScope, in schedule.Input, key uuid.UUID, epoch string) (schedule.Schedule, string, error) {
	return s.CreatePrivateWithRequirements(ctx, scope, in, key, epoch, nil)
}

func (s *Store) CreatePrivateWithRequirements(ctx context.Context, scope PrivateScope, in schedule.Input, key uuid.UUID, epoch string, proof *PrivateRequirements) (schedule.Schedule, string, error) {
	var empty schedule.Schedule
	if !privateInputOK(in) {
		return empty, "", schedule.Invalid("body")
	}
	now := s.now()
	in, err := schedule.Normalize(in, now)
	if err != nil {
		return empty, "", err
	}
	if !validPrivateModel(in.Model) {
		return empty, "", schedule.Invalid("model")
	}
	if in.Profile == "" {
		in.Profile = s.DefaultProfile
	}
	if in.Template == "" {
		in.Template = s.DefaultTemplate
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return empty, "", err
	}
	sum := sha256.Sum256(raw)
	fingerprint := requirementsFingerprint(hex.EncodeToString(sum[:]), proof)
	if err := validateRequirementsContent(in, proof); err != nil {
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
		Now: now, Profile: in.Profile, Template: in.Template, Workspace: &scope.Workspace, Agent: &scope.Agent, Binding: &scope.Binding, WithRequirements: proof != nil,
	})
	if e, ok := errors.AsType[*pgconn.PgError](err); ok && e.Code == "23505" {
		return empty, "", privateConflict()
	}
	if err != nil {
		return empty, "", err
	}
	if err = writeRequirements(ctx, q, id, r.EditRevision, proof); err != nil {
		return empty, "", err
	}
	if proof != nil && !requirementsFresh(proof) {
		return empty, "", RequirementsDenied()
	}
	if err = tx.Commit(ctx); err != nil {
		return empty, "", err
	}
	return record(r), Revision(epoch, id, r.EditRevision), nil
}

func replayPrivateCreate(ctx context.Context, q *db.Queries, r db.PrivateScheduleReceipt, scope PrivateScope, epoch, fingerprint string) (schedule.Schedule, string, error) {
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
	return s.UpdatePrivateWithRequirements(ctx, scope, id, patch, epoch, revision, key, nil)
}

func (s *Store) UpdatePrivateWithRequirements(ctx context.Context, scope PrivateScope, id uuid.UUID, patch []byte, epoch, revision string, key uuid.UUID, proof *PrivateRequirements) (schedule.Schedule, string, error) {
	var empty schedule.Schedule
	fingerprint, err := canonicalUpdate(id, epoch, revision, patch)
	if err != nil {
		return empty, "", err
	}
	fingerprint = requirementsFingerprint(fingerprint, proof)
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
	if current.PrivateRequirementsRevision != nil && proof == nil {
		return empty, "", requirementsNeeded()
	}
	r, err := lookupPrivate(ctx, q, scope, key, privateEdit)
	if err == nil {
		if r.ScheduleID != id || r.Fingerprint != fingerprint || r.EpochBinding != receiptEpochBinding(epoch) {
			return empty, "", privateConflict()
		}
		if current.EditRevision != r.AppliedRevision {
			return empty, "", privateAlreadyApplied()
		}
		return privateCard(ctx, q, current, epoch)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return empty, "", err
	}
	if revision != Revision(epoch, id, current.EditRevision) {
		return empty, "", schedule.Fail(412, "schedule_revision_mismatch", "Schedule revision no longer matches.")
	}
	if err := matchPriorRequirements(ctx, q, current, proof); err != nil {
		return empty, "", err
	}
	now := s.now()
	in, err := schedule.Patch(record(current).Input, patch)
	if err != nil {
		return empty, "", err
	}
	in, err = schedule.Normalize(in, now)
	if err != nil {
		return empty, "", err
	}
	if !validPrivateModel(in.Model) {
		return empty, "", schedule.Invalid("model")
	}
	if strings.ContainsRune(in.Prompt, 0) || strings.ContainsRune(in.Name, 0) {
		return empty, "", schedule.Invalid("body")
	}
	if err := validateRequirementsContent(in, proof); err != nil {
		return empty, "", err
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
		UpdatedAt: now, NextRunAt: next, CronStartedAt: cronStart, WithRequirements: proof != nil,
	})
	if err != nil {
		return empty, "", err
	}
	if in.Status == "paused" {
		if err = q.CancelPending(ctx, db.CancelPendingParams{ScheduleID: id, CompletedAt: new(now)}); err != nil {
			return empty, "", err
		}
	}
	if err = privateReceipt(ctx, q, scope, id, key, privateEdit, epoch, fingerprint, updated.EditRevision); errors.Is(err, pgx.ErrNoRows) {
		return empty, "", privateConflict()
	} else if err != nil {
		return empty, "", err
	}
	if err := writeRequirements(ctx, q, id, updated.EditRevision, proof); err != nil {
		return empty, "", err
	}
	out, applied, err := privateCard(ctx, q, updated, epoch)
	if err != nil {
		return empty, "", err
	}
	if proof != nil && !requirementsFresh(proof) {
		return empty, "", RequirementsDenied()
	}
	if err = tx.Commit(ctx); err != nil {
		return empty, "", err
	}
	return out, applied, nil
}

// CheckRole rejects unsafe runtime identities. It cannot certify disconnected
// old processes or provision database grants; those are rollout requirements.
func (s *Store) CheckRole(ctx context.Context, expected string) error {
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
	if err := s.Pool.QueryRow(ctx, check).Scan(&actual, &safe); err != nil {
		return err
	}
	if !safe || (expected != "" && expected != actual) || (expected == "" && (actual == "space_private_worker" || actual == "space_private_api" || actual == PrivateViewerRole)) {
		return fmt.Errorf("database role does not meet the private schedule fence")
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
