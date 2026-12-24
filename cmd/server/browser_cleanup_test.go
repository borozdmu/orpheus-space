package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
)

type cleanupRecorder struct {
	db.DBTX
	deletes int
}

func (r *cleanupRecorder) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	r.deletes++
	return pgconn.NewCommandTag("DELETE 0"), nil
}

func TestBrowserCleanupOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			mode        string
			private     bool
			api, worker int
		}{
			{"ordinary", false, 0, 2},
			{"private", true, 2, 0},
			{"rollback", false, 0, 2},
		} {
			api, worker := new(cleanupRecorder), new(cleanupRecorder)
			stopAPI := startBrowserAuthCleanup(t.Context(), api, "serve", tc.private)
			stopWorker := startBrowserAuthCleanup(t.Context(), worker, "worker", tc.private)
			// One pass issues one DELETE per table when neither batch is full.
			time.Sleep(10 * time.Minute)
			synctest.Wait()
			stopAPI()
			stopWorker()
			time.Sleep(10 * time.Minute)
			synctest.Wait()
			if api.deletes != tc.api || worker.deletes != tc.worker {
				t.Fatalf("%s: got API/worker deletes %d/%d, want %d/%d", tc.mode, api.deletes, worker.deletes, tc.api, tc.worker)
			}
		}
	})
}
