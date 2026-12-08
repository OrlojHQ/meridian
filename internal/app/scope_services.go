package app

import (
	"context"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func (r *scopedReader) GetProjectService(ctx context.Context, id domain.ProjectServiceID) (domain.ProjectService, error) {
	item, err := r.inner.GetProjectService(ctx, id)
	if err != nil {
		return domain.ProjectService{}, err
	}
	if err := r.project(ctx, item.ProjectID); err != nil {
		return domain.ProjectService{}, err
	}
	return item, nil
}

func (r *scopedReader) ListProjectServices(ctx context.Context, projectID domain.ProjectID) ([]domain.ProjectService, error) {
	if err := r.project(ctx, projectID); err != nil {
		return nil, err
	}
	return r.inner.ListProjectServices(ctx, projectID)
}

func (r *scopedReader) GetCapsuleService(ctx context.Context, capsuleID domain.CapsuleID, name string) (domain.CapsuleService, error) {
	if err := r.capsule(ctx, capsuleID); err != nil {
		return domain.CapsuleService{}, err
	}
	return r.inner.GetCapsuleService(ctx, capsuleID, name)
}

func (r *scopedReader) ListCapsuleServices(ctx context.Context, capsuleID domain.CapsuleID) ([]domain.CapsuleService, error) {
	if err := r.capsule(ctx, capsuleID); err != nil {
		return nil, err
	}
	return r.inner.ListCapsuleServices(ctx, capsuleID)
}

func (t *scopedTx) InsertProjectService(ctx context.Context, item domain.ProjectService) error {
	if err := t.project(ctx, item.ProjectID); err != nil {
		return err
	}
	return t.tx.InsertProjectService(ctx, item)
}

func (t *scopedTx) UpdateProjectService(ctx context.Context, item domain.ProjectService, expected domain.ResourceVersion) error {
	if err := t.project(ctx, item.ProjectID); err != nil {
		return err
	}
	if _, err := t.GetProjectService(ctx, item.ID); err != nil {
		return err
	}
	return t.tx.UpdateProjectService(ctx, item, expected)
}

func (t *scopedTx) DeleteProjectService(ctx context.Context, id domain.ProjectServiceID, expected domain.ResourceVersion) error {
	if _, err := t.GetProjectService(ctx, id); err != nil {
		return err
	}
	return t.tx.DeleteProjectService(ctx, id, expected)
}

func (t *scopedTx) InsertCapsuleServices(ctx context.Context, items []domain.CapsuleService) error {
	for _, item := range items {
		if err := t.capsule(ctx, item.CapsuleID); err != nil {
			return err
		}
	}
	return t.tx.InsertCapsuleServices(ctx, items)
}

func (t *scopedTx) UpdateCapsuleServiceState(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	name string,
	state domain.CapsuleServiceState,
	failureMessage string,
	updatedAt time.Time,
) error {
	if err := t.capsule(ctx, capsuleID); err != nil {
		return err
	}
	return t.tx.UpdateCapsuleServiceState(ctx, capsuleID, name, state, failureMessage, updatedAt)
}
