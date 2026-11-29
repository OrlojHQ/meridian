package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

const workQueueSelect = `
	SELECT grant_id, project_id, owner_user_id, max_concurrent, failure_pause_threshold,
		paused, pause_reason, consecutive_failures, resource_version, created_at, updated_at
	FROM work_queues`

const workQueueItemSelect = `
	SELECT id, grant_id, project_id, owner_user_id, position, title, after_item_id, state,
		created_by, link_id, capsule_id, pull_number, pull_url, failure_reason,
		content_nonce, content_ciphertext, dispatched_at, completed_at,
		resource_version, created_at, updated_at
	FROM work_queue_items`

func (r *repository) GetWorkQueue(
	ctx context.Context, grantID domain.CoordinationGrantID,
) (domain.WorkQueue, error) {
	return scanWorkQueue(r.q.QueryRowContext(ctx, workQueueSelect+` WHERE grant_id = ?`, grantID))
}

func (r *repository) PutWorkQueue(
	ctx context.Context, queue domain.WorkQueue, expected domain.ResourceVersion,
) error {
	if err := queue.Validate(); err != nil {
		return err
	}
	if expected == 0 {
		_, err := r.q.ExecContext(ctx, `
			INSERT INTO work_queues(
				grant_id, project_id, owner_user_id, max_concurrent, failure_pause_threshold,
				paused, pause_reason, consecutive_failures, resource_version, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			queue.GrantID, queue.ProjectID, queue.OwnerUserID, queue.MaxConcurrent,
			queue.FailurePauseThreshold, boolInt(queue.Paused), string(queue.PauseReason),
			queue.ConsecutiveFailures, queue.ResourceVersion,
			formatTime(queue.CreatedAt), formatTime(queue.UpdatedAt),
		)
		return mapError(err)
	}
	result, err := r.q.ExecContext(ctx, `
		UPDATE work_queues SET
			max_concurrent = ?, failure_pause_threshold = ?,
			paused = ?, pause_reason = ?, consecutive_failures = ?,
			resource_version = ?, updated_at = ?
		WHERE grant_id = ? AND resource_version = ?`,
		queue.MaxConcurrent, queue.FailurePauseThreshold,
		boolInt(queue.Paused), string(queue.PauseReason), queue.ConsecutiveFailures,
		queue.ResourceVersion, formatTime(queue.UpdatedAt),
		queue.GrantID, expected,
	)
	if err != nil {
		return mapError(err)
	}
	return checkVersionedWrite(ctx, r.q, result, "work_queues", "grant_id", string(queue.GrantID))
}

func (r *repository) GetWorkQueueItem(
	ctx context.Context, id domain.WorkQueueItemID,
) (domain.WorkQueueItem, error) {
	return scanWorkQueueItem(r.q.QueryRowContext(ctx, workQueueItemSelect+` WHERE id = ?`, id))
}

func (r *repository) ListWorkQueueItems(
	ctx context.Context, grantID domain.CoordinationGrantID,
) ([]domain.WorkQueueItem, error) {
	rows, err := r.q.QueryContext(ctx,
		workQueueItemSelect+` WHERE grant_id = ? ORDER BY position ASC, created_at ASC, id ASC`, grantID)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var items []domain.WorkQueueItem
	for rows.Next() {
		item, err := scanWorkQueueItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, mapError(rows.Err())
}

func (r *repository) GetWorkQueueItemByCapsule(
	ctx context.Context, capsuleID domain.CapsuleID,
) (domain.WorkQueueItem, error) {
	return scanWorkQueueItem(r.q.QueryRowContext(ctx,
		workQueueItemSelect+` WHERE capsule_id = ? ORDER BY updated_at DESC, id DESC LIMIT 1`, capsuleID))
}

func (r *repository) GetWorkQueueItemByLink(
	ctx context.Context, linkID domain.ThreadLinkID,
) (domain.WorkQueueItem, error) {
	return scanWorkQueueItem(r.q.QueryRowContext(ctx,
		workQueueItemSelect+` WHERE link_id = ? ORDER BY updated_at DESC, id DESC LIMIT 1`, linkID))
}

func (r *repository) CountWorkQueueLeadAddsSince(
	ctx context.Context, grantID domain.CoordinationGrantID, since time.Time,
) (int, error) {
	var count int
	err := r.q.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM work_queue_items
		WHERE grant_id = ? AND created_by = 'lead' AND created_at >= ?`,
		grantID, sortableTime(since),
	).Scan(&count)
	return count, mapError(err)
}

func (r *repository) InsertWorkQueueItem(ctx context.Context, item domain.WorkQueueItem) error {
	_, err := r.q.ExecContext(ctx, `
		INSERT INTO work_queue_items(
			id, grant_id, project_id, owner_user_id, position, title, after_item_id, state,
			created_by, link_id, capsule_id, pull_number, pull_url, failure_reason,
			content_nonce, content_ciphertext, dispatched_at, completed_at,
			resource_version, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.ID, item.GrantID, item.ProjectID, item.OwnerUserID, item.Position, item.Title,
		item.AfterItemID, string(item.State), string(item.CreatedBy),
		item.LinkID, item.CapsuleID, item.PullNumber, item.PullURL, item.FailureReason,
		item.ContentNonce, item.ContentCiphertext,
		optionalTime(item.DispatchedAt), optionalTime(item.CompletedAt),
		item.ResourceVersion, sortableTime(item.CreatedAt), formatTime(item.UpdatedAt),
	)
	return mapError(err)
}

func (r *repository) UpdateWorkQueueItem(
	ctx context.Context, item domain.WorkQueueItem, expected domain.ResourceVersion,
) error {
	result, err := r.q.ExecContext(ctx, `
		UPDATE work_queue_items SET
			position = ?, title = ?, after_item_id = ?, state = ?,
			link_id = ?, capsule_id = ?, pull_number = ?, pull_url = ?, failure_reason = ?,
			content_nonce = ?, content_ciphertext = ?,
			dispatched_at = ?, completed_at = ?,
			resource_version = ?, updated_at = ?
		WHERE id = ? AND resource_version = ?`,
		item.Position, item.Title, item.AfterItemID, string(item.State),
		item.LinkID, item.CapsuleID, item.PullNumber, item.PullURL, item.FailureReason,
		item.ContentNonce, item.ContentCiphertext,
		optionalTime(item.DispatchedAt), optionalTime(item.CompletedAt),
		item.ResourceVersion, formatTime(item.UpdatedAt),
		item.ID, expected,
	)
	if err != nil {
		return mapError(err)
	}
	return checkVersionedWrite(ctx, r.q, result, "work_queue_items", "id", string(item.ID))
}

func checkVersionedWrite(
	ctx context.Context, q queryer, result sql.Result, table, keyCol, keyVal string,
) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected > 0 {
		return nil
	}
	var exists int
	err = q.QueryRowContext(ctx, "SELECT 1 FROM "+table+" WHERE "+keyCol+" = ?", keyVal).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	}
	if err != nil {
		return mapError(err)
	}
	return domain.ErrConflict
}

func scanWorkQueue(row scanner) (domain.WorkQueue, error) {
	var queue domain.WorkQueue
	var paused int
	var pauseReason, createdAt, updatedAt string
	err := row.Scan(
		&queue.GrantID, &queue.ProjectID, &queue.OwnerUserID,
		&queue.MaxConcurrent, &queue.FailurePauseThreshold,
		&paused, &pauseReason, &queue.ConsecutiveFailures,
		&queue.ResourceVersion, &createdAt, &updatedAt,
	)
	if err != nil {
		return domain.WorkQueue{}, mapError(err)
	}
	queue.Paused = paused != 0
	queue.PauseReason = domain.WorkQueuePauseReason(pauseReason)
	if queue.CreatedAt, err = parseTime(createdAt); err != nil {
		return domain.WorkQueue{}, err
	}
	if queue.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return domain.WorkQueue{}, err
	}
	return queue, nil
}

func scanWorkQueueItem(row scanner) (domain.WorkQueueItem, error) {
	var item domain.WorkQueueItem
	var state, createdBy, dispatchedAt, completedAt, createdAt, updatedAt string
	err := row.Scan(
		&item.ID, &item.GrantID, &item.ProjectID, &item.OwnerUserID,
		&item.Position, &item.Title, &item.AfterItemID, &state,
		&createdBy, &item.LinkID, &item.CapsuleID, &item.PullNumber, &item.PullURL,
		&item.FailureReason, &item.ContentNonce, &item.ContentCiphertext,
		&dispatchedAt, &completedAt, &item.ResourceVersion, &createdAt, &updatedAt,
	)
	if err != nil {
		return domain.WorkQueueItem{}, mapError(err)
	}
	item.State = domain.WorkQueueItemState(state)
	item.CreatedBy = domain.WorkQueueCreator(createdBy)
	if dispatchedAt != "" {
		if item.DispatchedAt, err = parseTime(dispatchedAt); err != nil {
			return domain.WorkQueueItem{}, err
		}
	}
	if completedAt != "" {
		if item.CompletedAt, err = parseTime(completedAt); err != nil {
			return domain.WorkQueueItem{}, err
		}
	}
	if item.CreatedAt, err = parseTime(createdAt); err != nil {
		return domain.WorkQueueItem{}, err
	}
	if item.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return domain.WorkQueueItem{}, err
	}
	return item, nil
}
