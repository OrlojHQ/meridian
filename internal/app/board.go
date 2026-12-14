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
	Offset    int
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
	Items      []BoardItem
	Truncated  bool
	NextOffset int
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
	var nextOffset int
	var summaries map[domain.CapsuleID]*ports.BoardSummary
	scope, err := scopeOf(ctx)
	if err != nil {
		return Board{}, err
	}
	err = s.store.View(ctx, func(reader ports.Reader) error {
		page := ports.Page{Offset: query.Offset, Limit: boardMaxCapsules}
		capsules, more, err := reader.ListBoardCapsules(ctx, scope.keyOwner(), query.ProjectID, page)
		if err != nil {
			return err
		}
		// The cursor counts scanned Capsules, not visible rows. A page may
		// contain only quiet children folded under leads on other pages.
		if more {
			nextOffset = query.Offset + len(capsules)
		}
		ids := make([]domain.CapsuleID, len(capsules))
		for i := range capsules {
			ids[i] = capsules[i].ID
		}
		summaries, err = reader.BoardSummaries(ctx, ids)
		if err != nil {
			return err
		}
		checks := &boardChecksReader{Reader: reader, summaries: summaries}
		items = make([]BoardItem, 0, len(capsules))
		for _, capsule := range capsules {
			item, err := s.boardItemIn(ctx, checks, capsule)
			if err != nil {
				return err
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
		if err := s.setBoardStatus(ctx, item); err != nil {
			return Board{}, err
		}
		summary := summaries[item.Capsule.ID]
		if !summary.HasChildren {
			continue
		}
		rollup := ChildRollup{}
		for _, link := range summary.Children {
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

	visible := items[:0]
	for _, item := range items {
		if item.Capsule.Role == domain.CapsuleSub {
			item.Surfaced = item.Status == BoardNeedsYou
			switch {
			case !summaries[item.Capsule.ID].LeadListed:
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
	return Board{Items: visible, Truncated: nextOffset != 0, NextOffset: nextOffset}, nil
}

func (s *Service) boardItem(ctx context.Context, capsule domain.Capsule) (BoardItem, error) {
	var item BoardItem
	err := s.store.View(ctx, func(reader ports.Reader) error {
		summaries, err := reader.BoardSummaries(ctx, []domain.CapsuleID{capsule.ID})
		if err != nil {
			return err
		}
		item, err = s.boardItemIn(ctx, &boardChecksReader{Reader: reader, summaries: summaries}, capsule)
		return err
	})
	if err != nil {
		return BoardItem{}, err
	}
	if err := s.setBoardStatus(ctx, &item); err != nil {
		return BoardItem{}, err
	}
	return item, nil
}

func (s *Service) setBoardStatus(ctx context.Context, item *BoardItem) error {
	if item.Thread != nil {
		attention, err := s.ThreadAttention(ctx, *item.Thread)
		if err != nil &&
			!errors.Is(err, domain.ErrTranscriptCorrupt) && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		item.Attention = attention
	}
	item.Status, item.Since, item.NeedsYou = boardStatus(*item)
	return nil
}

func (s *Service) boardItemIn(ctx context.Context, reader *boardChecksReader, capsule domain.Capsule) (BoardItem, error) {
	row := reader.summaries[capsule.ID]
	if row == nil {
		return BoardItem{}, domain.ErrNotFound
	}
	s.attachCapsuleExpiry(&capsule)
	capsule.Startup = row.Startup
	item := BoardItem{
		Capsule: capsule, Thread: row.Thread, Run: row.Run, LatestDelivery: row.LatestDelivery,
		Link: row.Link, WorkQueue: row.WorkQueue,
	}
	if !row.HasProjectChecks && row.RemoteCI == nil {
		return item, nil
	}
	summary, ok, err := s.summaryIn(ctx, reader, capsule)
	if err != nil {
		return BoardItem{}, err
	}
	if ok {
		item.Checks = &summary
	}
	return item, nil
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
