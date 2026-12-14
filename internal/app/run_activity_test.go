package app_test

import (
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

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
