package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

type boardQueryCounter struct {
	queryer
	reads int
}

func (c *boardQueryCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.reads++
	return c.queryer.QueryContext(ctx, query, args...)
}

func (c *boardQueryCounter) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.reads++
	return c.queryer.QueryRowContext(ctx, query, args...)
}

func TestBoardSummariesBatchByKindNotCapsule(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	ids := make([]domain.CapsuleID, 100)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProject(ctx, domain.Project{
			ID: "project", OwnerUserID: domain.BootstrapOwnerID, Name: "project",
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		for i := range ids {
			id := fmt.Sprintf("cap-%d", i)
			ids[i] = domain.CapsuleID(id)
			if err := tx.InsertCapsule(ctx, domain.Capsule{
				ID: ids[i], ProjectID: "project", Name: id, State: domain.CapsuleReady,
				DesiredState: domain.IntentReady, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
			}); err != nil {
				return err
			}
			run := domain.Run{
				ID: domain.RunID("current-" + id), CapsuleID: ids[i], Harness: "mock", State: domain.RunSucceeded,
				CreatedAt: now, UpdatedAt: now, FinishedAt: now, ResourceVersion: 1,
			}
			if err := tx.InsertRun(ctx, run); err != nil {
				return err
			}
			if err := tx.InsertThread(ctx, domain.Thread{
				ID: domain.ThreadID("thread-" + id), CapsuleID: ids[i], State: domain.ThreadActive,
				CurrentRunID: run.ID, AdapterID: "mock", WrappedDEK: make([]byte, 64),
				KEKID: "test", KEKVersion: 1, EnvelopeVersion: 1,
				CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
			}); err != nil {
				return err
			}
			run.ID = domain.RunID("newer-" + id)
			run.CreatedAt = now.Add(time.Second)
			run.UpdatedAt, run.FinishedAt = run.CreatedAt, run.CreatedAt
			if err := tx.InsertRun(ctx, run); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{1, len(ids)} {
		counter := &boardQueryCounter{queryer: store.readDB}
		r := &repository{q: counter}
		rows, err := r.BoardSummaries(ctx, ids[:size])
		if err != nil {
			t.Fatal(err)
		}
		// Key lookup + selected Threads + selected Runs. An absent record
		// must not trigger a fallback query for each individual Capsule.
		if counter.reads > 3 || len(rows) != size {
			t.Fatalf("%d Capsules: %d rows in %d reads", size, len(rows), counter.reads)
		}
		for _, id := range ids[:size] {
			row := rows[id]
			if row == nil || row.Thread == nil || row.Run == nil || row.Thread.CurrentRunID != row.Run.ID ||
				row.HasProjectChecks || row.CheckRun != nil || row.RemoteCI != nil || row.LatestDelivery != nil {
				t.Fatalf("%s: %+v", id, row)
			}
		}
	}
}
