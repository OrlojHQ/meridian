package app_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func setClock(clock *testClock, at time.Time) {
	clock.mu.Lock()
	clock.now = at
	clock.mu.Unlock()
}

func insertRun(t *testing.T, f runtimeGoneFixture, capsuleID domain.CapsuleID, id domain.RunID, state domain.RunState) {
	t.Helper()
	now := f.clock.Now().UTC()
	if err := f.store.Transact(asSystem(f.ctx), func(tx ports.Transaction) error {
		return tx.InsertRun(f.ctx, domain.Run{
			ID: id, CapsuleID: capsuleID, Harness: "mock", State: state,
			CreatedAt: now, StartedAt: now, UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
}

// The active-run heartbeat extends the runtime of every Capsule with a
// started Run, past the live refresh's batch of 100, without moving
// LastActivityAt. Idle Capsules and Capsules with only queued Runs are not
// extended.
func TestActiveRunHeartbeatExtendsEveryActiveCapsule(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	provider := newIdleTTLProvider(clock, 24*time.Hour)
	f := newRuntimeGoneFixture(t, provider)
	provider.clock = f.clock
	project, err := f.service.CreateProject(f.ctx, "project", "project-heartbeat")
	if err != nil {
		t.Fatal(err)
	}
	const active = 105
	var capsules []domain.Capsule
	for index := range active + 2 {
		capsule, err := f.service.CreateCapsule(f.ctx, project.ID, fmt.Sprintf("c%03d", index), fmt.Sprintf("capsule-%03d", index))
		if err != nil {
			t.Fatal(err)
		}
		capsules = append(capsules, capsule)
	}
	for index := range capsules {
		capsules[index] = waitForCapsuleState(t, f.service, capsules[index].ID, domain.CapsuleReady)
	}
	for index, capsule := range capsules[:active] {
		insertRun(t, f, capsule.ID, domain.RunID(fmt.Sprintf("run-%03d", index)), domain.RunRunning)
	}
	queued := capsules[active]
	idle := capsules[active+1]
	insertRun(t, f, queued.ID, "run-queued", domain.RunQueued)

	beat := f.clock.Now().Add(23*time.Hour + 50*time.Minute)
	setClock(f.clock, beat)
	if err := f.service.ExtendActiveRunLifetimes(asSystem(f.ctx)); err != nil {
		t.Fatal(err)
	}
	f.service.WaitRuntimeLifetimeExtensions()
	want := beat.Add(24 * time.Hour)
	for _, capsule := range capsules[:active] {
		expiry, _ := provider.RuntimeExpiresAt(capsule.ProviderResourceID)
		if expiry.Before(want) {
			t.Fatalf("active Capsule %s expires %v, want %v", capsule.Name, expiry, want)
		}
		current, err := f.service.GetCapsule(f.ctx, capsule.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !current.LastActivityAt.Equal(capsule.LastActivityAt) {
			t.Fatalf("heartbeat moved LastActivityAt of %s", capsule.Name)
		}
		if !current.ExpiresAt.Equal(expiry) {
			t.Fatalf("Capsule.ExpiresAt = %v, want %v", current.ExpiresAt, expiry)
		}
	}
	for _, capsule := range []domain.Capsule{queued, idle} {
		if expiry, _ := provider.RuntimeExpiresAt(capsule.ProviderResourceID); !expiry.Before(want) {
			t.Fatalf("Capsule %s without a started Run was extended to %v", capsule.Name, expiry)
		}
	}
	if err := f.service.ExtendActiveRunLifetimes(operatorContext()); err == nil {
		t.Fatal("an operator ran the system heartbeat")
	}
}

// A heartbeat that finds the runtime gone hands the Capsule to the
// reconciler, which fails it as runtime_gone and fails its Run.
func TestActiveRunHeartbeatReportsAGoneRuntime(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	provider := newIdleTTLProvider(clock, 24*time.Hour)
	f := newRuntimeGoneFixture(t, provider)
	provider.clock = f.clock
	capsule := f.readyCapsule(t, "heartbeat-gone")
	insertRun(t, f, capsule.ID, "run-gone", domain.RunRunning)
	provider.expireResource(capsule.ProviderResourceID)
	if err := f.service.ExtendActiveRunLifetimes(asSystem(f.ctx)); err != nil {
		t.Fatal(err)
	}
	f.service.WaitRuntimeLifetimeExtensions()
	gone := waitForRuntimeGone(t, f.service, capsule.ID)
	if gone.Failure != domain.RuntimeGoneMessage(24*time.Hour) {
		t.Fatalf("failure = %q", gone.Failure)
	}
	run, err := f.service.GetRunStored(f.ctx, "run-gone")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != domain.RunFailed || run.Failure != domain.RuntimeGoneRunFailure(24*time.Hour) {
		t.Fatalf("Run = %s %q", run.State, run.Failure)
	}
}

// Activity extends the runtime in the background: a provider API that hangs
// or fails never delays or fails the request, a second request while one
// extension runs does not start another, and repeated activity is
// throttled by the provider.
func TestRuntimeLifetimeExtensionNeverBlocksActivity(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	provider := newIdleTTLProvider(clock, 24*time.Hour)
	f := newRuntimeGoneFixture(t, provider)
	provider.clock = f.clock
	capsule := f.readyCapsule(t, "slow-api")

	release := make(chan struct{})
	provider.setExtendHook(func(string) error {
		<-release
		return nil
	})
	calls := provider.calls()
	began := time.Now()
	for range 3 {
		if err := f.service.TouchCapsuleActivity(f.ctx, capsule.ID); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Fatalf("activity waited %s on a hung provider API", elapsed)
	}
	close(release)
	f.service.WaitRuntimeLifetimeExtensions()
	if got := provider.calls() - calls; got != 1 {
		t.Fatalf("extensions started while one was in flight: %d calls, want 1", got)
	}

	provider.setExtendHook(func(string) error { return errors.New("API server unavailable") })
	setClock(f.clock, f.clock.Now().Add(time.Minute))
	if err := f.service.TouchCapsuleActivity(f.ctx, capsule.ID); err != nil {
		t.Fatalf("activity failed with the provider API: %v", err)
	}
	f.service.WaitRuntimeLifetimeExtensions()
	current, err := f.service.GetCapsule(f.ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != domain.CapsuleReady || current.Failure != "" {
		t.Fatalf("a failed extension changed the Capsule: %+v", current)
	}

	provider.setExtendHook(nil)
	writes := provider.extensions()
	for range 5 {
		setClock(f.clock, f.clock.Now().Add(time.Minute))
		if err := f.service.TouchCapsuleActivity(f.ctx, capsule.ID); err != nil {
			t.Fatal(err)
		}
		f.service.WaitRuntimeLifetimeExtensions()
	}
	if got := provider.extensions() - writes; got != 0 {
		t.Fatalf("activity within the throttle window wrote %d extensions", got)
	}
	setClock(f.clock, f.clock.Now().Add(7*time.Hour))
	if err := f.service.TouchCapsuleActivity(f.ctx, capsule.ID); err != nil {
		t.Fatal(err)
	}
	f.service.WaitRuntimeLifetimeExtensions()
	if got := provider.extensions() - writes; got != 1 {
		t.Fatalf("activity after the throttle window wrote %d extensions, want 1", got)
	}
}
