package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// Standing lead work queues (ADR 0071). A standing lead's CoordinationGrant
// may hold one flat, ordered queue of coding tasks driven by PR merges.

const (
	OriginWorkQueue = "work_queue"
	OriginFromQueue = "from_queue"
)

// WorkQueueSummary is the content-free rollup of a lead's work queue.
type WorkQueueSummary struct {
	Total      int `json:"total"`
	Queued     int `json:"queued"`
	InProgress int `json:"inProgress"`
	PROpen     int `json:"prOpen"`
	Done       int `json:"done"`
	Failed     int `json:"failed"`
	Skipped    int `json:"skipped"`
}

// WorkQueueItemView is one work queue item as its owner or lead sees it.
type WorkQueueItemView struct {
	ID              string                 `json:"id"`
	GrantID         string                 `json:"grantId"`
	Position        int                    `json:"position"`
	Title           string                 `json:"title"`
	Prompt          string                 `json:"prompt"`
	IssueRef        string                 `json:"issueRef,omitempty"`
	Harness         string                 `json:"harness,omitempty"`
	Model           string                 `json:"model,omitempty"`
	AfterItemID     string                 `json:"afterItemId,omitempty"`
	State           string                 `json:"state"`
	CreatedBy       string                 `json:"createdBy"`
	LinkID          string                 `json:"linkId,omitempty"`
	CapsuleID       string                 `json:"capsuleId,omitempty"`
	PullNumber      int64                  `json:"pullNumber,omitempty"`
	PullURL         string                 `json:"pullUrl,omitempty"`
	FailureReason   string                 `json:"failureReason,omitempty"`
	DispatchedAt    *time.Time             `json:"dispatchedAt,omitempty"`
	CompletedAt     *time.Time             `json:"completedAt,omitempty"`
	ResourceVersion domain.ResourceVersion `json:"resourceVersion"`
	CreatedAt       time.Time              `json:"createdAt"`
	UpdatedAt       time.Time              `json:"updatedAt"`
}

// WorkQueueView is a standing lead's work queue and its ordered items.
type WorkQueueView struct {
	GrantID                string                 `json:"grantId"`
	ThreadID               string                 `json:"threadId"`
	ProjectID              string                 `json:"projectId"`
	MaxConcurrent          int                    `json:"maxConcurrent"`
	EffectiveMaxConcurrent int                    `json:"effectiveMaxConcurrent"`
	FailurePauseThreshold  int                    `json:"failurePauseThreshold"`
	Paused                 bool                   `json:"paused"`
	PauseReason            string                 `json:"pauseReason,omitempty"`
	ConsecutiveFailures    int                    `json:"consecutiveFailures"`
	Summary                WorkQueueSummary       `json:"summary"`
	Items                  []WorkQueueItemView    `json:"items"`
	ResourceVersion        domain.ResourceVersion `json:"resourceVersion"`
	CreatedAt              *time.Time             `json:"createdAt,omitempty"`
	UpdatedAt              *time.Time             `json:"updatedAt,omitempty"`
}

// WorkQueueItemInput adds a task to a lead's work queue.
type WorkQueueItemInput struct {
	Title       string                 `json:"title"`
	Prompt      string                 `json:"prompt"`
	IssueRef    string                 `json:"issueRef"`
	Harness     string                 `json:"harness"`
	Model       string                 `json:"model"`
	AfterItemID domain.WorkQueueItemID `json:"afterItemId"`
}

// WorkQueueUpdateInput updates queue-level settings or pause state.
type WorkQueueUpdateInput struct {
	MaxConcurrent           *int                   `json:"maxConcurrent"`
	FailurePauseThreshold   *int                   `json:"failurePauseThreshold"`
	Paused                  *bool                  `json:"paused"`
	ExpectedResourceVersion domain.ResourceVersion `json:"expectedResourceVersion"`
}

// WorkQueueItemUpdateInput edits a queued item or changes its state.
type WorkQueueItemUpdateInput struct {
	Title                   *string                    `json:"title"`
	Prompt                  *string                    `json:"prompt"`
	IssueRef                *string                    `json:"issueRef"`
	Harness                 *string                    `json:"harness"`
	Model                   *string                    `json:"model"`
	AfterItemID             *domain.WorkQueueItemID    `json:"afterItemId"`
	State                   *domain.WorkQueueItemState `json:"state"`
	ExpectedResourceVersion domain.ResourceVersion     `json:"expectedResourceVersion"`
}

// WorkQueueReorderInput replaces the item order of a work queue.
type WorkQueueReorderInput struct {
	ItemIDs                 []domain.WorkQueueItemID `json:"itemIds"`
	ExpectedResourceVersion domain.ResourceVersion   `json:"expectedResourceVersion"`
}

// workQueueItemContent is the sealed payload of one queue item.
type workQueueItemContent struct {
	Prompt   string `json:"prompt"`
	IssueRef string `json:"issueRef,omitempty"`
	Harness  string `json:"harness,omitempty"`
	Model    string `json:"model,omitempty"`
}

type workQueueAddReplay struct {
	ID     domain.WorkQueueItemID `json:"id"`
	Digest string                 `json:"digest"`
}

func (s *Service) workQueueSupported() error {
	if s.secretKey == nil {
		return fmt.Errorf("%w: work queues require an installation secret key", domain.ErrUnsupported)
	}
	return nil
}

// workQueueItemContentLabel binds the sealed content to its item and Project,
// leaving owner out so departed-member ownership transfer can hand the queue
// to the new owner (same discipline as routineContentLabel).
func workQueueItemContentLabel(item domain.WorkQueueItem) string {
	return "work_queue_item\x00" + string(item.ID) + "\x00" + string(item.ProjectID)
}

func (s *Service) sealWorkQueueItemContent(item *domain.WorkQueueItem, content workQueueItemContent) error {
	if err := s.workQueueSupported(); err != nil {
		return err
	}
	plain, err := json.Marshal(content)
	if err != nil {
		return err
	}
	defer wipe(plain)
	item.ContentNonce, item.ContentCiphertext, err = s.secretKey.SealBlob(workQueueItemContentLabel(*item), plain)
	return err
}

func (s *Service) openWorkQueueItemContent(item domain.WorkQueueItem) (workQueueItemContent, error) {
	if err := s.workQueueSupported(); err != nil {
		return workQueueItemContent{}, err
	}
	plain, err := s.secretKey.OpenBlob(workQueueItemContentLabel(item), item.ContentNonce, item.ContentCiphertext)
	if err != nil {
		return workQueueItemContent{}, err
	}
	defer wipe(plain)
	var content workQueueItemContent
	if err := json.Unmarshal(plain, &content); err != nil {
		return workQueueItemContent{}, domain.ErrCorrupt
	}
	return content, nil
}

func summarizeWorkQueueItems(items []domain.WorkQueueItem) WorkQueueSummary {
	summary := WorkQueueSummary{Total: len(items)}
	for _, item := range items {
		switch item.State {
		case domain.WorkQueueItemQueued:
			summary.Queued++
		case domain.WorkQueueItemInProgress:
			summary.InProgress++
		case domain.WorkQueueItemPROpen:
			summary.PROpen++
		case domain.WorkQueueItemDone:
			summary.Done++
		case domain.WorkQueueItemFailed:
			summary.Failed++
		case domain.WorkQueueItemSkipped:
			summary.Skipped++
		}
	}
	return summary
}

func effectiveQueueConcurrency(queue domain.WorkQueue, grant domain.CoordinationGrant) int {
	limit := queue.MaxConcurrent
	if limit <= 0 {
		limit = domain.WorkQueueDefaultMaxConcurrent
	}
	if grant.MaxLiveCapsules > 0 && grant.MaxLiveCapsules < limit {
		limit = grant.MaxLiveCapsules
	}
	if limit < 1 {
		limit = 1
	}
	return limit
}

func (s *Service) workQueueItemView(item domain.WorkQueueItem) (WorkQueueItemView, error) {
	content, err := s.openWorkQueueItemContent(item)
	if err != nil {
		return WorkQueueItemView{}, err
	}
	return WorkQueueItemView{
		ID:              string(item.ID),
		GrantID:         string(item.GrantID),
		Position:        item.Position,
		Title:           item.Title,
		Prompt:          content.Prompt,
		IssueRef:        content.IssueRef,
		Harness:         content.Harness,
		Model:           content.Model,
		AfterItemID:     string(item.AfterItemID),
		State:           string(item.State),
		CreatedBy:       string(item.CreatedBy),
		LinkID:          string(item.LinkID),
		CapsuleID:       string(item.CapsuleID),
		PullNumber:      item.PullNumber,
		PullURL:         item.PullURL,
		FailureReason:   item.FailureReason,
		DispatchedAt:    optionalTimeView(item.DispatchedAt),
		CompletedAt:     optionalTimeView(item.CompletedAt),
		ResourceVersion: item.ResourceVersion,
		CreatedAt:       item.CreatedAt,
		UpdatedAt:       item.UpdatedAt,
	}, nil
}

func (s *Service) leadGrantByThreadTx(
	ctx context.Context, reader ports.Reader, threadID domain.ThreadID,
) (domain.CoordinationGrant, domain.Project, error) {
	if _, err := reader.GetThread(ctx, threadID); err != nil {
		return domain.CoordinationGrant{}, domain.Project{}, err
	}
	grant, err := reader.GetCoordinationGrantByRootThread(ctx, threadID)
	if err != nil {
		return domain.CoordinationGrant{}, domain.Project{}, err
	}
	project, err := reader.GetProject(ctx, grant.ProjectID)
	if err != nil {
		return domain.CoordinationGrant{}, domain.Project{}, err
	}
	return grant, project, nil
}

func (s *Service) ensureWorkQueueTx(
	ctx context.Context, tx ports.Transaction, grant domain.CoordinationGrant, project domain.Project, now time.Time,
) (domain.WorkQueue, bool, error) {
	queue, err := tx.GetWorkQueue(ctx, grant.ID)
	if err == nil {
		return queue, false, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return domain.WorkQueue{}, false, err
	}
	queue = domain.DefaultWorkQueue(grant, project.OwnerUserID, now)
	if err := tx.PutWorkQueue(ctx, queue, 0); err != nil {
		return domain.WorkQueue{}, false, err
	}
	return queue, true, nil
}

func (s *Service) workQueueViewTx(
	ctx context.Context, reader ports.Reader, grant domain.CoordinationGrant,
) (WorkQueueView, error) {
	queue, err := reader.GetWorkQueue(ctx, grant.ID)
	if errors.Is(err, domain.ErrNotFound) {
		defaults := domain.DefaultWorkQueue(grant, "", s.clock.Now())
		return WorkQueueView{
			GrantID:                string(grant.ID),
			ThreadID:               string(grant.RootThreadID),
			ProjectID:              string(grant.ProjectID),
			MaxConcurrent:          defaults.MaxConcurrent,
			EffectiveMaxConcurrent: effectiveQueueConcurrency(defaults, grant),
			FailurePauseThreshold:  defaults.FailurePauseThreshold,
			Paused:                 false,
			Items:                  []WorkQueueItemView{},
			ResourceVersion:        0,
		}, nil
	}
	if err != nil {
		return WorkQueueView{}, err
	}
	items, err := reader.ListWorkQueueItems(ctx, grant.ID)
	if err != nil {
		return WorkQueueView{}, err
	}
	views := make([]WorkQueueItemView, 0, len(items))
	for _, item := range items {
		view, err := s.workQueueItemView(item)
		if err != nil {
			return WorkQueueView{}, err
		}
		views = append(views, view)
	}
	return WorkQueueView{
		GrantID:                string(grant.ID),
		ThreadID:               string(grant.RootThreadID),
		ProjectID:              string(grant.ProjectID),
		MaxConcurrent:          queue.MaxConcurrent,
		EffectiveMaxConcurrent: effectiveQueueConcurrency(queue, grant),
		FailurePauseThreshold:  queue.FailurePauseThreshold,
		Paused:                 queue.Paused,
		PauseReason:            string(queue.PauseReason),
		ConsecutiveFailures:    queue.ConsecutiveFailures,
		Summary:                summarizeWorkQueueItems(items),
		Items:                  views,
		ResourceVersion:        queue.ResourceVersion,
		CreatedAt:              optionalTimeView(queue.CreatedAt),
		UpdatedAt:              optionalTimeView(queue.UpdatedAt),
	}, nil
}

// GetWorkQueue returns the standing lead's work queue and ordered items.
func (s *Service) GetWorkQueue(ctx context.Context, threadID domain.ThreadID) (WorkQueueView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return WorkQueueView{}, err
	}
	var view WorkQueueView
	err := s.store.View(ctx, func(reader ports.Reader) error {
		grant, _, err := s.leadGrantByThreadTx(ctx, reader, threadID)
		if err != nil {
			return err
		}
		view, err = s.workQueueViewTx(ctx, reader, grant)
		return err
	})
	return view, err
}

// UpdateWorkQueue changes queue settings or pause/resume state on a lead.
func (s *Service) UpdateWorkQueue(
	ctx context.Context, threadID domain.ThreadID, input WorkQueueUpdateInput, key string,
) (WorkQueueView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return WorkQueueView{}, err
	}
	if err := requireIdempotency(key); err != nil {
		return WorkQueueView{}, err
	}
	if input.MaxConcurrent == nil && input.FailurePauseThreshold == nil && input.Paused == nil {
		return WorkQueueView{}, fmt.Errorf("%w: at least one queue field must be provided", domain.ErrInvalid)
	}
	var view WorkQueueView
	var grant domain.CoordinationGrant
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		var project domain.Project
		var err error
		grant, project, err = s.leadGrantByThreadTx(ctx, tx, threadID)
		if err != nil {
			return err
		}
		if grant.State != domain.GrantActive {
			return fmt.Errorf("%w: coordination grant is not active", domain.ErrIllegalTransition)
		}
		now := s.clock.Now().UTC()
		scope := "work_queue:" + string(grant.ID) + ":update"
		digest := digestWorkQueueUpdate(input)
		if replay, ok, err := getReplay[string](ctx, tx, scope, key); err != nil {
			return err
		} else if ok {
			if replay != digest {
				return fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
			}
			view, err = s.workQueueViewTx(ctx, tx, grant)
			return err
		}
		queue, err := tx.GetWorkQueue(ctx, grant.ID)
		expected := input.ExpectedResourceVersion
		if errors.Is(err, domain.ErrNotFound) {
			if expected != 0 {
				return domain.ErrConflict
			}
			queue = domain.DefaultWorkQueue(grant, project.OwnerUserID, now)
		} else if err != nil {
			return err
		} else {
			if expected == 0 || queue.ResourceVersion != expected {
				return domain.ErrConflict
			}
			queue.ResourceVersion++
		}
		if input.MaxConcurrent != nil {
			queue.MaxConcurrent = *input.MaxConcurrent
		}
		if input.FailurePauseThreshold != nil {
			queue.FailurePauseThreshold = *input.FailurePauseThreshold
		}
		if input.Paused != nil {
			if *input.Paused {
				queue.Paused = true
				if queue.PauseReason == domain.WorkQueuePauseNone {
					queue.PauseReason = domain.WorkQueuePauseOperator
				}
			} else {
				queue.Paused = false
				queue.PauseReason = domain.WorkQueuePauseNone
				queue.ConsecutiveFailures = 0
			}
		}
		queue.UpdatedAt = now
		if err := queue.Validate(); err != nil {
			return err
		}
		if err := tx.PutWorkQueue(ctx, queue, expected); err != nil {
			return err
		}
		if _, err := s.attendGrantTx(ctx, tx, grant, now); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]any{
			"paused":                queue.Paused,
			"pauseReason":           string(queue.PauseReason),
			"maxConcurrent":         queue.MaxConcurrent,
			"failurePauseThreshold": queue.FailurePauseThreshold,
		})
		if err := s.appendEvent(ctx, tx, "work_queue", string(grant.ID), "work_queue.updated", queue.ResourceVersion, data); err != nil {
			return err
		}
		if err := putReplay(ctx, tx, scope, key, digest, now); err != nil {
			return err
		}
		view, err = s.workQueueViewTx(ctx, tx, grant)
		return err
	})
	return view, err
}

// AddWorkQueueItem appends a new coding task to a standing lead's work queue.
func (s *Service) AddWorkQueueItem(
	ctx context.Context, threadID domain.ThreadID, input WorkQueueItemInput, key string,
) (WorkQueueItemView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return WorkQueueItemView{}, err
	}
	if err := s.workQueueSupported(); err != nil {
		return WorkQueueItemView{}, err
	}
	if err := requireIdempotency(key); err != nil {
		return WorkQueueItemView{}, err
	}
	var view WorkQueueItemView
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		grant, project, err := s.leadGrantByThreadTx(ctx, tx, threadID)
		if err != nil {
			return err
		}
		view, err = s.addWorkQueueItemTx(ctx, tx, grant, project, input, domain.WorkQueueCreatorOperator, key)
		return err
	})
	return view, err
}

func (s *Service) addWorkQueueItemTx(
	ctx context.Context,
	tx ports.Transaction,
	grant domain.CoordinationGrant,
	project domain.Project,
	input WorkQueueItemInput,
	creator domain.WorkQueueCreator,
	key string,
) (WorkQueueItemView, error) {
	if grant.State != domain.GrantActive {
		return WorkQueueItemView{}, fmt.Errorf("%w: coordination grant is not active", domain.ErrIllegalTransition)
	}
	title, err := domain.NormalizeWorkQueueTitle(input.Title)
	if err != nil {
		return WorkQueueItemView{}, err
	}
	prompt, issueRef, err := domain.ValidateWorkQueuePrompt(input.Prompt, input.IssueRef)
	if err != nil {
		return WorkQueueItemView{}, err
	}
	harness := strings.TrimSpace(input.Harness)
	model := strings.TrimSpace(input.Model)
	if harness != "" && !slices.Contains(grant.AllowedHarnesses, harness) {
		return WorkQueueItemView{}, fmt.Errorf("%w: harness %q is not allowed by this lead's grant",
			domain.ErrInvalid, harness)
	}
	if len(model) > 256 || strings.ContainsAny(model, "\x00\r\n") {
		return WorkQueueItemView{}, fmt.Errorf("%w: model must be a single line of at most 256 bytes", domain.ErrInvalid)
	}

	now := s.clock.Now().UTC()
	scope := "work_queue:" + string(grant.ID) + ":add:" + string(creator)
	digest := digestWorkQueueAdd(title, prompt, issueRef, harness, model, input.AfterItemID)
	if key != "" {
		if replay, ok, err := getReplay[workQueueAddReplay](ctx, tx, scope, key); err != nil {
			return WorkQueueItemView{}, err
		} else if ok {
			if replay.Digest != digest {
				return WorkQueueItemView{}, fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
			}
			existing, err := tx.GetWorkQueueItem(ctx, replay.ID)
			if err != nil {
				return WorkQueueItemView{}, err
			}
			return s.workQueueItemView(existing)
		}
	}

	if creator == domain.WorkQueueCreatorLead {
		added, err := tx.CountWorkQueueLeadAddsSince(ctx, grant.ID, now.Add(-domain.WorkQueueLeadAddWindow))
		if err != nil {
			return WorkQueueItemView{}, err
		}
		if added >= domain.WorkQueueLeadAddsPerHour {
			return WorkQueueItemView{}, fmt.Errorf("%w: lead queue additions are limited to %d per hour",
				domain.ErrResourceExhausted, domain.WorkQueueLeadAddsPerHour)
		}
	}

	queue, _, err := s.ensureWorkQueueTx(ctx, tx, grant, project, now)
	if err != nil {
		return WorkQueueItemView{}, err
	}
	items, err := tx.ListWorkQueueItems(ctx, grant.ID)
	if err != nil {
		return WorkQueueItemView{}, err
	}
	if len(items) >= domain.WorkQueueMaxItems {
		return WorkQueueItemView{}, fmt.Errorf("%w: work queue is limited to %d items",
			domain.ErrResourceExhausted, domain.WorkQueueMaxItems)
	}
	pending := 0
	maxPos := -1
	byID := make(map[domain.WorkQueueItemID]domain.WorkQueueItem, len(items))
	for _, existing := range items {
		byID[existing.ID] = existing
		if !existing.State.Terminal() {
			pending++
		}
		if existing.Position > maxPos {
			maxPos = existing.Position
		}
	}
	if pending >= domain.WorkQueueMaxPendingItems {
		return WorkQueueItemView{}, fmt.Errorf("%w: work queue is limited to %d active or queued items",
			domain.ErrResourceExhausted, domain.WorkQueueMaxPendingItems)
	}
	if input.AfterItemID != "" {
		if _, ok := byID[input.AfterItemID]; !ok {
			return WorkQueueItemView{}, fmt.Errorf("%w: afterItemId %q not found in this queue",
				domain.ErrNotFound, input.AfterItemID)
		}
	}

	item := domain.WorkQueueItem{
		ID:              domain.WorkQueueItemID(s.ids.NewID()),
		GrantID:         grant.ID,
		ProjectID:       grant.ProjectID,
		OwnerUserID:     queue.OwnerUserID,
		Position:        maxPos + 1,
		Title:           title,
		AfterItemID:     input.AfterItemID,
		State:           domain.WorkQueueItemQueued,
		CreatedBy:       creator,
		ResourceVersion: 1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.sealWorkQueueItemContent(&item, workQueueItemContent{
		Prompt: prompt, IssueRef: issueRef, Harness: harness, Model: model,
	}); err != nil {
		return WorkQueueItemView{}, err
	}
	if err := tx.InsertWorkQueueItem(ctx, item); err != nil {
		return WorkQueueItemView{}, err
	}
	prevQueueVersion := queue.ResourceVersion
	queue.ResourceVersion++
	queue.UpdatedAt = now
	if err := tx.PutWorkQueue(ctx, queue, prevQueueVersion); err != nil {
		return WorkQueueItemView{}, err
	}
	if creator == domain.WorkQueueCreatorOperator {
		if _, err := s.attendGrantTx(ctx, tx, grant, now); err != nil {
			return WorkQueueItemView{}, err
		}
	}
	data, _ := json.Marshal(map[string]any{
		"itemId":    string(item.ID),
		"createdBy": string(creator),
		"position":  item.Position,
	})
	if err := s.appendEvent(ctx, tx, "work_queue", string(grant.ID), "work_queue_item.added", queue.ResourceVersion, data); err != nil {
		return WorkQueueItemView{}, err
	}
	if key != "" {
		if err := putReplay(ctx, tx, scope, key, workQueueAddReplay{ID: item.ID, Digest: digest}, now); err != nil {
			return WorkQueueItemView{}, err
		}
	}
	return s.workQueueItemView(item)
}

// UpdateWorkQueueItem edits a queued item or applies an operator state
// transition (skip/cancel, manual done, or retry back to queued).
func (s *Service) UpdateWorkQueueItem(
	ctx context.Context,
	threadID domain.ThreadID,
	itemID domain.WorkQueueItemID,
	input WorkQueueItemUpdateInput,
	key string,
) (WorkQueueItemView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return WorkQueueItemView{}, err
	}
	if err := s.workQueueSupported(); err != nil {
		return WorkQueueItemView{}, err
	}
	if err := requireIdempotency(key); err != nil {
		return WorkQueueItemView{}, err
	}
	if input.ExpectedResourceVersion <= 0 {
		return WorkQueueItemView{}, fmt.Errorf("%w: expectedResourceVersion is required", domain.ErrInvalid)
	}
	var view WorkQueueItemView
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		grant, _, err := s.leadGrantByThreadTx(ctx, tx, threadID)
		if err != nil {
			return err
		}
		if grant.State != domain.GrantActive {
			return fmt.Errorf("%w: coordination grant is not active", domain.ErrIllegalTransition)
		}
		now := s.clock.Now().UTC()
		scope := "work_queue_item:" + string(itemID) + ":update"
		digest := digestWorkQueueItemUpdate(input)
		if replay, ok, err := getReplay[string](ctx, tx, scope, key); err != nil {
			return err
		} else if ok {
			if replay != digest {
				return fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
			}
			current, err := tx.GetWorkQueueItem(ctx, itemID)
			if err != nil || current.GrantID != grant.ID {
				return domain.ErrNotFound
			}
			view, err = s.workQueueItemView(current)
			return err
		}
		item, err := tx.GetWorkQueueItem(ctx, itemID)
		if err != nil {
			return err
		}
		if item.GrantID != grant.ID {
			return domain.ErrNotFound
		}
		if item.ResourceVersion != input.ExpectedResourceVersion {
			return domain.ErrConflict
		}
		items, err := tx.ListWorkQueueItems(ctx, grant.ID)
		if err != nil {
			return err
		}
		editingContent := input.Title != nil || input.Prompt != nil || input.IssueRef != nil ||
			input.Harness != nil || input.Model != nil || input.AfterItemID != nil
		nextState := item.State
		if input.State != nil {
			if !input.State.Valid() {
				return fmt.Errorf("%w: invalid work queue item state", domain.ErrInvalid)
			}
			if err := validateOperatorQueueTransition(item.State, *input.State); err != nil {
				return err
			}
			nextState = *input.State
		}
		if editingContent && item.State != domain.WorkQueueItemQueued && nextState != domain.WorkQueueItemQueued {
			return fmt.Errorf("%w: only queued items may be edited", domain.ErrIllegalTransition)
		}
		content, err := s.openWorkQueueItemContent(item)
		if err != nil {
			return err
		}
		if input.Title != nil {
			item.Title, err = domain.NormalizeWorkQueueTitle(*input.Title)
			if err != nil {
				return err
			}
		}
		if input.Prompt != nil {
			content.Prompt = *input.Prompt
		}
		if input.IssueRef != nil {
			content.IssueRef = *input.IssueRef
		}
		if input.Harness != nil {
			h := strings.TrimSpace(*input.Harness)
			if h != "" && !slices.Contains(grant.AllowedHarnesses, h) {
				return fmt.Errorf("%w: harness %q is not allowed by this lead's grant", domain.ErrInvalid, h)
			}
			content.Harness = h
		}
		if input.Model != nil {
			m := strings.TrimSpace(*input.Model)
			if len(m) > 256 || strings.ContainsAny(m, "\x00\r\n") {
				return fmt.Errorf("%w: model must be a single line of at most 256 bytes", domain.ErrInvalid)
			}
			content.Model = m
		}
		content.Prompt, content.IssueRef, err = domain.ValidateWorkQueuePrompt(content.Prompt, content.IssueRef)
		if err != nil {
			return err
		}
		if input.AfterItemID != nil {
			afterID := *input.AfterItemID
			if afterID != "" {
				found := false
				for _, other := range items {
					if other.ID == afterID {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("%w: afterItemId %q not found in this queue", domain.ErrNotFound, afterID)
				}
				if domain.HasWorkQueueCycle(items, item.ID, afterID) {
					return fmt.Errorf("%w: afterItemId creates a dependency cycle", domain.ErrInvalid)
				}
			}
			item.AfterItemID = afterID
		}

		// Apply state changes.
		if nextState != item.State {
			if nextState == domain.WorkQueueItemQueued {
				// Re-queueing (retry) counts against the pending cap.
				pending := 0
				for _, other := range items {
					if other.ID != item.ID && !other.State.Terminal() {
						pending++
					}
				}
				if pending >= domain.WorkQueueMaxPendingItems {
					return fmt.Errorf("%w: work queue is limited to %d active or queued items",
						domain.ErrResourceExhausted, domain.WorkQueueMaxPendingItems)
				}
				item.LinkID = ""
				item.CapsuleID = ""
				item.PullNumber = 0
				item.PullURL = ""
				item.FailureReason = ""
				item.DispatchedAt = time.Time{}
				item.CompletedAt = time.Time{}
			} else if nextState.Terminal() {
				item.CompletedAt = now
				if nextState == domain.WorkQueueItemDone {
					item.FailureReason = ""
				}
			}
			item.State = nextState
		}
		if err := s.sealWorkQueueItemContent(&item, content); err != nil {
			return err
		}
		previous := item.ResourceVersion
		item.ResourceVersion++
		item.UpdatedAt = now
		if err := tx.UpdateWorkQueueItem(ctx, item, previous); err != nil {
			return err
		}
		queue, err := tx.GetWorkQueue(ctx, grant.ID)
		if err != nil {
			return err
		}
		prevQ := queue.ResourceVersion
		if item.State == domain.WorkQueueItemDone {
			queue.ConsecutiveFailures = 0
		}
		queue.ResourceVersion++
		queue.UpdatedAt = now
		if err := tx.PutWorkQueue(ctx, queue, prevQ); err != nil {
			return err
		}
		if _, err := s.attendGrantTx(ctx, tx, grant, now); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]any{
			"itemId": string(item.ID),
			"state":  string(item.State),
		})
		if err := s.appendEvent(ctx, tx, "work_queue", string(grant.ID), "work_queue_item.updated", queue.ResourceVersion, data); err != nil {
			return err
		}
		if err := putReplay(ctx, tx, scope, key, digest, now); err != nil {
			return err
		}
		view, err = s.workQueueItemView(item)
		return err
	})
	return view, err
}

func validateOperatorQueueTransition(from, to domain.WorkQueueItemState) error {
	if from == to {
		return nil
	}
	switch to {
	case domain.WorkQueueItemSkipped:
		if from == domain.WorkQueueItemQueued || from == domain.WorkQueueItemInProgress || from == domain.WorkQueueItemPROpen {
			return nil
		}
	case domain.WorkQueueItemDone:
		if from == domain.WorkQueueItemQueued || from == domain.WorkQueueItemInProgress || from == domain.WorkQueueItemPROpen {
			return nil
		}
	case domain.WorkQueueItemFailed:
		if from == domain.WorkQueueItemInProgress || from == domain.WorkQueueItemPROpen {
			return nil
		}
	case domain.WorkQueueItemQueued:
		if from == domain.WorkQueueItemFailed || from == domain.WorkQueueItemSkipped {
			return nil
		}
	}
	return fmt.Errorf("%w: cannot transition queue item from %s to %s", domain.ErrIllegalTransition, from, to)
}

// ReorderWorkQueue sets the position of every item in a standing lead's queue.
func (s *Service) ReorderWorkQueue(
	ctx context.Context, threadID domain.ThreadID, input WorkQueueReorderInput, key string,
) (WorkQueueView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return WorkQueueView{}, err
	}
	if err := requireIdempotency(key); err != nil {
		return WorkQueueView{}, err
	}
	if input.ExpectedResourceVersion <= 0 {
		return WorkQueueView{}, fmt.Errorf("%w: expectedResourceVersion is required", domain.ErrInvalid)
	}
	var view WorkQueueView
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		grant, _, err := s.leadGrantByThreadTx(ctx, tx, threadID)
		if err != nil {
			return err
		}
		if grant.State != domain.GrantActive {
			return fmt.Errorf("%w: coordination grant is not active", domain.ErrIllegalTransition)
		}
		now := s.clock.Now().UTC()
		scope := "work_queue:" + string(grant.ID) + ":reorder"
		digest := digestWorkQueueReorder(input.ItemIDs)
		if replay, ok, err := getReplay[string](ctx, tx, scope, key); err != nil {
			return err
		} else if ok {
			if replay != digest {
				return fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
			}
			view, err = s.workQueueViewTx(ctx, tx, grant)
			return err
		}
		queue, err := tx.GetWorkQueue(ctx, grant.ID)
		if err != nil {
			return err
		}
		if queue.ResourceVersion != input.ExpectedResourceVersion {
			return domain.ErrConflict
		}
		items, err := tx.ListWorkQueueItems(ctx, grant.ID)
		if err != nil {
			return err
		}
		if len(input.ItemIDs) != len(items) {
			return fmt.Errorf("%w: itemIds must contain every item in the queue", domain.ErrInvalid)
		}
		byID := make(map[domain.WorkQueueItemID]domain.WorkQueueItem, len(items))
		for _, item := range items {
			byID[item.ID] = item
		}
		seen := make(map[domain.WorkQueueItemID]bool, len(items))
		for pos, id := range input.ItemIDs {
			item, ok := byID[id]
			if !ok || seen[id] {
				return fmt.Errorf("%w: itemIds must be a permutation of the queue's items", domain.ErrInvalid)
			}
			seen[id] = true
			if item.Position == pos {
				continue
			}
			prev := item.ResourceVersion
			item.Position = pos
			item.ResourceVersion++
			item.UpdatedAt = now
			if err := tx.UpdateWorkQueueItem(ctx, item, prev); err != nil {
				return err
			}
		}
		prevQ := queue.ResourceVersion
		queue.ResourceVersion++
		queue.UpdatedAt = now
		if err := tx.PutWorkQueue(ctx, queue, prevQ); err != nil {
			return err
		}
		if _, err := s.attendGrantTx(ctx, tx, grant, now); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "work_queue", string(grant.ID), "work_queue.reordered", queue.ResourceVersion, nil); err != nil {
			return err
		}
		if err := putReplay(ctx, tx, scope, key, digest, now); err != nil {
			return err
		}
		view, err = s.workQueueViewTx(ctx, tx, grant)
		return err
	})
	return view, err
}

func digestWorkQueueUpdate(input WorkQueueUpdateInput) string {
	b, _ := json.Marshal(input)
	return digestKey("update", string(b))
}

func digestWorkQueueAdd(
	title, prompt, issueRef, harness, model string, after domain.WorkQueueItemID,
) string {
	return digestKey("add", title, prompt, issueRef, harness, model, string(after))
}

func digestWorkQueueItemUpdate(input WorkQueueItemUpdateInput) string {
	b, _ := json.Marshal(input)
	return digestKey("item-update", string(b))
}

func digestWorkQueueReorder(ids []domain.WorkQueueItemID) string {
	parts := make([]string, 0, len(ids)+1)
	parts = append(parts, "reorder")
	for _, id := range ids {
		parts = append(parts, string(id))
	}
	return digestKey(parts...)
}
