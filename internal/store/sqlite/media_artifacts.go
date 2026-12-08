package sqlite

import (
	"context"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func (r *repository) GetProjectScreenSettings(ctx context.Context, projectID domain.ProjectID) (domain.ProjectScreenSettings, error) {
	var enabled int
	var egress string
	err := r.q.QueryRowContext(ctx, `
		SELECT screen_enabled, screen_egress FROM projects WHERE id = ?`, projectID).Scan(&enabled, &egress)
	if err != nil {
		return domain.ProjectScreenSettings{}, mapError(err)
	}
	mode := domain.ScreenEgress(egress)
	if !mode.Valid() {
		// A missing or corrupt stored value fails closed to Capsule-only.
		// The column default and the API request stay public.
		mode = domain.ScreenEgressCapsuleOnly
	}
	return domain.ProjectScreenSettings{
		Enabled: enabled != 0,
		Egress:  mode,
	}, nil
}

func (r *repository) UpdateProjectScreenSettings(
	ctx context.Context,
	projectID domain.ProjectID,
	settings domain.ProjectScreenSettings,
	expected domain.ResourceVersion,
	now time.Time,
) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	if projectID == "" || expected < 1 || now.IsZero() {
		return domain.ErrInvalid
	}
	result, err := r.q.ExecContext(ctx, `
		UPDATE projects
		SET screen_enabled = ?, screen_egress = ?, updated_at = ?, resource_version = ?
		WHERE id = ? AND resource_version = ?`,
		boolInt(settings.Enabled), string(settings.Egress), formatTime(now.UTC()), expected+1,
		projectID, expected,
	)
	return expectOneRow(result, err)
}

const mediaArtifactSelect = `
	SELECT id, capsule_id, owner_user_id, thread_id, kind, media_type, caption, url_path,
		artifact_digest, size_bytes, duration_ms, width, height, created_by, created_at
	FROM capsule_media_artifacts`

func (r *repository) GetCapsuleMediaArtifact(ctx context.Context, id domain.MediaArtifactID) (domain.CapsuleMediaArtifact, error) {
	return scanMediaArtifact(r.q.QueryRowContext(ctx, mediaArtifactSelect+` WHERE id = ?`, id))
}

func (r *repository) ListCapsuleMediaArtifacts(ctx context.Context, capsuleID domain.CapsuleID) ([]domain.CapsuleMediaArtifact, error) {
	rows, err := r.q.QueryContext(ctx, mediaArtifactSelect+` WHERE capsule_id = ? ORDER BY created_at DESC, id DESC`, capsuleID)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var items []domain.CapsuleMediaArtifact
	for rows.Next() {
		item, err := scanMediaArtifact(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *repository) InsertCapsuleMediaArtifact(ctx context.Context, item domain.CapsuleMediaArtifact) error {
	if err := item.Validate(); err != nil {
		return err
	}
	_, err := r.q.ExecContext(ctx, `
		INSERT INTO capsule_media_artifacts (
			id, capsule_id, owner_user_id, thread_id, kind, media_type, caption, url_path,
			artifact_digest, size_bytes, duration_ms, width, height, created_by, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.ID, item.CapsuleID, item.OwnerUserID, item.ThreadID, item.Kind, item.MediaType,
		item.Caption, item.URLPath, item.ArtifactDigest, item.SizeBytes, item.DurationMs,
		item.Width, item.Height, item.CreatedBy, formatTime(item.CreatedAt),
	)
	return mapError(err)
}

func (r *repository) DeleteCapsuleMediaArtifact(ctx context.Context, id domain.MediaArtifactID) (string, error) {
	item, err := r.GetCapsuleMediaArtifact(ctx, id)
	if err != nil {
		return "", err
	}
	result, err := r.q.ExecContext(ctx, `DELETE FROM capsule_media_artifacts WHERE id = ?`, id)
	if err := expectOneRow(result, err); err != nil {
		return "", err
	}
	return item.ArtifactDigest, nil
}

func (r *repository) DeleteCapsuleMediaArtifactsByCapsule(ctx context.Context, capsuleID domain.CapsuleID) ([]string, error) {
	items, err := r.ListCapsuleMediaArtifacts(ctx, capsuleID)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	if _, err := r.q.ExecContext(ctx, `DELETE FROM capsule_media_artifacts WHERE capsule_id = ?`, capsuleID); err != nil {
		return nil, mapError(err)
	}
	seen := make(map[string]struct{}, len(items))
	digests := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item.ArtifactDigest]; ok {
			continue
		}
		seen[item.ArtifactDigest] = struct{}{}
		digests = append(digests, item.ArtifactDigest)
	}
	return digests, nil
}

func scanMediaArtifact(row scanner) (domain.CapsuleMediaArtifact, error) {
	var item domain.CapsuleMediaArtifact
	var created string
	err := row.Scan(
		&item.ID, &item.CapsuleID, &item.OwnerUserID, &item.ThreadID, &item.Kind,
		&item.MediaType, &item.Caption, &item.URLPath, &item.ArtifactDigest,
		&item.SizeBytes, &item.DurationMs, &item.Width, &item.Height,
		&item.CreatedBy, &created,
	)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, mapError(err)
	}
	if item.CreatedAt, err = parseTime(created); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	return item, nil
}
