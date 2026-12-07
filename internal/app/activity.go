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
	at    time.Time
	owner domain.UserID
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
			s.activityMu.Unlock()
			return nil
		}
	}
	s.activityMu.Unlock()

	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		return s.touchCapsuleActivityTx(ctx, tx, id, now)
	})
}

func (s *Service) recordCapsuleActivityTouch(id domain.CapsuleID, owner domain.UserID, at time.Time) {
	s.activityMu.Lock()
	if s.activityTouched == nil {
		s.activityTouched = map[domain.CapsuleID]capsuleActivityTouch{}
	}
	s.activityTouched[id] = capsuleActivityTouch{at: at, owner: owner}
	s.activityMu.Unlock()
}

func (s *Service) touchCapsuleActivityTx(
	ctx context.Context,
	tx ports.Transaction,
	id domain.CapsuleID,
	now time.Time,
) error {
	capsule, err := tx.GetCapsule(ctx, id)
	if err != nil {
		return err
	}
	if !now.After(capsule.LastActivityAt) {
		return nil
	}
	// Activity is operational liveness metadata, not a mutation precondition.
	// Updating it must not invalidate a separately reviewed Capsule RV.
	if err := tx.TouchCapsuleActivity(ctx, id, now); err != nil {
		return err
	}
	s.recordCapsuleActivityTouch(id, capsule.OwnerUserID, now)
	return nil
}
