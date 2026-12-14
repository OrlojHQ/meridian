package app_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type refreshRuntime struct {
	runRuntime
	calls map[domain.RunID]int
}

func (r *refreshRuntime) GetRun(_ context.Context, _ string, id domain.RunID) (ports.RuntimeRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[id]++
	return ports.RuntimeRun{State: domain.RunRunning}, nil
}

func TestRuntimeRefreshRotatesBoundedBatchesAcrossChurn(t *testing.T) {
	ctx := asSystem(operatorContext())
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	runID := func(i int) domain.RunID { return domain.RunID(fmt.Sprintf("run-%03d", i)) }
	insert := func(tx ports.Transaction, i int, created time.Time) error {
		id := domain.CapsuleID(fmt.Sprintf("capsule-%03d", i))
		if err := tx.InsertCapsule(ctx, domain.Capsule{
			ID: id, ProjectID: "project", Name: string(id), ProviderResourceID: string(id),
			State: domain.CapsuleReady, DesiredState: domain.IntentReady,
			CreatedAt: created, UpdatedAt: created, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		return tx.InsertRun(ctx, domain.Run{
			ID: runID(i), CapsuleID: id, Harness: "mock", State: domain.RunRunning,
			CreatedAt: created, UpdatedAt: created, ResourceVersion: 1,
		})
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProject(ctx, domain.Project{
			ID: "project", OwnerUserID: domain.BootstrapOwnerID, Name: "project",
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		// Reverse insertion order and identical timestamps force the ID tie-break.
		for i := 120; i >= 1; i-- {
			if err := insert(tx, i, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runtime := &refreshRuntime{}
	service := app.NewService(store, &testClock{now: now}, &testIDs{}, &recordingQueue{}, runtime)
	refresh := func() {
		t.Helper()
		runtime.calls = make(map[domain.RunID]int)
		if err := service.RefreshLiveRuntime(ctx); err != nil {
			t.Fatal(err)
		}
		if len(runtime.calls) != 100 {
			t.Fatalf("refreshed %d distinct Runs, want 100", len(runtime.calls))
		}
	}
	check := func(i int) {
		t.Helper()
		if n := runtime.calls[runID(i)]; n != 1 {
			t.Fatalf("refresh calls for %s = %d, want 1", runID(i), n)
		}
	}
	for pass := range 5 {
		refresh()
		for j := range 100 {
			check((pass*100+j)%120 + 1)
		}
	}

	// The cursor is now Run 20. Remove it and a later Run, then insert
	// on both sides. Neither a missing key nor a shifted offset may skip 21.
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		for _, i := range []int{20, 50} {
			run, err := tx.GetRun(ctx, runID(i))
			if err != nil {
				return err
			}
			run.State = domain.RunSucceeded
			run.ResourceVersion++
			if err := tx.UpdateRun(ctx, run, run.ResourceVersion-1); err != nil {
				return err
			}
		}
		if err := insert(tx, 0, now.Add(-time.Second)); err != nil {
			return err
		}
		return insert(tx, 121, now.Add(time.Second))
	}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := service.RefreshLiveRuntime(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled refresh: %v", err)
	}
	refresh()
	for i := 21; i <= 121; i++ {
		if i != 50 {
			check(i)
		}
	}
	refresh()
	for i := range 20 {
		check(i)
	}
}
