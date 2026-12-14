package sqlite

import (
	"errors"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func TestListLiveRefreshRunsFiltersBeforeLimitAndScopesThreads(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProject(ctx, domain.Project{
			ID: "project", OwnerUserID: domain.BootstrapOwnerID, Name: "project",
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		for i, item := range []struct {
			id          string
			state       domain.RunState
			capsule     domain.CapsuleState
			desired     domain.CapsuleIntent
			maintenance string
		}{
			{"queued", domain.RunQueued, domain.CapsuleReady, domain.IntentReady, ""},
			{"done", domain.RunSucceeded, domain.CapsuleReady, domain.IntentReady, ""},
			{"paused", domain.RunRunning, domain.CapsulePaused, domain.IntentReady, ""},
			{"pausing", domain.RunRunning, domain.CapsuleReady, domain.IntentPaused, ""},
			{"busy", domain.RunRunning, domain.CapsuleReady, domain.IntentReady, "capture"},
			{"starting", domain.RunStarting, domain.CapsuleReady, domain.IntentReady, ""},
			{"running", domain.RunRunning, domain.CapsuleReady, domain.IntentReady, ""},
			{"cancelling", domain.RunCancelling, domain.CapsuleReady, domain.IntentReady, ""},
		} {
			created := now.Add(time.Duration(i) * time.Second)
			capsuleID := domain.CapsuleID(item.id)
			if err := tx.InsertCapsule(ctx, domain.Capsule{
				ID: capsuleID, ProjectID: "project", Name: item.id, State: item.capsule,
				DesiredState: item.desired, Maintenance: item.maintenance,
				CreatedAt: created, UpdatedAt: created, ResourceVersion: 1,
			}); err != nil {
				return err
			}
			if err := tx.InsertRun(ctx, domain.Run{
				ID: domain.RunID(item.id), CapsuleID: capsuleID, Harness: "mock", State: item.state,
				CreatedAt: created, UpdatedAt: created, ResourceVersion: 1,
			}); err != nil {
				return err
			}
			thread := domain.Thread{
				ID: domain.ThreadID("thread-" + item.id), CapsuleID: capsuleID, State: domain.ThreadActive,
				CurrentRunID: domain.RunID(item.id), AdapterID: "mock", WrappedDEK: make([]byte, 64),
				KEKID: "test", KEKVersion: 1, EnvelopeVersion: 1,
				CreatedAt: created, UpdatedAt: created, ResourceVersion: 1,
			}
			if err := tx.InsertThread(ctx, thread); err != nil {
				return err
			}
			if item.id == "starting" {
				thread.State = domain.ThreadPaused
				thread.ResourceVersion++
				if err := tx.UpdateThread(ctx, thread, 1); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.View(ctx, func(r ports.Reader) error {
		for _, limit := range []int{-1, 0, 1001} {
			if _, _, err := r.ListLiveRefreshRuns(ctx, time.Time{}, "", limit, true); !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("limit %d: %v", limit, err)
			}
		}
		runs, threads, err := r.ListLiveRefreshRuns(ctx, time.Time{}, "", 2, true)
		if err != nil {
			return err
		}
		if len(runs) != 2 || runs[0].ID != "starting" || runs[1].ID != "running" ||
			len(threads) != 2 || threads["starting"].State != domain.ThreadPaused || threads["running"].ID != "thread-running" {
			t.Fatalf("first batch: %v, %d Threads", runs, len(threads))
		}
		runs, threads, err = r.ListLiveRefreshRuns(ctx, runs[1].CreatedAt, runs[1].ID, 10, false)
		if err != nil {
			return err
		}
		if len(runs) != 3 || runs[0].ID != "cancelling" || runs[1].ID != "starting" || runs[2].ID != "running" || len(threads) != 0 {
			t.Fatalf("wrapped batch: %v, %d Threads", runs, len(threads))
		}
		recovery, err := r.ListRecoverableRuns(ctx)
		if err == nil && (len(recovery) != 7 || recovery[0].ID != "queued") {
			t.Fatalf("startup recovery: %v", recovery)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
