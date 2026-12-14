package app

import (
	"context"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

// The daemon's cursor spans owners. Only the system principal, which
// bypasses scopedReader, may read that queue.
func (*scopedReader) ListLiveRefreshRuns(
	context.Context, time.Time, domain.RunID, int, bool,
) ([]domain.Run, map[domain.RunID]domain.Thread, error) {
	return nil, nil, domain.ErrNotFound
}
