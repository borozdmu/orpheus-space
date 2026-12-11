//go:build integration

package migrate_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus-space/internal/migrate"
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
)

func TestOccurrenceMigrationRefusesDownAfterEnrollment(t *testing.T) {
	pool := testutil.Database(t)
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	p, err := migrate.Provider(db, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	sid := uuid.New()
	ctx := t.Context()
	if _, err = pool.Exec(ctx, `INSERT INTO schedules(id,name,prompt,cron,timezone,status,session_mode,owner_email,created_at,updated_at,cron_started_at,profile,template)
 VALUES($1,'Protected','private prompt','0 10 * * *','UTC','paused','new','owner@example.com',now(),now(),now(),'default','sandbox')`, sid); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO schedule_occurrence_enrollments(schedule_id,owner_revision,binding_key) VALUES($1,0,repeat('a',64))`, sid); err != nil {
		t.Fatal(err)
	}
	_, err = p.DownTo(ctx, 14)
	pg, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pg.Code != "23514" {
		t.Fatalf("expected protected rollback refusal, got %v", err)
	}
	if err = migrate.Ready(ctx, p); err != nil {
		t.Fatal(err)
	}
	var preserved int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM schedule_occurrence_enrollments WHERE schedule_id=$1`, sid).Scan(&preserved); err != nil || preserved != 1 {
		t.Fatalf("down refusal changed enrollment: %d, %v", preserved, err)
	}
}
