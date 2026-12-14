package capsuleproto

import (
	"slices"
	"strings"
	"time"
)

// Keep one default concurrency window of structured output for late sync,
// independent of the per-session replay limits of live adapters.
const maxStructuredHistoryBytes = defaultRunLimit * defaultOutputLimit

func (s *Server) activeRunsLocked() int {
	active := 0
	for _, run := range s.runs {
		if _, terminal := run.completion(); !terminal {
			active++
		}
	}
	return active
}

func (r *supervisedRun) completion() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.endedAt, r.state == RunSucceeded || r.state == RunFailed || r.state == RunCancelled
}

// Both kinds of start share one history. Order by completion, not start: a
// long-lived adapter that just exited still needs its final output synced.
// The caller holds s.mu so removal from the two indexes is atomic.
func (s *Server) pruneRunHistoryLocked() {
	type completedRun struct {
		id    string
		ended time.Time
	}
	completed := make([]completedRun, 0, len(s.runs))
	for id, run := range s.runs {
		if ended, terminal := run.completion(); terminal {
			completed = append(completed, completedRun{id, ended})
		}
	}
	slices.SortFunc(completed, func(a, b completedRun) int {
		if order := b.ended.Compare(a.ended); order != 0 {
			return order
		}
		return strings.Compare(a.id, b.id)
	})

	active := len(s.runs) - len(completed)
	// Preserve the most recent status/idempotency records irrespective of
	// whether a reader has already caught up.
	var pending, history []*structuredSession
	cutoff := time.Now().Add(-time.Minute)
	for i, entry := range completed {
		if active+i >= maxRunHistory {
			delete(s.runs, entry.id)
			delete(s.structured, entry.id)
			continue
		}
		if session := s.structured[entry.id]; session != nil {
			session.mu.Lock()
			unread := session.acknowledged < session.next
			session.mu.Unlock()
			if unread && entry.ended.After(cutoff) {
				pending = append(pending, session)
			} else {
				history = append(history, session)
			}
		}
	}
	// Give late sync priority for a minute (more than two long polls).
	// Both groups are newest-first. Even if all readers disappear, enforce
	// the hard byte ceiling and preserve explicit gaps for late readers.
	remaining := maxStructuredHistoryBytes
	for _, session := range append(pending, history...) {
		session.mu.Lock()
		session.trimEventsLocked(remaining)
		remaining -= session.eventBytes
		session.mu.Unlock()
	}
}
