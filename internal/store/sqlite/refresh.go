package sqlite

import (
	"context"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func (r *repository) ListLiveRefreshRuns(
	ctx context.Context, after time.Time, afterID domain.RunID, limit int, withThreads bool,
) ([]domain.Run, map[domain.RunID]domain.Thread, error) {
	if limit <= 0 || limit > 1000 {
		return nil, nil, domain.ErrInvalid
	}
	// Sort the keys after the cursor first, then those up to and including
	// it. A single LIMIT fills a short tail without repeating any Run, even
	// if the cursor Run has since finished or its Capsule has paused.
	rows, err := r.q.QueryContext(ctx, `
		SELECT r.id, r.capsule_id, r.harness, r.state, r.exit_status, r.failure,
			r.event_cursor, r.created_at, r.started_at, r.finished_at, r.updated_at, r.resource_version
		FROM runs r JOIN capsules c ON c.id = r.capsule_id
		WHERE r.state IN (?, ?, ?)
			AND c.state = ? AND c.desired_state = ? AND c.maintenance = ''
		ORDER BY (r.created_at, r.id) <= (?, ?), r.created_at, r.id LIMIT ?`,
		domain.RunStarting, domain.RunRunning, domain.RunCancelling,
		domain.CapsuleReady, domain.IntentReady, formatTime(after), afterID, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var runs []domain.Run
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if !withThreads || len(runs) == 0 {
		return runs, nil, nil
	}
	threads, err := r.liveRefreshThreads(ctx, runs)
	return runs, threads, err
}

func (r *repository) liveRefreshThreads(ctx context.Context, runs []domain.Run) (map[domain.RunID]domain.Thread, error) {
	ids := make([]any, len(runs))
	for i, run := range runs {
		ids[i] = run.ID
	}
	// Match the last Thread in recovery order per Run. current_run_id is
	// indexed but not unique, so bound the result to one Thread per Run.
	rows, err := r.q.QueryContext(ctx, threadSelect+`
		WHERE id IN (
			SELECT (SELECT id FROM threads
				WHERE current_run_id = runs.id AND capsule_id = runs.capsule_id
					AND state IN ('active', 'paused')
				ORDER BY created_at DESC, id DESC LIMIT 1)
			FROM runs WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)
		)`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	threads := make(map[domain.RunID]domain.Thread)
	for rows.Next() {
		thread, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		threads[thread.CurrentRunID] = thread
	}
	return threads, rows.Err()
}
