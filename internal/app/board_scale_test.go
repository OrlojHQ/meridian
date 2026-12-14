package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestBoardPrimaryThreadAcrossHistory(t *testing.T) {
	f := newCoordFixture(t)
	now := f.clock.Now()
	if err := seedBoard(f.ctx, f.store, "project-coord", 1, now); err != nil {
		t.Fatal(err)
	}
	var active domain.Thread
	if err := f.store.Transact(f.ctx, func(tx ports.Transaction) error {
		for i := range 103 {
			created := now.Add(time.Duration(i) * time.Minute)
			thread := domain.Thread{
				ID: domain.ThreadID(fmt.Sprintf("history-%03d", i)), CapsuleID: "board-0000",
				State: domain.ThreadActive, AdapterID: "mock", WrappedDEK: bytes.Repeat([]byte{1}, 64),
				KEKID: "key", KEKVersion: 1, EnvelopeVersion: 1, ResourceVersion: 1,
				CreatedAt: created, UpdatedAt: created,
			}
			if err := tx.InsertThread(f.ctx, thread); err != nil {
				return err
			}
			if i == 102 {
				active = thread
				break
			}
			thread.State, thread.ResourceVersion = domain.ThreadArchived, 2
			// Most recently updated is neither the last created nor on
			// the first page; the top two differ only by a nanosecond.
			thread.UpdatedAt = now.Add(3 * time.Hour)
			if i == 100 {
				thread.UpdatedAt = thread.UpdatedAt.Add(time.Nanosecond)
			}
			if err := tx.UpdateThread(f.ctx, thread, 1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if row := f.board(t, "").Items[0]; row.Thread == nil || row.Thread.ID != active.ID ||
		row.Run == nil || row.Run.ID != "run-board-0000" || row.Checks != nil {
		t.Fatalf("active Thread and fallback Run: %+v", row)
	}
	if err := f.store.Transact(f.ctx, func(tx ports.Transaction) error {
		active.State, active.ResourceVersion = domain.ThreadArchived, 2
		return tx.UpdateThread(f.ctx, active, 1)
	}); err != nil {
		t.Fatal(err)
	}
	if row := f.board(t, "").Items[0]; row.Thread == nil || row.Thread.ID != "history-100" {
		t.Fatalf("most recently updated retained Thread = %+v", row.Thread)
	}
}

func TestBoardFoldAcrossPages(t *testing.T) {
	f := newCoordFixture(t)
	disableAutoApproveTools(t, f.ctx, f.service)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{})
	if err := seedBoard(f.ctx, f.store, lead.Intent.ProjectID, 499, f.clock.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Minute)
	sub := f.spawnSubagent(t, mailbox, "over-page")
	first := f.board(t, "")
	row := boardRow(first, lead.Intent.CapsuleID)
	if len(first.Items) != 500 || !first.Truncated || first.NextOffset != 500 || row == nil ||
		row.Rollup == nil || row.Rollup.Total != 1 || boardRow(first, sub.ChildCapsuleID) != nil {
		t.Fatalf("first page: %d rows, next=%d, lead=%+v", len(first.Items), first.NextOffset, row)
	}
	second := func(expand app.BoardExpand) app.Board {
		t.Helper()
		board, err := f.service.Board(f.ctx, app.BoardQuery{
			ProjectID: lead.Intent.ProjectID, Offset: first.NextOffset, Expand: expand,
		})
		if err != nil || board.Truncated || board.NextOffset != 0 {
			t.Fatalf("second page: next=%d, err=%v", board.NextOffset, err)
		}
		return board
	}
	if len(second("").Items) != 0 || len(second(app.BoardExpandNone).Items) != 0 {
		t.Fatal("a quiet subagent was treated as orphaned across pages")
	}
	all := second(app.BoardExpandAll)
	if len(all.Items) != 1 || all.Items[0].Capsule.ID != sub.ChildCapsuleID || all.Items[0].Run == nil {
		t.Fatalf("expanded page: %+v", all)
	}
	f.runtime.askPermission(all.Items[0].Run.ID, "permission-1")
	if _, err := f.service.ThreadBlocks(f.ctx, sub.ChildThreadID, 0, 100); err != nil {
		t.Fatal(err)
	}
	if page := second(""); len(page.Items) != 1 || !page.Items[0].Surfaced || page.Items[0].NeedsYou != app.BoardAttentionPermission {
		t.Fatalf("attention across pages: %+v", page)
	}
}

func TestBoardOwnerScopePrecedesPagination(t *testing.T) {
	f := newTwoOwners(t)
	project, err := f.service.CreateProject(f.alice, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := seedBoard(f.alice, f.store, project.ID, 501, project.CreatedAt); err != nil {
		t.Fatal(err)
	}
	bob, err := f.service.CreateProject(f.bob, "bob", "bob")
	if err != nil {
		t.Fatal(err)
	}
	mine, err := f.service.CreateCapsule(f.bob, bob.ID, "mine", "mine")
	if err != nil {
		t.Fatal(err)
	}
	progress, err := domain.NewStartupProgress(mine.ID, domain.PhasePullingImage,
		[]domain.StartupPhase{domain.PhasePullingImage, domain.PhaseCreatingCapsule}, 1, 2, mine.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Transact(f.bob, func(tx ports.Transaction) error {
		return tx.PutStartup(f.bob, progress)
	}); err != nil {
		t.Fatal(err)
	}
	board, err := f.service.Board(f.bob, app.BoardQuery{})
	if err != nil || len(board.Items) != 1 || board.Items[0].Capsule.ID != mine.ID || board.Truncated {
		t.Fatalf("Bob's board: %+v, err=%v", board, err)
	}
	if !reflect.DeepEqual(board.Items[0].Capsule.Startup, &progress) {
		t.Fatalf("startup = %+v, want %+v", board.Items[0].Capsule.Startup, progress)
	}
	page, err := f.service.Board(f.bob, app.BoardQuery{Offset: 500})
	if err != nil || len(page.Items) != 0 || page.Truncated {
		t.Fatalf("Bob's continuation: %+v, err=%v", page, err)
	}
	if _, err := f.service.Board(f.bob, app.BoardQuery{ProjectID: project.ID, Offset: 500}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Bob's continuation for Alice's project = %v", err)
	}
}

func TestBoardBatchedChecksMatchCapsuleSummaries(t *testing.T) {
	f := newCoordFixture(t)
	now := f.clock.Now()
	if err := seedBoard(f.ctx, f.store, "project-coord", 2, now); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Transact(f.ctx, func(tx ports.Transaction) error {
		if err := tx.PutProjectChecks(f.ctx, domain.ProjectChecks{
			ProjectID: "project-coord", AutoRework: true, MaxReworkAttempts: 3, UpdatedAt: now,
			Checks: []domain.CheckCommand{{Name: "tests", Argv: []string{"test"}}},
		}); err != nil {
			return err
		}
		if err := tx.PutCheckControl(f.ctx, domain.CheckControl{CapsuleID: "board-0000", Stopped: true}); err != nil {
			return err
		}
		run := domain.CheckRun{
			ID: "failed", CapsuleID: "board-0000", ProjectID: "project-coord",
			Trigger: domain.CheckTriggerManual, State: domain.CheckFailed,
			CreatedAt: now, NotBefore: now, FinishedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertCheckRun(f.ctx, run); err != nil {
			return err
		}
		run.ID, run.State, run.CreatedAt = "cancelled", domain.CheckCancelled, now.Add(time.Minute)
		return tx.InsertCheckRun(f.ctx, run)
	}); err != nil {
		t.Fatal(err)
	}
	want, err := f.service.CheckSummaries(f.ctx, []domain.CapsuleID{"board-0000", "board-0001"})
	if err != nil {
		t.Fatal(err)
	}
	board := f.board(t, "")
	if len(board.Items) != 2 || board.Items[0].NeedsYou != app.BoardAttentionChecksFailing {
		t.Fatalf("checks status: %+v", board.Items)
	}
	for _, row := range board.Items {
		if row.Checks == nil || !reflect.DeepEqual(*row.Checks, want[row.Capsule.ID]) {
			t.Fatalf("checks for %s: %+v, want %+v", row.Capsule.ID, row.Checks, want[row.Capsule.ID])
		}
	}
}

func seedBoard(ctx context.Context, store ports.Store, project domain.ProjectID, count int, at time.Time) error {
	return store.Transact(ctx, func(tx ports.Transaction) error {
		for i := range count {
			id := fmt.Sprintf("board-%04d", i)
			if err := tx.InsertCapsule(ctx, domain.Capsule{
				ID: domain.CapsuleID(id), ProjectID: project, Name: id,
				State: domain.CapsuleReady, DesiredState: domain.IntentReady,
				ProviderResourceID: "resource-" + id,
				CreatedAt:          at, UpdatedAt: at, LastActivityAt: at, ResourceVersion: 1,
			}); err != nil {
				return err
			}
			if err := tx.InsertRun(ctx, domain.Run{
				ID: domain.RunID("run-" + id), CapsuleID: domain.CapsuleID(id),
				Harness: "test", State: domain.RunRunning,
				CreatedAt: at, UpdatedAt: at, ResourceVersion: 1,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Run with -benchtime=11x -count=1 to reproduce the warm service read probe.
func BenchmarkBoardReady(b *testing.B) {
	for _, count := range []int{1, 10, 100, 500} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			ctx := operatorContext()
			store, err := sqlite.Open(ctx, b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer store.Close()
			at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
			if err := store.Transact(ctx, func(tx ports.Transaction) error {
				return tx.InsertProject(ctx, domain.Project{
					OwnerUserID: domain.BootstrapOwnerID, ID: "project", Name: "project",
					CreatedAt: at, UpdatedAt: at, ResourceVersion: 1,
				})
			}); err != nil {
				b.Fatal(err)
			}
			if err := seedBoard(ctx, store, "project", count, at); err != nil {
				b.Fatal(err)
			}
			service := app.NewService(store, &testClock{now: at}, &testIDs{}, &recordingQueue{})
			read := func() {
				board, err := service.Board(ctx, app.BoardQuery{})
				if err != nil || len(board.Items) != count || board.Truncated || board.Items[0].Status != app.BoardWorking {
					b.Fatalf("board rows=%d truncated=%v err=%v", len(board.Items), board.Truncated, err)
				}
			}
			read()
			times := make([]time.Duration, b.N)
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				start := time.Now()
				read()
				times[i] = time.Since(start)
			}
			b.StopTimer()
			slices.Sort(times)
			b.ReportMetric(float64(times[len(times)/2])/1e6, "ms/median")
		})
	}
}
