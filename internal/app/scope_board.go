package app

import (
	"context"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func (r *scopedReader) ListBoardCapsules(ctx context.Context, owner domain.UserID, project domain.ProjectID, page ports.Page) ([]domain.Capsule, bool, error) {
	if project != "" {
		if err := r.project(ctx, project); err != nil {
			return nil, false, err
		}
	}
	if err := r.keyOwner(owner); err != nil {
		return nil, false, nil
	}
	capsules, more, err := r.inner.ListBoardCapsules(ctx, owner, project, page)
	if err != nil {
		return nil, false, err
	}
	// Reuse ownership checks only within this page's read transaction.
	for i := range capsules {
		c := &capsules[i]
		if err := r.scope.check(c.OwnerUserID); err != nil {
			return nil, false, err
		}
		r.capsules[c.ID] = ownerLookup{owner: c.OwnerUserID}
	}
	return capsules, more, nil
}

func (r *scopedReader) BoardSummaries(ctx context.Context, ids []domain.CapsuleID) (map[domain.CapsuleID]*ports.BoardSummary, error) {
	for _, id := range ids {
		if err := r.capsule(ctx, id); err != nil {
			return nil, err
		}
	}
	return r.inner.BoardSummaries(ctx, ids)
}
