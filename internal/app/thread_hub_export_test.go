package app

import "github.com/OrlojHQ/meridian/internal/domain"

// IsThreadWatchedForTest exposes threadHub pump state for package app_test.
func IsThreadWatchedForTest(s *Service, id domain.ThreadID) bool {
	return s.isThreadWatched(id)
}
