package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
)

const (
	threadHubLongPollWait = 20 * time.Second
	threadHubIdleWait     = 2 * time.Second
	threadHubFallbackPoll = 50 * time.Millisecond
	threadHubErrorBackoff = 500 * time.Millisecond
	// While a watched run is still Queued or Starting, ask the runtime
	// again on this interval. A Running or finished run is not asked.
	threadHubStartupReconcile = 500 * time.Millisecond
)

// ThreadSubscription receives wakeup signals whenever new blocks or lifecycle
// changes are persisted for a watched Thread.
type ThreadSubscription struct {
	C      <-chan struct{}
	ch     chan struct{}
	cancel func()
	once   sync.Once
}

// Close unsubscribes from the Thread and stops its background pump if no
// subscribers remain.
func (sub *ThreadSubscription) Close() {
	if sub == nil {
		return
	}
	sub.once.Do(func() {
		if sub.cancel != nil {
			sub.cancel()
		}
	})
}

type threadHubEntry struct {
	subs    map[*ThreadSubscription]struct{}
	wake    chan struct{}
	cancel  context.CancelFunc
	pumping bool
}

type threadHub struct {
	service *Service
	mu      sync.Mutex
	entries map[domain.ThreadID]*threadHubEntry
}

func newThreadHub(service *Service) *threadHub {
	return &threadHub{
		service: service,
		entries: map[domain.ThreadID]*threadHubEntry{},
	}
}

func (s *Service) getThreadHub() *threadHub {
	s.threadHubOnce.Do(func() {
		s.threadHub = newThreadHub(s)
	})
	return s.threadHub
}

// SubscribeThread registers an SSE watcher for a Thread and ensures a single
// long-poll pump goroutine is active while at least one watcher is attached.
func (s *Service) SubscribeThread(ctx context.Context, id domain.ThreadID) (*ThreadSubscription, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	if _, err := s.GetThread(ctx, id); err != nil {
		return nil, err
	}
	return s.getThreadHub().subscribe(id), nil
}

// isThreadWatched reports whether threadHub is currently running an active
// long-poll pump for the given Thread.
func (s *Service) isThreadWatched(id domain.ThreadID) bool {
	if s.threadHub == nil {
		return false
	}
	return s.threadHub.isPumping(id)
}

func (s *Service) notifyThread(id domain.ThreadID) {
	if s == nil || s.threadHub == nil || id == "" {
		return
	}
	s.threadHub.notify(id)
}

func (h *threadHub) subscribe(id domain.ThreadID) *ThreadSubscription {
	ch := make(chan struct{}, 1)
	sub := &ThreadSubscription{C: ch, ch: ch}
	sub.cancel = func() {
		h.unsubscribe(id, sub)
	}

	h.mu.Lock()
	entry, ok := h.entries[id]
	if !ok {
		pumpCtx, cancel := context.WithCancel(context.Background())
		entry = &threadHubEntry{
			subs:   map[*ThreadSubscription]struct{}{},
			wake:   make(chan struct{}, 1),
			cancel: cancel,
		}
		h.entries[id] = entry
		if h.service.structured != nil && h.service.transcriptKey != nil {
			go h.runPump(pumpCtx, id, entry)
		}
	}
	entry.subs[sub] = struct{}{}
	h.mu.Unlock()
	return sub
}

func (h *threadHub) unsubscribe(id domain.ThreadID, sub *ThreadSubscription) {
	h.mu.Lock()
	entry, ok := h.entries[id]
	if !ok {
		h.mu.Unlock()
		return
	}
	delete(entry.subs, sub)
	var cancel context.CancelFunc
	if len(entry.subs) == 0 {
		delete(h.entries, id)
		cancel = entry.cancel
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (h *threadHub) notify(id domain.ThreadID) {
	h.mu.Lock()
	entry, ok := h.entries[id]
	if !ok {
		h.mu.Unlock()
		return
	}
	for sub := range entry.subs {
		select {
		case sub.ch <- struct{}{}:
		default:
		}
	}
	select {
	case entry.wake <- struct{}{}:
	default:
	}
	h.mu.Unlock()
}

func (h *threadHub) setPumping(id domain.ThreadID, entry *threadHubEntry, active bool) {
	h.mu.Lock()
	if current, ok := h.entries[id]; ok && current == entry {
		entry.pumping = active
	}
	h.mu.Unlock()
}

func (h *threadHub) isPumping(id domain.ThreadID) bool {
	h.mu.Lock()
	entry, ok := h.entries[id]
	pumping := ok && entry.pumping
	h.mu.Unlock()
	return pumping
}

func (h *threadHub) runPump(ctx context.Context, id domain.ThreadID, entry *threadHubEntry) {
	defer h.setPumping(id, entry, false)
	systemCtx := principal.WithSystem(ctx)
	_, supportsWait := h.service.structured.(ports.StructuredEventWaiter)

	waitOrWake := func(d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-entry.wake:
			return true
		case <-timer.C:
			return true
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		thread, err := h.service.GetThread(systemCtx, id)
		if err != nil {
			h.setPumping(id, entry, false)
			if errors.Is(err, domain.ErrNotFound) {
				h.notify(id)
				return
			}
			if !waitOrWake(threadHubErrorBackoff) {
				return
			}
			continue
		}
		if thread.State == domain.ThreadArchived || thread.State == domain.ThreadDeleted {
			h.setPumping(id, entry, false)
			h.notify(id)
			return
		}
		if thread.CurrentRunID == "" {
			h.setPumping(id, entry, false)
			if !waitOrWake(threadHubIdleWait) {
				return
			}
			continue
		}
		run, err := h.service.GetRunStored(systemCtx, thread.CurrentRunID)
		if err != nil {
			h.setPumping(id, entry, false)
			if !waitOrWake(threadHubErrorBackoff) {
				return
			}
			continue
		}
		if run.State.Terminal() {
			h.setPumping(id, entry, false)
			if !waitOrWake(threadHubIdleWait) {
				return
			}
			continue
		}
		capsule, err := h.service.GetCapsule(systemCtx, thread.CapsuleID)
		if err != nil || capsule.State != domain.CapsuleReady ||
			capsule.DesiredState != domain.IntentReady || capsule.Maintenance != "" {
			h.setPumping(id, entry, false)
			if !waitOrWake(threadHubErrorBackoff) {
				return
			}
			continue
		}

		h.setPumping(id, entry, true)
		if run.State == domain.RunQueued || run.State == domain.RunStarting {
			// StartStructured returns Starting before the adapter process is
			// up, and this pump used to sync frames only. Ask the runtime
			// until the stored run leaves Queued or Starting, then stop.
			if err := h.service.reconcileWatchedStartup(systemCtx, capsule, thread, run); err != nil &&
				!errors.Is(err, domain.ErrConflict) &&
				!errors.Is(err, domain.ErrNotFound) &&
				!errors.Is(err, domain.ErrIllegalTransition) {
				if !waitOrWake(threadHubErrorBackoff) {
					return
				}
				continue
			}
			if ctx.Err() != nil {
				return
			}
			fresh, freshErr := h.service.GetRunStored(systemCtx, run.ID)
			if freshErr != nil {
				if !waitOrWake(threadHubErrorBackoff) {
					return
				}
				continue
			}
			if fresh.State == domain.RunQueued || fresh.State == domain.RunStarting {
				if !waitOrWake(threadHubStartupReconcile) {
					return
				}
				continue
			}
			if fresh.State != run.State {
				h.notify(id)
			}
			if fresh.State.Terminal() {
				h.setPumping(id, entry, false)
				if !waitOrWake(threadHubIdleWait) {
					return
				}
				continue
			}
			// Running: fall through and sync frames. Later iterations skip
			// this block, so a live run is not reconciled again.
		}
		wait := time.Duration(0)
		if supportsWait {
			wait = threadHubLongPollWait
		}
		changed, syncErr := h.service.syncThreadWithWait(systemCtx, id, wait)
		if ctx.Err() != nil {
			return
		}
		if syncErr != nil {
			if errors.Is(syncErr, domain.ErrNotFound) || errors.Is(syncErr, domain.ErrRuntimeStopped) {
				h.setPumping(id, entry, false)
				_ = h.service.reconcileStructuredRun(systemCtx, capsule, thread, run)
				h.notify(id)
			}
			if !waitOrWake(threadHubErrorBackoff) {
				return
			}
			continue
		}
		if changed {
			// notifyThread was already invoked by syncThreadWithWait; loop
			// immediately to drain any further buffered events.
			continue
		}
		if !supportsWait {
			if !waitOrWake(threadHubFallbackPoll) {
				return
			}
		}
	}
}
