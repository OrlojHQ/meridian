package ports

import "github.com/OrlojHQ/meridian/internal/domain"

// BoardSummary is the stored part of a Capsule's board row. Missing optional
// records are nil, including when a Project has no checks configured.
type BoardSummary struct {
	Startup        *domain.StartupProgress
	Thread         *domain.Thread
	Run            *domain.Run
	LatestDelivery *domain.Delivery
	Link           *domain.ThreadLink
	// Children excludes removed Capsules. HasChildren preserves an empty
	// rollup when every subagent was removed.
	HasChildren bool
	Children    []domain.ThreadLink
	WorkQueue   *domain.WorkQueue
	// LeadListed includes a lead whose primary Thread is on another page.
	LeadListed       bool
	HasProjectChecks bool
	RemoteCI         *domain.RemoteCIWatch
	CheckRun         *domain.CheckRun
	Control          domain.CheckControl
	CheckGate        bool
}
