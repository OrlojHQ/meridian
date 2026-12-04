package app

import (
	"context"
	"errors"
	"sync"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

const (
	liveRefreshBatchSize   = 100
	liveRefreshConcurrency = 8
)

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
	var runs []domain.Run
	var threads []domain.Thread
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		if runs, err = reader.ListRecoverableRuns(ctx); err != nil {
			return err
		}
		if s.structured != nil {
			threads, err = reader.ListRecoverableThreads(ctx)
		}
		return err
	}); err != nil {
		return err
	}
	threadByRun := make(map[domain.RunID]domain.Thread, len(threads))
	for _, thread := range threads {
		threadByRun[thread.CurrentRunID] = thread
	}

	type refreshWork struct {
		run       domain.Run
		capsule   domain.Capsule
		thread    domain.Thread
		hasThread bool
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
		if thread, ok := threadByRun[run.ID]; ok && s.isThreadWatched(thread.ID) {
			// The thread hub is pumping this thread. It reconciles a Queued
			// or Starting run itself, and once the run is Running it only
			// syncs frames, so this pass would duplicate those capsuled RPCs.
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
		thread, hasThread := threadByRun[run.ID]
		work = append(work, refreshWork{
			run:       run,
			capsule:   capsule,
			thread:    thread,
			hasThread: hasThread,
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
					err = s.reconcileStructuredRun(ctx, item.capsule, item.thread, item.run)
				} else if s.runtime != nil {
					_, err = s.GetRun(ctx, item.run.ID)
					if errors.Is(err, domain.ErrRuntimeStopped) {
						err = s.failStoppedRuntimeRun(ctx, item.run.ID, "")
						s.recheckStoppedRuntime(ctx, item.capsule.ID, domain.ErrRuntimeStopped)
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
