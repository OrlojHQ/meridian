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
		watched := hasThread && s.isThreadWatched(thread.ID)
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
			watched:   watched,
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
						s.recheckStoppedRuntime(ctx, item.capsule.ID, domain.ErrRuntimeDeleted)
					} else if errors.Is(err, domain.ErrRuntimeStopped) {
						err = s.failStoppedRuntimeRun(ctx, item.run.ID, "")
						s.recheckStoppedRuntime(ctx, item.capsule.ID, domain.ErrRuntimeStopped)
					}
				}
				if err == nil {
					// Keep active-run runtimes from expiring under an idle
					// provider TTL without touching LastActivityAt in SQLite
					// (which remains gated on persisted agent output so idle
					// pausing is unaffected).
					if current, getErr := s.GetRunStored(ctx, item.run.ID); getErr == nil && !current.State.Terminal() {
						s.extendRuntimeLifetime(ctx, item.capsule.ID, item.capsule.ProviderResourceID)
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
