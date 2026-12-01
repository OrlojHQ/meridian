package app_test

import (
	"context"
	"errors"
	"fmt"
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

type timeoutOncePauseProvider struct {
	*fake.Provider
	mu            sync.Mutex
	pauseTimeouts int
	pauseCalls    int
}

func (p *timeoutOncePauseProvider) Pause(ctx context.Context, id string) (ports.ProviderResource, error) {
	p.mu.Lock()
	p.pauseCalls++
	if p.pauseTimeouts > 0 {
		p.pauseTimeouts--
		p.mu.Unlock()
		return ports.ProviderResource{}, fmt.Errorf("wait for Sandbox paused: %w", context.DeadlineExceeded)
	}
	p.mu.Unlock()
	return p.Provider.Pause(ctx, id)
}

func TestReconcilerRetriesProviderOperationTimeoutOnPause(t *testing.T) {
	ctx, cancel := context.WithCancel(operatorContext())
	defer cancel()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	clock := &testClock{now: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)}
	ids := &testIDs{}
	provider := &timeoutOncePauseProvider{
		Provider:      fake.New(fake.Options{}),
		pauseTimeouts: 1,
	}
	reconciler := app.NewReconciler(store, provider, clock, ids)
	reconciler.Start(ctx)
	defer reconciler.Close()
	service := app.NewService(store, clock, ids, reconciler)

	project, err := service.CreateProject(ctx, "project", "project-timeout-pause")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "capsule", "capsule-timeout-pause")
	if err != nil {
		t.Fatal(err)
	}
	capsule = waitForCapsuleState(t, service, capsule.ID, domain.CapsuleReady)

	if _, err := service.PauseCapsule(ctx, capsule.ID, capsule.ResourceVersion, "pause-timeout"); err != nil {
		t.Fatal(err)
	}
	paused := waitForCapsuleState(t, service, capsule.ID, domain.CapsulePaused)
	if paused.DesiredState != domain.IntentPaused {
		t.Fatalf("paused desired state = %s, want Paused", paused.DesiredState)
	}
	provider.mu.Lock()
	calls := provider.pauseCalls
	provider.mu.Unlock()
	if calls < 2 {
		t.Fatalf("pause calls = %d, want retry after provider operation timeout", calls)
	}
}

func TestResumeCapsuleCancelsPendingPause(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	clock := &testClock{now: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)}
	queue := &recordingQueue{}
	service := app.NewService(store, clock, &testIDs{}, queue)
	capsuleID := insertReadyCapsule(t, ctx, store, clock)

	ready, err := service.GetCapsule(ctx, capsuleID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResumeCapsule(ctx, ready.ID, ready.ResourceVersion, "resume-ready"); !errors.Is(err, domain.ErrIllegalTransition) {
		t.Fatalf("ResumeCapsule on Ready/Ready = %v, want ErrIllegalTransition", err)
	}

	pausing, err := service.PauseCapsule(ctx, ready.ID, ready.ResourceVersion, "pause-pending")
	if err != nil {
		t.Fatal(err)
	}
	if pausing.State != domain.CapsuleReady || pausing.DesiredState != domain.IntentPaused {
		t.Fatalf("pausing = %+v", pausing)
	}
	woken, err := service.ResumeCapsule(ctx, pausing.ID, pausing.ResourceVersion, "resume-pausing")
	if err != nil {
		t.Fatalf("ResumeCapsule on Ready/Paused: %v", err)
	}
	if woken.DesiredState != domain.IntentReady {
		t.Fatalf("woken desired state = %s, want Ready", woken.DesiredState)
	}
}

func TestResumeThreadWakesPausedAndPausingCapsule(t *testing.T) {
	h := newRestartHarness(t)
	ctx := operatorContext()
	key, err := transcripts.NewInstallationKey("wake-thread-key", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	structured := &structuredRuntime{}
	h.service.ConfigureThreads(structured, key)

	created, err := h.service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: h.capsule.ID, Harness: "mock", FirstMessage: "hello",
		Start: true, IdempotencyKey: "create-wake-thread",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.CancelThread(ctx, created.Thread.ID, created.Thread.ResourceVersion, "stop-wake-thread"); err != nil {
		t.Fatal(err)
	}
	pausedThread, err := h.service.GetThread(ctx, created.Thread.ID)
	if err != nil || pausedThread.State != domain.ThreadPaused {
		t.Fatalf("paused thread = %#v, %v", pausedThread, err)
	}

	// Pause the Capsule fully and ensure ResumeThread wakes it and resumes the session.
	currentCapsule, err := h.service.GetCapsule(ctx, h.capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.PauseCapsule(ctx, currentCapsule.ID, currentCapsule.ResourceVersion, "pause-for-thread"); err != nil {
		t.Fatal(err)
	}
	h.await(t, h.capsule.ID, func(c domain.Capsule) bool { return c.State == domain.CapsulePaused })

	resumed, err := h.service.ResumeThread(ctx, pausedThread.ID, pausedThread.ResourceVersion, "wake-from-paused")
	if err != nil {
		t.Fatalf("ResumeThread on Paused Capsule: %v", err)
	}
	if resumed.Thread.State != domain.ThreadActive {
		t.Fatalf("resumed Thread state = %s, want active", resumed.Thread.State)
	}
	awake, err := h.service.GetCapsule(ctx, h.capsule.ID)
	if err != nil || awake.State != domain.CapsuleReady || awake.DesiredState != domain.IntentReady {
		t.Fatalf("Capsule after ResumeThread = %#v, %v", awake, err)
	}

	// Stop the session again, mark the Capsule as stuck Pausing (Ready -> Paused),
	// and ensure ResumeThread cancels the pending pause and resumes cleanly.
	if _, err := h.service.CancelThread(ctx, resumed.Thread.ID, resumed.Thread.ResourceVersion, "stop-again"); err != nil {
		t.Fatal(err)
	}
	pausedAgain, err := h.service.GetThread(ctx, resumed.Thread.ID)
	if err != nil || pausedAgain.State != domain.ThreadPaused {
		t.Fatalf("pausedAgain = %#v, %v", pausedAgain, err)
	}
	if err := h.store.Transact(ctx, func(tx ports.Transaction) error {
		c, err := tx.GetCapsule(ctx, h.capsule.ID)
		if err != nil {
			return err
		}
		prev := c.ResourceVersion
		c.DesiredState = domain.IntentPaused
		c.ResourceVersion++
		return tx.UpdateCapsule(ctx, c, prev)
	}); err != nil {
		t.Fatal(err)
	}

	resumedAgain, err := h.service.ResumeThread(ctx, pausedAgain.ID, pausedAgain.ResourceVersion, "wake-from-pausing")
	if err != nil {
		t.Fatalf("ResumeThread on Pausing Capsule: %v", err)
	}
	if resumedAgain.Thread.State != domain.ThreadActive {
		t.Fatalf("resumedAgain Thread state = %s, want active", resumedAgain.Thread.State)
	}
	awakeAgain, err := h.service.GetCapsule(ctx, h.capsule.ID)
	if err != nil || awakeAgain.State != domain.CapsuleReady || awakeAgain.DesiredState != domain.IntentReady {
		t.Fatalf("Capsule after wake-from-pausing = %#v, %v", awakeAgain, err)
	}
}

func TestSendThreadMessageWakesPausedCapsule(t *testing.T) {
	h := newRestartHarness(t)
	ctx := operatorContext()
	key, err := transcripts.NewInstallationKey("wake-send-key", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	structured := &structuredRuntime{}
	h.service.ConfigureThreads(structured, key)

	created, err := h.service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: h.capsule.ID, Harness: "mock", FirstMessage: "first",
		Start: true, IdempotencyKey: "create-wake-send",
	})
	if err != nil {
		t.Fatal(err)
	}
	currentCapsule, err := h.service.GetCapsule(ctx, h.capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.PauseCapsule(ctx, currentCapsule.ID, currentCapsule.ResourceVersion, "pause-active-thread"); err != nil {
		t.Fatal(err)
	}
	h.await(t, h.capsule.ID, func(c domain.Capsule) bool { return c.State == domain.CapsulePaused })

	sent, err := h.service.SendThreadMessage(
		ctx, created.Thread.ID, created.Thread.ResourceVersion, "wake and continue", "send-wake", "",
	)
	if err != nil {
		t.Fatalf("SendThreadMessage on Paused Capsule: %v", err)
	}
	if sent.MessageID == "" {
		t.Fatal("SendThreadMessage returned empty message ID")
	}
	awake, err := h.service.GetCapsule(ctx, h.capsule.ID)
	if err != nil || awake.State != domain.CapsuleReady || awake.DesiredState != domain.IntentReady {
		t.Fatalf("Capsule after SendThreadMessage = %#v, %v", awake, err)
	}
}
