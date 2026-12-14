package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// Work queue runtime: PR merge reconciliation, subagent binding, lead
// advancement wakes, and coordination mailbox handlers (ADR 0071).

// reconcileWorkQueueOnPRTx updates any work queue item bound to watch.CapsuleID
// when a pull request is discovered, merged, or closed. Returns the item's
// GrantID when the pull request transitioned the item to done (merged) so the
// caller can immediately wake/advance the standing lead.
func (s *Service) reconcileWorkQueueOnPRTx(
	ctx context.Context, tx ports.Transaction, watch domain.RemoteCIWatch,
) (domain.CoordinationGrantID, string, error) {
	item, err := tx.GetWorkQueueItemByCapsule(ctx, watch.CapsuleID)
	if errors.Is(err, domain.ErrNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if item.State.Terminal() {
		return "", "", nil
	}
	queue, err := tx.GetWorkQueue(ctx, item.GrantID)
	if err != nil {
		return "", "", err
	}
	now := s.clock.Now().UTC()
	changed := false
	merged := false
	failed := false

	if watch.PullNumber > 0 && item.PullNumber != watch.PullNumber {
		item.PullNumber = watch.PullNumber
		changed = true
	}
	if watch.PullURL != "" && item.PullURL != watch.PullURL {
		item.PullURL = watch.PullURL
		changed = true
	}
	switch watch.PullState {
	case domain.PullRequestMerged:
		item.State = domain.WorkQueueItemDone
		item.FailureReason = ""
		item.CompletedAt = now
		changed = true
		merged = true
	case domain.PullRequestClosed:
		item.State = domain.WorkQueueItemFailed
		item.FailureReason = "pr_closed"
		item.CompletedAt = now
		changed = true
		failed = true
	default:
		if watch.PullNumber > 0 && item.State == domain.WorkQueueItemInProgress {
			item.State = domain.WorkQueueItemPROpen
			changed = true
		}
	}
	if !changed {
		return "", "", nil
	}
	prevItem := item.ResourceVersion
	item.ResourceVersion++
	item.UpdatedAt = now
	if err := tx.UpdateWorkQueueItem(ctx, item, prevItem); err != nil {
		return "", "", err
	}
	prevQ := queue.ResourceVersion
	if merged {
		queue.ConsecutiveFailures = 0
	} else if failed {
		queue.ConsecutiveFailures++
		if queue.ConsecutiveFailures >= queue.FailurePauseThreshold {
			queue.Paused = true
			queue.PauseReason = domain.WorkQueuePauseFailureThreshold
		}
	}
	queue.ResourceVersion++
	queue.UpdatedAt = now
	if err := tx.PutWorkQueue(ctx, queue, prevQ); err != nil {
		return "", "", err
	}
	eventType := "work_queue_item.updated"
	if merged {
		eventType = "work_queue_item.merged"
	} else if failed {
		eventType = "work_queue_item.failed"
	}
	data, _ := json.Marshal(map[string]any{
		"itemId":     string(item.ID),
		"state":      string(item.State),
		"pullNumber": item.PullNumber,
		"paused":     queue.Paused,
	})
	if err := s.appendEvent(ctx, tx, "work_queue", string(queue.GrantID), eventType, queue.ResourceVersion, data); err != nil {
		return "", "", err
	}
	if !merged {
		return "", "", nil
	}
	notice := fmt.Sprintf("Pull request #%d for queued task %q (%s) merged.", item.PullNumber, item.Title, item.ID)
	return queue.GrantID, notice, nil
}

// onWorkQueuePRMerged immediately runs a queue advancement pass for the grant
// whose item just merged. If the lead is mid-turn, CoordinationTick will pick
// up the next unblocked queued item once the lead becomes idle.
func (s *Service) onWorkQueuePRMerged(ctx context.Context, grantID domain.CoordinationGrantID, notice string) {
	if grantID == "" {
		return
	}
	var grant domain.CoordinationGrant
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		grant, err = reader.GetCoordinationGrant(ctx, grantID)
		return err
	}); err != nil {
		return
	}
	s.advanceWorkQueue(ctx, grant, notice)
}

// bindWorkQueueItemOnSpawnTx links a newly spawned subagent to the requested
// queue item, or auto-binds when exactly one in_progress item has no link yet.
func (s *Service) bindWorkQueueItemOnSpawnTx(
	ctx context.Context,
	tx ports.Transaction,
	grantID domain.CoordinationGrantID,
	requestedID domain.WorkQueueItemID,
	linkID domain.ThreadLinkID,
	capsuleID domain.CapsuleID,
	now time.Time,
) error {
	queue, err := tx.GetWorkQueue(ctx, grantID)
	if errors.Is(err, domain.ErrNotFound) {
		if requestedID != "" {
			return fmt.Errorf("%w: no work queue on this lead", domain.ErrNotFound)
		}
		return nil
	}
	if err != nil {
		return err
	}
	items, err := tx.ListWorkQueueItems(ctx, grantID)
	if err != nil {
		return err
	}
	var target *domain.WorkQueueItem
	if requestedID != "" {
		for index := range items {
			if items[index].ID == requestedID {
				target = &items[index]
				break
			}
		}
		if target == nil {
			return fmt.Errorf("%w: work queue item %q not found", domain.ErrNotFound, requestedID)
		}
		if target.State != domain.WorkQueueItemInProgress && target.State != domain.WorkQueueItemQueued {
			return fmt.Errorf("%w: work queue item %q is %s and cannot be bound", domain.ErrIllegalTransition, requestedID, target.State)
		}
	} else {
		var unbound []*domain.WorkQueueItem
		for index := range items {
			if items[index].State == domain.WorkQueueItemInProgress && items[index].LinkID == "" {
				unbound = append(unbound, &items[index])
			}
		}
		if len(unbound) != 1 {
			return nil
		}
		target = unbound[0]
	}
	prev := target.ResourceVersion
	target.LinkID = linkID
	target.CapsuleID = capsuleID
	if target.State == domain.WorkQueueItemQueued {
		target.State = domain.WorkQueueItemInProgress
		target.DispatchedAt = now
	}
	target.ResourceVersion++
	target.UpdatedAt = now
	if err := tx.UpdateWorkQueueItem(ctx, *target, prev); err != nil {
		return err
	}
	prevQ := queue.ResourceVersion
	queue.ResourceVersion++
	queue.UpdatedAt = now
	return tx.PutWorkQueue(ctx, queue, prevQ)
}

// reconcileWorkQueueLinks checks active items on a grant against their bound
// subagents and RemoteCI watches. Called during CoordinationTick.
func (s *Service) reconcileWorkQueueLinks(ctx context.Context, grant domain.CoordinationGrant) {
	var items []domain.WorkQueueItem
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, err := reader.GetWorkQueue(ctx, grant.ID); err != nil {
			return err
		}
		var err error
		items, err = reader.ListWorkQueueItems(ctx, grant.ID)
		return err
	}); err != nil {
		return
	}
	for _, item := range items {
		if !item.State.Active() || (item.CapsuleID == "" && item.LinkID == "") {
			continue
		}
		// Check latest RemoteCI watch first (catches PRs recorded before bind).
		if item.CapsuleID != "" {
			var watch domain.RemoteCIWatch
			hasWatch := false
			_ = s.store.View(ctx, func(reader ports.Reader) error {
				w, err := reader.LatestRemoteCI(ctx, item.CapsuleID)
				if err == nil {
					watch = w
					hasWatch = true
				}
				return nil
			})
			if hasWatch {
				if workQueueNeedsPRReconcile(item, watch) {
					var mergedGrant domain.CoordinationGrantID
					var notice string
					_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
						var err error
						mergedGrant, notice, err = s.reconcileWorkQueueOnPRTx(ctx, tx, watch)
						return err
					})
					if mergedGrant != "" {
						s.onWorkQueuePRMerged(ctx, mergedGrant, notice)
					}
				}
				continue
			}
		}
		// If still in_progress with no PR, check whether the bound subagent failed or closed.
		if item.State != domain.WorkQueueItemInProgress || item.LinkID == "" {
			continue
		}
		var link domain.ThreadLink
		if err := s.store.View(ctx, func(reader ports.Reader) error {
			var err error
			link, err = reader.GetThreadLink(ctx, item.LinkID)
			return err
		}); err != nil {
			continue
		}
		failReason := ""
		if link.LastReportStatus == "failed" {
			failReason = "subagent_failed"
		} else if link.State == domain.LinkClosed {
			failReason = "subagent_closed"
		} else if s.linkPhase(ctx, link) == coordproto.PhaseFailed {
			failReason = "subagent_failed"
		}
		if failReason == "" {
			continue
		}
		_ = s.failWorkQueueItem(ctx, grant.ID, item.ID, failReason)
	}
}

func workQueueNeedsPRReconcile(item domain.WorkQueueItem, watch domain.RemoteCIWatch) bool {
	if item.State.Terminal() {
		return false
	}
	if watch.PullNumber > 0 && item.PullNumber != watch.PullNumber {
		return true
	}
	if watch.PullURL != "" && item.PullURL != watch.PullURL {
		return true
	}
	switch watch.PullState {
	case domain.PullRequestMerged, domain.PullRequestClosed:
		return true
	default:
		return watch.PullNumber > 0 && item.State == domain.WorkQueueItemInProgress
	}
}

func (s *Service) failWorkQueueItem(
	ctx context.Context, grantID domain.CoordinationGrantID, itemID domain.WorkQueueItemID, reason string,
) error {
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		item, err := tx.GetWorkQueueItem(ctx, itemID)
		if err != nil || item.GrantID != grantID || item.State.Terminal() {
			return err
		}
		queue, err := tx.GetWorkQueue(ctx, grantID)
		if err != nil {
			return err
		}
		now := s.clock.Now().UTC()
		prevItem := item.ResourceVersion
		item.State = domain.WorkQueueItemFailed
		item.FailureReason = reason
		item.CompletedAt = now
		item.ResourceVersion++
		item.UpdatedAt = now
		if err := tx.UpdateWorkQueueItem(ctx, item, prevItem); err != nil {
			return err
		}
		prevQ := queue.ResourceVersion
		queue.ConsecutiveFailures++
		if queue.ConsecutiveFailures >= queue.FailurePauseThreshold {
			queue.Paused = true
			queue.PauseReason = domain.WorkQueuePauseFailureThreshold
		}
		queue.ResourceVersion++
		queue.UpdatedAt = now
		if err := tx.PutWorkQueue(ctx, queue, prevQ); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]any{
			"itemId":              string(item.ID),
			"failureReason":       reason,
			"consecutiveFailures": queue.ConsecutiveFailures,
			"paused":              queue.Paused,
		})
		return s.appendEvent(ctx, tx, "work_queue", string(grantID), "work_queue_item.failed", queue.ResourceVersion, data)
	})
}

// advanceWorkQueue wakes an idle standing lead with the next unblocked queued
// item when the queue is active, has concurrency headroom, and the grant has
// remaining unattended time and spawn budget. Never updates lastOperatorAt.
func (s *Service) advanceWorkQueue(ctx context.Context, grant domain.CoordinationGrant, mergedNotice string) {
	now := s.clock.Now().UTC()
	if !mailboxOpen(grant) || !grant.Usable(now) {
		return
	}
	if s.structured == nil || s.transcriptKey == nil || s.secretKey == nil {
		return
	}
	var queue domain.WorkQueue
	var items []domain.WorkQueueItem
	var spawnsInWindow int
	var liveTotal int
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		queue, err = reader.GetWorkQueue(ctx, grant.ID)
		if err != nil {
			return err
		}
		items, err = reader.ListWorkQueueItems(ctx, grant.ID)
		if err != nil {
			return err
		}
		spawnsInWindow, err = reader.CountThreadLinksByGrantSince(ctx, grant.ID, domain.SpawnWindowStart(now))
		if err != nil {
			return err
		}
		if s.coordMaxLive > 0 {
			liveTotal, err = reader.CountLiveCapsules(ctx)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return
	}
	if queue.Paused {
		return
	}
	// Respect rolling 24h spawn caps and installation --max-live-capsules.
	if spawnsInWindow >= min(grant.MaxChildren, grant.MaxDescendants) {
		return
	}
	if s.coordMaxLive > 0 && liveTotal >= s.coordMaxLive {
		return
	}
	activeCount := 0
	stateByID := make(map[domain.WorkQueueItemID]domain.WorkQueueItemState, len(items))
	for _, item := range items {
		stateByID[item.ID] = item.State
		if item.State.Active() {
			activeCount++
		}
	}
	if activeCount >= effectiveQueueConcurrency(queue, grant) {
		return
	}
	var next *domain.WorkQueueItem
	for index := range items {
		candidate := &items[index]
		if candidate.State != domain.WorkQueueItemQueued {
			continue
		}
		if candidate.AfterItemID != "" && stateByID[candidate.AfterItemID] != domain.WorkQueueItemDone {
			continue
		}
		next = candidate
		break
	}
	if next == nil {
		return
	}

	thread, err := s.GetThread(ctx, grant.RootThreadID)
	if err != nil || thread.State != domain.ThreadActive || thread.CurrentRunID == "" {
		return
	}
	if err := s.SyncThread(ctx, thread.ID); err != nil {
		return
	}
	if thread, err = s.GetThread(ctx, grant.RootThreadID); err != nil {
		return
	}
	attention, err := s.ThreadAttention(ctx, thread)
	if err != nil || attention.Awaiting != nil || attention.Turn != ThreadTurnIdle {
		return
	}
	content, err := s.openWorkQueueItemContent(*next)
	if err != nil {
		return
	}
	text := formatWorkQueueWake(next, content, mergedNotice)
	key := fmt.Sprintf("queue-dispatch-%s-%d", next.ID, next.ResourceVersion)
	payload := persistedThreadBlock{
		Content: text,
		Origin:  &ThreadOrigin{Source: OriginWorkQueue, Kind: OriginFromQueue},
	}
	frame := func(messageID domain.ThreadMessageID, thread domain.Thread, saved persistedThreadBlock) adapterproto.Frame {
		return adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
			ID: string(messageID), SessionID: string(thread.ID), Role: adapterproto.RoleUser,
			Content: saved.Content,
		}
	}
	_, _ = s.appendAndSendHook(ctx, thread.ID, 0, key, "work-queue-dispatch",
		domain.ThreadRoleUser, domain.ThreadMessagePrompt, domain.ThreadBlockText, payload, frame,
		func(tx ports.Transaction, _ domain.Thread, _ domain.ThreadMessageID, at time.Time) error {
			current, err := tx.GetWorkQueueItem(ctx, next.ID)
			if err != nil {
				return err
			}
			if current.State != domain.WorkQueueItemQueued || current.ResourceVersion != next.ResourceVersion {
				return domain.ErrConflict
			}
			currentQ, err := tx.GetWorkQueue(ctx, grant.ID)
			if err != nil {
				return err
			}
			if currentQ.Paused {
				return domain.ErrConflict
			}
			prevItem := current.ResourceVersion
			current.State = domain.WorkQueueItemInProgress
			current.DispatchedAt = at
			current.ResourceVersion++
			current.UpdatedAt = at
			if err := tx.UpdateWorkQueueItem(ctx, current, prevItem); err != nil {
				return err
			}
			prevQ := currentQ.ResourceVersion
			currentQ.ResourceVersion++
			currentQ.UpdatedAt = at
			if err := tx.PutWorkQueue(ctx, currentQ, prevQ); err != nil {
				return err
			}
			data, _ := json.Marshal(map[string]any{
				"itemId": string(current.ID),
				"state":  string(current.State),
			})
			return s.appendEvent(ctx, tx, "work_queue", string(grant.ID), "work_queue_item.dispatched", currentQ.ResourceVersion, data)
		})
}

func formatWorkQueueWake(item *domain.WorkQueueItem, content workQueueItemContent, mergedNotice string) string {
	var b strings.Builder
	b.WriteString("[Meridian work queue] ")
	if mergedNotice != "" {
		b.WriteString(mergedNotice)
		b.WriteString(" ")
	}
	fmt.Fprintf(&b, "Next queued task is ready to start.\n\n")
	fmt.Fprintf(&b, "- Queue item ID: %s\n", item.ID)
	fmt.Fprintf(&b, "- Title: %s\n", item.Title)
	if content.IssueRef != "" {
		fmt.Fprintf(&b, "- Issue reference: %s\n", content.IssueRef)
	}
	if content.Harness != "" {
		fmt.Fprintf(&b, "- Preferred harness: %s\n", content.Harness)
	}
	if content.Model != "" {
		fmt.Fprintf(&b, "- Preferred model: %s\n", content.Model)
	}
	if content.Prompt != "" {
		b.WriteString("\nTask prompt:\n")
		b.WriteString(content.Prompt)
		if !strings.HasSuffix(content.Prompt, "\n") {
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, "\nStart a subagent for this task using the coordination spawn tool with queueItem=%q so Meridian tracks its pull request and advances the queue automatically when the pull request merges.", item.ID)
	b.WriteString(" The board tracks dispatch. Skip routine announcements; surface blockers, decisions or a new outcome.")
	return b.String()
}

// coordQueueAdd handles meridian_queue_add from a standing lead Capsule.
func (s *Service) coordQueueAdd(
	ctx context.Context, grant domain.CoordinationGrant, capsule domain.Capsule, request coordproto.Request,
) coordproto.Response {
	if err := s.workQueueSupported(); err != nil {
		return coordproto.Fail(coordproto.CodeUnavailable, "work queues are not available on this Station")
	}
	var view WorkQueueItemView
	var project domain.Project
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		project, err = tx.GetProject(ctx, grant.ProjectID)
		if err != nil {
			return err
		}
		view, err = s.addWorkQueueItemTx(ctx, tx, grant, project, WorkQueueItemInput{
			Title:       request.Title,
			Prompt:      request.Prompt,
			IssueRef:    request.IssueRef,
			Harness:     request.Harness,
			Model:       request.Model,
			AfterItemID: domain.WorkQueueItemID(request.AfterItemID),
		}, domain.WorkQueueCreatorLead, "coord:"+string(capsule.ID)+":"+request.Key)
		return err
	})
	if err != nil {
		return workQueueCoordError(err)
	}
	resp := coordproto.OK()
	resp.QueueItem = &coordproto.QueueItem{
		ID:          view.ID,
		Position:    view.Position,
		Title:       view.Title,
		AfterItemID: view.AfterItemID,
		State:       view.State,
		CreatedBy:   view.CreatedBy,
		IssueRef:    view.IssueRef,
	}
	return resp
}

// coordQueueList handles meridian_queue_list from a standing lead Capsule.
func (s *Service) coordQueueList(ctx context.Context, grant domain.CoordinationGrant) coordproto.Response {
	if err := s.workQueueSupported(); err != nil {
		return coordproto.Fail(coordproto.CodeUnavailable, "work queues are not available on this Station")
	}
	var view WorkQueueView
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		view, err = s.workQueueViewTx(ctx, reader, grant)
		return err
	})
	if err != nil {
		return workQueueCoordError(err)
	}
	items := make([]coordproto.QueueItem, 0, len(view.Items))
	for _, item := range view.Items {
		items = append(items, coordproto.QueueItem{
			ID:            item.ID,
			Position:      item.Position,
			Title:         item.Title,
			AfterItemID:   item.AfterItemID,
			State:         item.State,
			CreatedBy:     item.CreatedBy,
			LinkID:        item.LinkID,
			PullNumber:    item.PullNumber,
			PullURL:       item.PullURL,
			FailureReason: item.FailureReason,
			IssueRef:      item.IssueRef,
		})
	}
	resp := coordproto.OK()
	resp.Queue = &coordproto.QueueState{
		MaxConcurrent:          view.MaxConcurrent,
		EffectiveMaxConcurrent: view.EffectiveMaxConcurrent,
		FailurePauseThreshold:  view.FailurePauseThreshold,
		Paused:                 view.Paused,
		PauseReason:            view.PauseReason,
		ConsecutiveFailures:    view.ConsecutiveFailures,
		Items:                  items,
	}
	return resp
}

func workQueueCoordError(err error) coordproto.Response {
	switch {
	case errors.Is(err, domain.ErrResourceExhausted):
		return coordproto.Fail(coordproto.CodeRateLimited, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		return coordproto.Fail(coordproto.CodeNotFound, err.Error())
	case errors.Is(err, domain.ErrConflict):
		return coordproto.Fail(coordproto.CodeConflict, err.Error())
	case errors.Is(err, domain.ErrIllegalTransition):
		return coordproto.Fail(coordproto.CodeGrantInactive, err.Error())
	case errors.Is(err, domain.ErrInvalid):
		return coordproto.Fail(coordproto.CodeInvalidRequest, err.Error())
	default:
		return coordproto.Fail(coordproto.CodeInternal, "work queue request failed")
	}
}
