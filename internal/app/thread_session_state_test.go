package app_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// A harness reports its models and commands when its session starts and
// again only when they change. A long session pushes those reports out of
// the bounded tail replay the UI loads, which left the composer without its
// model and effort picker for the rest of the session. The tail page keeps
// the latest of each in front of its window.
func TestThreadBlocksTailPinsLatestModelsAndCommands(t *testing.T) {
	ctx := operatorContext()
	clock := &testClock{now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	store, service, runtime, key, capsuleID := threadServiceWithClock(t, ctx, clock)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-pinned-state",
	})
	if err != nil {
		t.Fatal(err)
	}
	thread := created.Thread
	models := func(current string) adapterproto.Frame {
		return adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindModels,
			Models: &adapterproto.ModelSet{
				Current: current,
				Options: []adapterproto.ModelOption{{ID: "sonnet", Label: "Sonnet"}, {ID: "opus", Label: "Opus"}},
				Effort: &adapterproto.EffortSet{Current: "high", Options: []adapterproto.ModelOption{
					{ID: "low", Label: "Low"}, {ID: "high", Label: "High"},
				}},
			},
		}
	}
	items := []ports.RuntimeStructuredEvent{
		{Sequence: 1, Frame: models("sonnet")},
		{Sequence: 2, Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindCommands,
			Commands: []adapterproto.Command{{Name: "review", Description: "Review the diff"}},
		}},
	}
	for index := range 40 {
		items = append(items, ports.RuntimeStructuredEvent{
			Sequence: uint64(len(items) + 1),
			Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindAssistantMessage,
				Content: fmt.Sprintf("turn %d", index),
			},
		})
	}
	runtime.events = ports.RuntimeStructuredEvents{Items: items, NextCursor: uint64(len(items))}
	if err := service.SyncThread(ctx, thread.ID); err != nil {
		t.Fatal(err)
	}

	pinned := func(t *testing.T, service *app.Service, wantModel string) {
		t.Helper()
		page, err := service.ThreadBlocksTail(ctx, thread.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if !page.More || len(page.Items) != 12 {
			t.Fatalf("page more=%v items=%d, want a bounded window plus two pinned blocks", page.More, len(page.Items))
		}
		first, second := page.Items[0], page.Items[1]
		if first.Event == nil || first.Event.Type != adapterproto.KindModels ||
			first.Event.Models == nil || first.Event.Models.Current != wantModel {
			t.Fatalf("first block = %#v, want the latest models report", first)
		}
		if second.Event == nil || second.Event.Type != adapterproto.KindCommands {
			t.Fatalf("second block = %#v, want the commands report", second)
		}
		window := page.Items[2:]
		for index, block := range window {
			if block.Event != nil &&
				(block.Event.Type == adapterproto.KindModels || block.Event.Type == adapterproto.KindCommands) {
				t.Fatalf("window block %d repeats a pinned report", index)
			}
		}
		if !(first.MessageSequence < second.MessageSequence &&
			second.MessageSequence < window[0].MessageSequence) {
			t.Fatalf("pinned blocks are out of order: %d, %d, %d",
				first.MessageSequence, second.MessageSequence, window[0].MessageSequence)
		}
		if page.NextCursor != window[len(window)-1].MessageSequence {
			t.Fatalf("next cursor = %d, want the window's last message", page.NextCursor)
		}
	}
	t.Run("recorded by sync", func(t *testing.T) { pinned(t, service, "sonnet") })
	t.Run("found after a daemon restart", func(t *testing.T) {
		restarted := app.NewService(store, clock, &testIDs{}, &recordingQueue{})
		restarted.ConfigureThreads(runtime, key)
		pinned(t, restarted, "sonnet")
		// The second read uses the location the scan recorded.
		pinned(t, restarted, "sonnet")
	})

	// A newer report inside the window is not joined by the older one.
	next := uint64(len(items) + 1)
	runtime.events = ports.RuntimeStructuredEvents{
		Items:      append(items, ports.RuntimeStructuredEvent{Sequence: next, Frame: models("opus")}),
		NextCursor: next,
	}
	if err := service.SyncThread(ctx, thread.ID); err != nil {
		t.Fatal(err)
	}
	page, err := service.ThreadBlocksTail(ctx, thread.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var reports []string
	for _, block := range page.Items {
		if block.Event != nil && block.Event.Type == adapterproto.KindModels {
			reports = append(reports, block.Event.Models.Current)
		}
	}
	if len(reports) != 1 || reports[0] != "opus" {
		t.Fatalf("models reports in page = %v, want only the newest", reports)
	}
	if first := page.Items[0]; first.Event == nil || first.Event.Type != adapterproto.KindCommands {
		t.Fatalf("first block = %#v, want the pinned commands report", first)
	}

	// A page that reaches the start of the transcript pins nothing.
	whole, err := service.ThreadBlocksTail(ctx, thread.ID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if whole.More {
		t.Fatal("whole transcript reported more")
	}
	seen := map[string]bool{}
	for _, block := range whole.Items {
		if seen[string(block.ID)] {
			t.Fatalf("block %s repeated", block.ID)
		}
		seen[string(block.ID)] = true
	}
}
