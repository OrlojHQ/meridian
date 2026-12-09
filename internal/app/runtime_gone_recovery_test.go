package app_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	fake "github.com/OrlojHQ/meridian/internal/testutil/fakeprovider"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

type runtimeGoneFixture struct {
	ctx        context.Context
	store      *sqlite.Store
	service    *app.Service
	reconciler *app.Reconciler
	clock      *testClock
}

func newRuntimeGoneFixture(t *testing.T, provider ports.CapsuleProvider) runtimeGoneFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(operatorContext())
	t.Cleanup(cancel)
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	clock := &testClock{now: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	ids := &testIDs{}
	reconciler := app.NewReconciler(store, provider, clock, ids)
	service := app.NewService(store, clock, ids, reconciler)
	reconciler.ConfigureRuntimeGone(service.FailRemovedRuntimeRuns)
	if lifetime, ok := provider.(ports.RuntimeLifetime); ok {
		service.ConfigureRuntimeLifetime(lifetime)
	}
	reconciler.Start(ctx)
	t.Cleanup(reconciler.Close)
	return runtimeGoneFixture{ctx: ctx, store: store, service: service, reconciler: reconciler, clock: clock}
}

func (f runtimeGoneFixture) readyCapsule(t *testing.T, name string) domain.Capsule {
	t.Helper()
	project, err := f.service.CreateProject(f.ctx, "project-"+name, "project-"+name)
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := f.service.CreateCapsule(f.ctx, project.ID, name, "capsule-"+name)
	if err != nil {
		t.Fatal(err)
	}
	return waitForCapsuleState(t, f.service, capsule.ID, domain.CapsuleReady)
}

func waitForRuntimeGone(t *testing.T, service *app.Service, id domain.CapsuleID) domain.Capsule {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		capsule, err := service.GetCapsule(operatorContext(), id)
		if err != nil {
			t.Fatal(err)
		}
		if capsule.IsRuntimeGone() {
			return capsule
		}
		if time.Now().After(deadline) {
			t.Fatalf("Capsule = %s %q (%s), want runtime_gone", capsule.State, capsule.Failure, capsule.FailureCode)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A provider without an idle lifetime (Docker, the fake) still reports a
// removed runtime as runtime_gone, with a sentence that claims no expiry,
// and Start fresh deletes what is left of the old runtime before creating
// the new one.
func TestRuntimeGoneWithoutIdleLifetimeStartsFreshAfterDeletingTheOldRuntime(t *testing.T) {
	provider := fake.New(fake.Options{})
	f := newRuntimeGoneFixture(t, provider)
	capsule := f.readyCapsule(t, "plain")
	if !capsule.ExpiresAt.IsZero() {
		t.Fatalf("provider without idle lifetime reported ExpiresAt %v", capsule.ExpiresAt)
	}
	provider.Set(capsule.ProviderResourceID, ports.ProviderDeleted, "")
	if _, err := f.service.PauseCapsule(f.ctx, capsule.ID, capsule.ResourceVersion, "pause"); err != nil {
		t.Fatal(err)
	}
	failed := waitForRuntimeGone(t, f.service, capsule.ID)
	if failed.Failure != domain.RuntimeGoneMessage(0) || strings.Contains(failed.Failure, "expired") {
		t.Fatalf("failure = %q", failed.Failure)
	}
	deletes := provider.Calls("delete")
	if _, err := f.service.RetryCapsule(f.ctx, failed.ID, failed.ResourceVersion, "fresh"); err != nil {
		t.Fatal(err)
	}
	ready := waitForCapsuleState(t, f.service, capsule.ID, domain.CapsuleReady)
	if provider.Calls("delete") != deletes+1 {
		t.Fatalf("Start fresh deleted the old runtime %d times, want 1", provider.Calls("delete")-deletes)
	}
	if ready.FailureCode != "" || ready.Failure != "" || provider.State(ready.ProviderResourceID) != ports.ProviderReady {
		t.Fatalf("fresh Capsule = %+v", ready)
	}
	// The new runtime is not deleted again by a later reconcile.
	if err := f.reconciler.Enqueue(asSystem(f.ctx), capsule.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if provider.Calls("delete") != deletes+1 || provider.State(ready.ProviderResourceID) != ports.ProviderReady {
		t.Fatal("a reconcile after Start fresh deleted the new runtime")
	}
}

// A Capsule that already failed before its runtime disappeared, including one
// that failed with the old raw "provider resource <id> is deleted" text, is
// rewritten to runtime_gone so Start fresh is offered and accepted.
func TestRuntimeGoneRewritesAnAlreadyFailedCapsule(t *testing.T) {
	provider := fake.New(fake.Options{})
	f := newRuntimeGoneFixture(t, provider)
	capsule := f.readyCapsule(t, "legacy")
	if err := f.store.Transact(asSystem(f.ctx), func(tx ports.Transaction) error {
		current, err := tx.GetCapsule(f.ctx, capsule.ID)
		if err != nil {
			return err
		}
		previous := current.ResourceVersion
		current.State = domain.CapsuleFailed
		current.Failure = "provider resource " + current.ProviderResourceID + " is deleted"
		current.ResourceVersion++
		return tx.UpdateCapsule(f.ctx, current, previous)
	}); err != nil {
		t.Fatal(err)
	}
	provider.Set(capsule.ProviderResourceID, ports.ProviderDeleted, "")
	legacy, err := f.service.GetCapsule(f.ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.RetryCapsule(f.ctx, legacy.ID, legacy.ResourceVersion, "too-early"); !errors.Is(err, domain.ErrIllegalTransition) {
		t.Fatalf("retry of a non-runtime-gone failure = %v, want illegal transition", err)
	}
	if err := f.reconciler.Enqueue(asSystem(f.ctx), capsule.ID); err != nil {
		t.Fatal(err)
	}
	gone := waitForRuntimeGone(t, f.service, capsule.ID)
	if gone.ResourceVersion <= legacy.ResourceVersion || strings.Contains(gone.Failure, "provider resource") {
		t.Fatalf("rewritten Capsule = %+v", gone)
	}
	if _, err := f.service.RetryCapsule(f.ctx, gone.ID, gone.ResourceVersion, "fresh"); err != nil {
		t.Fatal(err)
	}
	waitForCapsuleState(t, f.service, capsule.ID, domain.CapsuleReady)
}

// staleGetProvider lets a test act between the reconciler observing a
// deleted runtime and recording the failure.
type staleGetProvider struct {
	*fake.Provider
	mu    sync.Mutex
	onGet func(id string)
}

func (p *staleGetProvider) Get(ctx context.Context, id string) (ports.ProviderResource, error) {
	resource, err := p.Provider.Get(ctx, id)
	p.mu.Lock()
	hook := p.onGet
	p.mu.Unlock()
	if hook != nil && resource.State == ports.ProviderDeleted {
		hook(id)
	}
	return resource, err
}

// A reconcile that saw the old runtime gone cannot fail the Capsule after the
// operator started it fresh: the failure names the resource it observed.
func TestStaleRuntimeGoneReconcileCannotUndoStartFresh(t *testing.T) {
	provider := &staleGetProvider{Provider: fake.New(fake.Options{})}
	f := newRuntimeGoneFixture(t, provider)
	capsule := f.readyCapsule(t, "stale")
	provider.Set(capsule.ProviderResourceID, ports.ProviderDeleted, "")
	if err := f.reconciler.Enqueue(asSystem(f.ctx), capsule.ID); err != nil {
		t.Fatal(err)
	}
	gone := waitForRuntimeGone(t, f.service, capsule.ID)

	started := make(chan error, 1)
	var once sync.Once
	provider.mu.Lock()
	provider.onGet = func(id string) {
		if id != gone.ProviderResourceID {
			return
		}
		once.Do(func() {
			_, err := f.service.RetryCapsule(f.ctx, gone.ID, gone.ResourceVersion, "fresh")
			started <- err
		})
	}
	provider.mu.Unlock()
	if err := f.reconciler.Enqueue(asSystem(f.ctx), capsule.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	ready := waitForCapsuleState(t, f.service, capsule.ID, domain.CapsuleReady)
	if ready.FailureCode != "" {
		t.Fatalf("fresh Capsule = %+v", ready)
	}
}

// Start fresh checks the Project again: a Project that no longer accepts
// work, or whose isolation floor the provider cannot meet, is refused, and
// nothing about the failed Capsule changes.
func TestStartFreshRechecksTheProject(t *testing.T) {
	provider := fake.New(fake.Options{})
	f := newRuntimeGoneFixture(t, provider)
	capsule := f.readyCapsule(t, "recheck")
	provider.Set(capsule.ProviderResourceID, ports.ProviderDeleted, "")
	if err := f.reconciler.Enqueue(asSystem(f.ctx), capsule.ID); err != nil {
		t.Fatal(err)
	}
	gone := waitForRuntimeGone(t, f.service, capsule.ID)
	setProject := func(column, value string) {
		t.Helper()
		raw, err := sql.Open("sqlite", f.store.Path())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec("UPDATE projects SET "+column+" = ? WHERE id = ?", value, string(gone.ProjectID)); err != nil {
			t.Fatal(err)
		}
	}

	setProject("required_isolation", string(domain.IsolationMicroVM))
	f.service.ConfigureIsolation(domain.IsolationContainer)
	if _, err := f.service.RetryCapsule(f.ctx, gone.ID, gone.ResourceVersion, "floor"); err == nil {
		t.Fatal("Start fresh ignored the Project isolation floor")
	}
	setProject("required_isolation", "")
	setProject("state", string(domain.ProjectDeleting))
	if _, err := f.service.RetryCapsule(f.ctx, gone.ID, gone.ResourceVersion, "deleting"); !errors.Is(err, domain.ErrIllegalTransition) {
		t.Fatalf("Start fresh in a deleting Project = %v, want illegal transition", err)
	}
	unchanged, err := f.service.GetCapsule(f.ctx, gone.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !unchanged.IsRuntimeGone() || unchanged.ResourceVersion != gone.ResourceVersion ||
		unchanged.ProviderResourceID != gone.ProviderResourceID {
		t.Fatalf("refused Start fresh changed the Capsule: %+v", unchanged)
	}
}

// vanishingPreparer is a staged provider whose runtime is removed while the
// dependency setup runs.
type vanishingPreparer struct {
	*fake.Provider
}

func (p *vanishingPreparer) PreparationIdentity(context.Context, string) (ports.PreparationIdentity, error) {
	return ports.PreparationIdentity{SourceRevision: strings.Repeat("b", 40), Platform: "linux/amd64"}, nil
}

func (p *vanishingPreparer) FinishPreparation(_ context.Context, id string, _ []string, _, _ string) error {
	p.Set(id, ports.ProviderDeleted, "")
	return domain.ErrRuntimeDeleted
}

// A runtime that disappears while the Capsule is Preparing fails as
// runtime_gone, not as a setup command failure.
func TestRuntimeGoneDuringPreparation(t *testing.T) {
	provider := &vanishingPreparer{Provider: fake.New(fake.Options{})}
	f := newRuntimeGoneFixture(t, provider)
	project, err := f.service.CreateProject(f.ctx, "project-preparing", "project-preparing")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := f.service.CreateCapsule(f.ctx, project.ID, "preparing", "capsule-preparing")
	if err != nil {
		t.Fatal(err)
	}
	gone := waitForRuntimeGone(t, f.service, capsule.ID)
	if strings.Contains(gone.Failure, "setup") {
		t.Fatalf("failure = %q, want the runtime-gone sentence", gone.Failure)
	}
}

type cancelDeletedRuntime struct {
	*runRuntime
}

func (r *cancelDeletedRuntime) CancelRun(context.Context, string, domain.RunID) (ports.RuntimeRun, error) {
	return ports.RuntimeRun{}, domain.ErrRuntimeDeleted
}

// Cancelling a Run or structured Thread whose runtime was deleted must fail
// the Run with the runtime-gone sentence and enqueue the Capsule as
// runtime_gone, rather than reporting an unresponsive harness.
func TestCancelOnDeletedRuntimeFailsRunAndEnqueuesRuntimeGone(t *testing.T) {
	ctx, cancel := context.WithCancel(operatorContext())
	t.Cleanup(cancel)
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	clock := &testClock{now: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	ids := &testIDs{}
	provider := fake.New(fake.Options{})
	reconciler := app.NewReconciler(store, provider, clock, ids)
	runtime := &cancelDeletedRuntime{runRuntime: &runRuntime{}}
	service := app.NewService(store, clock, ids, reconciler, runtime)
	reconciler.ConfigureRuntimeGone(service.FailRemovedRuntimeRuns)
	key, err := transcripts.NewInstallationKey("cancel-deleted-test", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	structured := &structuredRuntime{}
	service.ConfigureThreads(structured, key)
	reconciler.Start(ctx)
	t.Cleanup(reconciler.Close)
	f := runtimeGoneFixture{ctx: ctx, store: store, service: service, reconciler: reconciler, clock: clock}

	// 1. Plain Run cancel on a deleted runtime.
	cap1 := f.readyCapsule(t, "cancel-run")
	run, err := f.service.StartRun(f.ctx, cap1.ID, "mock", "work", "start-run-1", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	provider.Set(cap1.ProviderResourceID, ports.ProviderDeleted, "")
	cancelled, err := f.service.CancelRun(f.ctx, run.ID, run.ResourceVersion, "cancel-run-1")
	if err != nil {
		t.Fatalf("CancelRun on deleted runtime = %v, want nil (not ErrHarnessUnresponsive)", err)
	}
	if cancelled.State != domain.RunFailed || cancelled.Failure != domain.RuntimeGoneRunFailure(0) {
		t.Fatalf("Run after cancel = %s %q, want Failed runtime-gone", cancelled.State, cancelled.Failure)
	}
	waitForRuntimeGone(t, f.service, cap1.ID)

	// 2. Structured Thread cancel on a deleted runtime.
	cap2 := f.readyCapsule(t, "cancel-thread")
	created, err := f.service.CreateThread(f.ctx, app.CreateThreadInput{
		CapsuleID: cap2.ID, Harness: "mock", FirstMessage: "hello", Start: true, IdempotencyKey: "thread-cancel-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	structured.mu.Lock()
	structured.cancelErr = domain.ErrRuntimeDeleted
	structured.mu.Unlock()
	provider.Set(cap2.ProviderResourceID, ports.ProviderDeleted, "")
	res, err := f.service.CancelThread(f.ctx, created.Thread.ID, created.Thread.ResourceVersion, "cancel-thread-1")
	if err != nil {
		t.Fatalf("CancelThread on deleted runtime = %v, want nil (not ErrHarnessUnresponsive)", err)
	}
	if res.Thread.State != domain.ThreadPaused {
		t.Fatalf("Thread state = %s, want paused", res.Thread.State)
	}
	if res.Run == nil || res.Run.State != domain.RunFailed || res.Run.Failure != domain.RuntimeGoneRunFailure(0) {
		t.Fatalf("Thread Run = %+v, want Failed runtime-gone", res.Run)
	}
	waitForRuntimeGone(t, f.service, cap2.ID)
}

type disappearingStoppedProvider struct {
	*fake.Provider
}

func (p *disappearingStoppedProvider) Resume(_ context.Context, id string) (ports.ProviderResource, error) {
	p.Set(id, ports.ProviderDeleted, "")
	return ports.ProviderResource{}, domain.ErrRuntimeDeleted
}

// If a stopped runtime disappears before or during restartStopped's Resume,
// the Capsule must fail as runtime_gone rather than a plain restartFailure.
func TestRestartStoppedHandlesGoneRuntimeAsRuntimeGone(t *testing.T) {
	provider := &disappearingStoppedProvider{Provider: fake.New(fake.Options{})}
	f := newRuntimeGoneFixture(t, provider)
	capsule := f.readyCapsule(t, "stopped-then-gone")
	provider.Set(capsule.ProviderResourceID, ports.ProviderStopped, "exited")
	if err := f.reconciler.Enqueue(asSystem(f.ctx), capsule.ID); err != nil {
		t.Fatal(err)
	}
	gone := waitForRuntimeGone(t, f.service, capsule.ID)
	if gone.Failure != domain.RuntimeGoneMessage(0) {
		t.Fatalf("failure = %q, want %q", gone.Failure, domain.RuntimeGoneMessage(0))
	}
}
