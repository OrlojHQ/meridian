package app

import (
	"context"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// capsuleActivityTouchInterval bounds how often read endpoints like git/diff
// and workspace file reads open a SQLite write transaction to record activity.
const capsuleActivityTouchInterval = 30 * time.Second

type capsuleActivityTouch struct {
	at         time.Time
	owner      domain.UserID
	resourceID string
}

// TouchCapsuleActivity records accepted operator or runtime use. Periodic
// read-only polling must not call this helper unless it observes meaningful
// runtime activity.
func (s *Service) TouchCapsuleActivity(ctx context.Context, id domain.CapsuleID) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	scope, err := scopeOf(ctx)
	if err != nil {
		return err
	}
	now := s.clock.Now().UTC()
	s.activityMu.Lock()
	if s.activityTouched != nil {
		if last, ok := s.activityTouched[id]; ok && scope.allows(last.owner) &&
			!now.Before(last.at) && now.Sub(last.at) < capsuleActivityTouchInterval {
			resourceID := last.resourceID
			s.activityMu.Unlock()
			s.extendRuntimeLifetime(ctx, id, resourceID)
			return nil
		}
	}
	s.activityMu.Unlock()

	var resourceID string
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		var txErr error
		resourceID, txErr = s.touchCapsuleActivityTxResource(ctx, tx, id, now)
		return txErr
	})
	if err == nil {
		s.extendRuntimeLifetime(ctx, id, resourceID)
	}
	return err
}

func (s *Service) recordCapsuleActivityTouch(id domain.CapsuleID, owner domain.UserID, resourceID string, at time.Time) {
	s.activityMu.Lock()
	if s.activityTouched == nil {
		s.activityTouched = map[domain.CapsuleID]capsuleActivityTouch{}
	}
	s.activityTouched[id] = capsuleActivityTouch{at: at, owner: owner, resourceID: resourceID}
	s.activityMu.Unlock()
}

func (s *Service) touchCapsuleActivityTx(
	ctx context.Context,
	tx ports.Transaction,
	id domain.CapsuleID,
	now time.Time,
) error {
	_, err := s.touchCapsuleActivityTxResource(ctx, tx, id, now)
	return err
}

func (s *Service) touchCapsuleActivityTxResource(
	ctx context.Context,
	tx ports.Transaction,
	id domain.CapsuleID,
	now time.Time,
) (string, error) {
	capsule, err := tx.GetCapsule(ctx, id)
	if err != nil {
		return "", err
	}
	if !now.After(capsule.LastActivityAt) {
		return capsule.ProviderResourceID, nil
	}
	// Activity is operational liveness metadata, not a mutation precondition.
	// Updating it must not invalidate a separately reviewed Capsule RV.
	if err := tx.TouchCapsuleActivity(ctx, id, now); err != nil {
		return "", err
	}
	s.recordCapsuleActivityTouch(id, capsule.OwnerUserID, capsule.ProviderResourceID, now)
	return capsule.ProviderResourceID, nil
}
