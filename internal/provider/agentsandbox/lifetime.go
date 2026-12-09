package agentsandbox

import (
	"context"
	"errors"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

const (
	// lifetimeExtendTimeout bounds one extension. A slow or unavailable
	// Kubernetes API delays only the extension, never the caller's work.
	lifetimeExtendTimeout = 10 * time.Second
	// lifetimeFailureBackoff spaces attempts after a failed extension;
	// lifetimeNearExpiryBackoff replaces it once the Sandbox nears expiry.
	lifetimeFailureBackoff    = 30 * time.Second
	lifetimeNearExpiryBackoff = 5 * time.Second
	// podTLSExpiryMargin keeps ShutdownTime this far before the pod-mTLS
	// certificate expires (ADR 0079). The Secret is immutable and is never
	// rotated, so a Sandbox outliving its certificate would stay alive while
	// every handshake failed.
	podTLSExpiryMargin = time.Hour
)

// sandboxLifetime is what the provider remembers about one Sandbox's idle
// lifetime. It is in memory only; a restart starts empty.
type sandboxLifetime struct {
	// extendedAt is when ShutdownTime was last written or confirmed.
	extendedAt time.Time
	// expiry is the last ShutdownTime observed or written.
	expiry   time.Time
	failedAt time.Time
	inFlight bool
	// capped is set when the last extension stopped at the certificate
	// limit; moving closer to expiry then cannot move ShutdownTime further.
	capped bool
	// certNotAfter is the earliest pod-mTLS certificate expiry for certUID.
	// The Secret is immutable per Sandbox UID, so it is read at most once
	// per Sandbox instance and never bleeds across a Start fresh recreation.
	certUID      types.UID
	certNotAfter time.Time
	certChecked  bool
}

// IdleTTL reports the configured idle lifetime before the Agent Sandbox
// controller deletes an inactive Sandbox and its workspace and home PVCs.
func (p *Provider) IdleTTL() time.Duration {
	return p.config.TTL
}

// RuntimeExpiresAt returns the last observed or written ShutdownTime for id.
func (p *Provider) RuntimeExpiresAt(id string) (time.Time, bool) {
	p.lifetimeMu.Lock()
	defer p.lifetimeMu.Unlock()
	state := p.lifetimes[id]
	if state == nil || state.expiry.IsZero() {
		return time.Time{}, false
	}
	return state.expiry, true
}

// ExtendLifetime pushes the Sandbox's ShutdownTime forward to now + TTL,
// keeping ShutdownPolicyDelete. It never moves ShutdownTime earlier and never
// past the pod-mTLS certificate expiry minus podTLSExpiryMargin. Calls for
// the same Sandbox are single-flight: a call made while another extension
// runs returns at once. Calls are throttled unless the Sandbox nears expiry,
// and back off after a failure. One attempt takes at most
// lifetimeExtendTimeout. ErrRuntimeDeleted means the Sandbox is gone.
func (p *Provider) ExtendLifetime(ctx context.Context, id string) error {
	if !p.validResourceID(id) {
		return domain.ErrNotFound
	}
	state := p.beginExtension(id)
	if state == nil {
		return nil
	}
	return p.finishExtension(ctx, id, state)
}

// finishExtension runs an extension beginExtension claimed and releases it.
func (p *Provider) finishExtension(ctx context.Context, id string, claimed *sandboxLifetime) error {
	err := p.extendLifetime(ctx, id)
	p.lifetimeMu.Lock()
	if p.lifetimes[id] == claimed {
		claimed.inFlight = false
		if err != nil {
			claimed.failedAt = p.clockNow()
		} else {
			claimed.failedAt = time.Time{}
		}
	}
	p.lifetimeMu.Unlock()
	return err
}

// extendLifetimeBestEffort extends in the background after runtime use, so
// the caller never waits on the Kubernetes API. Nothing starts when no
// extension is due.
func (p *Provider) extendLifetimeBestEffort(id string) {
	if !p.validResourceID(id) {
		return
	}
	state := p.beginExtension(id)
	if state == nil {
		return
	}
	p.lifetimeWG.Add(1)
	go func() {
		defer p.lifetimeWG.Done()
		_ = p.finishExtension(context.Background(), id, state)
	}()
}

func (p *Provider) beginExtension(id string) *sandboxLifetime {
	p.lifetimeMu.Lock()
	defer p.lifetimeMu.Unlock()
	state := p.lifetimeLocked(id)
	if !p.extensionDueLocked(state, p.clockNow()) {
		return nil
	}
	state.inFlight = true
	return state
}

func (p *Provider) extensionDueLocked(state *sandboxLifetime, now time.Time) bool {
	if state.inFlight {
		return false
	}
	near := !state.capped && !state.expiry.IsZero() && state.expiry.Sub(now) <= p.extendLead()
	if !state.failedAt.IsZero() && !now.Before(state.failedAt) {
		backoff := lifetimeFailureBackoff
		if near {
			backoff = lifetimeNearExpiryBackoff
		}
		if now.Sub(state.failedAt) < backoff {
			return false
		}
	}
	if state.extendedAt.IsZero() || near || now.Before(state.extendedAt) {
		return true
	}
	return now.Sub(state.extendedAt) >= p.extendThrottle()
}

func (p *Provider) extendLifetime(ctx context.Context, id string) error {
	timeout := min(p.config.OperationTimeout, lifetimeExtendTimeout)
	if timeout <= 0 {
		timeout = lifetimeExtendTimeout
	}
	opctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return wait.ExponentialBackoffWithContext(opctx, wait.Backoff{
		Duration: 50 * time.Millisecond, Factor: 1.5, Steps: 8, Cap: time.Second,
	}, func(ctx context.Context) (bool, error) {
		sandbox, err := p.sandboxes.Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				p.invalidatePodClient(id)
				p.forgetLifetime(id)
				return false, domain.ErrRuntimeDeleted
			}
			if retryableKubernetesError(err) {
				return false, nil
			}
			return false, mapKubernetesError("get Sandbox for lifetime extension", err)
		}
		capsuleID, err := p.verifySandboxIdentity(sandbox, "")
		if err != nil {
			return false, err
		}
		if state, stateErr := sandboxState(sandbox); stateErr == nil && state == ports.ProviderDeleted {
			p.invalidatePodClient(id)
			p.forgetLifetime(id)
			return false, domain.ErrRuntimeDeleted
		}
		now := p.clockNow()
		lifetime, err := p.lifetimeTarget(ctx, sandbox, domain.CapsuleID(capsuleID), now)
		if err != nil {
			if retryableLifetimeTargetError(err) {
				return false, nil
			}
			return false, err
		}
		if !lifetime.needsUpdate(sandbox) {
			if sandbox.Spec.Lifecycle.ShutdownTime != nil {
				p.recordLifetime(id, now, sandbox.Spec.Lifecycle.ShutdownTime.Time, lifetime.capped)
			}
			return true, nil
		}
		updated := sandbox.DeepCopy()
		lifetime.apply(updated)
		_, err = p.sandboxes.Update(ctx, updated, metav1.UpdateOptions{})
		if retryableKubernetesError(err) {
			return false, nil
		}
		if err != nil {
			return false, mapKubernetesError("extend Sandbox lifetime", err)
		}
		p.recordLifetime(id, now, updated.Spec.Lifecycle.ShutdownTime.Time, lifetime.capped)
		return true, nil
	})
}

// lifetimeTarget is the ShutdownTime an extension aims for.
type lifetimeTarget struct {
	shutdown time.Time
	// capped is set when the certificate limit, not the TTL, set shutdown.
	capped bool
}

// needsUpdate reports whether the Sandbox's lifecycle must be written:
// ShutdownTime is missing or earlier than the target, or the policy is not
// Delete.
func (t lifetimeTarget) needsUpdate(sandbox *sandboxv1beta1.Sandbox) bool {
	lifecycle := sandbox.Spec.Lifecycle
	return lifecycle.ShutdownTime == nil || lifecycle.ShutdownTime.Time.Before(t.shutdown) ||
		lifecycle.ShutdownPolicy == nil || *lifecycle.ShutdownPolicy != sandboxv1beta1.ShutdownPolicyDelete
}

// apply writes the target into sandbox, never moving ShutdownTime earlier.
func (t lifetimeTarget) apply(sandbox *sandboxv1beta1.Sandbox) {
	shutdown := t.shutdown
	if current := sandbox.Spec.Lifecycle.ShutdownTime; current != nil && current.Time.After(shutdown) {
		shutdown = current.Time
	}
	value := metav1.NewTime(shutdown)
	policy := sandboxv1beta1.ShutdownPolicyDelete
	sandbox.Spec.Lifecycle.ShutdownTime = &value
	sandbox.Spec.Lifecycle.ShutdownPolicy = &policy
}

// lifetimeTarget is now + TTL, capped at the pod-mTLS certificate expiry
// minus podTLSExpiryMargin. Sandboxes created before idle lifetimes have
// certificates that expire an hour after their first ShutdownTime; the cap
// keeps such a Sandbox from being extended past the point where it can no
// longer be reached.
func (p *Provider) lifetimeTarget(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
	now time.Time,
) (lifetimeTarget, error) {
	target := lifetimeTarget{shutdown: now.Add(p.config.TTL)}
	notAfter, err := p.podTLSNotAfter(ctx, sandbox, capsuleID)
	if err != nil {
		return lifetimeTarget{}, err
	}
	if !notAfter.IsZero() {
		if limit := notAfter.Add(-podTLSExpiryMargin); target.shutdown.After(limit) {
			target = lifetimeTarget{shutdown: limit, capped: true}
		}
	}
	return target, nil
}

// podTLSNotAfter returns the earliest expiry of the Sandbox's pod-mTLS
// certificates, or zero for a port-forward Sandbox or one whose Secret does
// not exist yet.
func (p *Provider) podTLSNotAfter(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
) (time.Time, error) {
	p.lifetimeMu.Lock()
	state := p.lifetimeLocked(sandbox.Name)
	if state.certChecked && state.certUID == sandbox.UID {
		notAfter := state.certNotAfter
		p.lifetimeMu.Unlock()
		return notAfter, nil
	}
	p.lifetimeMu.Unlock()
	transport, err := sandboxTransport(sandbox)
	if err != nil {
		return time.Time{}, err
	}
	var notAfter time.Time
	if transport == transportPodMTLS {
		secret, err := p.podTLSSecret(ctx, sandbox, capsuleID)
		if apierrors.IsNotFound(err) {
			return time.Time{}, nil
		}
		if err != nil {
			return time.Time{}, err
		}
		if notAfter, err = capsuleproto.PodTLSEarliestNotAfter(secret.Data); err != nil {
			return time.Time{}, errors.Join(domain.ErrCorrupt, err)
		}
	}
	p.lifetimeMu.Lock()
	if current := p.lifetimes[sandbox.Name]; current == state {
		current.certUID = sandbox.UID
		current.certNotAfter = notAfter
		current.certChecked = true
	}
	p.lifetimeMu.Unlock()
	return notAfter, nil
}

func retryableLifetimeTargetError(err error) bool {
	return !errors.Is(err, domain.ErrCorrupt) &&
		!errors.Is(err, domain.ErrConflict) &&
		!errors.Is(err, domain.ErrInvalid) &&
		retryableKubernetesError(err)
}

func (p *Provider) clockNow() time.Time {
	if p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

func (p *Provider) extendThrottle() time.Duration {
	throttle := p.throttle
	if throttle <= 0 {
		throttle = defaultLifetimeThrottle
	}
	if quarter := p.config.TTL / 4; quarter > 0 && quarter < throttle {
		throttle = quarter
	}
	return throttle
}

func (p *Provider) extendLead() time.Duration {
	lead := 2 * p.extendThrottle()
	if half := p.config.TTL / 2; half > 0 && lead > half {
		lead = half
	}
	return lead
}

// lifetimeLocked returns id's entry, creating it. lifetimeMu must be held.
func (p *Provider) lifetimeLocked(id string) *sandboxLifetime {
	if p.lifetimes == nil {
		p.lifetimes = make(map[string]*sandboxLifetime)
	}
	state := p.lifetimes[id]
	if state == nil {
		state = &sandboxLifetime{}
		p.lifetimes[id] = state
	}
	return state
}

func (p *Provider) recordLifetime(id string, extendedAt, expiry time.Time, capped bool) {
	p.lifetimeMu.Lock()
	state := p.lifetimeLocked(id)
	state.extendedAt = extendedAt.UTC()
	state.capped = capped
	if !expiry.IsZero() {
		state.expiry = expiry.UTC()
	}
	p.lifetimeMu.Unlock()
}

func (p *Provider) recordKnownExpiry(id string, expiry time.Time) {
	if expiry.IsZero() {
		return
	}
	p.lifetimeMu.Lock()
	p.lifetimeLocked(id).expiry = expiry.UTC()
	p.lifetimeMu.Unlock()
}

func (p *Provider) forgetLifetime(id string) {
	p.lifetimeMu.Lock()
	delete(p.lifetimes, id)
	p.lifetimeMu.Unlock()
}
