package app

import (
	"context"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func (r *scopedReader) GetProjectScreenSettings(ctx context.Context, projectID domain.ProjectID) (domain.ProjectScreenSettings, error) {
	if err := r.project(ctx, projectID); err != nil {
		return domain.ProjectScreenSettings{}, err
	}
	return r.inner.GetProjectScreenSettings(ctx, projectID)
}

func (r *scopedReader) GetCapsuleMediaArtifact(ctx context.Context, id domain.MediaArtifactID) (domain.CapsuleMediaArtifact, error) {
	item, err := r.inner.GetCapsuleMediaArtifact(ctx, id)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	if err := r.owned("capsule_media_artifact", string(id), item.OwnerUserID); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	return item, nil
}

func (r *scopedReader) ListCapsuleMediaArtifacts(ctx context.Context, capsuleID domain.CapsuleID) ([]domain.CapsuleMediaArtifact, error) {
	if err := r.capsule(ctx, capsuleID); err != nil {
		return nil, err
	}
	return r.inner.ListCapsuleMediaArtifacts(ctx, capsuleID)
}

func (t *scopedTx) UpdateProjectScreenSettings(
	ctx context.Context,
	projectID domain.ProjectID,
	settings domain.ProjectScreenSettings,
	expected domain.ResourceVersion,
	now time.Time,
) error {
	if err := t.project(ctx, projectID); err != nil {
		return err
	}
	return t.tx.UpdateProjectScreenSettings(ctx, projectID, settings, expected, now)
}

func (t *scopedTx) InsertCapsuleMediaArtifact(ctx context.Context, item domain.CapsuleMediaArtifact) error {
	if err := t.capsule(ctx, item.CapsuleID); err != nil {
		return err
	}
	if err := t.scope.check(item.OwnerUserID); err != nil {
		return err
	}
	return t.tx.InsertCapsuleMediaArtifact(ctx, item)
}

func (t *scopedTx) DeleteCapsuleMediaArtifact(ctx context.Context, id domain.MediaArtifactID) (string, error) {
	if _, err := t.GetCapsuleMediaArtifact(ctx, id); err != nil {
		return "", err
	}
	return t.tx.DeleteCapsuleMediaArtifact(ctx, id)
}

func (t *scopedTx) DeleteCapsuleMediaArtifactsByCapsule(ctx context.Context, capsuleID domain.CapsuleID) ([]string, error) {
	if err := t.capsule(ctx, capsuleID); err != nil {
		return nil, err
	}
	return t.tx.DeleteCapsuleMediaArtifactsByCapsule(ctx, capsuleID)
}
