package app_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

// countingRunRuntime counts GET /runs-style lookups. A watched structured
// run must leave Starting without one of these.
type countingRunRuntime struct {
	*runRuntime
	gets atomic.Int32
}

func (r *countingRunRuntime) GetRun(
	ctx context.Context, resourceID string, id domain.RunID,
) (ports.RuntimeRun, error) {
	r.gets.Add(1)
	return r.runRuntime.GetRun(ctx, resourceID, id)
}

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

func TestWatchedStartingRunAdvancesWithoutGetRun(t *testing.T) {
	ctx := operatorContext()
	clock := &testClock{now: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)}
	pty := &countingRunRuntime{runRuntime: &runRuntime{}}
	store, service, runtime, key, capsuleID := threadServiceWithRuntime(t, ctx, clock, pty)
	defer store.Close()
	defer key.Zero()
	runtime.startState = domain.RunStarting

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-starting",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Run == nil || created.Run.State != domain.RunStarting {
		t.Fatalf("stored run after start = %#v", created.Run)
	}
	runtime.mu.Lock()
	getsBeforeWatch := runtime.gets
	runtime.runs[created.Run.ID] = ports.RuntimeRun{State: domain.RunRunning, Structured: true}
	runtime.mu.Unlock()

	sub, err := service.SubscribeThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	deadline := time.Now().Add(2 * time.Second)
	var stored domain.Run
	for {
		stored, err = service.GetRunStored(ctx, created.Run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State == domain.RunRunning || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stored.State != domain.RunRunning {
		t.Fatalf("watched run stayed %s; want Running without GET /runs", stored.State)
	}
	if calls := pty.gets.Load(); calls != 0 {
		t.Fatalf("GET /runs lookups = %d, want 0", calls)
	}
	runtime.mu.Lock()
	gets := runtime.gets
	runtime.mu.Unlock()
	if gets <= getsBeforeWatch {
		t.Fatalf("structured status lookups = %d, want a reconcile past %d", gets, getsBeforeWatch)
	}
	time.Sleep(700 * time.Millisecond)
	runtime.mu.Lock()
	later := runtime.gets
	runtime.mu.Unlock()
	if later != gets {
		t.Fatalf("structured status lookups kept growing after Running: %d then %d", gets, later)
	}
}

func TestWatchedStartingRunFollowsAdapterStatusWithoutGetRun(t *testing.T) {
	ctx := operatorContext()
	clock := &testClock{now: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)}
	pty := &countingRunRuntime{runRuntime: &runRuntime{}}
	store, service, runtime, key, capsuleID := threadServiceWithRuntime(t, ctx, clock, pty)
	defer store.Close()
	defer key.Zero()
	runtime.startState = domain.RunStarting
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-status",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The runtime status stays Starting. A status frame is still proof the
	// adapter process is up, which is the state the UI is waiting on.
	setStructuredEvents(runtime, structuredEvent(1, adapterproto.Frame{
		Type: adapterproto.KindStatus, Status: adapterproto.StatusRunning,
	}))
	sub, err := service.SubscribeThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	deadline := time.Now().Add(2 * time.Second)
	var stored domain.Run
	for {
		stored, err = service.GetRunStored(ctx, created.Run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State == domain.RunRunning || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stored.State != domain.RunRunning {
		t.Fatalf("status frame left the watched run %s", stored.State)
	}
	if calls := pty.gets.Load(); calls != 0 {
		t.Fatalf("GET /runs lookups = %d, want 0", calls)
	}
}

func TestWatchedQueuedRunDoesNotFailWhenTheRuntimeHasNotSeenIt(t *testing.T) {
	ctx := operatorContext()
	clock := &testClock{now: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)}
	store, service, runtime, key, capsuleID := threadServiceWithClock(t, ctx, clock)
	defer store.Close()
	defer key.Zero()
	runtime.startState = domain.RunStarting
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-queued",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		run, err := tx.GetRun(ctx, created.Run.ID)
		if err != nil {
			return err
		}
		previous := run.ResourceVersion
		run.State = domain.RunQueued
		run.ResourceVersion++
		return tx.UpdateRun(ctx, run, previous)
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

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		runtime.mu.Lock()
		gets := runtime.gets
		runtime.mu.Unlock()
		if gets > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stored, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != domain.RunQueued {
		t.Fatalf("queued run the runtime has not seen is %s", stored.State)
	}
}

func TestSyncPromotesStartingWhenTheAdapterReportsModels(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	runtime.startState = domain.RunStarting
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-models",
	})
	if err != nil {
		t.Fatal(err)
	}
	setStructuredEvents(runtime, structuredEvent(1, adapterproto.Frame{
		Type: adapterproto.KindModels,
		Models: &adapterproto.ModelSet{
			Current: "mock",
			Options: []adapterproto.ModelOption{{ID: "mock", Label: "Mock"}},
		},
	}))
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != domain.RunRunning {
		t.Fatalf("run after models frame = %s, want Running", stored.State)
	}
}
