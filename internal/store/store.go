// Package store owns transactional schedule persistence.
package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/orpheus-agents/orpheus-space/internal/access"
	"github.com/orpheus-agents/orpheus-space/internal/schedule"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

type Store struct {
	Pool             *pgxpool.Pool
	Now              func() time.Time
	DefaultProfile   string
	DefaultTemplate  string
	Catalog          Catalog
	PrivateExecution bool
	PrivateEpoch     string
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}
func record(row db.Schedule) schedule.Schedule {
	return schedule.Schedule{Profile: row.Profile, Template: row.Template, Name: row.Name, Prompt: row.Prompt, Cron: row.Cron, Timezone: row.Timezone, Status: row.Status, Model: row.Model, SessionMode: row.SessionMode, OwnerEmail: row.OwnerEmail, Services: row.Services, ID: row.ID, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, NextRunAt: row.NextRunAt, DeletedAt: row.DeletedAt}
}
func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return schedule.Fail(404, "schedule_not_found", "Schedule not found.")
	}
	return err
}

// Revision is opaque to clients and is scoped to an external epoch and row identity.
func Revision(epoch string, id uuid.UUID, version int64) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "schedule-revision-v1:%s:%s:%d", epoch, id, version))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// receiptEpochBinding is metadata only; it never includes a patch or prompt.
// A different or unset external epoch makes old receipts unavailable for lookup.
func receiptEpochBinding(epoch string) string {
	sum := sha256.Sum256([]byte("schedule-update-receipt-epoch-v1:" + epoch))
	return hex.EncodeToString(sum[:])
}

// LookupEditReceipt reports only a positive committed update under this exact
// schedule and key. Unknown is never evidence of failure or permission to retry.
// It checks authorization and owner generation under a schedule row lock; these
// are point-in-time checks and do not authenticate the gateway's human actor.
func (s *Store) LookupEditReceipt(ctx context.Context, actor access.Principal, id, key uuid.UUID, epoch string) (*string, error) {
	if key == uuid.Nil || epoch == "" {
		return nil, nil
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	email := ""
	if actor.Email != nil {
		email = *actor.Email
	}
	// Filter by the principal before acquiring a row lock: a foreign user must
	// not wait on or hold a lock on another owner's schedule. The same check is
	// repeated after locking so a concurrent owner change still fails closed.
	scope, err := q.LockScheduleReceiptScope(ctx, db.LockScheduleReceiptScopeParams{
		ID: id, ManageAll: actor.ManageAll, ActorEmail: email,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if actor.RequireManage(scope.OwnerEmail) != nil || scope.DeletedAt != nil {
		return nil, nil
	}
	receipt, err := q.LookupUpdateReceipt(ctx, db.LookupUpdateReceiptParams{
		Key: key, ScheduleID: id, OwnerRevision: scope.OwnerRevision,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(receipt.EpochBinding), []byte(receiptEpochBinding(epoch))) != 1 {
		return nil, nil
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	revision := Revision(epoch, id, receipt.AppliedRevision)
	return &revision, nil
}

func (s *Store) GetRevision(ctx context.Context, id uuid.UUID, epoch string) (schedule.Schedule, string, error) {
	row, err := db.New(s.Pool).GetSchedule(ctx, id)
	if err != nil {
		return schedule.Schedule{}, "", missing(err)
	}
	out := record(row)
	if err = summary(ctx, db.New(s.Pool), &out); err != nil {
		return schedule.Schedule{}, "", err
	}
	return out, Revision(epoch, id, row.EditRevision), nil
}

func (s *Store) Get(ctx context.Context, id uuid.UUID) (schedule.Schedule, error) {
	row, err := db.New(s.Pool).GetSchedule(ctx, id)
	if err != nil {
		return schedule.Schedule{}, missing(err)
	}
	out := record(row)
	err = summary(ctx, db.New(s.Pool), &out)
	return out, err
}
func (s *Store) Create(ctx context.Context, actor access.Principal, in schedule.Input, key *uuid.UUID) (schedule.Schedule, error) {
	if err := actor.RequireOwner(in.OwnerEmail); err != nil {
		return schedule.Schedule{}, err
	}
	now := s.now()
	in, err := schedule.Normalize(in, now)
	if err != nil {
		return schedule.Schedule{}, err
	}
	normalized, _ := json.Marshal(in)
	hash := sha256.Sum256(normalized)
	fingerprint := hex.EncodeToString(hash[:])
	if key != nil {
		previous, err := db.New(s.Pool).GetCreateKey(ctx, *key)
		if err == nil {
			return replay(previous, fingerprint)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return schedule.Schedule{}, err
		}
	}
	if in.Profile == "" {
		in.Profile = s.DefaultProfile
	}
	if in.Template == "" {
		in.Template = s.DefaultTemplate
	}
	if strings.TrimSpace(in.Profile) == "" {
		return schedule.Schedule{}, schedule.Invalid("profile")
	}
	if strings.TrimSpace(in.Template) == "" {
		return schedule.Schedule{}, schedule.Invalid("template")
	}
	if err := s.validateSelection(ctx, in.Profile, in.Template, in.Services); err != nil {
		return schedule.Schedule{}, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return schedule.Schedule{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	if key != nil {
		_, err = q.ReserveCreateKey(ctx, db.ReserveCreateKeyParams{Key: *key, Fingerprint: fingerprint})
		if errors.Is(err, pgx.ErrNoRows) {
			previous, err := q.GetCreateKey(ctx, *key)
			if err != nil {
				return schedule.Schedule{}, err
			}
			return replay(previous, fingerprint)
		}
		if err != nil {
			return schedule.Schedule{}, err
		}
	}
	var next *time.Time
	if in.Status == "active" {
		value, err := schedule.Next(in.Cron, in.Timezone, now)
		if err != nil {
			return schedule.Schedule{}, err
		}
		next = &value
	}
	row, err := q.CreateSchedule(ctx, db.CreateScheduleParams{ID: uuid.New(), Name: in.Name, Prompt: in.Prompt, Cron: in.Cron, Timezone: in.Timezone, Status: in.Status, Model: in.Model, SessionMode: in.SessionMode, OwnerEmail: in.OwnerEmail, Services: in.Services, CreatedAt: now, NextRunAt: next, Profile: in.Profile, Template: in.Template})
	if err != nil {
		return schedule.Schedule{}, err
	}
	result := record(row)
	if key != nil {
		raw, err := json.Marshal(result)
		if err != nil {
			return schedule.Schedule{}, err
		}
		if err = q.SaveCreateResponse(ctx, db.SaveCreateResponseParams{Key: *key, Response: raw}); err != nil {
			return schedule.Schedule{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return schedule.Schedule{}, err
	}
	return result, nil
}
func (s *Store) Update(ctx context.Context, actor access.Principal, id uuid.UUID, patch []byte) (schedule.Schedule, error) {
	return s.updateWithRevision(ctx, actor, id, patch, "", "", nil)
}

type updateReceipt struct {
	key         uuid.UUID
	fingerprint string
}

// canonicalUpdate rejects duplicate keys and hashes JSON independently of key order
// and insignificant whitespace. It deliberately does not infer a human or tenant.
func canonicalUpdate(id uuid.UUID, epoch, revision string, patch []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(patch))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return "", schedule.Invalid("body")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return "", schedule.Invalid("body")
		}
		name, ok := t.(string)
		if !ok {
			return "", schedule.Invalid("body")
		}
		if _, exists := fields[name]; exists {
			return "", schedule.Invalid("body")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return "", schedule.Invalid("body")
		}
		fields[name] = value
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return "", schedule.Invalid("body")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", schedule.Invalid("body")
	}
	parsed := make(map[string]any, len(fields))
	for name, raw := range fields {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", schedule.Invalid("body")
		}
		parsed[name] = value
	}
	canonical, err := json.Marshal(parsed)
	if err != nil {
		return "", schedule.Invalid("body")
	}
	if _, err := schedule.Patch(schedule.Input{}, canonical); err != nil {
		return "", err
	}
	payload, err := json.Marshal(struct {
		Domain   string          `json:"domain"`
		ID       uuid.UUID       `json:"id"`
		Epoch    string          `json:"epoch"`
		Revision string          `json:"revision"`
		Patch    json.RawMessage `json:"patch"`
	}{"schedule-update-v2", id, epoch, revision, canonical})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Store) UpdateRevision(ctx context.Context, actor access.Principal, id uuid.UUID, patch []byte, epoch, revision string, key uuid.UUID) (schedule.Schedule, error) {
	if epoch == "" || revision == "" {
		return schedule.Schedule{}, schedule.InvalidAt("header", "If-Schedule-Revision")
	}
	if key == uuid.Nil {
		return schedule.Schedule{}, schedule.InvalidAt("header", "Idempotency-Key")
	}
	fingerprint, err := canonicalUpdate(id, epoch, revision, patch)
	if err != nil {
		return schedule.Schedule{}, err
	}
	return s.updateWithRevision(ctx, actor, id, patch, epoch, revision, &updateReceipt{key: key, fingerprint: fingerprint})
}

func (s *Store) updateWithRevision(ctx context.Context, actor access.Principal, id uuid.UUID, patch []byte, epoch, revision string, receipt *updateReceipt) (schedule.Schedule, error) {
	for {
		if receipt != nil {
			if result, found, err := s.replayUpdate(ctx, actor, id, *receipt); err != nil || found {
				return result, err
			}
		}
		row, err := db.New(s.Pool).GetSchedule(ctx, id)
		if err != nil {
			return schedule.Schedule{}, missing(err)
		}
		if err := actor.RequireManage(row.OwnerEmail); err != nil {
			return schedule.Schedule{}, err
		}
		if row.DeletedAt != nil {
			return schedule.Schedule{}, schedule.Fail(409, "schedule_deleted", "Deleted schedules cannot be edited.")
		}
		if revision != "" && Revision(epoch, id, row.EditRevision) != revision {
			return s.revisionConflict(ctx, actor, id, epoch, revision, receipt)
		}
		in, err := schedule.Patch(record(row).Input, patch)
		if err != nil {
			return schedule.Schedule{}, err
		}
		if err := actor.RequireOwner(in.OwnerEmail); err != nil {
			return schedule.Schedule{}, err
		}
		in.Services, err = schedule.ServiceCodes(in.Services)
		if err != nil {
			return schedule.Schedule{}, err
		}
		var services []string
		if !slices.Equal(in.Services, row.Services) || row.Status == "paused" && in.Status == "active" {
			services = in.Services
		}
		profile, template := "", ""
		if in.Profile != row.Profile {
			profile = in.Profile
			if strings.TrimSpace(profile) == "" {
				return schedule.Schedule{}, schedule.Invalid("profile")
			}
		}
		if in.Template != row.Template {
			template = in.Template
			if strings.TrimSpace(template) == "" {
				return schedule.Schedule{}, schedule.Invalid("template")
			}
		}
		if err = s.validateSelection(ctx, profile, template, services); err != nil {
			return schedule.Schedule{}, err
		}
		out, err := s.update(ctx, actor, id, patch, row, epoch, revision, receipt)
		if errors.Is(err, errSelectionChanged) {
			continue
		}
		return out, err
	}
}

func (s *Store) revisionConflict(ctx context.Context, actor access.Principal, id uuid.UUID, epoch, revision string, receipt *updateReceipt) (schedule.Schedule, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return schedule.Schedule{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	row, err := db.New(tx).LockSchedule(ctx, id)
	if err != nil {
		return schedule.Schedule{}, missing(err)
	}
	if err = actor.RequireManage(row.OwnerEmail); err != nil {
		return schedule.Schedule{}, err
	}
	if row.DeletedAt != nil {
		return schedule.Schedule{}, schedule.Fail(409, "schedule_deleted", "Deleted schedules cannot be edited.")
	}
	if receipt != nil {
		if result, found, err := updateReplay(ctx, db.New(tx), row, *receipt); err != nil || found {
			return result, err
		}
	}
	if Revision(epoch, id, row.EditRevision) != revision {
		return schedule.Schedule{}, schedule.Fail(412, "schedule_revision_conflict", "Schedule revision has changed.")
	}
	return schedule.Schedule{}, errors.New("schedule revision unexpectedly changed backwards")
}

// updateReplay is called only while the current schedule is locked and after
// current authorization/deletion checks. It never trusts a caller-supplied owner.
func updateReplay(ctx context.Context, q *db.Queries, current db.Schedule, receipt updateReceipt) (schedule.Schedule, bool, error) {
	previous, err := q.GetUpdateReceipt(ctx, receipt.key)
	if errors.Is(err, pgx.ErrNoRows) {
		return schedule.Schedule{}, false, nil
	}
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	if previous.Fingerprint != receipt.fingerprint {
		return schedule.Schedule{}, false, schedule.Fail(409, "idempotency_conflict", "Key was used with a different request.")
	}
	if previous.ScheduleID != current.ID || previous.OwnerRevision != current.OwnerRevision {
		return schedule.Schedule{}, false, schedule.Fail(409, "idempotency_replay_unavailable", "The previous result is no longer available.")
	}
	if previous.AppliedRevision != current.EditRevision {
		return schedule.Schedule{}, false, schedule.Fail(409, "already_applied_current_changed", "The previous update was applied; the schedule has since changed.")
	}
	out := record(current)
	if err := summary(ctx, q, &out); err != nil {
		return schedule.Schedule{}, false, err
	}
	return out, true, nil
}

func (s *Store) replayUpdate(ctx context.Context, actor access.Principal, id uuid.UUID, receipt updateReceipt) (schedule.Schedule, bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	row, err := q.LockSchedule(ctx, id)
	if err != nil {
		return schedule.Schedule{}, false, missing(err)
	}
	if err := actor.RequireManage(row.OwnerEmail); err != nil {
		return schedule.Schedule{}, false, err
	}
	if row.DeletedAt != nil {
		return schedule.Schedule{}, false, schedule.Fail(409, "schedule_deleted", "Deleted schedules cannot be edited.")
	}
	return updateReplay(ctx, q, row, receipt)
}

var errSelectionChanged = errors.New("schedule selection changed during validation")

func (s *Store) update(ctx context.Context, actor access.Principal, id uuid.UUID, patch []byte, checked db.Schedule, epoch, revision string, receipt *updateReceipt) (schedule.Schedule, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return schedule.Schedule{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	row, err := q.LockSchedule(ctx, id)
	if err != nil {
		return schedule.Schedule{}, missing(err)
	}
	if err := actor.RequireManage(row.OwnerEmail); err != nil {
		return schedule.Schedule{}, err
	}
	if row.DeletedAt != nil {
		return schedule.Schedule{}, schedule.Fail(409, "schedule_deleted", "Deleted schedules cannot be edited.")
	}
	if receipt != nil {
		if result, found, err := updateReplay(ctx, q, row, *receipt); err != nil || found {
			return result, err
		}
	}
	if revision != "" && Revision(epoch, id, row.EditRevision) != revision {
		return schedule.Schedule{}, schedule.Fail(412, "schedule_revision_conflict", "Schedule revision has changed.")
	}
	if row.Profile != checked.Profile || row.Template != checked.Template || row.Status != checked.Status || !slices.Equal(row.Services, checked.Services) {
		return schedule.Schedule{}, errSelectionChanged
	}
	current := record(row)
	in, err := schedule.Patch(current.Input, patch)
	if err != nil {
		return schedule.Schedule{}, err
	}
	now := s.now()
	in, err = schedule.Normalize(in, now)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if err := actor.RequireManage(in.OwnerEmail); err != nil {
		return schedule.Schedule{}, err
	}
	next, start := row.NextRunAt, row.CronStartedAt
	if in.Cron != current.Cron || in.Timezone != current.Timezone || current.Status == "paused" && in.Status == "active" {
		start = now
		value, err := schedule.Next(in.Cron, in.Timezone, now)
		if err != nil {
			return schedule.Schedule{}, err
		}
		next = &value
	}
	if in.Status == "paused" {
		next = nil
	}
	if in.Profile != current.Profile || in.Template != current.Template || in.SessionMode != current.SessionMode || !slices.Equal(in.Services, current.Services) || !equalString(in.Model, current.Model) {
		if err = q.ClearReusableSession(ctx, id); err != nil {
			return schedule.Schedule{}, err
		}
	}
	if in.Status == "paused" {
		if err = q.CancelPending(ctx, db.CancelPendingParams{ScheduleID: id, CompletedAt: new(now)}); err != nil {
			return schedule.Schedule{}, err
		}
	}
	row, err = q.UpdateSchedule(ctx, db.UpdateScheduleParams{ID: id, Name: in.Name, Prompt: in.Prompt, Cron: in.Cron, Timezone: in.Timezone, Status: in.Status, Model: in.Model, SessionMode: in.SessionMode, OwnerEmail: in.OwnerEmail, Services: in.Services, UpdatedAt: now, NextRunAt: next, CronStartedAt: start, Profile: in.Profile, Template: in.Template})
	if err != nil {
		return schedule.Schedule{}, err
	}
	out := record(row)
	if receipt != nil {
		_, err = q.InsertUpdateReceipt(ctx, db.InsertUpdateReceiptParams{Key: receipt.key, Fingerprint: receipt.fingerprint, ScheduleID: row.ID, OwnerRevision: row.OwnerRevision, AppliedRevision: row.EditRevision, EpochBinding: receiptEpochBinding(epoch)})
		if errors.Is(err, pgx.ErrNoRows) {
			return schedule.Schedule{}, schedule.Fail(409, "idempotency_conflict", "Key was used with a different request.")
		}
		if err != nil {
			return schedule.Schedule{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return schedule.Schedule{}, err
	}
	err = summary(ctx, db.New(s.Pool), &out)
	return out, err
}
func (s *Store) Delete(ctx context.Context, actor access.Principal, id uuid.UUID) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := db.New(tx)
	row, err := q.LockSchedule(ctx, id)
	if err != nil {
		return missing(err)
	}
	if err := actor.RequireManage(row.OwnerEmail); err != nil {
		return err
	}
	if err = q.CancelPending(ctx, db.CancelPendingParams{ScheduleID: id, CompletedAt: new(s.now())}); err != nil {
		return err
	}
	if err = q.DeleteSchedule(ctx, db.DeleteScheduleParams{ID: id, DeletedAt: new(s.now())}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type Filter struct {
	Owners  []string `json:"owners"`
	Unowned bool     `json:"unowned"`
	Status  string   `json:"status"`
}
type cursor struct {
	Version           int       `json:"v"`
	Upper             int64     `json:"upper"`
	Position          time.Time `json:"at"`
	ID                uuid.UUID `json:"id"`
	Filter            string    `json:"filter"`
	InventoryRevision string    `json:"inventory_revision,omitempty"`
}

func invalidCursor() error {
	err := schedule.InvalidAt("query", "cursor")
	err.Problem.Code = "invalid_cursor"
	err.Problem.Message = "Invalid cursor or changed filters."
	return err
}
func normalizeFilter(f Filter) (Filter, error) {
	if f.Unowned && len(f.Owners) > 0 {
		return f, schedule.InvalidAt("query", "unowned")
	}
	if f.Status != "" && f.Status != "active" && f.Status != "paused" {
		return f, schedule.InvalidAt("query", "status")
	}
	owners := []string{}
	for _, raw := range f.Owners {
		email, err := schedule.Email(raw)
		if err != nil {
			return f, schedule.InvalidAt("query", "owner_email")
		}
		owners = append(owners, email)
	}
	slices.Sort(owners)
	f.Owners = slices.Compact(owners)
	if len(f.Owners) > 100 {
		return f, schedule.InvalidAt("query", "owner_email")
	}
	return f, nil
}
func (s *Store) List(ctx context.Context, filter Filter, limit int, token string) (schedule.Page, error) {
	page := schedule.Page{Items: []schedule.Schedule{}}
	if limit < 1 || limit > 200 {
		return page, schedule.InvalidAt("query", "limit")
	}
	filter, err := normalizeFilter(filter)
	if err != nil {
		return page, err
	}
	q := db.New(s.Pool)
	rawFilter, _ := json.Marshal(filter)
	hash := sha256.Sum256(rawFilter)
	fingerprint := hex.EncodeToString(hash[:])
	c := cursor{Version: 1, Filter: fingerprint}
	if token != "" {
		if len(token) > 8192 {
			return page, invalidCursor()
		}
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			return page, invalidCursor()
		}
		if json.Unmarshal(raw, &c) != nil || c.Version != 1 || c.Upper < 0 || c.ID == uuid.Nil || c.Position.IsZero() || c.Filter != fingerprint {
			return page, invalidCursor()
		}
	} else {
		c.Upper, err = q.ScheduleUpperBound(ctx)
		if err != nil {
			return page, err
		}
	}
	rows, err := q.ListSchedules(ctx, db.ListSchedulesParams{UpperSequence: c.Upper, Status: filter.Status, Unowned: filter.Unowned, Owners: filter.Owners, HasPosition: token != "", PositionTime: c.Position, PositionID: c.ID, PageLimit: limit + 1})
	if err != nil {
		return page, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	last := make(map[uuid.UUID]schedule.Occurrence, len(rows))
	if len(ids) > 0 {
		occurrences, err := q.LastOccurrences(ctx, ids)
		if err != nil {
			return page, err
		}
		for _, row := range occurrences {
			last[row.ScheduleID] = occurrence(row)
		}
	}
	for _, row := range rows {
		out := record(row)
		if occ, ok := last[row.ID]; ok {
			out.LastOccurrence = new(occ)
		}
		page.Items = append(page.Items, out)
	}
	if more {
		last := rows[len(rows)-1]
		c.Position, c.ID = last.CreatedAt, last.ID
		raw, _ := json.Marshal(c)
		page.NextCursor = new(base64.RawURLEncoding.EncodeToString(raw))
	}
	return page, nil
}

func equalString(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func replay(previous db.GetCreateKeyRow, fingerprint string) (schedule.Schedule, error) {
	if previous.Fingerprint != fingerprint {
		return schedule.Schedule{}, schedule.Fail(409, "idempotency_conflict", "Key was used with a different request.")
	}
	var result schedule.Schedule
	err := json.Unmarshal(previous.Response, &result)
	return result, err
}
