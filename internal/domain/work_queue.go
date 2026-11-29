package domain

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type WorkQueueItemID string

type WorkQueueItemState string

const (
	WorkQueueItemQueued     WorkQueueItemState = "queued"
	WorkQueueItemInProgress WorkQueueItemState = "in_progress"
	WorkQueueItemPROpen     WorkQueueItemState = "pr_open"
	WorkQueueItemDone       WorkQueueItemState = "done"
	WorkQueueItemFailed     WorkQueueItemState = "failed"
	WorkQueueItemSkipped    WorkQueueItemState = "skipped"
)

func (s WorkQueueItemState) Valid() bool {
	switch s {
	case WorkQueueItemQueued, WorkQueueItemInProgress, WorkQueueItemPROpen,
		WorkQueueItemDone, WorkQueueItemFailed, WorkQueueItemSkipped:
		return true
	default:
		return false
	}
}

func (s WorkQueueItemState) Active() bool {
	return s == WorkQueueItemInProgress || s == WorkQueueItemPROpen
}

func (s WorkQueueItemState) Terminal() bool {
	return s == WorkQueueItemDone || s == WorkQueueItemFailed || s == WorkQueueItemSkipped
}

type WorkQueueCreator string

const (
	WorkQueueCreatorOperator WorkQueueCreator = "operator"
	WorkQueueCreatorLead     WorkQueueCreator = "lead"
)

func (c WorkQueueCreator) Valid() bool {
	return c == WorkQueueCreatorOperator || c == WorkQueueCreatorLead
}

type WorkQueuePauseReason string

const (
	WorkQueuePauseNone             WorkQueuePauseReason = ""
	WorkQueuePauseOperator         WorkQueuePauseReason = "operator"
	WorkQueuePauseFailureThreshold WorkQueuePauseReason = "failure_threshold"
)

func (r WorkQueuePauseReason) Valid() bool {
	return r == WorkQueuePauseNone || r == WorkQueuePauseOperator || r == WorkQueuePauseFailureThreshold
}

const (
	WorkQueueMaxItems                     = 64
	WorkQueueMaxPendingItems              = 32
	WorkQueueDefaultMaxConcurrent         = 1
	WorkQueueMinMaxConcurrent             = 1
	WorkQueueMaxMaxConcurrent             = 8
	WorkQueueDefaultFailurePauseThreshold = 2
	WorkQueueMinFailurePauseThreshold     = 1
	WorkQueueMaxFailurePauseThreshold     = 10
	WorkQueueMaxTitleBytes                = 160
	WorkQueueMaxPromptBytes               = 64 << 10
	WorkQueueMaxIssueRefBytes             = 256
	WorkQueueMaxFailureReasonBytes        = 128
	WorkQueueLeadAddsPerHour              = 32
	WorkQueueLeadAddWindow                = time.Hour
)

// WorkQueue is a standing lead's bounded, merge-driven coding task queue
// (ADR 0070).
type WorkQueue struct {
	GrantID               CoordinationGrantID
	ProjectID             ProjectID
	OwnerUserID           UserID
	MaxConcurrent         int
	FailurePauseThreshold int
	Paused                bool
	PauseReason           WorkQueuePauseReason
	ConsecutiveFailures   int
	ResourceVersion       ResourceVersion
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// DefaultWorkQueue returns an unpersisted queue with default settings.
func DefaultWorkQueue(grant CoordinationGrant, owner UserID, now time.Time) WorkQueue {
	return WorkQueue{
		GrantID:               grant.ID,
		ProjectID:             grant.ProjectID,
		OwnerUserID:           owner,
		MaxConcurrent:         WorkQueueDefaultMaxConcurrent,
		FailurePauseThreshold: WorkQueueDefaultFailurePauseThreshold,
		ResourceVersion:       1,
		CreatedAt:             now.UTC(),
		UpdatedAt:             now.UTC(),
	}
}

func (q WorkQueue) Validate() error {
	if q.GrantID == "" || q.ProjectID == "" {
		return fmt.Errorf("%w: work queue requires grant and project", ErrInvalid)
	}
	if q.MaxConcurrent < WorkQueueMinMaxConcurrent || q.MaxConcurrent > WorkQueueMaxMaxConcurrent {
		return fmt.Errorf("%w: maxConcurrent must be between %d and %d",
			ErrInvalid, WorkQueueMinMaxConcurrent, WorkQueueMaxMaxConcurrent)
	}
	if q.FailurePauseThreshold < WorkQueueMinFailurePauseThreshold ||
		q.FailurePauseThreshold > WorkQueueMaxFailurePauseThreshold {
		return fmt.Errorf("%w: failurePauseThreshold must be between %d and %d",
			ErrInvalid, WorkQueueMinFailurePauseThreshold, WorkQueueMaxFailurePauseThreshold)
	}
	if !q.PauseReason.Valid() {
		return fmt.Errorf("%w: invalid work queue pause reason", ErrInvalid)
	}
	if !q.Paused && q.PauseReason != WorkQueuePauseNone {
		return fmt.Errorf("%w: unpaused work queue must not have a pause reason", ErrInvalid)
	}
	if q.ConsecutiveFailures < 0 {
		return fmt.Errorf("%w: consecutiveFailures must not be negative", ErrInvalid)
	}
	return nil
}

// WorkQueueItem is one queued coding task on a standing lead. Prompt text,
// optional GitHub issue reference, and optional harness/model overrides live
// only in the sealed ContentCiphertext envelope.
type WorkQueueItem struct {
	ID                WorkQueueItemID
	GrantID           CoordinationGrantID
	ProjectID         ProjectID
	OwnerUserID       UserID
	Position          int
	Title             string
	AfterItemID       WorkQueueItemID
	State             WorkQueueItemState
	CreatedBy         WorkQueueCreator
	LinkID            ThreadLinkID
	CapsuleID         CapsuleID
	PullNumber        int64
	PullURL           string
	FailureReason     string
	ContentNonce      []byte
	ContentCiphertext []byte
	DispatchedAt      time.Time
	CompletedAt       time.Time
	ResourceVersion   ResourceVersion
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// NormalizeWorkQueueTitle trims whitespace, collapses internal whitespace to
// single spaces, rejects control characters, and enforces the byte bound.
func NormalizeWorkQueueTitle(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: title must be valid UTF-8", ErrInvalid)
	}
	var out strings.Builder
	space := false
	for _, r := range raw {
		if r == '\x00' || (unicode.IsControl(r) && !unicode.IsSpace(r)) {
			return "", fmt.Errorf("%w: title must not contain control characters", ErrInvalid)
		}
		if unicode.IsSpace(r) {
			if out.Len() > 0 {
				space = true
			}
			continue
		}
		if space {
			out.WriteByte(' ')
			space = false
		}
		out.WriteRune(r)
	}
	title := out.String()
	if title == "" {
		return "", fmt.Errorf("%w: title is required", ErrInvalid)
	}
	if len(title) > WorkQueueMaxTitleBytes {
		return "", fmt.Errorf("%w: title exceeds %d bytes", ErrInvalid, WorkQueueMaxTitleBytes)
	}
	return title, nil
}

// ValidateWorkQueuePrompt validates prompt text and optional issue reference.
// At least one of prompt or issueRef must be non-empty.
func ValidateWorkQueuePrompt(prompt, issueRef string) (string, string, error) {
	if !utf8.ValidString(prompt) || strings.ContainsRune(prompt, '\x00') {
		return "", "", fmt.Errorf("%w: prompt must be valid UTF-8 without NUL", ErrInvalid)
	}
	if len(prompt) > WorkQueueMaxPromptBytes {
		return "", "", fmt.Errorf("%w: prompt exceeds %d bytes", ErrInvalid, WorkQueueMaxPromptBytes)
	}
	issueRef = strings.TrimSpace(issueRef)
	if !utf8.ValidString(issueRef) || strings.ContainsAny(issueRef, "\x00\r\n") {
		return "", "", fmt.Errorf("%w: issueRef must be a single valid UTF-8 line", ErrInvalid)
	}
	if len(issueRef) > WorkQueueMaxIssueRefBytes {
		return "", "", fmt.Errorf("%w: issueRef exceeds %d bytes", ErrInvalid, WorkQueueMaxIssueRefBytes)
	}
	if strings.TrimSpace(prompt) == "" && issueRef == "" {
		return "", "", fmt.Errorf("%w: prompt or issueRef is required", ErrInvalid)
	}
	return prompt, issueRef, nil
}

// HasWorkQueueCycle reports whether setting itemID's afterItemID to afterID
// introduces a dependency cycle among items.
func HasWorkQueueCycle(items []WorkQueueItem, itemID, afterID WorkQueueItemID) bool {
	if afterID == "" {
		return false
	}
	if afterID == itemID {
		return true
	}
	afterByID := make(map[WorkQueueItemID]WorkQueueItemID, len(items))
	for _, item := range items {
		afterByID[item.ID] = item.AfterItemID
	}
	seen := map[WorkQueueItemID]bool{itemID: true}
	cur := afterID
	for cur != "" {
		if seen[cur] {
			return true
		}
		seen[cur] = true
		cur = afterByID[cur]
	}
	return false
}
