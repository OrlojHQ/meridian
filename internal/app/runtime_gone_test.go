package app_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	fake "github.com/OrlojHQ/meridian/internal/testutil/fakeprovider"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

// idleTTLProvider wraps fake.Provider with ports.RuntimeLifetime semantics so
// reconciler and service tests can exercise Agent Sandbox's idle TTL, active
// run extension, expiry display, and expired-runtime recovery.
type idleTTLProvider struct {
	*fake.Provider
	clock   *testClock
	idleTTL time.Duration

	mu          sync.Mutex
	expiresAt   map[string]time.Time
	extendCalls int
}

func newIdleTTLProvider(clock *testClock, ttl time.Duration) *idleTTLProvider {
	return &idleTTLProvider{
		Provider:  fake.New(fake.Options{}),
		clock:     clock,
		idleTTL:   ttl,
		expiresAt: make(map[string]time.Time),
	}
}

func (p *idleTTLProvider) Create(ctx context.Context, req ports.CreateCapsuleRequest) (ports.ProviderResource, error) {
	res, err := p.Provider.Create(ctx, req)
	if err == nil {
		p.mu.Lock()
		p.expiresAt[res.ID] = p.clock.Now().UTC().Add(p.idleTTL)
		p.mu.Unlock()
	}
	return res, err
}

func (p *idleTTLProvider) Resume(ctx context.Context, id string) (ports.ProviderResource, error) {
	res, err := p.Provider.Resume(ctx, id)
	if err == nil {
		p.mu.Lock()
		p.expiresAt[res.ID] = p.clock.Now().UTC().Add(p.idleTTL)
		p.mu.Unlock()
	}
	return res, err
}

func (p *idleTTLProvider) IdleTTL() time.Duration { return p.idleTTL }

func (p *idleTTLProvider) RuntimeExpiresAt(id string) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.expiresAt[id]
	return t, ok
}

func (p *idleTTLProvider) ExtendLifetime(_ context.Context, id string) error {
	if p.Provider.State(id) == ports.ProviderDeleted {
		return domain.ErrRuntimeDeleted
	}
	p.mu.Lock()
	p.extendCalls++
	p.expiresAt[id] = p.clock.Now().UTC().Add(p.idleTTL)
	p.mu.Unlock()
	return nil
}

func (p *idleTTLProvider) expireResource(id string) {
	p.Provider.Set(id, ports.ProviderDeleted, "")
	p.mu.Lock()
	delete(p.expiresAt, id)
	p.mu.Unlock()
}

func (p *idleTTLProvider) extensions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.extendCalls
}

func TestReconcilerDeletedResourceOnWakeGivesClearReasonAndStartFreshPath(t *testing.T) {
	ctx, cancel := context.WithCancel(operatorContext())
	defer cancel()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clock := &testClock{now: time.Date(2026, 12, 6, 11, 20, 20, 0, time.UTC)}
	ids := &testIDs{}
	provider := newIdleTTLProvider(clock, 24*time.Hour)
	reconciler := app.NewReconciler(store, provider, clock, ids)
	key, err := transcripts.NewInstallationKey("runtime-gone-test", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	structured := &structuredRuntime{}
	service := app.NewService(store, clock, ids, reconciler)
	service.ConfigureThreads(structured, key)
	service.ConfigureRuntimeLifetime(provider)
	reconciler.ConfigureRuntimeRecovery(service.FailStoppedRuntimeRuns)
	reconciler.ConfigureRuntimeGone(service.FailRemovedRuntimeRuns)
	reconciler.Start(ctx)
	defer reconciler.Close()

	project, err := service.CreateProject(ctx, "project", "proj-gone")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "capsule", "cap-gone")
	if err != nil {
		t.Fatal(err)
	}
	capsule = waitForCapsuleState(t, service, capsule.ID, domain.CapsuleReady)
	if capsule.ExpiresAt.IsZero() {
		t.Fatal("Ready Capsule missing ExpiresAt")
	}

	// Start a structured Thread and record a harness resume state.
	created, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsule.ID, Harness: "mock", FirstMessage: "initial prompt",
		Start: true, IdempotencyKey: "thread-gone",
	})
	if err != nil {
		t.Fatal(err)
	}
	setStructuredEvents(structured, structuredEvent(1, adapterproto.Frame{
		Type: adapterproto.KindStatus, Status: adapterproto.StatusIdle,
		ResumeState: "old-sandbox-resume-token", SessionID: "old-session",
	}))
	if err := service.SyncThread(ctx, created.Thread.ID); err != nil {
		t.Fatal(err)
	}
	syncedThread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelThread(ctx, syncedThread.ID, syncedThread.ResourceVersion, "stop-before-pause"); err != nil {
		t.Fatal(err)
	}
	pausedThread, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil || pausedThread.State != domain.ThreadPaused {
		t.Fatalf("pausedThread = %#v, %v", pausedThread, err)
	}

	// Pause the Capsule (sleeping).
	current, err := service.GetCapsule(ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.PauseCapsule(ctx, current.ID, current.ResourceVersion, "pause-before-expire"); err != nil {
		t.Fatal(err)
	}
	paused := waitForCapsuleState(t, service, capsule.ID, domain.CapsulePaused)
	if paused.ExpiresAt.IsZero() {
		t.Fatal("Paused Capsule missing ExpiresAt")
	}

	// Advance past 24h TTL and simulate the Agent Sandbox controller deleting the Sandbox.
	clock.mu.Lock()
	clock.now = clock.now.Add(25 * time.Hour)
	clock.mu.Unlock()
	provider.expireResource(paused.ProviderResourceID)

	// Waking the Capsule must NOT fail with the raw "provider resource ... is deleted" error.
	if _, err := service.ResumeCapsule(ctx, paused.ID, paused.ResourceVersion, "wake-expired"); err != nil {
		t.Fatal(err)
	}
	failed := waitForCapsuleState(t, service, capsule.ID, domain.CapsuleFailed)
	if !failed.IsRuntimeGone() {
		t.Fatalf("expected IsRuntimeGone()=true, got failure=%q", failed.Failure)
	}
	if strings.Contains(failed.Failure, "provider resource") {
		t.Fatalf("raw provider error leaked into failure: %q", failed.Failure)
	}
	want := "Capsule runtime expired after 24 idle hours; workspace was removed."
	if failed.Failure != want {
		t.Fatalf("failure = %q, want %q", failed.Failure, want)
	}
	if !failed.ExpiresAt.IsZero() {
		t.Fatalf("Failed Capsule should omit ExpiresAt, got %v", failed.ExpiresAt)
	}

	// One-click "Start fresh" (RetryCapsule) creates a new runtime for the SAME Capsule and SAME Thread.
	clock.mu.Lock()
	clock.now = clock.now.Add(time.Minute)
	clock.mu.Unlock()
	recreating, err := service.RetryCapsule(ctx, failed.ID, failed.ResourceVersion, "start-fresh")
	if err != nil {
		t.Fatalf("Start fresh (RetryCapsule) failed: %v", err)
	}
	if recreating.State != domain.CapsuleCreating || recreating.ProviderResourceID != "" || recreating.Failure != "" {
		t.Fatalf("recreating Capsule = %#v", recreating)
	}
	readyAgain := waitForCapsuleState(t, service, capsule.ID, domain.CapsuleReady)
	if readyAgain.ProviderResourceID == "" {
		t.Fatal("recreated Capsule has empty ProviderResourceID")
	}
	if provider.State(readyAgain.ProviderResourceID) != ports.ProviderReady {
		t.Fatalf("provider state after Start fresh = %s, want ready", provider.State(readyAgain.ProviderResourceID))
	}

	// Resuming the SAME Thread must start a fresh harness session (KindStart, NOT stale KindResume)
	// because the old workspace/home PVCs were deleted, while keeping the prior transcript intact.
	structured.mu.Lock()
	structured.startFrames = nil
	structured.mu.Unlock()
	threadBeforeResume, err := service.GetThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := service.ResumeThread(ctx, threadBeforeResume.ID, threadBeforeResume.ResourceVersion, "resume-after-fresh")
	if err != nil {
		t.Fatalf("ResumeThread on recreated runtime: %v", err)
	}
	if resumed.Thread.ID != created.Thread.ID {
		t.Fatalf("Thread ID changed: %s != %s", resumed.Thread.ID, created.Thread.ID)
	}
	structured.mu.Lock()
	startFrames := append([]adapterproto.Frame(nil), structured.startFrames...)
	structured.mu.Unlock()
	if len(startFrames) != 1 {
		t.Fatalf("structured starts = %d, want 1", len(startFrames))
	}
	if startFrames[0].Type != adapterproto.KindStart || startFrames[0].ResumeState != "" {
		t.Fatalf("recreated runtime sent frame type=%q resumeState=%q, want fresh KindStart",
			startFrames[0].Type, startFrames[0].ResumeState)
	}
}

func TestActiveRunNearExpiryGetsExtendedByRuntimeRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(operatorContext())
	defer cancel()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clock := &testClock{now: time.Date(2026, 12, 6, 11, 20, 20, 0, time.UTC)}
	ids := &testIDs{}
	provider := newIdleTTLProvider(clock, 24*time.Hour)
	reconciler := app.NewReconciler(store, provider, clock, ids)
	key, err := transcripts.NewInstallationKey("active-run-extend", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	structured := &structuredRuntime{}
	service := app.NewService(store, clock, ids, reconciler)
	service.ConfigureThreads(structured, key)
	service.ConfigureRuntimeLifetime(provider)
	reconciler.Start(ctx)
	defer reconciler.Close()

	project, err := service.CreateProject(ctx, "project", "proj-active")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "capsule", "cap-active")
	if err != nil {
		t.Fatal(err)
	}
	capsule = waitForCapsuleState(t, service, capsule.ID, domain.CapsuleReady)

	if _, err := service.CreateThread(ctx, app.CreateThreadInput{
		CapsuleID: capsule.ID, Harness: "mock", FirstMessage: "long running build",
		Start: true, IdempotencyKey: "thread-active",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate an active run approaching the 24h expiry (23h50m elapsed, only heartbeats).
	setStructuredEvents(structured, structuredEvent(1, adapterproto.Frame{Type: adapterproto.KindHeartbeat}))
	beforeRefresh, err := service.GetCapsule(ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	beforeActivity := beforeRefresh.LastActivityAt
	beforeExtensions := provider.extensions()
	clock.mu.Lock()
	clock.now = clock.now.Add(23*time.Hour + 50*time.Minute)
	refreshBase := clock.now
	clock.mu.Unlock()

	if err := service.RefreshLiveRuntime(asSystem(ctx)); err != nil {
		t.Fatalf("RefreshLiveRuntime: %v", err)
	}
	if provider.extensions() <= beforeExtensions {
		t.Fatalf("expected active run to extend provider lifetime; extensions=%d before=%d",
			provider.extensions(), beforeExtensions)
	}
	expiry, ok := provider.RuntimeExpiresAt(capsule.ProviderResourceID)
	if !ok {
		t.Fatal("missing provider expiry after extension")
	}
	minWantExpiry := refreshBase.UTC().Add(24 * time.Hour)
	if expiry.Before(minWantExpiry) || expiry.After(minWantExpiry.Add(time.Second)) {
		t.Fatalf("extended expiry = %v, want near %v", expiry, minWantExpiry)
	}
	// Heartbeat refresh must NOT have moved LastActivityAt (preserving idle-pause semantics).
	updated, err := service.GetCapsule(ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.LastActivityAt.Equal(beforeActivity) {
		t.Fatalf("heartbeat refresh moved LastActivityAt from %v to %v", beforeActivity, updated.LastActivityAt)
	}
	if !updated.ExpiresAt.Equal(expiry) {
		t.Fatalf("Capsule.ExpiresAt = %v, want %v", updated.ExpiresAt, expiry)
	}
}
