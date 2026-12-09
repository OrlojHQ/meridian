package agentsandbox

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktesting "k8s.io/client-go/testing"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

func TestIdleLifetimeCreatePauseResumeAndActivity(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 7, 11, 20, 20, 0, time.UTC)
	provider, agents, _ := testProviderWith(t, func(config *Config) {
		config.TTL = 24 * time.Hour
	})
	provider.now = func() time.Time { return current }

	// 1. Create sets ShutdownTime = now + TTL with ShutdownPolicyDelete.
	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-idle-ttl"})
	if err != nil {
		t.Fatal(err)
	}
	getSandbox := func() *sandboxv1beta1.Sandbox {
		t.Helper()
		sb, err := provider.sandboxes.Get(ctx, resource.ID, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}
	sb := getSandbox()
	if sb.Spec.Lifecycle.ShutdownTime == nil || !sb.Spec.Lifecycle.ShutdownTime.Time.Equal(current.Add(24*time.Hour)) {
		t.Fatalf("create ShutdownTime = %v, want %v", sb.Spec.Lifecycle.ShutdownTime, current.Add(24*time.Hour))
	}
	if sb.Spec.Lifecycle.ShutdownPolicy == nil || *sb.Spec.Lifecycle.ShutdownPolicy != sandboxv1beta1.ShutdownPolicyDelete {
		t.Fatalf("create ShutdownPolicy = %v, want Delete", sb.Spec.Lifecycle.ShutdownPolicy)
	}
	if expiry, ok := provider.RuntimeExpiresAt(resource.ID); !ok || !expiry.Equal(current.Add(24*time.Hour)) {
		t.Fatalf("RuntimeExpiresAt after create = %v, %v", expiry, ok)
	}

	// 2. Pause does NOT extend ShutdownTime.
	createdExpiry := sb.Spec.Lifecycle.ShutdownTime.Time
	current = current.Add(2 * time.Hour)
	if _, err := provider.Pause(ctx, resource.ID); err != nil {
		t.Fatal(err)
	}
	sb = getSandbox()
	if !sb.Spec.Lifecycle.ShutdownTime.Time.Equal(createdExpiry) {
		t.Fatalf("Pause moved ShutdownTime from %v to %v", createdExpiry, sb.Spec.Lifecycle.ShutdownTime.Time)
	}

	// 3. Resume pushes ShutdownTime forward to now + TTL, retrying 409 conflicts.
	var conflictInjected atomic.Bool
	agents.PrependReactor("update", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if conflictInjected.CompareAndSwap(false, true) {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: sandboxv1beta1.GroupVersion.Group, Resource: "sandboxes"},
				resource.ID,
				errors.New("stale resourceVersion"),
			)
		}
		return false, nil, nil
	})
	current = current.Add(6 * time.Hour)
	if _, err := provider.Resume(ctx, resource.ID); err != nil {
		t.Fatalf("Resume under conflict: %v", err)
	}
	if !conflictInjected.Load() {
		t.Fatal("expected conflict reactor to run")
	}
	sb = getSandbox()
	wantResumeExpiry := current.Add(24 * time.Hour)
	if !sb.Spec.Lifecycle.ShutdownTime.Time.Equal(wantResumeExpiry) {
		t.Fatalf("Resume ShutdownTime = %v, want %v", sb.Spec.Lifecycle.ShutdownTime.Time, wantResumeExpiry)
	}
	if sb.Spec.Lifecycle.ShutdownPolicy == nil || *sb.Spec.Lifecycle.ShutdownPolicy != sandboxv1beta1.ShutdownPolicyDelete {
		t.Fatalf("Resume ShutdownPolicy = %v, want Delete", sb.Spec.Lifecycle.ShutdownPolicy)
	}

	// 4. Activity (StartStructured / SendStructured) moves ShutdownTime forward
	// once past throttle, in the background.
	current = current.Add(10 * time.Minute)
	if _, err := provider.StartStructured(ctx, ports.RuntimeStructuredStartRequest{
		RunID:      "structured-run",
		ResourceID: resource.ID,
		Harness:    "mock",
		Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindStart,
			ID: "start-1", SessionID: "thread-1",
		},
	}); err != nil {
		t.Fatalf("StartStructured: %v", err)
	}
	provider.lifetimeWG.Wait()
	sb = getSandbox()
	wantStartExpiry := current.Add(24 * time.Hour)
	if !sb.Spec.Lifecycle.ShutdownTime.Time.Equal(wantStartExpiry) {
		t.Fatalf("StartStructured ShutdownTime = %v, want %v", sb.Spec.Lifecycle.ShutdownTime.Time, wantStartExpiry)
	}

	current = current.Add(6 * time.Minute)
	if err := provider.SendStructured(ctx, ports.RuntimeStructuredSendRequest{
		ResourceID: resource.ID,
		RunID:      "structured-run",
		Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
			ID: "msg-1", SessionID: "thread-1", Role: adapterproto.RoleUser, Content: "hi",
		},
	}); err != nil {
		t.Fatalf("SendStructured: %v", err)
	}
	provider.lifetimeWG.Wait()
	sb = getSandbox()
	if !sb.Spec.Lifecycle.ShutdownTime.Time.Equal(current.Add(24 * time.Hour)) {
		t.Fatalf("SendStructured ShutdownTime = %v, want %v", sb.Spec.Lifecycle.ShutdownTime.Time, current.Add(24*time.Hour))
	}
}

func TestExtendLifetimeThrottlesAndBypassesNearExpiry(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	provider, agents, _ := testProviderWith(t, func(config *Config) {
		config.TTL = 24 * time.Hour
	})
	provider.now = func() time.Time { return current }

	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-throttle"})
	if err != nil {
		t.Fatal(err)
	}

	var updates atomic.Int32
	agents.PrependReactor("update", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		updates.Add(1)
		return false, nil, nil
	})

	// Within the 5-minute throttle window: repeated heartbeats issue zero updates.
	for _, step := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		current = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC).Add(step)
		if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
			t.Fatalf("ExtendLifetime at +%s: %v", step, err)
		}
	}
	if got := updates.Load(); got != 0 {
		t.Fatalf("updates within throttle window = %d, want 0", got)
	}

	// Once throttle elapses (5m): exactly one update extends ShutdownTime.
	current = time.Date(2026, 12, 7, 12, 5, 0, 0, time.UTC)
	if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
		t.Fatalf("ExtendLifetime at +5m: %v", err)
	}
	if got := updates.Load(); got != 1 {
		t.Fatalf("updates after throttle = %d, want 1", got)
	}
	sb, err := provider.sandboxes.Get(ctx, resource.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !sb.Spec.Lifecycle.ShutdownTime.Time.Equal(current.Add(24 * time.Hour)) {
		t.Fatalf("extended ShutdownTime = %v, want %v", sb.Spec.Lifecycle.ShutdownTime.Time, current.Add(24*time.Hour))
	}

	// Immediate follow-up call is throttled again.
	current = current.Add(time.Minute)
	if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
		t.Fatalf("throttled follow-up: %v", err)
	}
	if got := updates.Load(); got != 1 {
		t.Fatalf("updates after throttled follow-up = %d, want 1", got)
	}

	// Near-expiry override: simulate a Sandbox whose ShutdownTime is 3m away
	// even though lastExtended was 1m ago. ExtendLifetime must extend immediately.
	nearExpiry := current.Add(3 * time.Minute)
	provider.recordKnownExpiry(resource.ID, nearExpiry)
	sbCopy := sb.DeepCopy()
	sbCopy.Spec.Lifecycle.ShutdownTime = &metav1.Time{Time: nearExpiry}
	if err := agents.Tracker().Update(
		sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sbCopy, provider.config.Namespace,
	); err != nil {
		t.Fatal(err)
	}
	if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
		t.Fatalf("near-expiry ExtendLifetime: %v", err)
	}
	if got := updates.Load(); got != 2 {
		t.Fatalf("updates after near-expiry override = %d, want 2", got)
	}
	sb, err = provider.sandboxes.Get(ctx, resource.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !sb.Spec.Lifecycle.ShutdownTime.Time.Equal(current.Add(24 * time.Hour)) {
		t.Fatalf("near-expiry extended ShutdownTime = %v, want %v", sb.Spec.Lifecycle.ShutdownTime.Time, current.Add(24*time.Hour))
	}
}

func TestExpiredOrDeletedSandboxReturnsErrRuntimeDeletedAndRecreatesCleanly(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	provider, agents, _ := testProviderWith(t, func(config *Config) {
		config.TTL = 24 * time.Hour
	})
	provider.now = func() time.Time { return current }

	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-expired"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate the upstream controller marking the Sandbox Expired before GC removes it.
	sb, err := provider.sandboxes.Get(ctx, resource.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	expired := sb.DeepCopy()
	expired.Status.Conditions = []metav1.Condition{{
		Type:   string(sandboxv1beta1.SandboxConditionReady),
		Status: metav1.ConditionFalse,
		Reason: sandboxv1beta1.SandboxReasonExpired,
	}}
	if err := agents.Tracker().Update(
		sandboxv1beta1.GroupVersion.WithResource("sandboxes"), expired, provider.config.Namespace,
	); err != nil {
		t.Fatal(err)
	}

	current = current.Add(25 * time.Hour)
	if err := provider.ExtendLifetime(ctx, resource.ID); !errors.Is(err, domain.ErrRuntimeDeleted) {
		t.Fatalf("ExtendLifetime on expired Sandbox = %v, want ErrRuntimeDeleted", err)
	}
	if _, err := provider.GitStatus(ctx, resource.ID); !errors.Is(err, domain.ErrRuntimeDeleted) {
		t.Fatalf("GitStatus on expired Sandbox = %v, want ErrRuntimeDeleted", err)
	}
	if _, err := provider.Resume(ctx, resource.ID); !errors.Is(err, domain.ErrRuntimeDeleted) {
		t.Fatalf("Resume on expired Sandbox = %v, want ErrRuntimeDeleted", err)
	}

	// Creating again for the same Capsule deletes the expired Sandbox and allocates a fresh one.
	recreated, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-expired"})
	if err != nil {
		t.Fatalf("recreate after expiry: %v", err)
	}
	if recreated.State != ports.ProviderReady {
		t.Fatalf("recreated state = %s, want ready", recreated.State)
	}
	fresh, err := provider.sandboxes.Get(ctx, recreated.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !fresh.Spec.Lifecycle.ShutdownTime.Time.Equal(current.Add(24 * time.Hour)) {
		t.Fatalf("recreated ShutdownTime = %v, want %v", fresh.Spec.Lifecycle.ShutdownTime.Time, current.Add(24*time.Hour))
	}

	// Simulate the controller deleting the Sandbox completely.
	if err := agents.Tracker().Delete(
		sandboxv1beta1.GroupVersion.WithResource("sandboxes"), provider.config.Namespace, recreated.ID,
	); err != nil {
		t.Fatal(err)
	}
	current = current.Add(25 * time.Hour)
	if err := provider.ExtendLifetime(ctx, recreated.ID); !errors.Is(err, domain.ErrRuntimeDeleted) {
		t.Fatalf("ExtendLifetime on deleted Sandbox = %v, want ErrRuntimeDeleted", err)
	}
	if _, err := provider.GitStatus(ctx, recreated.ID); !errors.Is(err, domain.ErrRuntimeDeleted) {
		t.Fatalf("GitStatus on deleted Sandbox = %v, want ErrRuntimeDeleted", err)
	}
}

// A Suspended (Paused) Sandbox that the controller marks Expired before GC
// removes it must be reported as ProviderDeleted, refused by Resume without
// extending it, and replaced by Create. If a Sandbox disappears or expires
// while Resume is waiting for readiness, waitForState must fail fast with
// ErrRuntimeDeleted instead of spinning until timeout.
func TestExpiredSuspendedSandboxAndMidWaitDeletionReturnErrRuntimeDeleted(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	provider, agents, _ := testProviderWith(t, func(config *Config) {
		config.TTL = 24 * time.Hour
		config.OperationTimeout = 30 * time.Second
	})
	provider.now = func() time.Time { return current }

	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-suspended-expired"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Pause(ctx, resource.ID); err != nil {
		t.Fatal(err)
	}
	sb, err := provider.sandboxes.Get(ctx, resource.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	expired := sb.DeepCopy()
	expired.Generation = 2
	expired.Status.Conditions = []metav1.Condition{
		{
			Type:               string(sandboxv1beta1.SandboxConditionSuspended),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 2,
		},
		{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			Reason:             sandboxv1beta1.SandboxReasonExpired,
			ObservedGeneration: 1,
		},
	}
	if err := agents.Tracker().Update(
		sandboxv1beta1.GroupVersion.WithResource("sandboxes"), expired, provider.config.Namespace,
	); err != nil {
		t.Fatal(err)
	}

	got, err := provider.Get(ctx, resource.ID)
	if err != nil || got.State != ports.ProviderDeleted {
		t.Fatalf("Get on expired suspended Sandbox = %+v, %v; want ProviderDeleted", got, err)
	}
	current = current.Add(25 * time.Hour)
	if _, err := provider.Resume(ctx, resource.ID); !errors.Is(err, domain.ErrRuntimeDeleted) {
		t.Fatalf("Resume on expired suspended Sandbox = %v, want ErrRuntimeDeleted", err)
	}
	recreated, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-suspended-expired"})
	if err != nil || recreated.State != ports.ProviderReady {
		t.Fatalf("Create after expired suspended Sandbox = %+v, %v; want ProviderReady", recreated, err)
	}

	// Mid-wait deletion: after Resume updates OperatingMode, the Sandbox is
	// deleted while waitForStateHook polls for Ready. It must fail fast with
	// ErrRuntimeDeleted rather than retrying NotFound until OperationTimeout.
	if _, err := provider.Pause(ctx, recreated.ID); err != nil {
		t.Fatal(err)
	}
	var updatedOnce atomic.Bool
	agents.PrependReactor("update", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if updatedOnce.CompareAndSwap(false, true) {
			return false, nil, nil
		}
		return false, nil, nil
	})
	var deletedMidWait atomic.Bool
	agents.PrependReactor("get", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if updatedOnce.Load() && deletedMidWait.CompareAndSwap(false, true) {
			_ = agents.Tracker().Delete(
				sandboxv1beta1.GroupVersion.WithResource("sandboxes"), provider.config.Namespace, recreated.ID,
			)
		}
		return false, nil, nil
	})
	began := time.Now()
	if _, err := provider.Resume(ctx, recreated.ID); !errors.Is(err, domain.ErrRuntimeDeleted) {
		t.Fatalf("Resume when Sandbox deleted mid-wait = %v, want ErrRuntimeDeleted", err)
	}
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("mid-wait deletion took %s, want fast fail", elapsed)
	}
}
