package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

type structuredRuntime struct {
	mu           sync.Mutex
	runs         map[domain.RunID]ports.RuntimeRun
	starts       map[domain.RunID]int
	sends        map[string]int
	frames       map[string]adapterproto.Frame
	startFrames  []adapterproto.Frame
	sendFailures int
	events       ports.RuntimeStructuredEvents
	cancels      int
	cancelErr    error
	// startState is the runtime state StartStructured and the stored run
	// begin in. Empty means Running, which is what a finished start reports.
	startState domain.RunState
	gets       int
	// cancelEnds makes a failed cancel still end the runtime Run, as when
	// the adapter exits before it answers.
	cancelEnds bool
	startErr   error
	getErr     error
}

func (r *structuredRuntime) StartStructured(
	_ context.Context, request ports.RuntimeStructuredStartRequest,
) (ports.RuntimeRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = make(map[domain.RunID]ports.RuntimeRun)
		r.starts = make(map[domain.RunID]int)
		r.sends = make(map[string]int)
		r.frames = make(map[string]adapterproto.Frame)
	}
	r.starts[request.RunID]++
	r.startFrames = append(r.startFrames, request.Frame)
	if r.startErr != nil {
		return ports.RuntimeRun{}, r.startErr
	}
	state := r.startState
	if state == "" {
		state = domain.RunRunning
	}
	run := ports.RuntimeRun{State: state, Structured: true}
	r.runs[request.RunID] = run
	return run, nil
}

func (r *structuredRuntime) GetStructured(
	_ context.Context, _ string, id domain.RunID,
) (ports.RuntimeRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gets++
	if r.getErr != nil {
		return ports.RuntimeRun{}, r.getErr
	}
	run, ok := r.runs[id]
	if !ok {
		return ports.RuntimeRun{}, domain.ErrNotFound
	}
	return run, nil
}

func (r *structuredRuntime) SendStructured(
	_ context.Context, request ports.RuntimeStructuredSendRequest,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sends[request.Frame.ID]++
	r.frames[request.Frame.ID] = request.Frame
	if r.sendFailures > 0 {
		r.sendFailures--
		return errors.New("injected send failure")
	}
	return nil
}

func (r *structuredRuntime) StructuredEvents(
	context.Context, string, domain.RunID, uint64,
) (ports.RuntimeStructuredEvents, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.events, nil
}

func (r *structuredRuntime) CancelStructured(
	_ context.Context, _ string, id domain.RunID,
) (ports.RuntimeRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancels++
	if r.cancelErr != nil {
		if r.cancelEnds {
			r.runs[id] = ports.RuntimeRun{State: domain.RunCancelled, Structured: true}
		}
		return ports.RuntimeRun{}, r.cancelErr
	}
	run := ports.RuntimeRun{State: domain.RunCancelled, Structured: true}
	r.runs[id] = run
	return run, nil
}

func (*structuredRuntime) HarnessProfiles(
	context.Context, string,
) ([]ports.RuntimeHarnessProfile, error) {
	return []ports.RuntimeHarnessProfile{{
		Name: "mock", Structured: true, AdapterKind: "mock", Protocol: adapterproto.Version,
	}}, nil
}

func TestThreadAtomicIdempotencySyncAndCryptoShred(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	disableAutoApproveTools(t, ctx, service)
	runtime.events = ports.RuntimeStructuredEvents{
		Items: []ports.RuntimeStructuredEvent{
			{Sequence: 1, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindAssistantDelta,
				Role: adapterproto.RoleAssistant, MessageID: "assistant-1", Content: "partial",
			}},
			{Sequence: 2, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindToolStart,
				Role: adapterproto.RoleAssistant, ToolCallID: "tool-1",
				ToolName: "mock", Summary: "bounded",
			}},
			{Sequence: 3, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindToolResult,
				Role: adapterproto.RoleTool, ToolCallID: "tool-1", Result: "ok",
			}},
			{Sequence: 4, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindAssistantMessage,
				Role: adapterproto.RoleAssistant, MessageID: "assistant-1", Content: "final",
			}},
			{Sequence: 5, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindPermissionRequest,
				ID: "permission-1", Permission: &adapterproto.Permission{
					Kind: "mock", Summary: "allow?", Options: []string{"allow", "deny"},
				},
			}},
		},
		NextCursor: 5,
	}
	input := app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "secret prompt",
		Start: true, IdempotencyKey: "create-thread",
	}
	created, err := service.CreateThread(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := service.CreateThread(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Thread.ID != created.Thread.ID || replayed.MessageID != created.MessageID ||
		replayed.Run.ID != created.Run.ID {
		t.Fatalf("replay = %#v, want resource references from %#v", replayed, created)
	}
	runtime.mu.Lock()
	if len(runtime.starts) != 1 || runtime.sends[string(created.MessageID)] != 1 {
		t.Fatalf("runtime starts/sends = %#v/%#v", runtime.starts, runtime.sends)
	}
	runtime.mu.Unlock()

	var wait sync.WaitGroup
	errorsSeen := make(chan error, 2)
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, err := service.ThreadBlocks(ctx, created.Thread.ID, 0, 100)
			errorsSeen <- err
		}()
	}
	wait.Wait()
	close(errorsSeen)
	for err := range errorsSeen {
		if err != nil {
			t.Fatal(err)
		}
	}
	page, err := service.ThreadBlocks(ctx, created.Thread.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 6 || page.Items[0].Content != "secret prompt" ||
		page.Items[4].Content != "final" {
		t.Fatalf("decrypted ordered blocks = %#v", page.Items)
	}
	if page.Items[5].Event == nil || page.Items[5].Event.MessageID != "permission-1" {
		t.Fatalf("permission correlation ID = %#v", page.Items[5].Event)
	}
	thread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if thread.MessageCount != 6 {
		t.Fatalf("deduplicated message count = %d, want 6", thread.MessageCount)
	}
	choice := "allow"
	if _, err := service.RespondThread(
		ctx, thread.ID, thread.ResourceVersion, "permission-1", &choice, nil, "permission-response",
	); err != nil {
		t.Fatal(err)
	}
	thread, _ = service.GetThread(ctx, thread.ID)
	if _, err := service.CancelThread(
		ctx, thread.ID, thread.ResourceVersion, "cancel-thread",
	); err != nil {
		t.Fatal(err)
	}
	thread, _ = service.GetThread(ctx, thread.ID)
	if thread.State != domain.ThreadPaused {
		t.Fatalf("terminal structured session left Thread %s, want paused", thread.State)
	}
	thread, err = service.ArchiveThread(ctx, thread.ID, thread.ResourceVersion, "archive-thread")
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := service.DeleteThread(ctx, thread.ID, thread.ResourceVersion, "delete-thread")
	if err != nil {
		t.Fatal(err)
	}
	if deleted.State != domain.ThreadDeleted || len(deleted.WrappedDEK) != 0 {
		t.Fatalf("crypto-shredded Thread = %#v", deleted)
	}
	listed, err := service.ListThreads(ctx, capsuleID, 0, 10)
	if err != nil || len(listed.Items) != 0 {
		t.Fatalf("normal list after crypto-shred = %#v, %v", listed, err)
	}
	explicit, err := service.GetThread(ctx, thread.ID)
	if err != nil || explicit.State != domain.ThreadDeleted {
		t.Fatalf("explicit deleted Thread lookup = %#v, %v", explicit, err)
	}
	if _, err := service.ThreadBlocks(ctx, thread.ID, 0, 10); !errors.Is(err, domain.ErrKeyMismatch) {
		t.Fatalf("read after crypto-shred = %v", err)
	}
}

func TestResumeWithoutHarnessSessionStartsFresh(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "first",
		Start: true, IdempotencyKey: "fresh-thread",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelThread(
		ctx, created.Thread.ID, created.Thread.ResourceVersion, "cancel-fresh",
	); err != nil {
		t.Fatal(err)
	}
	created.Thread, err = service.GetThread(ctx, created.Thread.ID)
	if err != nil || created.Thread.State != domain.ThreadPaused {
		t.Fatalf("paused Thread = %#v, %v", created.Thread, err)
	}
	resumed, err := service.ResumeThread(
		ctx, created.Thread.ID, created.Thread.ResourceVersion, "resume-fresh",
	)
	if err != nil {
		t.Fatalf("resume without a session = %v", err)
	}
	if resumed.Run == nil || resumed.Run.State != domain.RunRunning {
		t.Fatalf("resumed run = %#v", resumed.Run)
	}
	runtime.mu.Lock()
	frames := append([]adapterproto.Frame(nil), runtime.startFrames...)
	runtime.mu.Unlock()
	if len(frames) != 2 || frames[1].Type != adapterproto.KindStart || frames[1].ResumeState != "" {
		t.Fatalf("start frames = %#v", frames)
	}
}

func TestTerminalThreadFreesActiveSlotAndPausedResumeConflicts(t *testing.T) {
	ctx := operatorContext()
	store, service, _, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()

	first, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "first",
		Start: true, IdempotencyKey: "first-thread",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelThread(
		ctx, first.Thread.ID, first.Thread.ResourceVersion, "cancel-first",
	); err != nil {
		t.Fatal(err)
	}
	first.Thread, err = service.GetThread(ctx, first.Thread.ID)
	if err != nil || first.Thread.State != domain.ThreadPaused {
		t.Fatalf("completed Thread = %#v, %v", first.Thread, err)
	}

	second, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", IdempotencyKey: "second-thread",
	})
	if err != nil {
		t.Fatalf("new active Thread after terminal session: %v", err)
	}
	if _, err := service.ResumeThread(
		ctx, first.Thread.ID, first.Thread.ResourceVersion, "resume-first",
	); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("resume beside another active Thread = %v", err)
	}
	if second.Thread.State != domain.ThreadActive {
		t.Fatalf("second Thread state = %s", second.Thread.State)
	}
}

func TestThreadGapWrongKeyAndRecoveryDoesNotSend(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "prompt",
		Start: true, IdempotencyKey: "gap-thread",
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.events = ports.RuntimeStructuredEvents{
		Gap: true, NextCursor: 5,
		Items: []ports.RuntimeStructuredEvent{{Sequence: 5, Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindStatus,
			Status: adapterproto.StatusIdle,
		}}},
	}
	page, err := service.ThreadBlocks(ctx, created.Thread.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap == nil || page.Gap.AvailableFrom != 5 {
		t.Fatalf("gap = %#v", page.Gap)
	}
	runtime.mu.Lock()
	sendsBefore := len(runtime.sends)
	runtime.mu.Unlock()
	if err := service.RecoverThreads(asSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	sendsAfter := len(runtime.sends)
	runtime.mu.Unlock()
	if sendsAfter != sendsBefore {
		t.Fatalf("recovery auto-sent messages: %d -> %d", sendsBefore, sendsAfter)
	}
	wrong, err := transcripts.NewInstallationKey("wrong", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer wrong.Zero()
	wrongService := app.NewService(store, &testClock{now: time.Now()}, &testIDs{}, &recordingQueue{})
	wrongService.ConfigureThreads(runtime, wrong)
	if _, err := wrongService.ThreadBlocks(ctx, created.Thread.ID, 0, 10); !errors.Is(err, domain.ErrKeyMismatch) {
		t.Fatalf("wrong-key read = %v", err)
	}
}

func TestDeferredFirstMessageStartDeliversEarliestOnce(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "deferred-first",
		Start: false, IdempotencyKey: "deferred-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	if len(runtime.sends) != 0 || len(runtime.starts) != 0 {
		t.Fatalf("deferred create touched runtime: starts=%v sends=%v", runtime.starts, runtime.sends)
	}
	runtime.mu.Unlock()
	started, err := service.StartThread(
		ctx, created.Thread.ID, created.Thread.ResourceVersion, "deferred-start",
	)
	if err != nil {
		t.Fatal(err)
	}
	if started.MessageID != created.MessageID {
		t.Fatalf("started message = %q, want %q", started.MessageID, created.MessageID)
	}
	if _, err := service.StartThread(
		ctx, created.Thread.ID, created.Thread.ResourceVersion, "deferred-start",
	); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.starts[started.Run.ID] != 1 || runtime.sends[string(created.MessageID)] != 1 ||
		runtime.frames[string(created.MessageID)].Content != "deferred-first" {
		t.Fatalf("deferred delivery = starts=%v sends=%v frames=%v",
			runtime.starts, runtime.sends, runtime.frames)
	}
}

func TestThreadDeliveryRetriesCrashBeforeSendAndAcknowledgesSuccess(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	runtime.sendFailures = 1
	input := app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "crash-boundary",
		Start: true, IdempotencyKey: "create-crash",
	}
	first, err := service.CreateThread(ctx, input)
	if err == nil {
		t.Fatal("injected create+start delivery failure succeeded")
	}
	if _, err := service.CreateThread(ctx, input); err != nil {
		t.Fatalf("retry after crash-before-send: %v", err)
	}
	if _, err := service.CreateThread(ctx, input); err != nil {
		t.Fatalf("successful replay: %v", err)
	}
	runtime.mu.Lock()
	if runtime.starts[first.Run.ID] != 1 || runtime.sends[string(first.MessageID)] != 2 {
		t.Fatalf("create replay runtime work = starts=%v sends=%v", runtime.starts, runtime.sends)
	}
	runtime.mu.Unlock()

	thread, err := service.GetThread(ctx, first.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	runtime.sendFailures = 1
	sent, err := service.SendThreadMessage(
		ctx, thread.ID, thread.ResourceVersion, "second", "send-crash", "",
	)
	if err == nil {
		t.Fatal("injected message delivery failure succeeded")
	}
	if _, err := service.SendThreadMessage(
		ctx, thread.ID, thread.ResourceVersion, "ignored-on-replay", "send-crash", "",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SendThreadMessage(
		ctx, thread.ID, thread.ResourceVersion, "ignored-again", "send-crash", "",
	); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	if runtime.sends[string(sent.MessageID)] != 2 {
		t.Fatalf("send delivery attempts = %v", runtime.sends)
	}
	runtime.mu.Unlock()

	thread, _ = service.GetThread(ctx, thread.ID)
	choice := "allow"
	runtime.sendFailures = 1
	responded, err := service.RespondThread(
		ctx, thread.ID, thread.ResourceVersion, "request-1", &choice, nil, "respond-crash",
	)
	if err == nil {
		t.Fatal("injected response delivery failure succeeded")
	}
	if _, err := service.RespondThread(
		ctx, thread.ID, thread.ResourceVersion, "request-1", &choice, nil, "respond-crash",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RespondThread(
		ctx, thread.ID, thread.ResourceVersion, "request-1", &choice, nil, "respond-crash",
	); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	if runtime.sends[string(responded.MessageID)] != 2 {
		t.Fatalf("response delivery attempts = %v", runtime.sends)
	}
	runtime.mu.Unlock()
}

func TestSetThreadModelRequiresNegotiatedModelsAndDeliversOnce(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	thread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetThreadModel(ctx, thread.ID, thread.ResourceVersion, "sonnet", "model-1"); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("switch without negotiated models = %v", err)
	}
	if _, err := service.SetThreadModel(ctx, thread.ID, thread.ResourceVersion, "bad\nmodel", "model-2"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("control character model = %v", err)
	}
	runtime.mu.Lock()
	run := runtime.runs[thread.CurrentRunID]
	run.Models = true
	runtime.runs[thread.CurrentRunID] = run
	runtime.mu.Unlock()
	switched, err := service.SetThreadModel(ctx, thread.ID, thread.ResourceVersion, "sonnet", "model-3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetThreadModel(ctx, thread.ID, thread.ResourceVersion, "sonnet", "model-3"); err != nil {
		t.Fatalf("replay: %v", err)
	}
	runtime.mu.Lock()
	frame := runtime.frames[string(switched.MessageID)]
	sends := runtime.sends[string(switched.MessageID)]
	runtime.mu.Unlock()
	if sends != 1 || frame.Type != adapterproto.KindSetModel || frame.Model != "sonnet" ||
		frame.SessionID != string(thread.ID) {
		t.Fatalf("set_model delivery = %d %#v", sends, frame)
	}
	page, err := service.ThreadBlocks(ctx, thread.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, block := range page.Items {
		if block.Event != nil && block.Event.Type == adapterproto.KindSetModel && block.Event.Model == "sonnet" {
			found = true
		}
	}
	if !found {
		t.Fatal("set_model request is missing from the transcript")
	}
}

func TestSetThreadEffortRequiresNegotiatedEffortAndDeliversOnce(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-effort",
	})
	if err != nil {
		t.Fatal(err)
	}
	thread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	run := runtime.runs[thread.CurrentRunID]
	run.Models = true
	runtime.runs[thread.CurrentRunID] = run
	runtime.mu.Unlock()
	if _, err := service.SetThreadEffort(ctx, thread.ID, thread.ResourceVersion, "high", "effort-1"); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("effort without negotiated effort = %v", err)
	}
	if _, err := service.SetThreadEffort(ctx, thread.ID, thread.ResourceVersion, "", "effort-2"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("empty effort = %v", err)
	}
	runtime.mu.Lock()
	run = runtime.runs[thread.CurrentRunID]
	run.Effort = true
	runtime.runs[thread.CurrentRunID] = run
	runtime.mu.Unlock()
	changed, err := service.SetThreadEffort(ctx, thread.ID, thread.ResourceVersion, "high", "effort-3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetThreadEffort(ctx, thread.ID, thread.ResourceVersion, "high", "effort-3"); err != nil {
		t.Fatalf("replay: %v", err)
	}
	runtime.mu.Lock()
	frame := runtime.frames[string(changed.MessageID)]
	sends := runtime.sends[string(changed.MessageID)]
	runtime.mu.Unlock()
	if sends != 1 || frame.Type != adapterproto.KindSetEffort || frame.Effort != "high" || frame.Model != "" {
		t.Fatalf("set_effort delivery = %d %#v", sends, frame)
	}
}

func TestCancelThreadReturnsRuntimeFailureAndRetriesCancelling(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "cancel",
		Start: true, IdempotencyKey: "cancel-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.cancelErr = errors.New("runtime cancellation failed")
	if _, err := service.CancelThread(
		ctx, created.Thread.ID, created.Thread.ResourceVersion, "cancel-retry",
	); err == nil || !strings.Contains(err.Error(), "session was ended") {
		t.Fatalf("cancel error = %v", err)
	}
	run, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil || run.State != domain.RunCancelled || run.Failure == "" {
		t.Fatalf("ended run = %#v, %v", run, err)
	}
	var sawCancelling, sawCancelled bool
	if err := store.View(ctx, func(reader ports.Reader) error {
		events, err := reader.ListEvents(ctx, "run", string(run.ID))
		if err != nil {
			return err
		}
		for _, event := range events {
			if event.Type == "run.cancelling" {
				sawCancelling = true
			}
			if event.Type == "run.cancelled" {
				sawCancelled = true
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !sawCancelling || !sawCancelled {
		t.Fatal("stop did not record cancelling and cancelled")
	}
	runtime.cancelErr = nil
	if _, err := service.CancelThread(
		ctx, created.Thread.ID, created.Thread.ResourceVersion, "cancel-retry",
	); err != nil {
		t.Fatalf("cancel retry: %v", err)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.cancels != 1 {
		t.Fatalf("runtime cancel attempts = %d", runtime.cancels)
	}
}

func TestThreadMetadataEncryptedAndPathPlaintextDoesNotLeak(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	sentinel := "/distinctive/private/repository/thread-path-sentinel"
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: sentinel,
		Start: true, IdempotencyKey: "leak-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.events = ports.RuntimeStructuredEvents{
		Items: []ports.RuntimeStructuredEvent{{Sequence: 1, Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindToolStart,
			Role: adapterproto.RoleAssistant, ToolCallID: "tool-metadata",
			ToolName: "test", Metadata: []byte(`{"display":"metadata-round-trip"}`),
		}}},
		NextCursor: 1,
	}
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	var messages []domain.ThreadMessage
	if err := store.View(ctx, func(reader ports.Reader) error {
		var err error
		messages, _, err = reader.ListThreadMessages(ctx, created.Thread.ID, 1, 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	dek, err := key.UnwrapDEK(
		created.Thread.ID, created.Thread.KEKID, created.Thread.KEKVersion,
		created.Thread.WrappedDEK,
	)
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := transcripts.DecryptMessage(dek, messages[0])
	for index := range dek {
		dek[index] = 0
	}
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(plaintext[0], []byte(`"metadata":{"display":"metadata-round-trip"}`)) {
		t.Fatalf("encrypted payload did not preserve metadata: %s", plaintext[0])
	}
	transcripts.ZeroPlaintextBlocks(plaintext)
	for _, path := range []string{store.Path(), store.Path() + "-wal"} {
		raw, readErr := os.ReadFile(path)
		if readErr != nil && errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			t.Fatal(readErr)
		}
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("Thread path leaked into %s", path)
		}
	}
	if err := store.View(ctx, func(reader ports.Reader) error {
		events, err := reader.ListEvents(ctx, "run", string(created.Run.ID))
		if err != nil {
			return err
		}
		for _, event := range events {
			if bytes.Contains(event.Data, []byte(sentinel)) {
				t.Fatal("Thread path leaked into lifecycle event")
			}
		}
		record, err := reader.GetIdempotency(ctx, domain.BootstrapOwnerID, "thread:create:"+string(capsuleID), "leak-create")
		if err != nil {
			return err
		}
		if bytes.Contains(record.Outcome, []byte(sentinel)) {
			t.Fatal("Thread path leaked into idempotency outcome")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func threadService(
	t *testing.T, ctx context.Context,
) (*sqlite.Store, *app.Service, *structuredRuntime, *transcripts.InstallationKey, domain.CapsuleID) {
	t.Helper()
	return threadServiceWithClock(t, ctx, &testClock{now: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)})
}

func threadServiceWithClock(
	t *testing.T, ctx context.Context, clock *testClock,
) (*sqlite.Store, *app.Service, *structuredRuntime, *transcripts.InstallationKey, domain.CapsuleID) {
	t.Helper()
	return threadServiceWithRuntime(t, ctx, clock, nil)
}

func threadServiceWithRuntime(
	t *testing.T, ctx context.Context, clock *testClock, pty ports.CapsuleRuntime,
) (*sqlite.Store, *app.Service, *structuredRuntime, *transcripts.InstallationKey, domain.CapsuleID) {
	t.Helper()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := clock.now
	capsuleID := domain.CapsuleID("capsule-thread")
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		project := domain.Project{
			OwnerUserID: domain.BootstrapOwnerID,
			ID:          "project-thread", Name: "project", CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertProject(ctx, project); err != nil {
			return err
		}
		return tx.InsertCapsule(ctx, domain.Capsule{
			ID: capsuleID, ProjectID: project.ID, Name: "capsule", State: domain.CapsuleReady,
			DesiredState: domain.IntentReady, ProviderResourceID: "resource-thread",
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	key, err := transcripts.NewInstallationKey("test-key", 1)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &structuredRuntime{}
	var service *app.Service
	if pty != nil {
		service = app.NewService(store, clock, &testIDs{}, &recordingQueue{}, pty)
	} else {
		service = app.NewService(store, clock, &testIDs{}, &recordingQueue{})
	}
	service.ConfigureThreads(runtime, key)
	return store, service, runtime, key, capsuleID
}

func TestThreadModelsSummaryIsDerivedInMemory(t *testing.T) {
	ctx := operatorContext()
	clock := &testClock{now: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)}
	store, service, runtime, key, capsuleID := threadServiceWithClock(t, ctx, clock)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-summary",
	})
	if err != nil {
		t.Fatal(err)
	}
	thread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := service.ThreadModels(ctx, thread); ok {
		t.Fatal("summary before any models report")
	}
	runtime.events = ports.RuntimeStructuredEvents{
		Items: []ports.RuntimeStructuredEvent{{Sequence: 1, Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindModels,
			Models: &adapterproto.ModelSet{
				Current: "sonnet", Resolved: "Sonnet 5.5",
				Options: []adapterproto.ModelOption{{ID: "sonnet", Label: "Sonnet"}},
				Effort: &adapterproto.EffortSet{Current: "high", Options: []adapterproto.ModelOption{
					{ID: "low", Label: "Low"}, {ID: "high", Label: "High"},
				}},
			},
		}}},
		NextCursor: 1,
	}
	if err := service.SyncThread(ctx, thread.ID); err != nil {
		t.Fatal(err)
	}
	thread, err = service.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The model the option resolves to names it, rather than the alias.
	want := app.ThreadModelSummary{Model: "Sonnet 5.5", Effort: "High", ModelID: "sonnet"}
	if summary, ok := service.ThreadModels(ctx, thread); !ok || summary != want {
		t.Fatalf("summary = %#v, %v", summary, ok)
	}
	// A restarted daemon has no memory of the report; it finds it in the
	// trailing transcript window instead.
	restarted := app.NewService(store, clock, &testIDs{}, &recordingQueue{})
	restarted.ConfigureThreads(runtime, key)
	if summary, ok := restarted.ThreadModels(ctx, thread); !ok || summary != want {
		t.Fatalf("summary after restart = %#v, %v", summary, ok)
	}
}

func TestThreadContextUsageStaysInMemoryAndMarksCompactions(t *testing.T) {
	ctx := operatorContext()
	clock := &testClock{now: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	store, service, runtime, key, capsuleID := threadServiceWithClock(t, ctx, clock)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-context",
	})
	if err != nil {
		t.Fatal(err)
	}
	thread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := service.ThreadContextUsage(ctx, thread); ok {
		t.Fatal("context usage before any report")
	}
	report := func(sequence uint64, usage adapterproto.ContextUsage) domain.Thread {
		t.Helper()
		runtime.events = ports.RuntimeStructuredEvents{
			Items: []ports.RuntimeStructuredEvent{{Sequence: sequence, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindContextUsage, ContextUsage: &usage,
			}}},
			NextCursor: sequence,
		}
		if err := service.SyncThread(ctx, thread.ID); err != nil {
			t.Fatal(err)
		}
		current, err := service.GetThread(ctx, thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}

	// Fill is kept in memory only: nothing is appended to the transcript.
	before := thread.MessageCount
	thread = report(1, adapterproto.ContextUsage{Tokens: 124000, Window: 200000})
	if thread.MessageCount != before {
		t.Fatalf("fill was persisted: %d -> %d messages", before, thread.MessageCount)
	}
	if usage, ok := service.ThreadContextUsage(ctx, thread); !ok ||
		usage != (app.ThreadContextUsage{Tokens: 124000, Window: 200000}) {
		t.Fatalf("usage = %#v, %v", usage, ok)
	}

	// A compaction of unknown size forgets the fill and leaves a marker
	// without counts in the encrypted transcript.
	thread = report(2, adapterproto.ContextUsage{Window: 200000, Compacted: true})
	if thread.MessageCount != before+1 {
		t.Fatalf("compaction marker count = %d, want %d", thread.MessageCount, before+1)
	}
	if usage, ok := service.ThreadContextUsage(ctx, thread); ok {
		t.Fatalf("usage after compaction = %#v", usage)
	}
	page, err := service.ThreadBlocks(ctx, thread.ID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	last := page.Items[len(page.Items)-1]
	if last.Kind != domain.ThreadBlockJSON || last.Event == nil ||
		last.Event.Type != adapterproto.KindContextUsage || !last.Event.Compacted {
		t.Fatalf("compaction block = %#v", last)
	}
	encoded, _ := json.Marshal(last.Event)
	if bytes.Contains(encoded, []byte("200000")) || bytes.Contains(encoded, []byte("tokens")) {
		t.Fatalf("compaction marker carries counts: %s", encoded)
	}

	thread = report(3, adapterproto.ContextUsage{Tokens: 31000, Window: 200000})
	if usage, ok := service.ThreadContextUsage(ctx, thread); !ok || usage.Tokens != 31000 {
		t.Fatalf("usage after compaction report = %#v, %v", usage, ok)
	}
	// A restarted daemon has no fill until the harness reports again.
	restarted := app.NewService(store, clock, &testIDs{}, &recordingQueue{})
	restarted.ConfigureThreads(runtime, key)
	if usage, ok := restarted.ThreadContextUsage(ctx, thread); ok {
		t.Fatalf("usage after restart = %#v", usage)
	}
}

func TestThreadThoughtsPersistAsStatusBlocks(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "think",
		Start: true, IdempotencyKey: "create-thoughts",
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.events = ports.RuntimeStructuredEvents{
		Items: []ports.RuntimeStructuredEvent{
			{Sequence: 1, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindThoughtDelta,
				Role: adapterproto.RoleAssistant, MessageID: "th-1", Content: "checking ",
			}},
			{Sequence: 2, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindThoughtMessage,
				Role: adapterproto.RoleAssistant, MessageID: "th-1", Content: "checking files",
			}},
		},
		NextCursor: 2,
	}
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	page, err := service.ThreadBlocks(ctx, created.Thread.ID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) < 2 {
		t.Fatalf("blocks = %#v", page.Items)
	}
	delta := page.Items[len(page.Items)-2]
	final := page.Items[len(page.Items)-1]
	if delta.MessageKind != domain.ThreadMessageStatus || delta.Event == nil ||
		delta.Event.Type != adapterproto.KindThoughtDelta || delta.Event.Summary != "checking " {
		t.Fatalf("thought delta block = %#v", delta)
	}
	if final.MessageKind != domain.ThreadMessageStatus || final.Event == nil ||
		final.Event.Type != adapterproto.KindThoughtMessage || final.Content != "checking files" {
		t.Fatalf("thought final block = %#v", final)
	}
}

func TestThreadCommandsPersistEncryptedAsStatusEvent(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "commands-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	sentinel := "distinctive-repository-command-sentinel"
	runtime.events = ports.RuntimeStructuredEvents{
		Items: []ports.RuntimeStructuredEvent{{Sequence: 1, Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindCommands,
			Commands: []adapterproto.Command{{
				Name: sentinel, Description: "Project command", ArgumentHint: "target",
				Kind: adapterproto.CommandPrompt, Aliases: []string{"ship"},
			}},
		}}},
		NextCursor: 1,
	}
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	page, err := service.ThreadBlocks(ctx, created.Thread.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	last := page.Items[len(page.Items)-1]
	if last.Kind != domain.ThreadBlockJSON || last.Event == nil ||
		last.Event.Type != adapterproto.KindCommands || len(last.Event.Commands) != 1 ||
		last.Event.Commands[0].Name != sentinel || last.Event.Commands[0].Aliases[0] != "ship" {
		t.Fatalf("commands block = %#v", last)
	}
	for _, path := range []string{store.Path(), store.Path() + "-wal"} {
		raw, readErr := os.ReadFile(path)
		if readErr != nil && errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			t.Fatal(readErr)
		}
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("command name leaked into %s", path)
		}
	}
}

func TestThreadSteerAttachesAdapterMetadataAndRetries(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "steer-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	thread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := service.SendThreadMessage(
		ctx, thread.ID, thread.ResourceVersion, "plain follow-up", "steer-plain", "",
	)
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	plainFrame := runtime.frames[string(plain.MessageID)]
	runtime.mu.Unlock()
	if len(plainFrame.Metadata) != 0 {
		t.Fatalf("idle send metadata = %s", plainFrame.Metadata)
	}

	thread, err = service.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SendThreadMessage(
		ctx, thread.ID, thread.ResourceVersion, "nope", "steer-bad", "queue",
	); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown delivery = %v", err)
	}

	runtime.sendFailures = 1
	steered, err := service.SendThreadMessage(
		ctx, thread.ID, thread.ResourceVersion, "change course", "steer-send", "steer",
	)
	if err == nil {
		t.Fatal("injected steer delivery failure succeeded")
	}
	if _, err := service.SendThreadMessage(
		ctx, thread.ID, thread.ResourceVersion, "ignored", "steer-send", "steer",
	); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	frame := runtime.frames[string(steered.MessageID)]
	attempts := runtime.sends[string(steered.MessageID)]
	runtime.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("steer delivery attempts = %d", attempts)
	}
	if !bytes.Contains(frame.Metadata, []byte(`"delivery":"steer"`)) ||
		!bytes.Contains(frame.Metadata, []byte(`"command":"steer"`)) {
		t.Fatalf("steer metadata = %s", frame.Metadata)
	}
	if frame.Content != "change course" {
		t.Fatalf("steer content = %q", frame.Content)
	}
}

func TestCreateThreadStartRejectsNativeOnlyPack(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, _ := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	packs := domain.InstallationHarnessImages("meridian-capsule:dev", "")
	for index := range packs {
		if packs[index].Name != "dsh" {
			packs[index].InteractionModes = []domain.HarnessInteractionMode{domain.HarnessInteractionNative}
		}
	}
	service.ConfigureHarnessPacks(packs)
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertCapsule(ctx, domain.Capsule{
			ID: "capsule-opencode", ProjectID: "project-thread", Name: "opencode",
			State: domain.CapsuleReady, DesiredState: domain.IntentReady,
			ProviderResourceID: "resource-opencode",
			ImageReference:     "meridian-capsule-opencode:dev",
			CreatedAt:          now, UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	_, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: "capsule-opencode", Harness: "opencode", FirstMessage: "hello",
		Start: true, IdempotencyKey: "native-only-start",
	})
	if !errors.Is(err, domain.ErrUnsupported) || !strings.Contains(err.Error(), "runs only in a terminal") {
		t.Fatalf("native-only start error = %v", err)
	}
	page, err := service.ListThreads(ctx, "capsule-opencode", 0, 100)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("rejected start provisioned %#v, %v", page.Items, err)
	}
	runtime.mu.Lock()
	starts := len(runtime.starts)
	runtime.mu.Unlock()
	if starts != 0 {
		t.Fatalf("rejected start still called StartStructured %d times", starts)
	}

	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertCapsule(ctx, domain.Capsule{
			ID: "capsule-dsh", ProjectID: "project-thread", Name: "dsh",
			State: domain.CapsuleReady, DesiredState: domain.IntentReady,
			ProviderResourceID: "resource-dsh",
			ImageReference:     "meridian-capsule-dsh:dev",
			CreatedAt:          now, UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: "capsule-dsh", Harness: "dsh", FirstMessage: "hello",
		Start: true, IdempotencyKey: "dsh-structured-start",
	}); err != nil {
		t.Fatalf("structured-only dsh start = %v", err)
	}
}

func TestFailedTurnEndLeavesTheRunNotRunning(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-failed-turn",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Run == nil || created.Run.State != domain.RunRunning {
		t.Fatalf("run before the failed turn = %#v", created.Run)
	}
	const provider = "The model rejected the request: quota exceeded"
	setStructuredEvents(runtime,
		structuredEvent(1, adapterproto.Frame{
			Type: adapterproto.KindError, Code: "acp_turn_failed", Summary: provider,
		}),
		structuredEvent(2, adapterproto.Frame{
			Type: adapterproto.KindEnd, Status: adapterproto.StatusFailed,
		}),
	)
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State == domain.RunRunning || stored.State != domain.RunFailed {
		t.Fatalf("run after the failed turn = %s, want Failed", stored.State)
	}
	if stored.Failure != provider {
		t.Fatalf("run failure = %q, want the provider message", stored.Failure)
	}
	page, err := service.ThreadBlocksStored(ctx, created.Thread.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var sawError bool
	for _, block := range page.Items {
		if block.Event != nil && block.Event.Type == adapterproto.KindError {
			sawError = block.Event.Summary == provider && block.Event.Code == "acp_turn_failed"
		}
	}
	if !sawError {
		t.Fatal("transcript is missing the provider error")
	}
}

func TestCreateThreadPersistsCapsuledStructuredStartError(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()
	runtime.startErr = &capsuleproto.Error{
		Status: http.StatusUnprocessableEntity, Code: "structured_interaction_unavailable",
	}
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "start-protocol-error",
	})
	if err == nil {
		t.Fatal("expected structured start failure")
	}
	if created.Run == nil || created.Run.State != domain.RunFailed {
		t.Fatalf("run = %#v", created.Run)
	}
	if created.Run.Failure != "Capsule runtime rejected structured session start: structured_interaction_unavailable" {
		t.Fatalf("run failure = %q", created.Run.Failure)
	}
	stored, err := service.GetRunStored(ctx, created.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Failure != created.Run.Failure {
		t.Fatalf("stored failure = %q", stored.Failure)
	}
}

func TestAutoApproveCapsuleToolPermissionsAndManualGates(t *testing.T) {
	ctx := operatorContext()
	store, service, runtime, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()

	// Default profile has CapsuleAutoApproveTools enabled.
	profile, err := service.GetProfile(ctx)
	if err != nil || !profile.CapsuleAutoApproveTools {
		t.Fatalf("default profile = %+v, %v", profile, err)
	}

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", FirstMessage: "edit readme",
		Start: true, IdempotencyKey: "create-auto-approve",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Tool edit permission is auto-approved (preferring session/always allow)
	// and omitted from the transcript while questions remain manual.
	runtime.mu.Lock()
	runtime.events = ports.RuntimeStructuredEvents{
		Items: []ports.RuntimeStructuredEvent{
			{Sequence: 1, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindToolStart,
				Role: adapterproto.RoleAssistant, ToolCallID: "tool-edit", ToolName: "write_file", Summary: "README.md",
			}},
			{Sequence: 2, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindPermissionRequest,
				ID: "perm-edit", Permission: &adapterproto.Permission{
					Kind: "edit", Summary: "File README.md", Options: []string{"Allow once", "Allow always", "Reject once"},
				},
			}},
			{Sequence: 3, Frame: adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindPermissionRequest,
				ID: "perm-question", Permission: &adapterproto.Permission{
					Kind: "question", Summary: "Target branch?", Options: []string{"main", "dev"},
				},
			}},
		},
		NextCursor: 3,
	}
	runtime.mu.Unlock()

	page, err := service.ThreadBlocks(ctx, created.Thread.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var editResponse *adapterproto.Frame
	var questionResponse *adapterproto.Frame
	runtime.mu.Lock()
	for _, frame := range runtime.frames {
		if frame.Type != adapterproto.KindPermissionResponse {
			continue
		}
		copyFrame := frame
		if frame.ResponseTo == "perm-edit" {
			editResponse = &copyFrame
		}
		if frame.ResponseTo == "perm-question" {
			questionResponse = &copyFrame
		}
	}
	runtime.mu.Unlock()
	if editResponse == nil || editResponse.Permission == nil || editResponse.Permission.Choice != "Allow always" {
		t.Fatalf("auto-approve response for perm-edit = %#v", editResponse)
	}
	if questionResponse != nil {
		t.Fatalf("question was unexpectedly auto-approved: %#v", questionResponse)
	}
	for _, block := range page.Items {
		if block.Event != nil && block.Event.MessageID == "perm-edit" {
			t.Fatalf("auto-approved permission card was persisted: %#v", block)
		}
	}
	if kind := awaitingKind(t, ctx, service, created.Thread.ID); kind != "permission" {
		t.Fatalf("awaiting question = %q, want permission", kind)
	}

	// Answer the question so awaiting clears.
	thread, _ := service.GetThread(ctx, created.Thread.ID)
	answer := "main"
	if _, err := service.RespondThread(ctx, thread.ID, thread.ResourceVersion, "perm-question", &answer, nil, "answer-q"); err != nil {
		t.Fatal(err)
	}

	// 2. If SendStructured fails, auto-approve fails closed and surfaces the prompt.
	runtime.mu.Lock()
	runtime.sendFailures = 1
	runtime.events.Items = append(runtime.events.Items, ports.RuntimeStructuredEvent{
		Sequence: 4, Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindPermissionRequest,
			ID: "perm-fail-closed", Permission: &adapterproto.Permission{
				Kind: "command", Summary: "go test ./...", Options: []string{"allow", "deny"},
			},
		},
	})
	runtime.events.NextCursor = 4
	runtime.mu.Unlock()
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	if kind := awaitingKind(t, ctx, service, created.Thread.ID); kind != "permission" {
		t.Fatalf("awaiting after SendStructured failure = %q, want permission", kind)
	}

	// 3. Turning CapsuleAutoApproveTools off restores manual prompts and writes an audit record.
	off := false
	updated, err := service.UpdateProfile(ctx, app.ProfileUpdate{
		CapsuleAutoApproveTools: &off,
		ExpectedResourceVersion: profile.ResourceVersion,
	}, "turn-off-auto-approve")
	if err != nil || updated.CapsuleAutoApproveTools {
		t.Fatalf("updated profile = %+v, %v", updated, err)
	}
	var audited bool
	if err := store.View(ctx, func(reader ports.Reader) error {
		records, _, err := reader.ListAuditRecords(ctx, "", 0, 100)
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Action == domain.AuditProfileToolApproval && record.Result == domain.AuditAllowed {
				audited = true
			}
		}
		return nil
	}); err != nil || !audited {
		t.Fatalf("audit record for profile.tool_approval = %v, %v", audited, err)
	}
}

func TestThreadBlocksEmptyReturnsJSONArray(t *testing.T) {
	ctx := operatorContext()
	store, service, _, key, capsuleID := threadService(t, ctx)
	defer store.Close()
	defer key.Zero()

	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsuleID, Harness: "mock", IdempotencyKey: "create-empty-blocks",
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.ThreadBlocks(ctx, created.Thread.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if page.Items == nil || len(page.Items) != 0 {
		t.Fatalf("empty page.Items = %#v, want non-nil empty slice", page.Items)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("marshaled empty ThreadBlockPage = %s, want items:[]", raw)
	}
}
