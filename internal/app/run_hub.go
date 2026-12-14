package app

import (
	"context"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/principal"
)

// Only the wake-up is shared. Each viewer replays its own authorized page
// from SQLite, so coalescing notifications cannot drop events or block a pump.
type runHub struct {
	mu      sync.Mutex
	entries map[domain.RunID]*runWatch
}

type runWatch struct {
	subs   map[chan struct{}]struct{}
	cancel context.CancelFunc
}

func (h *runHub) watched(id domain.RunID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.entries[id] != nil
}

// SubscribeRun starts one poller per Run, independent of the number of SSE
// viewers. A closed channel means refresh failed; the client can reconnect
// from its last durable cursor. The caller must unsubscribe on every exit.
func (s *Service) SubscribeRun(ctx context.Context, id domain.RunID) (<-chan struct{}, func(), error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, nil, err
	}
	run, err := s.GetRunStored(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if run.State.Terminal() {
		return nil, func() {}, nil
	}
	h := &s.runHub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = make(map[domain.RunID]*runWatch)
	}
	entry := h.entries[id]
	if entry == nil {
		pumpCtx, cancel := context.WithCancel(principal.WithSystem(context.Background()))
		entry = &runWatch{subs: make(map[chan struct{}]struct{}), cancel: cancel}
		h.entries[id] = entry
		go s.pollRun(pumpCtx, run, entry)
	}
	ch := make(chan struct{}, 1)
	entry.subs[ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(entry.subs, ch)
		if len(entry.subs) == 0 && h.entries[id] == entry {
			delete(h.entries, id)
			entry.cancel()
		}
	}, nil
}

func (s *Service) pollRun(ctx context.Context, last domain.Run, entry *runWatch) {
	defer entry.cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	h := &s.runHub
	for {
		run, err := s.refreshRun(ctx, last.ID, true)
		h.mu.Lock()
		if h.entries[last.ID] != entry {
			h.mu.Unlock()
			return
		}
		if err != nil || run.State.Terminal() {
			delete(h.entries, last.ID)
		}
		if err != nil || run.ResourceVersion != last.ResourceVersion || run.State.Terminal() {
			for ch := range entry.subs {
				if err != nil {
					close(ch)
					continue
				}
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}
		h.mu.Unlock()
		if err != nil || run.State.Terminal() {
			return
		}
		last = run
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
