package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

const (
	liveRefreshBatchSize   = 100
	liveRefreshConcurrency = 8
)

type liveRefreshCursor struct {
	mu        sync.Mutex
	createdAt time.Time
	id        domain.RunID
}

func (s *Service) nextLiveRefreshBatch(ctx context.Context) ([]domain.Run, map[domain.RunID]domain.Thread, error) {
	// Serialize selection only. Advance by the last selected key, even if
	// a runtime fails or a Capsule becomes ineligible before reconciliation.
	cursor := &s.liveRefresh
	cursor.mu.Lock()
	defer cursor.mu.Unlock()
	var runs []domain.Run
	var threads map[domain.RunID]domain.Thread
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		runs, threads, err = reader.ListLiveRefreshRuns(ctx, cursor.createdAt, cursor.id, liveRefreshBatchSize, s.structured != nil)
		return err
	}); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(runs) > 0 {
		last := runs[len(runs)-1]
		cursor.createdAt, cursor.id = last.CreatedAt, last.ID
	}
	return runs, threads, nil
}

// RefreshLiveRuntime reconciles started, non-terminal Runs in Ready Capsules
// with their runtime so Run state and structured Thread transcripts stay
// current while no client is watching. It never starts, resends, or resumes
// work: queued Runs remain owned by startup recovery and explicit retries.
// Only persisted agent output records Capsule activity, so refreshing does not
// defeat idle pausing. A Run whose Capsule runtime stopped fails, and the
// Capsule is queued for the reconciler to start its runtime again.
func (s *Service) RefreshLiveRuntime(ctx context.Context) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	if s.runtime == nil && s.structured == nil {
		return nil
	}
	runs, threadByRun, err := s.nextLiveRefreshBatch(ctx)
	if err != nil {
		return err
	}

	type refreshWork struct {
		run       domain.Run
		capsule   domain.Capsule
		thread    domain.Thread
		hasThread bool
		watched   bool
	}

	var failures []error
	var work []refreshWork
	for _, run := range runs {
		if len(work) == liveRefreshBatchSize {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if run.State == domain.RunQueued {
			continue
		}
		thread, hasThread := threadByRun[run.ID]
		if !hasThread {
			// GetRun rechecks the Capsule before querying the native runtime.
			work = append(work, refreshWork{run: run})
			continue
		}
		capsule, err := s.GetCapsule(ctx, run.CapsuleID)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if capsule.State != domain.CapsuleReady ||
			capsule.DesiredState != domain.IntentReady ||
			capsule.Maintenance != "" {
			continue
		}
		work = append(work, refreshWork{
			run:       run,
			capsule:   capsule,
			thread:    thread,
			hasThread: hasThread,
			watched:   s.isThreadWatched(thread.ID),
		})
	}
	if len(work) == 0 {
		return errors.Join(failures...)
	}

	workers := liveRefreshConcurrency
	if len(work) < workers {
		workers = len(work)
	}
	jobs := make(chan refreshWork, len(work))
	for _, item := range work {
		jobs <- item
	}
	close(jobs)

	var failuresMu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for item := range jobs {
				if ctx.Err() != nil {
					return
				}
				var err error
				if item.hasThread {
					if item.watched {
						// threadHub pumps events; still reconcile Run state so
						// Starting -> Running and terminal exits stay current.
						_, err = s.reconcileStructuredRunState(ctx, item.capsule, item.thread, item.run)
					} else {
						err = s.reconcileStructuredRun(ctx, item.capsule, item.thread, item.run)
					}
				} else if s.runtime != nil {
					_, err = s.GetRun(ctx, item.run.ID)
					if errors.Is(err, domain.ErrRuntimeDeleted) {
						err = s.failRemovedRuntimeRun(ctx, item.run.ID, "")
						s.recheckStoppedRuntime(ctx, item.run.CapsuleID, domain.ErrRuntimeDeleted)
					} else if errors.Is(err, domain.ErrRuntimeStopped) {
						err = s.failStoppedRuntimeRun(ctx, item.run.ID, "")
						s.recheckStoppedRuntime(ctx, item.run.CapsuleID, domain.ErrRuntimeStopped)
					}
				}
				if err != nil && !errors.Is(err, domain.ErrConflict) &&
					!errors.Is(err, domain.ErrNotFound) &&
					!errors.Is(err, domain.ErrIllegalTransition) {
					failuresMu.Lock()
					failures = append(failures, err)
					failuresMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(failures...)
}
