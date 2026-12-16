//go:build integration

package migrate_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus-space/internal/migrate"
	"github.com/orpheus-agents/orpheus-space/internal/testutil"
)

func TestReceiptEpochMigrationPreservesLegacyRowsAndIsReversible(t *testing.T) {
	pool := testutil.Database(t)
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	p, err := migrate.Provider(db, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.DownTo(t.Context(), 13); err != nil {
		t.Fatal(err)
	}
	id, key := uuid.New(), uuid.New()
	_, err = pool.Exec(t.Context(), `INSERT INTO schedules(id,name,prompt,cron,timezone,status,session_mode,owner_email,created_at,updated_at,cron_started_at,profile,template)
		VALUES($1,'Legacy','private prompt','0 10 * * *','UTC','paused','new','owner@example.com',now(),now(),now(),'default','sandbox')`, id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(t.Context(), `INSERT INTO schedule_update_receipts(key,fingerprint,schedule_id,owner_revision,applied_revision) VALUES($1,'legacy-fingerprint',$2,0,0)`, key, id)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = p.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		var binding, prompt, fingerprint string
		if err = pool.QueryRow(t.Context(), `SELECT r.epoch_binding,s.prompt,r.fingerprint FROM schedule_update_receipts r JOIN schedules s ON s.id=r.schedule_id WHERE r.key=$1`, key).Scan(&binding, &prompt, &fingerprint); err != nil {
			t.Fatal(err)
		}
		if binding != "" || prompt != "private prompt" || fingerprint != "legacy-fingerprint" {
			t.Fatalf("legacy data changed: binding=%q", binding)
		}
		if _, err = p.DownTo(t.Context(), 13); err != nil {
			t.Fatal(err)
		}
		var count int
		if err = pool.QueryRow(t.Context(), `SELECT count(*) FROM schedule_update_receipts WHERE key=$1 AND fingerprint='legacy-fingerprint'`, key).Scan(&count); err != nil || count != 1 {
			t.Fatalf("receipt lost on rollback: %d %v", count, err)
		}
	}
	if _, err = p.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
}
