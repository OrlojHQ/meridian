package agentsandbox

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/ports"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

func shutdownTime(t *testing.T, provider *Provider, id string) time.Time {
	t.Helper()
	sandbox, err := provider.sandboxes.Get(context.Background(), id, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sandbox.Spec.Lifecycle.ShutdownTime == nil {
		t.Fatal("Sandbox has no ShutdownTime")
	}
	return sandbox.Spec.Lifecycle.ShutdownTime.Time.UTC()
}

// A Sandbox created before idle lifetimes kept a pod-mTLS Secret whose
// certificates expire an hour after its first ShutdownTime. The Secret is
// immutable and reused, so extensions stop an hour before that expiry: the
// Sandbox is then deleted on time instead of living on unreachable.
func TestLegacyPodTLSSecretCapsLifetimeExtension(t *testing.T) {
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Second)
	current := created
	provider, _, core := testProviderWith(t, func(config *Config) {
		config.InCluster = true
		config.TTL = 24 * time.Hour
	})
	usePodTLSRuntime(t, provider, core)
	provider.now = func() time.Time { return current }
	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-legacy-tls"})
	if err != nil {
		t.Fatal(err)
	}
	firstShutdown := shutdownTime(t, provider, resource.ID)

	// Replace the material with what ADR 0065 generated: NotAfter is the
	// first ShutdownTime plus an hour.
	secrets := core.CoreV1().Secrets(provider.config.Namespace)
	secret, err := secrets.Get(ctx, podTLSSecretName(resource.ID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := capsuleproto.GeneratePodTLS(capsuleproto.PodTLSServerName(resource.ID), firstShutdown.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	secret.Data = legacy
	if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	provider.forgetLifetime(resource.ID)

	for _, step := range []time.Duration{6 * time.Hour, 20 * time.Hour, 23*time.Hour + 30*time.Minute} {
		current = created.Add(step)
		if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
			t.Fatalf("ExtendLifetime at +%s: %v", step, err)
		}
		if got := shutdownTime(t, provider, resource.ID); !got.Equal(firstShutdown) {
			t.Fatalf("ShutdownTime at +%s = %v, want the certificate cap %v", step, got, firstShutdown)
		}
	}
	if expiry, ok := provider.RuntimeExpiresAt(resource.ID); !ok || !expiry.Equal(firstShutdown) {
		t.Fatalf("RuntimeExpiresAt = %v, %v", expiry, ok)
	}

	// Resume is capped the same way.
	current = created.Add(23*time.Hour + 40*time.Minute)
	if _, err := provider.Pause(ctx, resource.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Resume(ctx, resource.ID); err != nil {
		t.Fatal(err)
	}
	if got := shutdownTime(t, provider, resource.ID); !got.Equal(firstShutdown) {
		t.Fatalf("Resume ShutdownTime = %v, want the certificate cap %v", got, firstShutdown)
	}
}

// A new pod-mTLS Sandbox has a certificate far beyond the TTL, so the cap
// does not shorten its extensions.
func TestNewPodTLSSandboxExtendsByTheFullTTL(t *testing.T) {
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Second)
	current := created
	provider, _, core := testProviderWith(t, func(config *Config) {
		config.InCluster = true
		config.TTL = 24 * time.Hour
	})
	usePodTLSRuntime(t, provider, core)
	provider.now = func() time.Time { return current }
	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-new-tls"})
	if err != nil {
		t.Fatal(err)
	}
	current = created.Add(20 * time.Hour)
	if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
		t.Fatal(err)
	}
	if got, want := shutdownTime(t, provider, resource.ID), current.Add(24*time.Hour); !got.Equal(want) {
		t.Fatalf("ShutdownTime = %v, want %v", got, want)
	}
}

// A Kubernetes API that fails or hangs costs one bounded attempt; later
// calls back off without touching the API, and background extensions
// never block their caller.
func TestExtendLifetimeFailsSafeWhenTheKubernetesAPIFails(t *testing.T) {
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Second)
	var current atomic.Int64
	current.Store(start.UnixNano())
	provider, agents, _ := testProviderWith(t, func(config *Config) {
		config.TTL = 24 * time.Hour
		config.OperationTimeout = 300 * time.Millisecond
	})
	provider.now = func() time.Time { return time.Unix(0, current.Load()).UTC() }
	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-api-down"})
	if err != nil {
		t.Fatal(err)
	}
	before := shutdownTime(t, provider, resource.ID)

	var gets atomic.Int32
	release := make(chan struct{})
	var hang, failing atomic.Bool
	failing.Store(true)
	agents.PrependReactor("get", "sandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
		if !failing.Load() {
			return false, nil, nil
		}
		gets.Add(1)
		if hang.Load() {
			<-release
		}
		return true, nil, apierrors.NewServiceUnavailable("API server unavailable")
	})

	current.Store(start.Add(time.Hour).UnixNano())
	began := time.Now()
	err = provider.ExtendLifetime(ctx, resource.ID)
	if err == nil {
		t.Fatal("ExtendLifetime succeeded against a failing API")
	}
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("failed extension took %s", elapsed)
	}
	attempts := gets.Load()
	if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
		t.Fatalf("call during backoff = %v, want nil", err)
	}
	if gets.Load() != attempts {
		t.Fatal("a call during the failure backoff reached the API")
	}

	// After the backoff the next attempt goes out again, in the background:
	// the caller returns at once even while the API hangs, and a second call
	// for the same Sandbox does not start another attempt.
	current.Store(start.Add(time.Hour + lifetimeFailureBackoff).UnixNano())
	hang.Store(true)
	began = time.Now()
	provider.extendLifetimeBestEffort(resource.ID)
	provider.extendLifetimeBestEffort(resource.ID)
	if err := provider.ExtendLifetime(ctx, resource.ID); err != nil {
		t.Fatalf("call during an in-flight extension = %v, want nil", err)
	}
	if elapsed := time.Since(began); elapsed > 100*time.Millisecond {
		t.Fatalf("background extension blocked its caller for %s", elapsed)
	}
	deadline := time.Now().Add(2 * time.Second)
	for gets.Load() == attempts && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	hang.Store(false)
	close(release)
	provider.lifetimeWG.Wait()
	if gets.Load() == attempts {
		t.Fatal("no background attempt after the backoff")
	}

	failing.Store(false)
	if got := shutdownTime(t, provider, resource.ID); !got.Equal(before) {
		t.Fatalf("failed extensions changed ShutdownTime from %v to %v", before, got)
	}
}

// Upgrading an idle Capsule's image restarts or rewrites its Sandbox but is
// not use, so it does not extend the idle lifetime.
func TestImageUpgradeDoesNotExtendTheIdleLifetime(t *testing.T) {
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Second)
	current := created
	provider, agents, _ := testProviderWith(t, func(config *Config) {
		config.TTL = 24 * time.Hour
	})
	provider.now = func() time.Time { return current }
	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-idle-upgrade"})
	if err != nil {
		t.Fatal(err)
	}
	before := shutdownTime(t, provider, resource.ID)
	if _, err := provider.Pause(ctx, resource.ID); err != nil {
		t.Fatal(err)
	}
	var lifecycleWrites atomic.Int32
	agents.PrependReactor("update", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		updated := action.(ktesting.UpdateAction).GetObject().(*sandboxv1beta1.Sandbox)
		if shutdown := updated.Spec.Lifecycle.ShutdownTime; shutdown != nil && !shutdown.Time.Equal(before) {
			lifecycleWrites.Add(1)
		}
		return false, nil, nil
	})
	current = created.Add(6 * time.Hour)
	if _, err := provider.UpgradeImage(ctx, ports.UpgradeCapsuleRequest{
		CapsuleID:      "cap-idle-upgrade",
		ResourceID:     resource.ID,
		ImageReference: "example.invalid/meridian@sha256:" + strings.Repeat("c", 64),
		Paused:         true,
	}); err != nil {
		t.Fatalf("UpgradeImage: %v", err)
	}
	if got := shutdownTime(t, provider, resource.ID); !got.Equal(before) || lifecycleWrites.Load() != 0 {
		t.Fatalf("idle upgrade moved ShutdownTime from %v to %v", before, got)
	}
}

// Recreating a Capsule via Start fresh reuses the deterministic Sandbox name
// with a new UID and a 365-day pod-mTLS Secret. A cached cert cap from the
// previous UID must not cap the new Sandbox, and transient Kubernetes errors
// when reading the Secret during extension are retried.
func TestRecreatedSandboxDoesNotInheritLegacyCertCapAndRetriesTransientSecretErrors(t *testing.T) {
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Second)
	current := created
	provider, agents, core := testProviderWith(t, func(config *Config) {
		config.InCluster = true
		config.TTL = 24 * time.Hour
	})
	usePodTLSRuntime(t, provider, core)
	provider.now = func() time.Time { return current }

	first, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "cap-recreate-uid"})
	if err != nil {
		t.Fatal(err)
	}
	firstShutdown := shutdownTime(t, provider, first.ID)
	secrets := core.CoreV1().Secrets(provider.config.Namespace)
	secret, err := secrets.Get(ctx, podTLSSecretName(first.ID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := capsuleproto.GeneratePodTLS(capsuleproto.PodTLSServerName(first.ID), firstShutdown.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	secret.Data = legacy
	if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	provider.forgetLifetime(first.ID)
	current = created.Add(6 * time.Hour)
	if err := provider.ExtendLifetime(ctx, first.ID); err != nil {
		t.Fatalf("ExtendLifetime on legacy Sandbox: %v", err)
	}
	if got := shutdownTime(t, provider, first.ID); !got.Equal(firstShutdown) {
		t.Fatalf("legacy ShutdownTime = %v, want %v", got, firstShutdown)
	}

	// Simulate the Sandbox being recreated with a new UID and a fresh 365-day
	// Secret while keeping the stale certNotAfter entry in memory (as if an
	// earlier lookup wrote it without a forgetLifetime in between).
	sb, err := provider.sandboxes.Get(ctx, first.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	newSandbox := sb.DeepCopy()
	newSandbox.UID = sb.UID + "-recreated"
	if err := agents.Tracker().Update(
		sandboxv1beta1.GroupVersion.WithResource("sandboxes"), newSandbox, provider.config.Namespace,
	); err != nil {
		t.Fatal(err)
	}
	freshMaterial, err := capsuleproto.GeneratePodTLS(capsuleproto.PodTLSServerName(first.ID), current.Add(podTLSCertLifetime))
	if err != nil {
		t.Fatal(err)
	}
	secret, err = secrets.Get(ctx, podTLSSecretName(first.ID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	secret.OwnerReferences[0].UID = newSandbox.UID
	secret.Data = freshMaterial
	if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Inject one transient 503 on the Secret lookup; ExtendLifetime must retry
	// it and extend the new Sandbox by the full TTL rather than keeping the
	// old UID's cap.
	var injected atomic.Bool
	core.PrependReactor("get", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		if injected.CompareAndSwap(false, true) {
			return true, nil, apierrors.NewServiceUnavailable("transient secret API error")
		}
		return false, nil, nil
	})
	current = created.Add(20 * time.Hour)
	if err := provider.ExtendLifetime(ctx, first.ID); err != nil {
		t.Fatalf("ExtendLifetime on recreated Sandbox: %v", err)
	}
	if !injected.Load() {
		t.Fatal("expected transient secret error reactor to run")
	}
	if got, want := shutdownTime(t, provider, first.ID), current.Add(24*time.Hour); !got.Equal(want) {
		t.Fatalf("recreated ShutdownTime = %v, want %v (must not inherit old UID cap)", got, want)
	}
}
