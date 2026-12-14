package app_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

type activityStore struct {
	ports.Store
	writes atomic.Int32
}

func (s *activityStore) Transact(ctx context.Context, fn func(ports.Transaction) error) error {
	s.writes.Add(1)
	return s.Store.Transact(ctx, fn)
}

type activityRuntime struct {
	*runRuntime
	polls   chan context.Context
	states  chan domain.RunState
	replays atomic.Int32
}

func (r *activityRuntime) GetRun(ctx context.Context, _ string, _ domain.RunID) (ports.RuntimeRun, error) {
	select {
	case r.polls <- ctx:
	case <-ctx.Done():
		return ports.RuntimeRun{}, ctx.Err()
	}
	select {
	case state := <-r.states:
		return ports.RuntimeRun{State: state}, nil
	case <-ctx.Done():
		return ports.RuntimeRun{}, ctx.Err()
	}
}

func (r *activityRuntime) RunEvents(_ context.Context, _ string, _ domain.RunID, after uint64) (ports.RuntimeEvents, error) {
	if r.replays.Add(1) == 1 {
		return ports.RuntimeEvents{}, nil
	}
	return ports.RuntimeEvents{Items: []ports.RuntimeEvent{{Sequence: after + 1, Type: "output"}}, NextCursor: after + 1}, nil
}

func TestSharedRunActivity(t *testing.T) {
	ctx, cancel := context.WithTimeout(operatorContext(), 5*time.Second)
	defer cancel()
	db, _, _, key, capsule := threadService(t, ctx)
	defer db.Close()
	defer key.Zero()
	rt := &activityRuntime{runRuntime: &runRuntime{}, polls: make(chan context.Context, 10), states: make(chan domain.RunState, 3)}
	store := &activityStore{Store: db}
	s := app.NewService(store, &testClock{now: time.Now()}, &testIDs{}, &recordingQueue{}, rt)
	now := time.Now()
	id := domain.RunID("watched")
	if err := db.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertRun(ctx, domain.Run{
			ID: id, CapsuleID: capsule, Harness: "mock", State: domain.RunRunning,
			CreatedAt: now, StartedAt: now, UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SubscribeRun(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing Run: %v", err)
	}
	poll := func() context.Context {
		t.Helper()
		select {
		case c := <-rt.polls:
			return c
		case <-ctx.Done():
			t.Fatal("timed out waiting for poll")
			return nil
		}
	}
	var watchers []<-chan struct{}
	var closeWatch []func()
	for range 10 {
		ch, stop, err := s.SubscribeRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		watchers = append(watchers, ch)
		closeWatch = append(closeWatch, stop)
	}
	pump := poll()
	for range 40 {
		if _, err := s.GetRun(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RunEvents(ctx, id, 0, 100); err != nil {
			t.Fatal(err)
		}
	}
	rt.states <- domain.RunRunning
	if poll() != pump || rt.replays.Load() != 1 || store.writes.Load() != 0 {
		t.Fatalf("idle replay count=%d, transactions=%d", rt.replays.Load(), store.writes.Load())
	}
	rt.states <- domain.RunRunning
	if poll() != pump {
		t.Fatal("multiple pumps")
	}
	for i, ch := range watchers {
		// Leave one slow consumer unread. It must not block the others.
		if i == 0 {
			continue
		}
		select {
		case <-ch:
		default:
			t.Fatal("missed wake")
		}
		closeWatch[i]()
	}
	closeWatch[0]()
	select {
	case <-pump.Done():
	case <-ctx.Done():
		t.Fatal("last unsubscribe did not stop poll")
	}
	ch, stop, err := s.SubscribeRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	poll()
	rt.states <- domain.RunSucceeded
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal("no terminal notification")
	}
	page, err := s.RunEvents(ctx, id, 0, 100)
	if err != nil || len(page.Items) != 3 || page.Items[1].Type != "run.runtime_event" || page.Items[2].Type != "run.succeeded" || !page.RunState.Terminal() {
		t.Fatalf("expected both runtime events before terminal state: %v, %v", page, err)
	}
}

// Both supervisor endpoints serve the same Run ID. Native startup events
// 1 and 2 must not acknowledge structured hello and assistant frames 1 and 2.
func TestRunActivityCannotConsumeThreadFrames(t *testing.T) {
	ctx := operatorContext()
	clock := &testClock{now: time.Now()}
	db, _, structured, key, capsule := threadServiceWithClock(t, ctx, clock)
	defer db.Close()
	defer key.Zero()
	native := &runRuntime{}
	ids := &testIDs{}
	newService := func() *app.Service {
		s := app.NewService(db, clock, ids, &recordingQueue{}, native)
		s.ConfigureThreads(structured, key)
		return s
	}
	s := newService()
	created, err := s.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsule, Harness: "mock", FirstMessage: "hello", Start: true, IdempotencyKey: "create",
	})
	if err != nil {
		t.Fatal(err)
	}
	id := created.Run.ID
	native.runs = map[domain.RunID]ports.RuntimeRun{id: {State: domain.RunRunning}}
	setStructuredEvents(structured,
		structuredEvent(1, adapterproto.Frame{Type: adapterproto.KindHello, ID: "peer", Capabilities: &adapterproto.Capabilities{}}),
		structuredEvent(2, adapterproto.Frame{Type: adapterproto.KindAssistantMessage, MessageID: "answer", Role: adapterproto.RoleAssistant, Content: "ok"}),
	)
	if _, err := s.RunEvents(ctx, id, 0, 100); err != nil {
		t.Fatal(err)
	}
	if run, err := s.GetRunStored(ctx, id); err != nil || run.EventCursor != 0 {
		t.Fatalf("early activity read: cursor = %d, err = %v", run.EventCursor, err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := s.RunEvents(ctx, id, 0, 100); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := s.SyncThread(ctx, created.Thread.ID); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// A new Service has no in-memory cursor or per-Run locks.
	restarted := newService()
	if err := restarted.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	page, err := restarted.ThreadBlocksStored(ctx, created.Thread.ID, 0, 100)
	if err != nil || len(page.Items) != 2 || page.Items[1].Role != domain.ThreadRoleAssistant {
		t.Fatalf("expected one prompt and one reply, got %d blocks, err = %v", len(page.Items), err)
	}
	if native.eventCalls != 0 {
		t.Fatalf("read native events %d times for a structured Run", native.eventCalls)
	}
}
