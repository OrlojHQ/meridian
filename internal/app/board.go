package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// The board is built from content-free summaries: Capsule, Thread, Run,
// Delivery and ThreadLink rows plus the in-memory Thread attention. It never
// reads transcript content beyond that derivation and never polls Git.

// BoardStatus is the group a board row sorts into.
type BoardStatus string

const (
	BoardNeedsYou       BoardStatus = "needs_you"
	BoardWorking        BoardStatus = "working"
	BoardPROpen         BoardStatus = "pr_open"
	BoardReadyForReview BoardStatus = "ready_for_review"
	BoardIdle           BoardStatus = "idle"
	BoardPaused         BoardStatus = "paused"
	BoardSealed         BoardStatus = "sealed"
)

var boardStatusOrder = []BoardStatus{
	BoardNeedsYou, BoardWorking, BoardPROpen, BoardReadyForReview, BoardIdle, BoardPaused, BoardSealed,
}

// BoardAttention says why a row needs the operator.
type BoardAttention string

const (
	BoardAttentionPermission       BoardAttention = "permission"
	BoardAttentionInput            BoardAttention = "input"
	BoardAttentionFailed           BoardAttention = "failed"
	BoardAttentionSpawnApproval    BoardAttention = "spawn_approval"
	BoardAttentionProposedDelivery BoardAttention = "proposed_delivery"
	BoardAttentionChecksPassed     BoardAttention = "checks_passed"
	BoardAttentionChecksFailing    BoardAttention = "checks_failing"
	BoardAttentionChecksError      BoardAttention = "checks_error"
	BoardAttentionCIPassed         BoardAttention = "ci_passed"
	BoardAttentionCIFailing        BoardAttention = "ci_failing"
	BoardAttentionCIReconnect      BoardAttention = "ci_reconnect"
	BoardAttentionCIConnect        BoardAttention = "ci_connect"
	BoardAttentionCIUnreadable     BoardAttention = "ci_unreadable"
	BoardAttentionQueuePaused      BoardAttention = "queue_paused"
)

// BoardExpand chooses which subagent Capsules get their own rows.
type BoardExpand string

const (
	// BoardExpandAttention lists main Capsules plus subagents that need the
	// operator. It is the default.
	BoardExpandAttention BoardExpand = "attention"
	BoardExpandAll       BoardExpand = "all"
	BoardExpandNone      BoardExpand = "none"
)

// boardMaxCapsules bounds one board read; the page says when it was cut.
const boardMaxCapsules = 500

type BoardQuery struct {
	ProjectID domain.ProjectID
	Expand    BoardExpand
}

// ChildRollup counts a lead's subagents by state. Subagents whose Capsule the
// operator removed are not counted.
type ChildRollup struct {
	Total    int
	Working  int
	Idle     int
	Done     int
	NeedsYou int
	Failed   int
	// Archived counts auto-archived subagents. They are also counted as done.
	Archived int
}

type BoardItem struct {
	Capsule        domain.Capsule
	Thread         *domain.Thread
	Run            *domain.Run
	Attention      ThreadAttention
	LatestDelivery *domain.Delivery
	Link           *domain.ThreadLink
	Status         BoardStatus
	Since          time.Time
	NeedsYou       BoardAttention
	Rollup         *ChildRollup
	// Surfaced marks a subagent listed on its own because it needs the operator.
	Surfaced  bool
	Checks    *ChecksSummaryView
	WorkQueue *domain.WorkQueue
}

type Board struct {
	Items     []BoardItem
	Truncated bool
}

func (s *Service) Board(ctx context.Context, query BoardQuery) (Board, error) {
	if err := requirePrincipal(ctx); err != nil {
		return Board{}, err
	}
	switch query.Expand {
	case "":
		query.Expand = BoardExpandAttention
	case BoardExpandAttention, BoardExpandAll, BoardExpandNone:
	default:
		return Board{}, fmt.Errorf("%w: expand must be attention, all or none", domain.ErrInvalid)
	}
	var items []BoardItem
	var truncated bool
	byThread := make(map[domain.ThreadID]int)
	scope, err := scopeOf(ctx)
	if err != nil {
		return Board{}, err
	}
	err = s.store.View(ctx, func(reader ports.Reader) error {
		capsules, cut, err := s.boardCapsulesIn(ctx, reader, scope.keyOwner(), query.ProjectID)
		if err != nil {
			return err
		}
		truncated = cut
		items = make([]BoardItem, 0, len(capsules))
		for _, capsule := range capsules {
			item, err := s.boardItemIn(ctx, reader, capsule)
			if err != nil {
				return err
			}
			if item.Thread != nil {
				byThread[item.Thread.ID] = len(items)
			}
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return Board{}, err
	}
	for index := range items {
		item := &items[index]
		if item.Thread != nil {
			if item.Attention, err = s.ThreadAttention(ctx, *item.Thread); err != nil &&
				!errors.Is(err, domain.ErrTranscriptCorrupt) && !errors.Is(err, domain.ErrNotFound) {
				return Board{}, err
			}
		}
		item.Status, item.Since, item.NeedsYou = boardStatus(*item)
	}
	for index := range items {
		item := &items[index]
		if item.Thread == nil {
			continue
		}
		links, err := s.ListThreadLinks(ctx, item.Thread.ID)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return Board{}, err
		}
		if len(links) == 0 {
			continue
		}
		// A subagent the operator removed no longer belongs to the lead, so
		// it is left out of the counts.
		rollup := ChildRollup{}
		for _, link := range links {
			if s.ThreadLinkCapsuleRemoved(ctx, link) {
				continue
			}
			rollup.Total++
			if !link.ArchivedAt.IsZero() {
				rollup.Archived++
				rollup.Done++
				continue
			}
			switch s.linkPhase(ctx, link) {
			case coordproto.PhaseAwaiting:
				rollup.NeedsYou++
			case coordproto.PhaseFailed:
				rollup.Failed++
			case coordproto.PhaseEnded:
				rollup.Done++
			case coordproto.PhaseIdle:
				rollup.Idle++
			default:
				rollup.Working++
			}
		}
		item.Rollup = &rollup
	}

	visible := make([]BoardItem, 0, len(items))
	for _, item := range items {
		if item.Capsule.Role == domain.CapsuleSub {
			_, leadListed := byThread[item.Capsule.LeadThreadID]
			item.Surfaced = item.Status == BoardNeedsYou
			switch {
			case !leadListed:
				// A subagent whose lead is gone is never hidden.
			case query.Expand == BoardExpandAll:
			case query.Expand == BoardExpandAttention && item.Surfaced:
			default:
				continue
			}
		}
		visible = append(visible, item)
	}
	slices.SortStableFunc(visible, func(a, b BoardItem) int {
		if order := slices.Index(boardStatusOrder, a.Status) - slices.Index(boardStatusOrder, b.Status); order != 0 {
			return order
		}
		if a.Status == BoardNeedsYou {
			return a.Since.Compare(b.Since)
		}
		return b.Since.Compare(a.Since)
	})
	return Board{Items: visible, Truncated: truncated}, nil
}

func (s *Service) boardCapsulesIn(
	ctx context.Context, reader ports.Reader, keyOwner domain.UserID, projectID domain.ProjectID,
) ([]domain.Capsule, bool, error) {
	var capsules []domain.Capsule
	truncated := false
	var projects []domain.ProjectID
	if projectID != "" {
		if _, err := reader.GetProject(ctx, projectID); err != nil {
			return nil, false, err
		}
		projects = []domain.ProjectID{projectID}
	} else {
		for offset := 0; ; {
			page, more, err := reader.ListProjects(ctx, keyOwner, ports.Page{Offset: offset, Limit: 100})
			if err != nil {
				return nil, false, err
			}
			for _, project := range page {
				projects = append(projects, project.ID)
			}
			if !more {
				break
			}
			offset += len(page)
		}
	}
	for _, id := range projects {
		for offset := 0; ; {
			page, more, err := reader.ListCapsules(ctx, id, "", ports.Page{Offset: offset, Limit: 100})
			if err != nil {
				return nil, false, err
			}
			for _, capsule := range page {
				if capsule.State == domain.CapsuleDeleted {
					continue
				}
				if len(capsules) == boardMaxCapsules {
					truncated = true
					return capsules, truncated, nil
				}
				capsules = append(capsules, capsule)
			}
			if !more {
				break
			}
			offset += len(page)
		}
	}
	return capsules, truncated, nil
}

func (s *Service) boardItem(ctx context.Context, capsule domain.Capsule) (BoardItem, error) {
	var item BoardItem
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		item, err = s.boardItemIn(ctx, reader, capsule)
		return err
	})
	if err != nil {
		return BoardItem{}, err
	}
	if item.Thread != nil {
		if item.Attention, err = s.ThreadAttention(ctx, *item.Thread); err != nil &&
			!errors.Is(err, domain.ErrTranscriptCorrupt) && !errors.Is(err, domain.ErrNotFound) {
			return BoardItem{}, err
		}
	}
	item.Status, item.Since, item.NeedsYou = boardStatus(item)
	return item, nil
}

func (s *Service) boardItemIn(ctx context.Context, reader ports.Reader, capsule domain.Capsule) (BoardItem, error) {
	s.attachCapsuleExpiry(&capsule)
	item := BoardItem{Capsule: capsule}
	if err := loadStartup(ctx, reader, &item.Capsule); err != nil {
		return BoardItem{}, err
	}
	threads, _, err := reader.ListThreads(ctx, capsule.ID, ports.Page{Limit: 100})
	if err != nil {
		return BoardItem{}, err
	}
	item.Thread = primaryThread(threads)
	if item.Thread != nil && item.Thread.CurrentRunID != "" {
		run, err := reader.GetRun(ctx, item.Thread.CurrentRunID)
		if err == nil {
			item.Run = &run
		} else if !errors.Is(err, domain.ErrNotFound) {
			return BoardItem{}, err
		}
	}
	if item.Run == nil {
		run, err := reader.LatestRun(ctx, capsule.ID)
		if err == nil {
			item.Run = &run
		} else if !errors.Is(err, domain.ErrNotFound) {
			return BoardItem{}, err
		}
	}
	deliveries, _, err := reader.ListDeliveries(ctx, capsule.ID, ports.Page{Limit: 1})
	if err != nil {
		return BoardItem{}, err
	}
	if len(deliveries) > 0 {
		item.LatestDelivery = &deliveries[0]
	}
	if capsule.LinkID != "" {
		link, err := reader.GetThreadLink(ctx, capsule.LinkID)
		if err == nil {
			item.Link = &link
		} else if !errors.Is(err, domain.ErrNotFound) {
			return BoardItem{}, err
		}
	}
	summary, ok, err := s.summaryIn(ctx, reader, capsule)
	if err != nil {
		return BoardItem{}, err
	}
	if ok {
		item.Checks = &summary
	}
	if item.Thread != nil {
		if grant, err := reader.GetCoordinationGrantByRootThread(ctx, item.Thread.ID); err == nil {
			if queue, err := reader.GetWorkQueue(ctx, grant.ID); err == nil {
				item.WorkQueue = &queue
			} else if !errors.Is(err, domain.ErrNotFound) {
				return BoardItem{}, err
			}
		} else if !errors.Is(err, domain.ErrNotFound) {
			return BoardItem{}, err
		}
	}
	return item, nil
}

// primaryThread is the Thread a Capsule's row stands for: its most recently
// updated active Thread, or else its most recent retained one.
func primaryThread(threads []domain.Thread) *domain.Thread {
	var active, retained *domain.Thread
	for index := range threads {
		thread := &threads[index]
		switch thread.State {
		case domain.ThreadDeleted:
			continue
		case domain.ThreadActive:
			if active == nil || thread.UpdatedAt.After(active.UpdatedAt) {
				active = thread
			}
		}
		if retained == nil || thread.UpdatedAt.After(retained.UpdatedAt) {
			retained = thread
		}
	}
	if active != nil {
		return active
	}
	return retained
}

func remoteCIBoard(item BoardItem) (BoardStatus, time.Time, BoardAttention, bool) {
	if item.Checks == nil || item.Checks.RemoteCI == nil {
		return "", time.Time{}, "", false
	}
	ci := item.Checks.RemoteCI
	if !domain.PullRequestState(ci.PullState).Active() {
		return "", time.Time{}, "", false
	}
	since := item.Capsule.UpdatedAt
	switch domain.RemoteCIState(ci.State) {
	case domain.RemoteCIWaiting:
		return BoardWorking, since, "", true
	case domain.RemoteCIFailing:
		if ci.ReworkSent && ci.Attempt < ci.MaxAttempts {
			return BoardWorking, since, "", true
		}
		return BoardNeedsYou, since, BoardAttentionCIFailing, true
	case domain.RemoteCIReconnect:
		return BoardNeedsYou, since, BoardAttentionCIReconnect, true
	case domain.RemoteCIConnect:
		return BoardNeedsYou, since, BoardAttentionCIConnect, true
	case domain.RemoteCIUnreadable:
		return BoardNeedsYou, since, BoardAttentionCIUnreadable, true
	case domain.RemoteCIPassed:
		if item.Attention.Turn == ThreadTurnWorking {
			return "", time.Time{}, "", false
		}
		if ci.PullRequestURL != "" {
			return BoardPROpen, since, "", true
		}
		return BoardReadyForReview, since, "", true
	default:
		return "", time.Time{}, "", false
	}
}

func boardStatus(item BoardItem) (BoardStatus, time.Time, BoardAttention) {
	capsule, run := item.Capsule, item.Run
	if item.Link != nil && item.Link.State == domain.LinkPendingApproval {
		return BoardNeedsYou, item.Link.CreatedAt, BoardAttentionSpawnApproval
	}
	if item.Link != nil && item.Link.CloseReason == domain.LinkDenied {
		return BoardIdle, item.Link.UpdatedAt, ""
	}
	switch {
	case capsule.State == domain.CapsuleSealed:
		return BoardSealed, capsule.UpdatedAt, ""
	case capsule.State == domain.CapsuleFailed:
		return BoardNeedsYou, capsule.UpdatedAt, BoardAttentionFailed
	case capsule.State == domain.CapsuleDeleting, capsule.DesiredState == domain.IntentDeleted,
		capsule.State == domain.CapsuleCreating, capsule.State == domain.CapsulePreparing:
		return BoardWorking, capsule.UpdatedAt, ""
	case capsule.State == domain.CapsulePaused && capsule.DesiredState == domain.IntentReady:
		return BoardWorking, capsule.UpdatedAt, ""
	case capsule.State == domain.CapsulePaused:
		if delivered(item.LatestDelivery) {
			return BoardPROpen, item.LatestDelivery.UpdatedAt, ""
		}
		return BoardPaused, capsule.UpdatedAt, ""
	case capsule.DesiredState != domain.IntentReady, capsule.Maintenance != "":
		return BoardWorking, capsule.UpdatedAt, ""
	}
	if delivery := item.LatestDelivery; delivery != nil && delivery.State == domain.DeliveryProposed &&
		(item.Checks == nil || !item.Checks.ProposalWithheld) {
		return BoardNeedsYou, delivery.UpdatedAt, BoardAttentionProposedDelivery
	}
	if awaiting := item.Attention.Awaiting; awaiting != nil {
		reason := BoardAttentionInput
		if awaiting.Kind == ThreadAwaitingPermission {
			reason = BoardAttentionPermission
		}
		return BoardNeedsYou, awaiting.Since, reason
	}
	if run != nil && run.State == domain.RunFailed {
		return BoardNeedsYou, runFinishedAt(*run), BoardAttentionFailed
	}
	if item.WorkQueue != nil && item.WorkQueue.Paused && item.WorkQueue.PauseReason == domain.WorkQueuePauseFailureThreshold {
		return BoardNeedsYou, item.WorkQueue.UpdatedAt, BoardAttentionQueuePaused
	}
	if delivery := item.LatestDelivery; delivery != nil && delivery.State.Executable() {
		return BoardWorking, delivery.UpdatedAt, ""
	}
	if item.Checks != nil {
		switch domain.CheckPhase(item.Checks.Phase) {
		case domain.CheckPhaseQueued, domain.CheckPhaseRunning, domain.CheckPhaseReworking, domain.CheckPhaseStale:
			return BoardWorking, capsule.UpdatedAt, ""
		}
	}
	if status, since, reason, ok := remoteCIBoard(item); ok {
		return status, since, reason
	}
	if item.Checks != nil && item.Checks.Phase != "" && item.Attention.Turn != ThreadTurnWorking {
		since := capsule.UpdatedAt
		if item.Checks.FinishedAt != nil {
			since = *item.Checks.FinishedAt
		}
		switch domain.CheckPhase(item.Checks.Phase) {
		case domain.CheckPhaseFailing:
			return BoardNeedsYou, since, BoardAttentionChecksFailing
		case domain.CheckPhaseError:
			return BoardNeedsYou, since, BoardAttentionChecksError
		case domain.CheckPhasePassed:
			if delivered(item.LatestDelivery) {
				return BoardPROpen, item.LatestDelivery.UpdatedAt, ""
			}
			return BoardReadyForReview, since, ""
		}
	}
	sessionIdle := item.Attention.Turn == ThreadTurnIdle
	if run != nil && !run.State.Terminal() && !sessionIdle {
		since := run.CreatedAt
		if !run.StartedAt.IsZero() {
			since = run.StartedAt
		}
		return BoardWorking, since, ""
	}
	if delivered(item.LatestDelivery) {
		return BoardPROpen, item.LatestDelivery.UpdatedAt, ""
	}
	switch {
	case run == nil:
		return BoardIdle, capsule.UpdatedAt, ""
	case sessionIdle:
		since := run.UpdatedAt
		if item.Thread != nil {
			since = item.Thread.UpdatedAt
		}
		return BoardIdle, since, ""
	case run.State.Terminal():
		return BoardReadyForReview, runFinishedAt(*run), ""
	}
	return BoardIdle, run.UpdatedAt, ""
}

func delivered(delivery *domain.Delivery) bool {
	return delivery != nil && delivery.State == domain.DeliverySucceeded && delivery.ResultPullRequestURL != ""
}

func runFinishedAt(run domain.Run) time.Time {
	if !run.FinishedAt.IsZero() {
		return run.FinishedAt
	}
	return run.UpdatedAt
}
