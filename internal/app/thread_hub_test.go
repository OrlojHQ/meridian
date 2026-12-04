package app_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

type hubClock struct {
	now time.Time
}

func (c hubClock) Now() time.Time { return c.now }

type hubIDs struct {
	mu   sync.Mutex
	next int
}

func (i *hubIDs) NewID() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.next++
	return fmt.Sprintf("hub-id-%d", i.next)
}

type hubQueue struct{}

func (hubQueue) Enqueue(context.Context, domain.CapsuleID) error { return nil }

type waitingStructuredRuntime struct {
	structuredRuntime
	waitMu    sync.Mutex
	waitCalls int
	pushCh    chan struct{}
}

func (r *waitingStructuredRuntime) StructuredEventsWait(
	ctx context.Context, _ string, _ domain.RunID, after uint64, wait time.Duration,
) (ports.RuntimeStructuredEvents, error) {
	r.waitMu.Lock()
	r.waitCalls++
	r.waitMu.Unlock()

	check := func() (ports.RuntimeStructuredEvents, bool) {
		r.mu.Lock()
		defer r.mu.Unlock()
		page := ports.RuntimeStructuredEvents{NextCursor: after}
		for _, item := range r.events.Items {
			if item.Sequence > after {
				page.Items = append(page.Items, item)
				if item.Sequence > page.NextCursor {
					page.NextCursor = item.Sequence
				}
			}
		}
		if r.events.NextCursor > page.NextCursor {
			page.NextCursor = r.events.NextCursor
		}
		return page, len(page.Items) > 0
	}

	if page, ok := check(); ok || wait <= 0 {
		return page, nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ports.RuntimeStructuredEvents{}, ctx.Err()
	case <-r.pushCh:
		page, _ := check()
		return page, nil
	case <-timer.C:
		page, _ := check()
		return page, nil
	}
}

func (r *waitingStructuredRuntime) push(ev ports.RuntimeStructuredEvent) {
	r.mu.Lock()
	r.events.Items = append(r.events.Items, ev)
	if ev.Sequence > r.events.NextCursor {
		r.events.NextCursor = ev.Sequence
	}
	r.mu.Unlock()
	select {
	case r.pushCh <- struct{}{}:
	default:
	}
}

func TestThreadHubLongPollFanOutAndSendWakeup(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := hubClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	idSrc := &hubIDs{}
	runtime := &waitingStructuredRuntime{pushCh: make(chan struct{}, 4)}
	service := app.NewService(store, clk, idSrc, hubQueue{}, nil)
	key, err := transcripts.OpenOrCreateKey(transcripts.DefaultKeyPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service.ConfigureThreads(runtime, key)

	project, err := service.CreateProject(ctx, "hub-proj", "hub-proj-1")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "hub-cap", "hub-cap-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		c, err := tx.GetCapsule(ctx, capsule.ID)
		if err != nil {
			return err
		}
		prev := c.ResourceVersion
		if err := c.Transition(domain.CapsulePreparing, clk.Now()); err != nil {
			return err
		}
		if err := c.Transition(domain.CapsuleReady, clk.Now()); err != nil {
			return err
		}
		c.ProviderResourceID = "res-hub-1"
		return tx.UpdateCapsule(ctx, c, prev)
	}); err != nil {
		t.Fatal(err)
	}

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID:      capsule.ID,
		Harness:        "mock",
		FirstMessage:   "hello",
		Start:          true,
		IdempotencyKey: "create-thread-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	sub1, err := service.SubscribeThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sub1.Close()
	sub2, err := service.SubscribeThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sub2.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if app.IsThreadWatchedForTest(service, created.Thread.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !app.IsThreadWatchedForTest(service, created.Thread.ID) {
		t.Fatal("expected thread to be marked watched by threadHub")
	}

	runtime.push(ports.RuntimeStructuredEvent{
		Sequence: 1,
		Frame: adapterproto.Frame{
			Protocol:  adapterproto.Version,
			Type:      adapterproto.KindAssistantDelta,
			Role:      adapterproto.RoleAssistant,
			MessageID: "assistant-1",
			SessionID: string(created.Thread.ID),
			Content:   "streamed token",
		},
	})

	for i, sub := range []*app.ThreadSubscription{sub1, sub2} {
		select {
		case <-sub.C:
		case <-time.After(2 * time.Second):
			t.Fatalf("subscriber %d did not wake on long-poll event", i+1)
		}
	}

	page, err := service.ThreadBlocksStored(ctx, created.Thread.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) < 2 {
		t.Fatalf("expected at least 2 blocks (user + assistant delta), got %d", len(page.Items))
	}

	fresh, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SendThreadMessage(ctx, created.Thread.ID, fresh.ResourceVersion, "follow up", "send-1", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub1.C:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("subscriber did not wake immediately on SendThreadMessage")
	}

	sub1.Close()
	sub2.Close()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !app.IsThreadWatchedForTest(service, created.Thread.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if app.IsThreadWatchedForTest(service, created.Thread.ID) {
		t.Fatal("expected threadHub pump to stop after all subscribers closed")
	}
}

type startingWaitingRuntime struct {
	waitingStructuredRuntime
	startState domain.RunState
}

func (r *startingWaitingRuntime) StartStructured(
	ctx context.Context, request ports.RuntimeStructuredStartRequest,
) (ports.RuntimeRun, error) {
	run, err := r.structuredRuntime.StartStructured(ctx, request)
	if err != nil {
		return ports.RuntimeRun{}, err
	}
	if r.startState != "" {
		run.State = r.startState
		r.mu.Lock()
		r.runs[request.RunID] = run
		r.mu.Unlock()
	}
	return run, nil
}

func TestWatchedThreadRefreshesStartingAndTerminalRunStates(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := hubClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	idSrc := &hubIDs{}
	runtime := &startingWaitingRuntime{
		waitingStructuredRuntime: waitingStructuredRuntime{pushCh: make(chan struct{}, 4)},
		startState:               domain.RunStarting,
	}
	service := app.NewService(store, clk, idSrc, hubQueue{}, nil)
	key, err := transcripts.OpenOrCreateKey(transcripts.DefaultKeyPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service.ConfigureThreads(runtime, key)

	project, err := service.CreateProject(ctx, "hub-state-proj", "hub-state-proj-1")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "hub-state-cap", "hub-state-cap-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		c, err := tx.GetCapsule(ctx, capsule.ID)
		if err != nil {
			return err
		}
		prev := c.ResourceVersion
		if err := c.Transition(domain.CapsulePreparing, clk.Now()); err != nil {
			return err
		}
		if err := c.Transition(domain.CapsuleReady, clk.Now()); err != nil {
			return err
		}
		c.ProviderResourceID = "res-hub-state-1"
		return tx.UpdateCapsule(ctx, c, prev)
	}); err != nil {
		t.Fatal(err)
	}

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID:      capsule.ID,
		Harness:        "mock",
		FirstMessage:   "hello",
		Start:          true,
		IdempotencyKey: "create-starting-thread-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Run == nil || created.Run.State != domain.RunStarting {
		t.Fatalf("initial run = %#v, want Starting", created.Run)
	}

	sub, err := service.SubscribeThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if app.IsThreadWatchedForTest(service, created.Thread.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !app.IsThreadWatchedForTest(service, created.Thread.ID) {
		t.Fatal("expected thread to be watched by threadHub")
	}

	// capsuled moves the session to Running without emitting any events yet.
	// RefreshLiveRuntime must still reconcile Run state for watched Threads.
	runtime.mu.Lock()
	runtime.runs[created.Run.ID] = ports.RuntimeRun{State: domain.RunRunning, Structured: true}
	runtime.mu.Unlock()

	if err := service.RefreshLiveRuntime(asSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	run, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil || run.State != domain.RunRunning {
		t.Fatalf("run after watched refresh = %#v, %v, want Running", run, err)
	}
	select {
	case <-sub.C:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected subscriber wakeup when watched Run transitioned to Running")
	}

	// If the adapter crashes/exits in capsuled without an end frame while the
	// Thread is still watched, RefreshLiveRuntime must mark the Run Failed and
	// pause the Thread instead of leaving it stuck on Running.
	runtime.mu.Lock()
	runtime.runs[created.Run.ID] = ports.RuntimeRun{
		State:      domain.RunFailed,
		Structured: true,
		Failure:    "structured adapter exited unsuccessfully",
	}
	runtime.mu.Unlock()

	if err := service.RefreshLiveRuntime(asSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	run, err = service.GetRunStored(ctx, created.Run.ID)
	if err != nil || run.State != domain.RunFailed || run.Failure != "structured adapter exited unsuccessfully" {
		t.Fatalf("failed watched run = %#v, %v", run, err)
	}
	thread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil || thread.State != domain.ThreadPaused {
		t.Fatalf("thread after failed watched run = %#v, %v, want paused", thread, err)
	}
	select {
	case <-sub.C:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected subscriber wakeup when watched Run failed")
	}
}

func TestSyncThreadAdvancesStartingRunAndPreservesEndFailure(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := hubClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	runtime := &startingWaitingRuntime{
		waitingStructuredRuntime: waitingStructuredRuntime{pushCh: make(chan struct{}, 4)},
		startState:               domain.RunStarting,
	}
	service := app.NewService(store, clk, &hubIDs{}, hubQueue{}, nil)
	key, err := transcripts.OpenOrCreateKey(transcripts.DefaultKeyPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service.ConfigureThreads(runtime, key)

	project, err := service.CreateProject(ctx, "sync-state-proj", "sync-state-proj-1")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "sync-state-cap", "sync-state-cap-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		c, err := tx.GetCapsule(ctx, capsule.ID)
		if err != nil {
			return err
		}
		prev := c.ResourceVersion
		if err := c.Transition(domain.CapsulePreparing, clk.Now()); err != nil {
			return err
		}
		if err := c.Transition(domain.CapsuleReady, clk.Now()); err != nil {
			return err
		}
		c.ProviderResourceID = "res-sync-state-1"
		return tx.UpdateCapsule(ctx, c, prev)
	}); err != nil {
		t.Fatal(err)
	}

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID:      capsule.ID,
		Harness:        "mock",
		FirstMessage:   "hello",
		Start:          true,
		IdempotencyKey: "create-sync-starting-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Run == nil || created.Run.State != domain.RunStarting {
		t.Fatalf("initial run = %#v, want Starting", created.Run)
	}

	// Receiving adapter events advances a Starting Run to Running immediately
	// without waiting for a separate status poll.
	runtime.push(ports.RuntimeStructuredEvent{
		Sequence: 1,
		Frame: adapterproto.Frame{
			Protocol: adapterproto.Version,
			Type:     adapterproto.KindStatus,
			Status:   adapterproto.StatusIdle,
		},
	})
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	run, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil || run.State != domain.RunRunning {
		t.Fatalf("run after first event sync = %#v, %v, want Running", run, err)
	}

	// Receiving KindError followed by KindEnd(failed) transitions the Run to
	// Failed and preserves the error summary on run.Failure.
	runtime.push(ports.RuntimeStructuredEvent{
		Sequence: 2,
		Frame: adapterproto.Frame{
			Protocol: adapterproto.Version,
			Type:     adapterproto.KindError,
			Code:     "acp_session_failed",
			Summary:  "Model quota exceeded",
		},
	})
	runtime.push(ports.RuntimeStructuredEvent{
		Sequence: 3,
		Frame: adapterproto.Frame{
			Protocol: adapterproto.Version,
			Type:     adapterproto.KindEnd,
			Status:   adapterproto.StatusFailed,
		},
	})
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	run, err = service.GetRunStored(ctx, created.Run.ID)
	if err != nil || run.State != domain.RunFailed || run.Failure != "Model quota exceeded" {
		t.Fatalf("run after error+end sync = %#v, %v", run, err)
	}
}

func TestWatchedQueuedRunStaysQueuedUntilRuntimeStartsThenAdvances(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := hubClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	runtime := &startingWaitingRuntime{
		waitingStructuredRuntime: waitingStructuredRuntime{pushCh: make(chan struct{}, 4)},
		startState:               domain.RunStarting,
	}
	service := app.NewService(store, clk, &hubIDs{}, hubQueue{}, nil)
	key, err := transcripts.OpenOrCreateKey(transcripts.DefaultKeyPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service.ConfigureThreads(runtime, key)

	project, err := service.CreateProject(ctx, "queued-proj", "queued-proj-1")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "queued-cap", "queued-cap-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		c, err := tx.GetCapsule(ctx, capsule.ID)
		if err != nil {
			return err
		}
		prev := c.ResourceVersion
		if err := c.Transition(domain.CapsulePreparing, clk.Now()); err != nil {
			return err
		}
		if err := c.Transition(domain.CapsuleReady, clk.Now()); err != nil {
			return err
		}
		c.ProviderResourceID = "res-queued-1"
		return tx.UpdateCapsule(ctx, c, prev)
	}); err != nil {
		t.Fatal(err)
	}

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID:      capsule.ID,
		Harness:        "mock",
		FirstMessage:   "hello",
		Start:          true,
		IdempotencyKey: "create-queued-watch-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a newly queued run that has not reached capsuled yet.
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		run, err := tx.GetRun(ctx, created.Run.ID)
		if err != nil {
			return err
		}
		prev := run.ResourceVersion
		run.State = domain.RunQueued
		run.ResourceVersion++
		return tx.UpdateRun(ctx, run, prev)
	}); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	delete(runtime.runs, created.Run.ID)
	runtime.mu.Unlock()

	sub, err := service.SubscribeThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if app.IsThreadWatchedForTest(service, created.Thread.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	stored, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil || stored.State != domain.RunQueued {
		t.Fatalf("queued run not yet known to runtime = %#v, %v, want Queued", stored, err)
	}

	// Once capsuled reports the run Running, the watcher must step Queued ->
	// Starting -> Running cleanly.
	runtime.mu.Lock()
	runtime.runs[created.Run.ID] = ports.RuntimeRun{State: domain.RunRunning, Structured: true}
	runtime.mu.Unlock()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stored, err = service.GetRunStored(ctx, created.Run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State == domain.RunRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stored.State != domain.RunRunning {
		t.Fatalf("queued run after runtime started = %s, want Running", stored.State)
	}
}

// A watched Thread whose StartStructured call has not returned is Starting in
// the store and unknown to the runtime. The hub must not fail that Run.
func TestWatchedThreadStartInFlightIsNotFailed(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := hubClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	runtime := &structuredRuntime{}
	service := app.NewService(store, clk, &hubIDs{}, hubQueue{}, nil)
	key, err := transcripts.OpenOrCreateKey(transcripts.DefaultKeyPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service.ConfigureThreads(runtime, key)

	project, err := service.CreateProject(ctx, "inflight-proj", "inflight-proj-1")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "inflight-cap", "inflight-cap-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		c, err := tx.GetCapsule(ctx, capsule.ID)
		if err != nil {
			return err
		}
		prev := c.ResourceVersion
		if err := c.Transition(domain.CapsulePreparing, clk.Now()); err != nil {
			return err
		}
		if err := c.Transition(domain.CapsuleReady, clk.Now()); err != nil {
			return err
		}
		c.ProviderResourceID = "res-inflight-1"
		return tx.UpdateCapsule(ctx, c, prev)
	}); err != nil {
		t.Fatal(err)
	}

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID:      capsule.ID,
		Harness:        "mock",
		FirstMessage:   "hello",
		IdempotencyKey: "create-inflight-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	gate := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	t.Cleanup(release)
	runtime.mu.Lock()
	runtime.blockStart = gate
	runtime.mu.Unlock()

	started := make(chan error, 1)
	go func() {
		_, err := service.StartThread(ctx, created.Thread.ID, created.Thread.ResourceVersion, "start-inflight")
		started <- err
	}()

	var runID domain.RunID
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		thread, err := service.GetThread(ctx, created.Thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		if thread.CurrentRunID == "" {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		run, err := service.GetRunStored(ctx, thread.CurrentRunID)
		if err != nil {
			t.Fatal(err)
		}
		if run.State == domain.RunFailed {
			t.Fatalf("start failed before the runtime registered it: %s", run.Failure)
		}
		if run.State == domain.RunStarting {
			runID = run.ID
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("run did not reach Starting while StartStructured was blocked")
	}

	sub, err := service.SubscribeThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if app.IsThreadWatchedForTest(service, created.Thread.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !app.IsThreadWatchedForTest(service, created.Thread.ID) {
		t.Fatal("expected thread to be watched by threadHub")
	}
	if err := service.RefreshLiveRuntime(asSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	// The hub checks a Starting run immediately and again after 500ms.
	time.Sleep(700 * time.Millisecond)
	run, err := service.GetRunStored(ctx, runID)
	if err != nil || run.State != domain.RunStarting {
		t.Fatalf("in-flight start = %#v, %v; want it still Starting", run, err)
	}

	release()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartThread did not return after the runtime was released")
	}
	run, err = service.GetRunStored(ctx, runID)
	if err != nil || run.State != domain.RunRunning {
		t.Fatalf("run after start returned = %#v, %v; want Running", run, err)
	}
}
