package app

import (
	"context"
	"errors"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// ConfigureRuntimeLifetime attaches a provider whose runtimes expire after an
// idle lifetime (such as Kubernetes Agent Sandbox), so activity and active
// Runs extend the runtime deadline and Capsule reads expose expiresAt.
func (s *Service) ConfigureRuntimeLifetime(lifetime ports.RuntimeLifetime) {
	s.lifetime = lifetime
}

func (s *Service) providerIdleTTL() time.Duration {
	if s.lifetime == nil {
		return 0
	}
	return s.lifetime.IdleTTL()
}

// extendRuntimeLifetime asks the provider to push a runtime's idle expiry
// forward, in the background. Callers include request handlers, the thread
// pump, and code that holds locks, so none of them waits on the provider's
// API. At most one extension per resource runs at a time; the provider
// throttles and backs off on its own. A runtime the provider reports deleted
// is handed to the reconciler, which records it as runtime_gone.
func (s *Service) extendRuntimeLifetime(ctx context.Context, capsuleID domain.CapsuleID, resourceID string) {
	if s.lifetime == nil || resourceID == "" {
		return
	}
	s.lifetimeMu.Lock()
	if s.lifetimeInFlight[resourceID] {
		s.lifetimeMu.Unlock()
		return
	}
	if s.lifetimeInFlight == nil {
		s.lifetimeInFlight = make(map[string]bool)
	}
	s.lifetimeInFlight[resourceID] = true
	s.lifetimeWG.Add(1)
	s.lifetimeMu.Unlock()
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer s.lifetimeWG.Done()
		var err error
		defer func() {
			s.lifetimeMu.Lock()
			delete(s.lifetimeInFlight, resourceID)
			s.lifetimeMu.Unlock()
			if errors.Is(err, domain.ErrRuntimeDeleted) && s.queue != nil && capsuleID != "" {
				_ = s.queue.Enqueue(ctx, capsuleID)
			}
		}()
		err = s.lifetime.ExtendLifetime(ctx, resourceID)
	}()
}

// ExtendActiveRunLifetimes keeps the runtime of every Capsule with a started
// Run from expiring while the Run works, whether or not it produces output
// (ADR 0079). It covers every such Capsule, with no batch limit, and does not
// depend on the live runtime refresh. It never touches LastActivityAt, so idle
// pause still sees only real activity. Extensions run in the background; the
// provider throttles them.
func (s *Service) ExtendActiveRunLifetimes(ctx context.Context) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	if s.lifetime == nil {
		return nil
	}
	var capsules []domain.Capsule
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		runs, err := reader.ListRecoverableRuns(ctx)
		if err != nil {
			return err
		}
		seen := make(map[domain.CapsuleID]bool)
		for _, run := range runs {
			if run.State == domain.RunQueued || seen[run.CapsuleID] {
				continue
			}
			seen[run.CapsuleID] = true
			capsule, err := reader.GetCapsule(ctx, run.CapsuleID)
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			capsules = append(capsules, capsule)
		}
		return nil
	}); err != nil {
		return err
	}
	resources := make(map[string]bool, len(capsules))
	for _, capsule := range capsules {
		if capsule.State != domain.CapsuleReady || capsule.ProviderResourceID == "" ||
			resources[capsule.ProviderResourceID] {
			continue
		}
		resources[capsule.ProviderResourceID] = true
		s.extendRuntimeLifetime(ctx, capsule.ID, capsule.ProviderResourceID)
	}
	return nil
}

// RuntimeLifetimeHeartbeat is how often the daemon calls
// ExtendActiveRunLifetimes: at most a minute, and an eighth of the idle TTL
// for short TTLs, so an active Run is extended several times per TTL. Zero
// means the provider has no idle lifetime.
func (s *Service) RuntimeLifetimeHeartbeat() time.Duration {
	ttl := s.providerIdleTTL()
	if ttl <= 0 {
		return 0
	}
	return max(min(time.Minute, ttl/8), time.Second)
}

// attachCapsuleExpiry sets ExpiresAt on a Ready or Paused Capsule. The value
// is the ShutdownTime the provider last observed or wrote. Before the
// provider has seen the runtime since the daemon started, it is estimated as
// LastActivityAt + TTL. The estimate is early when the runtime was extended
// without recorded activity, for example by the active-run heartbeat before
// a restart; the daemon runs the heartbeat and reconciles every Capsule at
// startup, which replaces the estimate with the provider's value.
func (s *Service) attachCapsuleExpiry(capsule *domain.Capsule) {
	if s.lifetime == nil || capsule == nil || capsule.ProviderResourceID == "" {
		return
	}
	if capsule.State != domain.CapsuleReady && capsule.State != domain.CapsulePaused {
		return
	}
	ttl := s.lifetime.IdleTTL()
	if ttl <= 0 {
		return
	}
	if expiresAt, ok := s.lifetime.RuntimeExpiresAt(capsule.ProviderResourceID); ok && !expiresAt.IsZero() {
		capsule.ExpiresAt = expiresAt.UTC()
		return
	}
	base := capsule.LastActivityAt
	if base.IsZero() {
		base = capsule.UpdatedAt
	}
	if base.IsZero() {
		base = capsule.CreatedAt
	}
	if !base.IsZero() {
		capsule.ExpiresAt = base.UTC().Add(ttl)
	}
}
