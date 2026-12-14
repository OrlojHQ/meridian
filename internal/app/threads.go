package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

// errNoHarnessSession means the thread never received adapter resume state,
// which happens when the harness fails before its session is open.
var errNoHarnessSession = errors.New("thread has no harness session")

type ThreadPage struct {
	Items      []domain.Thread
	NextOffset int
}

type ThreadMutationResult struct {
	Thread    domain.Thread
	Run       *domain.Run
	MessageID domain.ThreadMessageID
}

type CreateThreadInput struct {
	CapsuleID      domain.CapsuleID
	Harness        string
	FirstMessage   string
	Start          bool
	IdempotencyKey string
	// NoteChoice is the "Include Project notes" choice (ADR 0060). Empty
	// follows the Project's notesDelivery.
	NoteChoice domain.NoteChoice
}

type ThreadBlockView struct {
	ID              domain.ThreadBlockID     `json:"id"`
	MessageID       domain.ThreadMessageID   `json:"messageId"`
	MessageSequence int64                    `json:"messageSequence"`
	Sequence        int64                    `json:"sequence"`
	Role            domain.ThreadMessageRole `json:"role"`
	MessageKind     domain.ThreadMessageKind `json:"messageKind"`
	Kind            domain.ThreadBlockKind   `json:"kind"`
	Content         string                   `json:"content,omitempty"`
	Event           *ThreadAdapterEvent      `json:"event,omitempty"`
	Origin          *ThreadOrigin            `json:"origin,omitempty"`
	Attachments     []ThreadAttachment       `json:"attachments,omitempty"`
	CreatedAt       time.Time                `json:"createdAt"`
}

type ThreadAdapterEvent struct {
	Type            adapterproto.Kind        `json:"type"`
	RuntimeSequence uint64                   `json:"runtimeSequence,omitempty"`
	MessageID       string                   `json:"messageId,omitempty"`
	ResponseTo      string                   `json:"responseTo,omitempty"`
	ToolCallID      string                   `json:"toolCallId,omitempty"`
	ToolName        string                   `json:"toolName,omitempty"`
	Summary         string                   `json:"summary,omitempty"`
	Result          string                   `json:"result,omitempty"`
	Status          adapterproto.Status      `json:"status,omitempty"`
	Code            string                   `json:"code,omitempty"`
	Retryable       bool                     `json:"retryable,omitempty"`
	Reason          string                   `json:"reason,omitempty"`
	Permission      *adapterproto.Permission `json:"permission,omitempty"`
	Input           *adapterproto.Input      `json:"input,omitempty"`
	RequestedAfter  uint64                   `json:"requestedAfter,omitempty"`
	AvailableFrom   uint64                   `json:"availableFrom,omitempty"`
	Commands        []adapterproto.Command   `json:"commands,omitempty"`
	Models          *adapterproto.ModelSet   `json:"models,omitempty"`
	Model           string                   `json:"model,omitempty"`
	Effort          string                   `json:"effort,omitempty"`
	// Compacted marks where the harness compacted the conversation. A
	// context_usage event is persisted only for a compaction, and carries
	// no token counts.
	Compacted bool `json:"compacted,omitempty"`
	// NotesChanged marks a resumed session that received a different
	// Project-note set, and how many notes changed (ADR 0060). It names no
	// note and carries no content.
	NotesChanged int `json:"notesChanged,omitempty"`
}

type ThreadBlockPage struct {
	Items      []ThreadBlockView   `json:"items"`
	NextCursor int64               `json:"nextCursor"`
	More       bool                `json:"more"`
	Gap        *ThreadAdapterEvent `json:"gap,omitempty"`
}

type threadOutcome struct {
	ThreadID  domain.ThreadID        `json:"threadId"`
	RunID     domain.RunID           `json:"runId,omitempty"`
	MessageID domain.ThreadMessageID `json:"messageId,omitempty"`
}

type persistedThreadBlock struct {
	Content     string              `json:"content,omitempty"`
	Event       *ThreadAdapterEvent `json:"event,omitempty"`
	Metadata    json.RawMessage     `json:"metadata,omitempty"`
	SessionID   string              `json:"sessionId,omitempty"`
	ResumeState string              `json:"resumeState,omitempty"`
	Origin      *ThreadOrigin       `json:"origin,omitempty"`
	Attachments []ThreadAttachment  `json:"attachments,omitempty"`
}

// ThreadOrigin marks a user-role message that Meridian wrote on behalf of
// coordination rather than the operator. It is stored inside the encrypted
// payload so the UI can label it without trusting message text.
type ThreadOrigin struct {
	Source  string                `json:"source"`
	Kind    string                `json:"kind"`
	LinkIDs []domain.ThreadLinkID `json:"linkIds,omitempty"`
}

const (
	OriginCoordination  = "coordination"
	OriginFromLead      = "from_lead"
	OriginFromSubagents = "from_subagents"
	// originFromHelpers is stored in transcripts encrypted while subagents
	// were still called helpers. It reads as OriginFromSubagents.
	originFromHelpers = "from_helpers"
	// Closed-loop subagent PR wakes (ADR 0070).
	OriginRemoteCI     = "remote_ci"
	OriginFromPRReview = "from_pr_review"
	OriginFromPREvent  = "from_pr_event"
)

func (o *ThreadOrigin) UnmarshalJSON(data []byte) error {
	type stored ThreadOrigin
	var decoded stored
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.Kind == originFromHelpers {
		decoded.Kind = OriginFromSubagents
	}
	*o = ThreadOrigin(decoded)
	return nil
}

func (s *Service) CreateThread(ctx context.Context, input CreateThreadInput) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	if s.structured == nil || s.transcriptKey == nil {
		return ThreadMutationResult{}, domain.ErrUnsupported
	}
	input.Harness = strings.TrimSpace(input.Harness)
	if input.CapsuleID == "" || input.Harness == "" || len(input.Harness) > 128 ||
		strings.ContainsAny(input.Harness, "/\\\x00\r\n") {
		return ThreadMutationResult{}, fmt.Errorf("%w: structured harness is invalid", domain.ErrInvalid)
	}
	if len(input.FirstMessage) > adapterproto.MaxContentBytes {
		return ThreadMutationResult{}, fmt.Errorf("%w: message exceeds size limit", domain.ErrResourceExhausted)
	}
	if input.Start && input.FirstMessage == "" {
		return ThreadMutationResult{}, fmt.Errorf("%w: an atomic start requires a first message", domain.ErrInvalid)
	}
	if err := requireIdempotency(input.IdempotencyKey); err != nil {
		return ThreadMutationResult{}, err
	}
	scope := "thread:create:" + string(input.CapsuleID)
	var outcome threadOutcome
	var result ThreadMutationResult
	var replayed bool
	var firstMessage domain.ThreadMessage
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		replay, ok, err := getReplay[threadOutcome](ctx, tx, scope, input.IdempotencyKey)
		if err != nil {
			return err
		}
		if ok {
			outcome, replayed = replay, true
			result.Thread, err = tx.GetThread(ctx, replay.ThreadID)
			if err != nil {
				return err
			}
			if replay.RunID != "" {
				run, runErr := tx.GetRun(ctx, replay.RunID)
				if runErr != nil {
					return runErr
				}
				result.Run = &run
			}
			result.MessageID = replay.MessageID
			return nil
		}
		capsule, err := tx.GetCapsule(ctx, input.CapsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady {
			return fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
		}
		if capsule.Maintenance != "" {
			return fmt.Errorf("%w: Capsule maintenance is active", domain.ErrConflict)
		}
		if _, err := tx.GetActiveThread(ctx, input.CapsuleID); err == nil {
			return fmt.Errorf("%w: Capsule already has an active Thread", domain.ErrConflict)
		} else if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		if input.Start {
			active, err := tx.HasActiveRun(ctx, input.CapsuleID)
			if err != nil {
				return err
			}
			if active {
				return fmt.Errorf("%w: Capsule already has an active Run", domain.ErrConflict)
			}
			project, err := tx.GetProject(ctx, capsule.ProjectID)
			if err != nil {
				return err
			}
			if domain.StructuredUnsupported(s.harnessPacks, domain.HarnessImage{
				Name: input.Harness, ImageReference: capsule.WorkspaceImage(project),
			}) {
				return fmt.Errorf(
					"%w: harness pack %q runs only in a terminal and cannot start a structured session",
					domain.ErrUnsupported, input.Harness,
				)
			}
		}
		now := s.clock.Now().UTC()
		threadID := domain.ThreadID(s.ids.NewID())
		dek, err := s.transcriptKey.NewDEK()
		if err != nil {
			return err
		}
		defer wipe(dek)
		wrapped, err := s.transcriptKey.WrapDEK(threadID, dek)
		if err != nil {
			return err
		}
		keyID, keyVersion := s.transcriptKey.Metadata()
		result.Thread = domain.Thread{
			ID: threadID, CapsuleID: input.CapsuleID, State: domain.ThreadActive,
			AdapterID: input.Harness, WrappedDEK: wrapped, KEKID: keyID,
			KEKVersion: keyVersion, EnvelopeVersion: transcripts.EnvelopeVersion,
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertThread(ctx, result.Thread); err != nil {
			return err
		}
		if input.NoteChoice != domain.NoteChoiceDefault {
			capsule, err := tx.GetCapsule(ctx, input.CapsuleID)
			if err != nil {
				return err
			}
			project, err := tx.GetProject(ctx, capsule.ProjectID)
			if err != nil {
				return err
			}
			if err := s.setThreadNoteChoiceTx(ctx, tx, project, threadID, input.NoteChoice, now); err != nil {
				return err
			}
		}
		if input.FirstMessage != "" {
			messageID := domain.ThreadMessageID(s.ids.NewID())
			firstMessage, err = s.encryptThreadMessage(dek, result.Thread, messageID, 1,
				domain.ThreadRoleUser, domain.ThreadMessagePrompt, domain.ThreadBlockText,
				persistedThreadBlock{Content: input.FirstMessage}, now)
			if err != nil {
				return err
			}
			if err := tx.AppendThreadMessage(ctx, firstMessage); err != nil {
				return err
			}
			outcome.MessageID, result.MessageID = messageID, messageID
		}
		if input.Start {
			run := domain.Run{
				ID: domain.RunID(s.ids.NewID()), CapsuleID: input.CapsuleID,
				Harness: input.Harness, State: domain.RunQueued, CreatedAt: now,
				UpdatedAt: now, ResourceVersion: 1,
			}
			if err := tx.InsertRun(ctx, run); err != nil {
				return err
			}
			current, err := tx.GetThread(ctx, threadID)
			if err != nil {
				return err
			}
			previous := current.ResourceVersion
			current.CurrentRunID = run.ID
			current.UpdatedAt = now
			current.ResourceVersion++
			if err := tx.UpdateThread(ctx, current, previous); err != nil {
				return err
			}
			if err := s.appendEvent(ctx, tx, "run", string(run.ID), "run.queued", 1, nil); err != nil {
				return err
			}
			result.Thread, result.Run = current, &run
			outcome.RunID = run.ID
			if firstMessage.ID != "" {
				if err := tx.InsertThreadDelivery(ctx, domain.ThreadDelivery{
					ThreadID: threadID, MessageID: firstMessage.ID, RunID: run.ID,
					ControllerID: string(firstMessage.ID), CreatedAt: now,
				}); err != nil {
					return err
				}
			}
		} else {
			result.Thread, err = tx.GetThread(ctx, threadID)
			if err != nil {
				return err
			}
		}
		outcome.ThreadID = threadID
		if err := s.touchCapsuleActivityTx(ctx, tx, input.CapsuleID, now); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, input.IdempotencyKey, outcome, now)
	})
	if err != nil {
		return ThreadMutationResult{}, err
	}
	if input.Start {
		if replayed && outcome.MessageID != "" {
			firstMessage, err = s.findThreadMessage(ctx, outcome.ThreadID, outcome.MessageID)
			if err != nil {
				return result, err
			}
		}
		run := *result.Run
		var startErr error
		acknowledged := firstMessage.ID == ""
		if firstMessage.ID != "" {
			acknowledged, startErr = s.threadDeliveryAcknowledged(
				ctx, result.Thread.ID, run.ID, firstMessage.ID,
			)
		}
		if startErr == nil && (!replayed || run.State == domain.RunQueued ||
			run.State == domain.RunStarting) {
			run, startErr = s.startStructuredRuntime(ctx, result.Thread, run, false)
		}
		result.Run = &run
		if startErr == nil && firstMessage.ID != "" && !acknowledged {
			startErr = s.deliverThreadMessage(ctx, result.Thread, run, firstMessage,
				func(saved persistedThreadBlock) adapterproto.Frame {
					return userMessageFrame(firstMessage.ID, result.Thread.ID, saved)
				})
		}
		if fresh, getErr := s.GetThread(ctx, result.Thread.ID); getErr == nil {
			result.Thread = fresh
		}
		return result, startErr
	}
	return result, nil
}

func (s *Service) GetThread(ctx context.Context, id domain.ThreadID) (domain.Thread, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Thread{}, err
	}
	var thread domain.Thread
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		thread, err = reader.GetThread(ctx, id)
		return err
	})
	return thread, err
}

func (s *Service) ListThreads(ctx context.Context, capsuleID domain.CapsuleID, offset, limit int) (ThreadPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadPage{}, err
	}
	page := normalizePage(offset, limit)
	var result ThreadPage
	err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, err := reader.GetCapsule(ctx, capsuleID); err != nil {
			return err
		}
		var more bool
		var err error
		result.Items, more, err = reader.ListThreads(ctx, capsuleID, page)
		if more {
			result.NextOffset = page.Offset + len(result.Items)
		}
		return err
	})
	return result, err
}

func (s *Service) ArchiveThread(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key string,
) (domain.Thread, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Thread{}, err
	}
	return s.mutateThreadState(ctx, id, expected, key, "archive", domain.ThreadArchived)
}

func (s *Service) mutateThreadState(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion,
	key, operation string, state domain.ThreadState,
) (domain.Thread, error) {
	if expected <= 0 {
		return domain.Thread{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(key); err != nil {
		return domain.Thread{}, err
	}
	scope := "thread:" + string(id) + ":" + operation
	var result domain.Thread
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		replay, ok, err := getReplay[threadOutcome](ctx, tx, scope, key)
		if err != nil {
			return err
		}
		if ok {
			result, err = tx.GetThread(ctx, replay.ThreadID)
			return err
		}
		current, err := tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		if current.ResourceVersion != expected {
			return domain.ErrConflict
		}
		if current.CurrentRunID != "" {
			run, err := tx.GetRun(ctx, current.CurrentRunID)
			if err != nil {
				return err
			}
			if !run.State.Terminal() {
				return fmt.Errorf("%w: cancel the active Thread session first", domain.ErrConflict)
			}
			current.CurrentRunID = ""
		}
		previous := current.ResourceVersion
		if err := current.Transition(state, s.clock.Now()); err != nil {
			return err
		}
		if err := tx.UpdateThread(ctx, current, previous); err != nil {
			return err
		}
		result = current
		return putReplay(ctx, tx, scope, key, threadOutcome{ThreadID: id}, current.UpdatedAt)
	})
	if err == nil {
		s.notifyThread(id)
	}
	return result, err
}

func (s *Service) DeleteThread(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key string,
) (domain.Thread, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Thread{}, err
	}
	if expected <= 0 {
		return domain.Thread{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(key); err != nil {
		return domain.Thread{}, err
	}
	scope := "thread:" + string(id) + ":delete"
	var result domain.Thread
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		replay, ok, err := getReplay[threadOutcome](ctx, tx, scope, key)
		if err != nil {
			return err
		}
		if ok {
			result, err = tx.GetThread(ctx, replay.ThreadID)
			return err
		}
		current, err := tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		if current.ResourceVersion != expected {
			return domain.ErrConflict
		}
		if current.CurrentRunID != "" {
			run, err := tx.GetRun(ctx, current.CurrentRunID)
			if err != nil {
				return err
			}
			if !run.State.Terminal() {
				return fmt.Errorf("%w: cancel the active Thread session before crypto-shred", domain.ErrConflict)
			}
		}
		now := s.clock.Now().UTC()
		if err := tx.CryptoShredThread(ctx, id, expected, now); err != nil {
			return err
		}
		// Shredding a lead also shreds its tree's working notes (ADR 0060).
		if grant, err := tx.GetCoordinationGrantByRootThread(ctx, id); err == nil {
			if err := s.shredNoteScopeTx(ctx, tx, grant.ProjectID, grant.ID, now); err != nil {
				return err
			}
		} else if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		result, err = tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, key, threadOutcome{ThreadID: id}, now)
	})
	if err == nil {
		s.attentionMu.Lock()
		delete(s.attention, id)
		s.attentionMu.Unlock()
		s.modelsMu.Lock()
		delete(s.modelSets, id)
		delete(s.models, id)
		s.modelsMu.Unlock()
		s.notifyThread(id)
	}
	return result, err
}

func (s *Service) StartThread(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key string,
) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	return s.beginThreadSession(ctx, id, expected, key, false)
}

func (s *Service) ResumeThread(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key string,
) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	return s.beginThreadSession(ctx, id, expected, key, true)
}

func (s *Service) beginThreadSession(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key string, resume bool,
) (ThreadMutationResult, error) {
	if s.structured == nil || s.transcriptKey == nil {
		return ThreadMutationResult{}, domain.ErrUnsupported
	}
	if expected <= 0 {
		return ThreadMutationResult{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(key); err != nil {
		return ThreadMutationResult{}, err
	}
	if existing, getErr := s.GetThread(ctx, id); getErr == nil {
		if waitErr := s.waitForCapsuleUpgrade(ctx, existing.CapsuleID); waitErr != nil {
			return ThreadMutationResult{}, waitErr
		}
		// The upgrade the request waited on may have resumed this very
		// session already (ADR 0064).
		if resume {
			if result, ok := s.resumedByUpgrade(ctx, existing.CapsuleID, id, expected); ok {
				return result, nil
			}
		}
		if existing.ResourceVersion == expected &&
			(existing.State == domain.ThreadActive || (resume && existing.State == domain.ThreadPaused)) {
			if wakeErr := s.ensureCapsuleAwake(ctx, existing.CapsuleID); wakeErr != nil {
				return ThreadMutationResult{}, wakeErr
			}
		}
	}
	operation := "start"
	if resume {
		operation = "resume"
	}
	scope := "thread:" + string(id) + ":" + operation
	var result ThreadMutationResult
	var replayed bool
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		replay, ok, err := getReplay[threadOutcome](ctx, tx, scope, key)
		if err != nil {
			return err
		}
		if ok {
			replayed = true
			result.Thread, err = tx.GetThread(ctx, replay.ThreadID)
			if err != nil {
				return err
			}
			run, err := tx.GetRun(ctx, replay.RunID)
			result.Run, result.MessageID = &run, replay.MessageID
			return err
		}
		thread, err := tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		if thread.ResourceVersion != expected {
			return domain.ErrConflict
		}
		if thread.State != domain.ThreadActive && !(resume && thread.State == domain.ThreadPaused) {
			return fmt.Errorf("%w: Thread cannot %s from %s", domain.ErrIllegalTransition, operation, thread.State)
		}
		capsule, err := tx.GetCapsule(ctx, thread.CapsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady ||
			capsule.DesiredState != domain.IntentReady ||
			capsule.Maintenance != "" {
			return fmt.Errorf("%w: Capsule is not available for a Thread session", domain.ErrIllegalTransition)
		}
		active, err := tx.HasActiveRun(ctx, thread.CapsuleID)
		if err != nil {
			return err
		}
		if active {
			return fmt.Errorf("%w: Capsule already has an active Run", domain.ErrConflict)
		}
		now := s.clock.Now().UTC()
		run := domain.Run{
			ID: domain.RunID(s.ids.NewID()), CapsuleID: thread.CapsuleID, Harness: thread.AdapterID,
			State: domain.RunQueued, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertRun(ctx, run); err != nil {
			return err
		}
		previous := thread.ResourceVersion
		thread.CurrentRunID = run.ID
		if thread.State == domain.ThreadPaused {
			if err := thread.Transition(domain.ThreadActive, now); err != nil {
				return err
			}
			if err := s.unarchiveTx(ctx, tx, thread.ID, now); err != nil {
				return err
			}
		} else {
			thread.UpdatedAt, thread.ResourceVersion = now, thread.ResourceVersion+1
		}
		if err := tx.UpdateThread(ctx, thread, previous); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "run", string(run.ID), "run.queued", 1, nil); err != nil {
			return err
		}
		var messageID domain.ThreadMessageID
		if !resume {
			message, messageErr := tx.FindUndeliveredUserMessage(ctx, id)
			if messageErr == nil {
				messageID = message.ID
				if err := tx.InsertThreadDelivery(ctx, domain.ThreadDelivery{
					ThreadID: id, MessageID: message.ID, RunID: run.ID,
					ControllerID: string(message.ID), CreatedAt: now,
				}); err != nil {
					return err
				}
			} else if !errors.Is(messageErr, domain.ErrNotFound) {
				return messageErr
			}
		}
		result.Thread, result.Run = thread, &run
		result.MessageID = messageID
		if err := s.touchCapsuleActivityTx(ctx, tx, thread.CapsuleID, now); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, key,
			threadOutcome{ThreadID: id, RunID: run.ID, MessageID: messageID}, now)
	})
	if err != nil {
		return ThreadMutationResult{}, err
	}
	run := *result.Run
	acknowledged := result.MessageID == ""
	if result.MessageID != "" {
		acknowledged, err = s.threadDeliveryAcknowledged(
			ctx, result.Thread.ID, run.ID, result.MessageID,
		)
	}
	if err == nil && (!replayed || run.State == domain.RunQueued || run.State == domain.RunStarting) {
		run, err = s.startStructuredRuntime(ctx, result.Thread, run, resume)
	}
	result.Run = &run
	if err == nil && result.MessageID != "" && !acknowledged {
		message, findErr := s.findThreadMessage(ctx, id, result.MessageID)
		if findErr != nil {
			err = findErr
		} else {
			err = s.deliverThreadMessage(ctx, result.Thread, run, message,
				func(saved persistedThreadBlock) adapterproto.Frame {
					return userMessageFrame(message.ID, result.Thread.ID, saved)
				})
		}
	}
	if fresh, getErr := s.GetThread(ctx, id); getErr == nil {
		result.Thread = fresh
	}
	s.notifyThread(id)
	return result, err
}

func (s *Service) SendThreadMessage(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion,
	content, key, delivery string,
) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	return s.SendThreadMessageWithAttachments(ctx, id, expected, content, key, delivery, nil)
}

func (s *Service) SendThreadMessageWithAttachments(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion,
	content, key, delivery string, attachments []ThreadAttachmentInput,
) (result ThreadMutationResult, err error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	defer wipeAttachments(attachments)
	if len(content) > adapterproto.MaxContentBytes {
		return ThreadMutationResult{}, fmt.Errorf("%w: message must be non-empty and bounded", domain.ErrInvalid)
	}
	if content == "" && len(attachments) == 0 {
		return ThreadMutationResult{}, fmt.Errorf("%w: message must be non-empty and bounded", domain.ErrInvalid)
	}
	if expected <= 0 {
		return ThreadMutationResult{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	deliveryMeta, err := userMessageDeliveryMetadata(delivery)
	if err != nil {
		return ThreadMutationResult{}, err
	}
	thread, err := s.GetThread(ctx, id)
	if err != nil {
		return ThreadMutationResult{}, err
	}
	images := len(attachments) > 0 && s.threadAcceptsImages(ctx, thread)
	_, prepared, imageMeta, err := prepareAttachments(id, key, content, attachments, images)
	if err != nil {
		return ThreadMutationResult{}, err
	}
	metadata, err := mergeMessageMetadata(deliveryMeta, imageMeta)
	if err != nil {
		return ThreadMutationResult{}, err
	}
	replayed := false
	if len(prepared) > 0 {
		viewErr := s.store.View(ctx, func(reader ports.Reader) error {
			_, replayed, err = getReplay[threadOutcome](ctx, reader, "thread:"+string(id)+":message", key)
			return err
		})
		if viewErr != nil {
			return ThreadMutationResult{}, viewErr
		}
	}
	if len(prepared) > 0 && !replayed {
		capsule, capsuleErr := s.GetCapsule(ctx, thread.CapsuleID)
		if capsuleErr != nil {
			return ThreadMutationResult{}, capsuleErr
		}
		if writeErr := s.writePreparedAttachments(ctx, capsule.ProviderResourceID, prepared); writeErr != nil {
			s.auditFailure(ctx, domain.AuditWorkspaceWrite, "capsule", string(thread.CapsuleID), writeErr)
			return ThreadMutationResult{}, writeErr
		}
	}
	payload := persistedThreadBlock{
		Content: content, Metadata: metadata, Attachments: storedAttachments(prepared),
	}
	frame := func(
		messageID domain.ThreadMessageID, thread domain.Thread, saved persistedThreadBlock,
	) adapterproto.Frame {
		return userMessageFrame(messageID, thread.ID, saved)
	}
	hook := s.countOperatorMessage(ctx)
	if len(prepared) > 0 {
		counted := hook
		hook = func(tx ports.Transaction, thread domain.Thread, messageID domain.ThreadMessageID, now time.Time) error {
			if err := s.audit(ctx, tx, domain.AuditWorkspaceWrite, "capsule", string(thread.CapsuleID)); err != nil {
				return err
			}
			if counted != nil {
				return counted(tx, thread, messageID, now)
			}
			return nil
		}
	}
	result, err = s.appendAndSendHook(ctx, id, expected, key, "message", domain.ThreadRoleUser,
		domain.ThreadMessagePrompt, domain.ThreadBlockText, payload, frame, hook)
	if err == nil {
		_ = s.InterruptChecks(ctx, result.Thread.CapsuleID)
	}
	return result, err
}

func userMessageFrame(
	messageID domain.ThreadMessageID, threadID domain.ThreadID, saved persistedThreadBlock,
) adapterproto.Frame {
	content := saved.Content
	if len(saved.Attachments) > 0 {
		prepared := make([]preparedAttachment, len(saved.Attachments))
		for i, item := range saved.Attachments {
			prepared[i].ThreadAttachment = item
		}
		if prompt, err := harnessPrompt(saved.Content, prepared); err == nil {
			content = prompt
		}
	}
	return adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
		ID: string(messageID), SessionID: string(threadID), Role: adapterproto.RoleUser,
		Content: content, Metadata: saved.Metadata,
	}
}

// userMessageDeliveryMetadata maps the HTTP delivery field onto the opaque
// user-message metadata Pi and Codex already document. Other adapters ignore
// unknown keys. An empty value is a normal prompt.
func userMessageDeliveryMetadata(delivery string) (json.RawMessage, error) {
	switch strings.TrimSpace(delivery) {
	case "":
		return nil, nil
	case "steer":
		return json.RawMessage(`{"codex":{"delivery":"steer"},"pi":{"command":"steer"}}`), nil
	default:
		return nil, fmt.Errorf("%w: delivery must be steer when set", domain.ErrInvalid)
	}
}

func (s *Service) RespondThread(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion,
	responseTo string, choice, inputValue *string, key string,
) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	if responseTo == "" || (choice == nil) == (inputValue == nil) {
		return ThreadMutationResult{}, fmt.Errorf("%w: exactly one permission choice or input value is required", domain.ErrInvalid)
	}
	event := &ThreadAdapterEvent{
		Type: adapterproto.KindPermissionResponse, ResponseTo: responseTo,
	}
	if choice != nil {
		event.Permission = &adapterproto.Permission{Kind: "permission", Choice: *choice}
	} else {
		event.Type = adapterproto.KindInputResponse
		event.Input = &adapterproto.Input{Value: *inputValue}
	}
	payload := persistedThreadBlock{Event: event}
	frame := func(
		messageID domain.ThreadMessageID, thread domain.Thread, saved persistedThreadBlock,
	) adapterproto.Frame {
		result := adapterproto.Frame{
			Protocol: adapterproto.Version, ID: string(messageID),
			SessionID: string(thread.ID),
		}
		if saved.Event != nil {
			result.ResponseTo = saved.Event.ResponseTo
		}
		if saved.Event != nil && saved.Event.Type == adapterproto.KindPermissionResponse {
			result.Type = adapterproto.KindPermissionResponse
			result.Permission = saved.Event.Permission
		} else {
			result.Type = adapterproto.KindInputResponse
			if saved.Event != nil {
				result.Input = saved.Event.Input
			}
		}
		return result
	}
	return s.appendAndSend(ctx, id, expected, key, "respond", domain.ThreadRoleUser,
		domain.ThreadMessageStatus, domain.ThreadBlockJSON, payload, frame)
}

// SetThreadModel asks the current session's harness to use another of the
// models it reported. The request is persisted in the encrypted transcript
// and delivered like a permission response; the adapter accepts only an ID
// from its own latest list and reports the list again once it has switched.
func (s *Service) SetThreadModel(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, model, key string,
) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	if !adapterproto.ValidModelID(model) {
		return ThreadMutationResult{}, fmt.Errorf("%w: model must be a bounded identifier", domain.ErrInvalid)
	}
	return s.setThreadOption(ctx, id, expected, key, &ThreadAdapterEvent{Type: adapterproto.KindSetModel, Model: model})
}

// SetThreadEffort asks the current session's harness to use another of the
// reasoning effort levels it reported for its model. Like a model switch, the
// request is persisted in the encrypted transcript and delivered once.
func (s *Service) SetThreadEffort(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, effort, key string,
) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	if !adapterproto.ValidModelID(effort) {
		return ThreadMutationResult{}, fmt.Errorf("%w: effort must be a bounded identifier", domain.ErrInvalid)
	}
	return s.setThreadOption(ctx, id, expected, key, &ThreadAdapterEvent{Type: adapterproto.KindSetEffort, Effort: effort})
}

type sessionCapabilities struct {
	models bool
	effort bool
}

func (s *Service) rememberSessionCapabilities(runID domain.RunID, models, effort bool) {
	if runID == "" || (!models && !effort) {
		return
	}
	s.sessionCapsMu.Lock()
	defer s.sessionCapsMu.Unlock()
	if s.sessionCaps == nil {
		s.sessionCaps = map[domain.RunID]sessionCapabilities{}
	}
	prev := s.sessionCaps[runID]
	s.sessionCaps[runID] = sessionCapabilities{
		models: prev.models || models,
		effort: prev.effort || effort,
	}
}

func (s *Service) lookupSessionCapabilities(runID domain.RunID) (sessionCapabilities, bool) {
	s.sessionCapsMu.Lock()
	defer s.sessionCapsMu.Unlock()
	caps, ok := s.sessionCaps[runID]
	return caps, ok
}

func (s *Service) forgetSessionCapabilities(runID domain.RunID) {
	if runID == "" {
		return
	}
	s.sessionCapsMu.Lock()
	delete(s.sessionCaps, runID)
	s.sessionCapsMu.Unlock()
}

// setThreadOption delivers a set_model or set_effort frame to the active
// session after checking that its adapter negotiated the matching frames.
func (s *Service) setThreadOption(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key string, event *ThreadAdapterEvent,
) (ThreadMutationResult, error) {
	if s.structured == nil {
		return ThreadMutationResult{}, domain.ErrUnsupported
	}
	thread, err := s.GetThread(ctx, id)
	if err != nil {
		return ThreadMutationResult{}, err
	}
	if thread.State != domain.ThreadActive || thread.CurrentRunID == "" {
		return ThreadMutationResult{}, fmt.Errorf("%w: Thread has no active structured session", domain.ErrIllegalTransition)
	}
	operation := "model"
	wantEffort := event.Type == adapterproto.KindSetEffort
	if wantEffort {
		operation = "effort"
	}
	supported := false
	if cached, ok := s.lookupSessionCapabilities(thread.CurrentRunID); ok {
		if wantEffort && cached.effort {
			supported = true
		} else if !wantEffort && cached.models {
			supported = true
		}
	}
	if !supported {
		capsule, err := s.GetCapsule(ctx, thread.CapsuleID)
		if err != nil {
			return ThreadMutationResult{}, err
		}
		runtimeRun, err := s.structured.GetStructured(ctx, capsule.ProviderResourceID, thread.CurrentRunID)
		if err != nil {
			return ThreadMutationResult{}, err
		}
		s.rememberSessionCapabilities(thread.CurrentRunID, runtimeRun.Models, runtimeRun.Effort)
		if wantEffort {
			if !runtimeRun.Effort {
				return ThreadMutationResult{}, fmt.Errorf("%w: this harness session does not report reasoning effort", domain.ErrUnsupported)
			}
		} else if !runtimeRun.Models {
			return ThreadMutationResult{}, fmt.Errorf("%w: this harness session does not report models", domain.ErrUnsupported)
		}
	}
	payload := persistedThreadBlock{Event: event}
	frame := func(
		messageID domain.ThreadMessageID, thread domain.Thread, saved persistedThreadBlock,
	) adapterproto.Frame {
		result := adapterproto.Frame{
			Protocol: adapterproto.Version, Type: event.Type,
			ID: string(messageID), SessionID: string(thread.ID),
		}
		if saved.Event != nil {
			result.Model, result.Effort = saved.Event.Model, saved.Event.Effort
		}
		return result
	}
	return s.appendAndSend(ctx, id, expected, key, operation, domain.ThreadRoleUser,
		domain.ThreadMessageStatus, domain.ThreadBlockJSON, payload, frame)
}

func (s *Service) appendAndSend(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key, operation string,
	role domain.ThreadMessageRole, messageKind domain.ThreadMessageKind, blockKind domain.ThreadBlockKind,
	payload persistedThreadBlock,
	makeFrame func(domain.ThreadMessageID, domain.Thread, persistedThreadBlock) adapterproto.Frame,
) (ThreadMutationResult, error) {
	if expected <= 0 {
		return ThreadMutationResult{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	return s.appendAndSendHook(ctx, id, expected, key, operation, role, messageKind, blockKind,
		payload, makeFrame, nil)
}

// appendTxHook runs inside the append transaction after the message is
// written. Returning an error aborts the append.
type appendTxHook func(tx ports.Transaction, thread domain.Thread, messageID domain.ThreadMessageID, now time.Time) error

// appendAndSendHook is appendAndSend for internal callers. An expected
// version of zero skips the optimistic check; the hook commits atomically
// with the message.
func (s *Service) appendAndSendHook(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key, operation string,
	role domain.ThreadMessageRole, messageKind domain.ThreadMessageKind, blockKind domain.ThreadBlockKind,
	payload persistedThreadBlock,
	makeFrame func(domain.ThreadMessageID, domain.Thread, persistedThreadBlock) adapterproto.Frame,
	hook appendTxHook,
) (ThreadMutationResult, error) {
	if s.structured == nil || s.transcriptKey == nil {
		return ThreadMutationResult{}, domain.ErrUnsupported
	}
	if err := requireIdempotency(key); err != nil {
		return ThreadMutationResult{}, err
	}
	if existing, getErr := s.GetThread(ctx, id); getErr == nil {
		if waitErr := s.waitForCapsuleUpgrade(ctx, existing.CapsuleID); waitErr != nil {
			return ThreadMutationResult{}, waitErr
		}
		// An upgrade that stopped and resumed this Thread's session changed
		// its version; a send made before it still applies (ADR 0064).
		expected = s.rebaseAfterUpgrade(existing.CapsuleID, id, expected)
		if makeFrame != nil && existing.State == domain.ThreadActive &&
			(expected == 0 || existing.ResourceVersion == expected) {
			if wakeErr := s.ensureCapsuleAwake(ctx, existing.CapsuleID); wakeErr != nil {
				return ThreadMutationResult{}, wakeErr
			}
		}
	}
	scope := "thread:" + string(id) + ":" + operation
	if makeFrame != nil {
		renewed, err := s.renewStaleSession(ctx, id, expected, scope, key)
		if err != nil {
			return ThreadMutationResult{}, err
		}
		expected = renewed
	}
	var result ThreadMutationResult
	var appendedMessage domain.ThreadMessage
	appendedNew := false
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		appendedNew = false
		replay, ok, err := getReplay[threadOutcome](ctx, tx, scope, key)
		if err != nil {
			return err
		}
		if ok {
			result.Thread, err = tx.GetThread(ctx, replay.ThreadID)
			if err != nil {
				return err
			}
			run, err := tx.GetRun(ctx, replay.RunID)
			result.Run, result.MessageID = &run, replay.MessageID
			return err
		}
		thread, err := tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		if expected != 0 && thread.ResourceVersion != expected {
			return domain.ErrConflict
		}
		if thread.State != domain.ThreadActive || thread.CurrentRunID == "" {
			return fmt.Errorf("%w: Thread has no active structured session", domain.ErrIllegalTransition)
		}
		run, err := tx.GetRun(ctx, thread.CurrentRunID)
		if err != nil {
			return err
		}
		if run.State.Terminal() || run.State == domain.RunCancelling {
			return fmt.Errorf("%w: Thread session is not accepting input", domain.ErrIllegalTransition)
		}
		dek, err := s.unwrapThread(thread)
		if err != nil {
			return err
		}
		defer wipe(dek)
		now := s.clock.Now().UTC()
		messageID := domain.ThreadMessageID(s.ids.NewID())
		message, err := s.encryptThreadMessage(dek, thread, messageID, thread.MessageCount+1,
			role, messageKind, blockKind, payload, now)
		if err != nil {
			return err
		}
		if err := tx.AppendThreadMessage(ctx, message); err != nil {
			return err
		}
		appendedMessage = message
		appendedNew = true
		if makeFrame != nil {
			if err := tx.InsertThreadDelivery(ctx, domain.ThreadDelivery{
				ThreadID: id, MessageID: messageID, RunID: run.ID,
				ControllerID: string(messageID), CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		result.Thread, err = tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		result.Run, result.MessageID = &run, messageID
		if hook != nil {
			if err := hook(tx, result.Thread, messageID, now); err != nil {
				return err
			}
		}
		if err := s.touchCapsuleActivityTx(ctx, tx, thread.CapsuleID, now); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, key,
			threadOutcome{ThreadID: id, RunID: run.ID, MessageID: messageID}, now)
	})
	if err != nil {
		return ThreadMutationResult{}, err
	}
	if appendedNew {
		s.advanceThreadAttention(id, []attentionDelta{{message: appendedMessage, payload: payload}})
	}
	s.notifyThread(id)
	if makeFrame == nil {
		return result, nil
	}
	acknowledged, err := s.threadDeliveryAcknowledged(
		ctx, result.Thread.ID, result.Run.ID, result.MessageID,
	)
	if err != nil || acknowledged {
		return result, err
	}
	if appendedNew {
		frame := makeFrame(result.MessageID, result.Thread, payload)
		err = s.deliverThreadFrame(ctx, result.Thread, *result.Run, result.MessageID, frame)
		return result, err
	}
	savedMessage, err := s.findThreadMessage(ctx, id, result.MessageID)
	if err != nil {
		return result, err
	}
	savedPayload, err := s.decryptPersistedMessage(result.Thread, savedMessage)
	if err != nil {
		return result, err
	}
	frame := makeFrame(result.MessageID, result.Thread, savedPayload)
	err = s.deliverThreadFrame(ctx, result.Thread, *result.Run, savedMessage.ID, frame)
	return result, err
}

func (s *Service) CancelThread(
	ctx context.Context, id domain.ThreadID, expected domain.ResourceVersion, key string,
) (ThreadMutationResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadMutationResult{}, err
	}
	if s.structured == nil {
		return ThreadMutationResult{}, domain.ErrUnsupported
	}
	if expected <= 0 {
		return ThreadMutationResult{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(key); err != nil {
		return ThreadMutationResult{}, err
	}
	scope := "thread:" + string(id) + ":cancel"
	var result ThreadMutationResult
	var capsule domain.Capsule
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		replay, ok, err := getReplay[threadOutcome](ctx, tx, scope, key)
		if err != nil {
			return err
		}
		if ok {
			result.Thread, err = tx.GetThread(ctx, replay.ThreadID)
			if err != nil {
				return err
			}
			run, err := tx.GetRun(ctx, replay.RunID)
			result.Run = &run
			capsule, _ = tx.GetCapsule(ctx, result.Thread.CapsuleID)
			return err
		}
		thread, err := tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		if thread.ResourceVersion != expected {
			return domain.ErrConflict
		}
		if thread.CurrentRunID == "" {
			return fmt.Errorf("%w: Thread has no current session", domain.ErrIllegalTransition)
		}
		run, err := tx.GetRun(ctx, thread.CurrentRunID)
		if err != nil {
			return err
		}
		if run.State.Terminal() {
			return fmt.Errorf("%w: Thread session is already terminal", domain.ErrIllegalTransition)
		}
		capsule, err = tx.GetCapsule(ctx, thread.CapsuleID)
		if err != nil {
			return err
		}
		previous := run.ResourceVersion
		if run.State != domain.RunCancelling {
			if err := run.Transition(domain.RunCancelling, s.clock.Now()); err != nil {
				return err
			}
			if err := tx.UpdateRun(ctx, run, previous); err != nil {
				return err
			}
			if err := s.appendEvent(ctx, tx, "run", string(run.ID), "run.cancelling", run.ResourceVersion, nil); err != nil {
				return err
			}
		}
		result.Thread, result.Run = thread, &run
		return putReplay(ctx, tx, scope, key, threadOutcome{ThreadID: id, RunID: run.ID}, s.clock.Now())
	})
	if err != nil {
		return ThreadMutationResult{}, err
	}
	if result.Run.State.Terminal() {
		return result, nil
	}
	_ = s.InterruptChecks(ctx, capsule.ID)
	return s.finishStructuredCancel(ctx, id, capsule.ProviderResourceID, result)
}

// harnessCancelWait bounds a stop. The harness is asked to cancel, then the
// session is ended even if it never answers, so a hung turn cannot leave the
// run Running with no event.
var harnessCancelWait = 5 * time.Second

func (s *Service) finishStructuredCancel(
	ctx context.Context, id domain.ThreadID, resourceID string, result ThreadMutationResult,
) (ThreadMutationResult, error) {
	cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), harnessCancelWait)
	defer stop()
	runtimeRun, cancelErr := s.structured.CancelStructured(cancelCtx, resourceID, result.Run.ID)
	if errors.Is(cancelErr, domain.ErrRuntimeDeleted) {
		if err := s.failRemovedRuntimeRun(ctx, result.Run.ID, id); err != nil {
			return result, err
		}
		s.recheckStoppedRuntime(ctx, result.Thread.CapsuleID, cancelErr)
		s.notifyThread(id)
		if fresh, getErr := s.GetRunStored(ctx, result.Run.ID); getErr == nil {
			result.Run = &fresh
		}
		if fresh, getErr := s.GetThread(ctx, id); getErr == nil {
			result.Thread = fresh
		}
		return result, nil
	}
	if errors.Is(cancelErr, domain.ErrRuntimeStopped) {
		return result, nil
	}
	if cancelErr == nil {
		if !runtimeRun.State.Terminal() {
			// The runtime accepted the cancel and is still stopping. Leave
			// the run Cancelling so a later update, or a force delete, can
			// finish it. A call that never returns is handled below.
			return result, nil
		}
		run, applyErr := s.applyRuntimeState(ctx, result.Run.ID, runtimeRun)
		result.Run = &run
		if applyErr != nil {
			return result, applyErr
		}
		if err := s.pauseCompletedThread(ctx, id, run.ID); err != nil {
			return result, err
		}
		if fresh, getErr := s.GetThread(ctx, id); getErr == nil {
			result.Thread = fresh
		}
		return result, nil
	}
	run, err := s.forceEndRun(ctx, result.Run.ID, id)
	if err != nil {
		return result, err
	}
	result.Run = &run
	if fresh, getErr := s.GetThread(ctx, id); getErr == nil {
		result.Thread = fresh
	}
	return result, domain.ErrHarnessUnresponsive
}

// forceEndRun marks a session cancelled when the harness does not answer a
// stop. The failure is a fixed sentence and contains no harness output.
func (s *Service) forceEndRun(ctx context.Context, id domain.RunID, thread domain.ThreadID) (domain.Run, error) {
	current, err := s.GetRunStored(ctx, id)
	if err != nil {
		return domain.Run{}, err
	}
	if current.State.Terminal() {
		return current, nil
	}
	run, err := s.transitionRun(ctx, id, domain.RunCancelled, &runCompletion{
		Failure: domain.ErrHarnessUnresponsive.Error(),
	})
	if err != nil {
		return domain.Run{}, err
	}
	if thread != "" {
		if err := s.pauseCompletedThread(ctx, thread, id); err != nil {
			return run, err
		}
	}
	return run, nil
}

func (s *Service) shouldSyncThreadForRead(ctx context.Context, thread domain.Thread, after int64, tail bool) bool {
	if thread.State == domain.ThreadDeleted || thread.CurrentRunID == "" || s.structured == nil {
		return false
	}
	if !tail && after > 0 && after < thread.MessageCount {
		// Pure forward pagination through already-persisted history.
		return false
	}
	run, err := s.GetRunStored(ctx, thread.CurrentRunID)
	if err == nil && run.State.Terminal() {
		return false
	}
	return true
}

func (s *Service) ThreadBlocks(
	ctx context.Context, id domain.ThreadID, after int64, limit int,
) (ThreadBlockPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadBlockPage{}, err
	}
	if after < 0 || limit < 1 || limit > 1000 {
		return ThreadBlockPage{}, fmt.Errorf("%w: invalid Thread block page", domain.ErrInvalid)
	}
	thread, err := s.GetThread(ctx, id)
	if err != nil {
		return ThreadBlockPage{}, err
	}
	if s.shouldSyncThreadForRead(ctx, thread, after, false) {
		if err := s.SyncThread(ctx, id); err != nil &&
			!errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrIllegalTransition) {
			return ThreadBlockPage{}, err
		}
		thread, err = s.GetThread(ctx, id)
		if err != nil {
			return ThreadBlockPage{}, err
		}
	}
	return s.readThreadBlocks(ctx, thread, after, limit, false)
}

// ThreadBlocksTail returns the most recent limit messages of a Thread in
// ascending sequence order in a single query + bounded decryption pass.
// When earlier messages hold the latest models or commands report, that
// block comes first, so the page still says which model, effort, and
// commands the session runs (see pinSessionState).
func (s *Service) ThreadBlocksTail(
	ctx context.Context, id domain.ThreadID, limit int,
) (ThreadBlockPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadBlockPage{}, err
	}
	if limit < 1 || limit > 1000 {
		return ThreadBlockPage{}, fmt.Errorf("%w: invalid Thread block page", domain.ErrInvalid)
	}
	thread, err := s.GetThread(ctx, id)
	if err != nil {
		return ThreadBlockPage{}, err
	}
	if s.shouldSyncThreadForRead(ctx, thread, 0, true) {
		if err := s.SyncThread(ctx, id); err != nil &&
			!errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrIllegalTransition) {
			return ThreadBlockPage{}, err
		}
		thread, err = s.GetThread(ctx, id)
		if err != nil {
			return ThreadBlockPage{}, err
		}
	}
	page, err := s.readThreadBlocks(ctx, thread, 0, limit, true)
	if err != nil {
		return ThreadBlockPage{}, err
	}
	return s.pinSessionState(ctx, thread, page)
}

func (s *Service) SyncThread(ctx context.Context, id domain.ThreadID) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	_, err := s.syncThreadWithWait(ctx, id, 0)
	return err
}

func (s *Service) syncThreadWithWait(ctx context.Context, id domain.ThreadID, wait time.Duration) (bool, error) {
	if err := requirePrincipal(ctx); err != nil {
		return false, err
	}
	if s.structured == nil || s.transcriptKey == nil {
		return false, domain.ErrUnsupported
	}
	var unlock func()
	if wait <= 0 {
		unlock = s.lockThreadSync(id)
		defer unlock()
	}
	thread, err := s.GetThread(ctx, id)
	if err != nil {
		return false, err
	}
	if thread.State == domain.ThreadDeleted || thread.CurrentRunID == "" {
		return false, nil
	}
	run, err := s.GetRunStored(ctx, thread.CurrentRunID)
	if err != nil {
		return false, err
	}
	capsule, err := s.GetCapsule(ctx, thread.CapsuleID)
	if err != nil {
		return false, err
	}
	if capsule.State != domain.CapsuleReady ||
		capsule.DesiredState != domain.IntentReady ||
		capsule.Maintenance != "" {
		return false, fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	var events ports.RuntimeStructuredEvents
	if wait > 0 {
		if waiter, ok := s.structured.(ports.StructuredEventWaiter); ok {
			events, err = waiter.StructuredEventsWait(ctx, capsule.ProviderResourceID, run.ID, run.EventCursor, wait)
		} else {
			events, err = s.structured.StructuredEvents(ctx, capsule.ProviderResourceID, run.ID, run.EventCursor)
		}
	} else {
		events, err = s.structured.StructuredEvents(ctx, capsule.ProviderResourceID, run.ID, run.EventCursor)
	}
	if err != nil {
		return false, err
	}
	if len(events.Items) == 0 && events.NextCursor == run.EventCursor && !events.Gap {
		if !run.State.Terminal() {
			s.deliverUpgradeResend(ctx, thread, run)
		}
		return false, nil
	}
	if wait > 0 {
		unlock = s.lockThreadSync(id)
		defer unlock()
		thread, err = s.GetThread(ctx, id)
		if err != nil {
			return false, err
		}
		if thread.State == domain.ThreadDeleted || thread.CurrentRunID != run.ID {
			return false, nil
		}
		run, err = s.GetRunStored(ctx, run.ID)
		if err != nil {
			return false, err
		}
	}
	dek, err := s.unwrapThread(thread)
	if err != nil {
		return false, err
	}
	defer wipe(dek)
	autoApproved := map[uint64]bool{}
	if !run.State.Terminal() {
		autoApproveTools := false
		if viewErr := s.store.View(ctx, func(reader ports.Reader) error {
			profile, err := reader.GetUserProfile(ctx, capsule.OwnerUserID)
			if err != nil {
				return err
			}
			autoApproveTools = profile.CapsuleAutoApproveTools
			return nil
		}); viewErr == nil && autoApproveTools {
			for _, event := range events.Items {
				if event.Sequence <= run.EventCursor ||
					event.Frame.Type != adapterproto.KindPermissionRequest ||
					event.Frame.ID == "" {
					continue
				}
				choice, ok := autoApprovePermissionChoice(event.Frame.Permission)
				if !ok {
					continue
				}
				responseFrame := adapterproto.Frame{
					Protocol:   adapterproto.Version,
					Type:       adapterproto.KindPermissionResponse,
					ID:         s.ids.NewID(),
					SessionID:  string(thread.ID),
					ResponseTo: event.Frame.ID,
					Permission: &adapterproto.Permission{
						Kind:   event.Frame.Permission.Kind,
						Choice: choice,
					},
				}
				if sendErr := s.structured.SendStructured(ctx, ports.RuntimeStructuredSendRequest{
					ResourceID: capsule.ProviderResourceID, RunID: run.ID, Frame: responseFrame,
				}); sendErr == nil {
					autoApproved[event.Sequence] = true
				}
			}
		}
	}
	var endStatus adapterproto.Status
	var lastErrorSummary string
	var reportedModels *adapterproto.ModelSet
	var reportedUsage *adapterproto.ContextUsage
	var reportedHello *adapterproto.Capabilities
	authRequired := false
	resumeFailed := false
	changed := false
	leftStarting := false
	persisted := false
	var deltas []attentionDelta
	var finalMessageCount int64
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		endStatus = ""
		lastErrorSummary = ""
		reportedModels = nil
		reportedUsage = nil
		reportedHello = nil
		authRequired = false
		resumeFailed = false
		changed = false
		leftStarting = false
		persisted = false
		deltas = deltas[:0]
		currentThread, err := tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		currentRun, err := tx.GetRun(ctx, run.ID)
		if err != nil {
			return err
		}
		cursor := currentRun.EventCursor
		messageSequence := currentThread.MessageCount
		sawLiveAdapter := false
		now := s.clock.Now().UTC()
		appendGap := func(requested, available uint64) error {
			if available <= requested+1 {
				return nil
			}
			messageSequence++
			payload := persistedThreadBlock{Event: &ThreadAdapterEvent{
				Type: adapterproto.KindGap, RequestedAfter: requested, AvailableFrom: available,
			}}
			message, err := s.encryptThreadMessage(dek, currentThread,
				domain.ThreadMessageID(s.ids.NewID()), messageSequence,
				domain.ThreadRoleSystem, domain.ThreadMessageStatus,
				domain.ThreadBlockError, payload, now)
			if err != nil {
				return err
			}
			if err := tx.AppendThreadMessage(ctx, message); err != nil {
				return err
			}
			deltas = append(deltas, attentionDelta{message: message, payload: payload})
			if s.observer != nil {
				s.observer.EventGap()
			}
			return nil
		}
		if events.Gap {
			available := events.NextCursor + 1
			if len(events.Items) > 0 {
				available = events.Items[0].Sequence
			}
			if available > cursor+1 {
				if err := appendGap(cursor, available); err != nil {
					return err
				}
				cursor = available - 1
			}
		}
		for _, event := range events.Items {
			if event.Sequence <= cursor {
				continue
			}
			if event.Sequence > cursor+1 {
				if err := appendGap(cursor, event.Sequence); err != nil {
					return err
				}
				cursor = event.Sequence - 1
			}
			if autoApproved[event.Sequence] {
				persisted = true
				cursor = event.Sequence
				continue
			}
			role, messageKind, blockKind, payload, persist := mapStructuredEvent(event)
			if persist {
				messageSequence++
				message, err := s.encryptThreadMessage(dek, currentThread,
					domain.ThreadMessageID(s.ids.NewID()), messageSequence,
					role, messageKind, blockKind, payload, now)
				if err != nil {
					return err
				}
				if err := tx.AppendThreadMessage(ctx, message); err != nil {
					return err
				}
				deltas = append(deltas, attentionDelta{message: message, payload: payload})
				persisted = true
			}
			if event.Frame.Type == adapterproto.KindEnd {
				endStatus = event.Frame.Status
			}
			if frameMeansRunRunning(event.Frame) {
				sawLiveAdapter = true
			}
			if event.Frame.Type == adapterproto.KindModels && event.Frame.Models != nil {
				reportedModels = event.Frame.Models
			}
			if event.Frame.Type == adapterproto.KindContextUsage && event.Frame.ContextUsage != nil {
				reportedUsage = event.Frame.ContextUsage
			}
			if event.Frame.Type == adapterproto.KindHello && event.Frame.Capabilities != nil {
				reportedHello = event.Frame.Capabilities
			}
			if event.Frame.Type == adapterproto.KindError && event.Frame.Summary != "" {
				lastErrorSummary = event.Frame.Summary
			}
			if event.Frame.Type == adapterproto.KindError && event.Frame.Code == "acp_auth_required" {
				authRequired = true
			}
			if event.Frame.Type == adapterproto.KindError && isHarnessResumeFailureCode(event.Frame.Code) {
				resumeFailed = true
			}
			cursor = event.Sequence
		}
		if events.NextCursor > cursor {
			if err := appendGap(cursor, events.NextCursor+1); err != nil {
				return err
			}
			cursor = events.NextCursor
		}
		if cursor == currentRun.EventCursor {
			return nil
		}
		changed = true
		finalMessageCount = messageSequence
		// Live adapter frames are emitted only after capsuled starts the
		// adapter process and marks the run Running. Promote a stored
		// Starting run atomically in the same transaction when this batch
		// does not already end the run.
		if sawLiveAdapter && endStatus == "" && currentRun.State == domain.RunStarting {
			currentRun.State = domain.RunRunning
			if currentRun.StartedAt.IsZero() {
				currentRun.StartedAt = now
			}
			leftStarting = true
		}
		previous := currentRun.ResourceVersion
		currentRun.EventCursor = cursor
		currentRun.UpdatedAt = now
		currentRun.ResourceVersion++
		if err := tx.UpdateRun(ctx, currentRun, previous); err != nil {
			return err
		}
		if leftStarting {
			if err := s.appendEvent(
				ctx, tx, "run", string(currentRun.ID), "run.running",
				currentRun.ResourceVersion, nil,
			); err != nil {
				return err
			}
		}
		// Heartbeats and replay gaps advance the cursor but are not agent
		// activity; counting them would keep background-refreshed Capsules
		// awake indefinitely.
		if !persisted {
			return nil
		}
		return s.touchCapsuleActivityTx(ctx, tx, currentThread.CapsuleID, now)
	})
	if err != nil {
		return false, err
	}
	if persisted {
		s.extendRuntimeLifetime(ctx, capsule.ID, capsule.ProviderResourceID)
	}
	if leftStarting {
		run.State = domain.RunRunning
		s.clearResumeAttemptIfSettled(run.ID, domain.RunRunning)
		if s.observer != nil {
			s.observer.RunTransition(string(domain.RunStarting), string(domain.RunRunning))
		}
	}
	if len(deltas) > 0 {
		s.advanceThreadAttention(id, deltas)
		s.noteSessionStateMessages(id, deltas)
	}
	if reportedModels != nil {
		s.rememberThreadModelSet(id, finalMessageCount, reportedModels)
		if s.rememberThreadModels(id, reportedModels) {
			s.refreshLeadMailboxForModels(ctx, id)
		}
	}
	if reportedUsage != nil {
		s.rememberContextUsage(id, run.ID, *reportedUsage)
	}
	if reportedHello != nil {
		s.rememberSessionCapabilities(run.ID, reportedHello.Models, reportedHello.Effort)
		s.recordNotesIndexed(ctx, id, reportedHello.Notes)
	}
	if resumeFailed {
		s.noteResumeFailure(run.ID)
	}
	if authRequired {
		s.noteAntigravityAuthRequired(ctx, capsule, thread.AdapterID)
	}
	runTransitioned := leftStarting
	if endStatus != "" {
		status := domain.RunFailed
		switch endStatus {
		case adapterproto.StatusSucceeded:
			status = domain.RunSucceeded
		case adapterproto.StatusCancelled:
			status = domain.RunCancelled
		}
		completion := &runCompletion{}
		if status == domain.RunFailed {
			completion.Failure = boundedRunFailure(lastErrorSummary)
		}
		_, err = s.transitionRun(ctx, run.ID, status, completion)
		if err == nil {
			runTransitioned = true
			err = s.pauseCompletedThread(ctx, id, run.ID)
		}
		if s.takeResumeFailure(run.ID) && err == nil && status == domain.RunFailed {
			err = s.retryFreshSessionAfterUpgrade(ctx, id, run.ID)
		}
	} else if !run.State.Terminal() {
		s.deliverUpgradeResend(ctx, thread, run)
	}
	if err == nil {
		if changed || endStatus != "" || runTransitioned {
			s.notifyThread(id)
		}
		s.ConsiderChecks(ctx, capsule.ID)
	}
	return changed || endStatus != "" || runTransitioned, err
}

func (s *Service) ThreadBlocksStored(
	ctx context.Context, id domain.ThreadID, after int64, limit int,
) (ThreadBlockPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ThreadBlockPage{}, err
	}
	if after < 0 || limit < 1 || limit > 1000 {
		return ThreadBlockPage{}, fmt.Errorf("%w: invalid Thread block page", domain.ErrInvalid)
	}
	thread, err := s.GetThread(ctx, id)
	if err != nil {
		return ThreadBlockPage{}, err
	}
	return s.readThreadBlocks(ctx, thread, after, limit, false)
}

func (s *Service) readThreadBlocks(
	ctx context.Context, thread domain.Thread, after int64, limit int, tail bool,
) (ThreadBlockPage, error) {
	if thread.State == domain.ThreadDeleted || len(thread.WrappedDEK) == 0 ||
		s.transcriptKey == nil || !s.transcriptKey.Matches(thread.KEKID, thread.KEKVersion) {
		return ThreadBlockPage{}, domain.ErrKeyMismatch
	}
	var messages []domain.ThreadMessage
	var more bool
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		if tail {
			messages, more, err = reader.ListThreadMessagesTail(ctx, thread.ID, limit)
		} else {
			messages, more, err = reader.ListThreadMessages(ctx, thread.ID, after, limit)
		}
		return err
	})
	if err != nil {
		return ThreadBlockPage{}, err
	}
	result := ThreadBlockPage{Items: make([]ThreadBlockView, 0), More: more, NextCursor: after}
	if len(messages) == 0 {
		return result, nil
	}
	dek, err := s.unwrapThread(thread)
	if err != nil {
		return ThreadBlockPage{}, err
	}
	defer wipe(dek)
	for _, message := range messages {
		plaintext, err := transcripts.DecryptMessage(dek, message)
		if err != nil {
			return ThreadBlockPage{}, err
		}
		for index, raw := range plaintext {
			var payload persistedThreadBlock
			if err := json.Unmarshal(raw, &payload); err != nil {
				transcripts.ZeroPlaintextBlocks(plaintext)
				return ThreadBlockPage{}, domain.ErrTranscriptCorrupt
			}
			view := threadBlockView(message, index, payload)
			if payload.Event != nil && payload.Event.Type == adapterproto.KindGap {
				result.Gap = payload.Event
			}
			result.Items = append(result.Items, view)
		}
		transcripts.ZeroPlaintextBlocks(plaintext)
		result.NextCursor = message.Sequence
	}
	return result, nil
}

// threadBlockView is the API view of a decrypted transcript block.
func threadBlockView(message domain.ThreadMessage, index int, payload persistedThreadBlock) ThreadBlockView {
	block := message.Blocks[index]
	return ThreadBlockView{
		ID: block.ID, MessageID: message.ID, MessageSequence: message.Sequence,
		Sequence: block.Sequence, Role: message.Role, MessageKind: message.Kind,
		Kind: block.Kind, Content: payload.Content, Event: payload.Event,
		Origin: payload.Origin, Attachments: payload.Attachments, CreatedAt: block.CreatedAt,
	}
}

func (s *Service) RecoverThreads(ctx context.Context) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	if s.structured == nil {
		return nil
	}
	var threads []domain.Thread
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		threads, err = reader.ListRecoverableThreads(ctx)
		return err
	}); err != nil {
		return err
	}
	for _, thread := range threads {
		capsule, err := s.GetCapsule(ctx, thread.CapsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady ||
			capsule.DesiredState != domain.IntentReady ||
			capsule.Maintenance != "" {
			continue
		}
		run, err := s.GetRunStored(ctx, thread.CurrentRunID)
		if err != nil {
			return err
		}
		if run.State == domain.RunQueued {
			// Reconcile only the durable session intent. The first/user messages
			// remain unsent until the caller retries their idempotent mutation.
			_, _ = s.startStructuredRuntime(ctx, thread, run, false)
			continue
		}
		if err := s.reconcileStructuredRun(ctx, capsule, thread, run); err != nil {
			return err
		}
	}
	return nil
}

// reconcileStructuredRun applies the runtime's view of a started structured
// session and ingests its pending frames. A session the Capsule runtime no
// longer knows, or whose runtime stopped, becomes a failed terminal Run;
// durable messages are not resent. A Queued run, or a Starting run whose
// StartStructured call has not finished, is left alone: the runtime does
// not know that session yet.
func (s *Service) reconcileStructuredRun(
	ctx context.Context, capsule domain.Capsule, thread domain.Thread, run domain.Run,
) error {
	_, err := s.reconcileStructuredRunWithSync(ctx, capsule, thread, run, true)
	return err
}

// reconcileStructuredRunState applies the runtime's Run status without
// duplicating event pulls for Threads actively pumped by threadHub. If the
// runtime reports a terminal Run, it still drains trailing frames and pauses
// the completed Thread so watched sessions never stay stuck on Starting or
// Running. It reports whether the durable Run state changed.
func (s *Service) reconcileStructuredRunState(
	ctx context.Context, capsule domain.Capsule, thread domain.Thread, run domain.Run,
) (bool, error) {
	return s.reconcileStructuredRunWithSync(ctx, capsule, thread, run, false)
}

// boundedRunFailure keeps an adapter error summary compact and UTF-8 safe
// when stored as the Run's failure reason. The transcript retains the full frame.
func boundedRunFailure(summary string) string {
	summary = strings.Join(strings.Fields(summary), " ")
	const limit = 300
	if summary == "" || len(summary) <= limit {
		return summary
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(summary[cut]) {
		cut--
	}
	if cut == 0 {
		return ""
	}
	return summary[:cut]
}

// frameMeansRunRunning reports adapter frames that exist only after capsuled
// has started the adapter process and marked the Run Running.
func frameMeansRunRunning(frame adapterproto.Frame) bool {
	switch frame.Type {
	case adapterproto.KindHello, adapterproto.KindModels, adapterproto.KindCommands,
		adapterproto.KindAssistantDelta, adapterproto.KindAssistantMessage,
		adapterproto.KindThoughtDelta, adapterproto.KindThoughtMessage,
		adapterproto.KindToolStart, adapterproto.KindToolResult,
		adapterproto.KindPermissionRequest, adapterproto.KindInputRequest,
		adapterproto.KindContextUsage:
		return true
	case adapterproto.KindStatus:
		switch frame.Status {
		case adapterproto.StatusStarting, adapterproto.StatusRunning,
			adapterproto.StatusIdle, adapterproto.StatusWaiting:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// structuredSessionGoneFailure is the Run failure recorded when the Capsule
// runtime has no structured session for a start that has already finished.
const structuredSessionGoneFailure = "Capsule runtime no longer knows this structured session"

// errStructuredStartPending means a missing runtime session is not evidence
// the session is gone: StartStructured has not finished, or it finished
// during the status read.
var errStructuredStartPending = errors.New("structured start in flight")

type structuredStartTrack struct {
	n   int
	gen uint64
}

func (s *Service) beginStructuredStart(id domain.RunID) {
	s.structuredStartMu.Lock()
	defer s.structuredStartMu.Unlock()
	if s.structuredStarts == nil {
		s.structuredStarts = map[domain.RunID]structuredStartTrack{}
	}
	track := s.structuredStarts[id]
	track.n++
	track.gen++
	s.structuredStarts[id] = track
}

func (s *Service) endStructuredStart(id domain.RunID) {
	s.structuredStartMu.Lock()
	defer s.structuredStartMu.Unlock()
	track, ok := s.structuredStarts[id]
	if !ok {
		return
	}
	if track.n > 0 {
		track.n--
	}
	track.gen++
	s.structuredStarts[id] = track
}

func (s *Service) observeStructuredStart(id domain.RunID) (inFlight bool, gen uint64) {
	s.structuredStartMu.Lock()
	defer s.structuredStartMu.Unlock()
	track := s.structuredStarts[id]
	return track.n > 0, track.gen
}

func (s *Service) structuredStartInFlight(id domain.RunID) bool {
	inFlight, _ := s.observeStructuredStart(id)
	return inFlight
}

// readStructuredRun returns the runtime's view of run. A missing session is
// errStructuredStartPending while the run is still Queued or StartStructured
// has not finished registering it, including when that call begins or ends
// during the read. The caller retries instead of failing the Run.
func (s *Service) readStructuredRun(
	ctx context.Context, resourceID string, run domain.Run,
) (ports.RuntimeRun, error) {
	inFlight, gen := s.observeStructuredStart(run.ID)
	runtimeRun, err := s.structured.GetStructured(ctx, resourceID, run.ID)
	if err == nil {
		return runtimeRun, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return ports.RuntimeRun{}, err
	}
	if run.State == domain.RunQueued || inFlight {
		return ports.RuntimeRun{}, errStructuredStartPending
	}
	inFlight, genAfter := s.observeStructuredStart(run.ID)
	if inFlight || genAfter != gen {
		return ports.RuntimeRun{}, errStructuredStartPending
	}
	return ports.RuntimeRun{}, domain.ErrNotFound
}

func (s *Service) reconcileStructuredRunWithSync(
	ctx context.Context, capsule domain.Capsule, thread domain.Thread, run domain.Run, syncEvents bool,
) (bool, error) {
	runtimeRun, getErr := s.readStructuredRun(ctx, capsule.ProviderResourceID, run)
	if errors.Is(getErr, errStructuredStartPending) {
		return false, nil
	}
	if getErr == nil {
		originalState := run.State
		// Queued cannot transition directly to Running or Succeeded. Step
		// through Starting first when the runtime is already past it.
		if run.State == domain.RunQueued &&
			runtimeRun.State != domain.RunQueued &&
			runtimeRun.State != domain.RunStarting &&
			runtimeRun.State != domain.RunFailed &&
			runtimeRun.State != domain.RunCancelling {
			if stepped, stepErr := s.transitionRun(ctx, run.ID, domain.RunStarting, nil); stepErr == nil {
				run = stepped
			} else if !errors.Is(stepErr, domain.ErrConflict) && !errors.Is(stepErr, domain.ErrIllegalTransition) {
				return false, stepErr
			}
		}
		updated, err := s.applyObservedRunState(ctx, run, runtimeRun)
		if err != nil && !errors.Is(err, domain.ErrConflict) {
			return false, err
		}
		if err == nil {
			s.clearResumeAttemptIfSettled(run.ID, updated.State)
		} else {
			s.clearResumeAttemptIfSettled(run.ID, runtimeRun.State)
		}
		changed := (err == nil && updated.State != originalState) || run.State != originalState
		terminal := (err == nil && updated.State.Terminal()) || runtimeRun.State.Terminal()
		if syncEvents || terminal {
			if err := s.SyncThread(ctx, thread.ID); err != nil &&
				!errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrNotFound) {
				return changed, err
			}
		}
		if terminal {
			if err := s.pauseCompletedThread(ctx, thread.ID, run.ID); err != nil &&
				!errors.Is(err, domain.ErrConflict) {
				return changed, err
			}
			if s.takeResumeFailure(run.ID) && updated.State == domain.RunFailed {
				if err := s.retryFreshSessionAfterUpgrade(ctx, thread.ID, run.ID); err != nil {
					return changed, err
				}
			}
		}
		if changed {
			s.notifyThread(thread.ID)
		}
		return changed, nil
	}
	if errors.Is(getErr, domain.ErrRuntimeDeleted) {
		if err := s.failRemovedRuntimeRun(ctx, run.ID, thread.ID); err != nil {
			return false, err
		}
		s.recheckStoppedRuntime(ctx, capsule.ID, getErr)
		s.notifyThread(thread.ID)
		return true, nil
	}
	if errors.Is(getErr, domain.ErrRuntimeStopped) {
		if err := s.failStoppedRuntimeRun(ctx, run.ID, thread.ID); err != nil {
			return false, err
		}
		s.recheckStoppedRuntime(ctx, capsule.ID, getErr)
		s.notifyThread(thread.ID)
		return true, nil
	}
	if errors.Is(getErr, domain.ErrNotFound) {
		return s.failUnknownStructuredSession(ctx, thread, run)
	}
	return false, nil
}

// failUnknownStructuredSession marks run Failed when the runtime has no
// session and the start call is no longer in flight. A KindResume that never
// reached Running falls back to a fresh session, the same recovery as a
// harness resume-failure code after an image upgrade.
func (s *Service) failUnknownStructuredSession(
	ctx context.Context, thread domain.Thread, run domain.Run,
) (bool, error) {
	_, changed, err := s.transitionRunFrom(ctx, run.ID, &runSnapshot{
		state: run.State, version: run.ResourceVersion,
	}, domain.RunFailed, &runCompletion{Failure: structuredSessionGoneFailure}, func() bool {
		return !s.structuredStartInFlight(run.ID)
	})
	if errors.Is(err, errStructuredStartPending) || errors.Is(err, domain.ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	if err := s.pauseCompletedThread(ctx, thread.ID, run.ID); err != nil &&
		!errors.Is(err, domain.ErrConflict) {
		return true, err
	}
	s.notifyThread(thread.ID)
	if s.takeResumeAttempt(run.ID) {
		if err := s.retryFreshSessionAfterUpgrade(ctx, thread.ID, run.ID); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (s *Service) ListHarnessProfiles(
	ctx context.Context, capsuleID domain.CapsuleID,
) ([]ports.RuntimeHarnessProfile, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	if s.profiles == nil {
		return nil, domain.ErrUnsupported
	}
	capsule, err := s.GetCapsule(ctx, capsuleID)
	if err != nil {
		return nil, err
	}
	if capsule.State != domain.CapsuleReady ||
		capsule.DesiredState != domain.IntentReady ||
		capsule.Maintenance != "" {
		return nil, fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	return s.profiles.HarnessProfiles(ctx, capsule.ProviderResourceID)
}

func (s *Service) GetRunStored(ctx context.Context, id domain.RunID) (domain.Run, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Run{}, err
	}
	var run domain.Run
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		run, err = reader.GetRun(ctx, id)
		return err
	})
	return run, err
}

func (s *Service) startStructuredRuntime(
	ctx context.Context, thread domain.Thread, run domain.Run, resume bool,
) (domain.Run, error) {
	// The Run is Starting before capsuled has registered the session. Hold
	// the in-flight mark across prep and StartStructured so a status read
	// in that window does not fail the Run.
	s.beginStructuredStart(run.ID)
	defer s.endStructuredStart(run.ID)
	if run.State == domain.RunQueued {
		var err error
		run, err = s.transitionRun(ctx, run.ID, domain.RunStarting, nil)
		if err != nil {
			return domain.Run{}, err
		}
	}
	capsule, err := s.GetCapsule(ctx, thread.CapsuleID)
	if err != nil {
		return run, err
	}
	if capsule.State != domain.CapsuleReady ||
		capsule.DesiredState != domain.IntentReady ||
		capsule.Maintenance != "" {
		return run, fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	frame := adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindStart,
		ID: "start-" + string(thread.ID), SessionID: string(thread.ID),
	}
	project, err := s.GetProject(ctx, capsule.ProjectID)
	if err != nil {
		return run, err
	}
	var (
		secretValues    map[string]string
		secretErr       error
		resumeState     string
		resumeSessionID string
		resumeErr       error
		role            string
		roleErr         error
		leadBrief       *adapterproto.LeadWorkerBrief
		notes           *sessionNotes
		notesErr        error
		setup           *harnesssetup.RuntimeSetup
		setupErr        error
		connection      *harnesssetup.Connection
		connBaseURL     string
		connErr         error
		gitIdentity     *harnesssetup.GitIdentity
		gitErr          error
		githubAccess    *harnesssetup.GitHubAccess
		prepWG          sync.WaitGroup
	)
	prepWG.Add(7)
	go func() {
		defer prepWG.Done()
		secretValues, secretErr = s.resolveHarnessSecrets(ctx, project)
	}()
	go func() {
		defer prepWG.Done()
		if resume {
			resumeState, resumeSessionID, resumeErr = s.latestResumeState(ctx, thread)
		}
	}()
	go func() {
		defer prepWG.Done()
		role, roleErr = s.coordinationBriefRole(ctx, thread, capsule)
		if roleErr == nil && role == adapterproto.CoordinationLead {
			leadBrief = s.leadWorkerBrief(ctx, thread)
		}
	}()
	go func() {
		defer prepWG.Done()
		notes, notesErr = s.buildSessionNotes(ctx, thread, capsule)
	}()
	go func() {
		defer prepWG.Done()
		setup, setupErr = s.runtimeHarnessSetup(ctx, capsule.ID, thread.AdapterID)
	}()
	go func() {
		defer prepWG.Done()
		connection, connBaseURL, connErr = s.runtimeProviderConnectionCore(ctx, capsule, thread.AdapterID)
	}()
	go func() {
		defer prepWG.Done()
		gitIdentity, gitErr = s.runtimeGitIdentity(ctx, capsule.ID)
		githubAccess, _ = s.runtimeGitHubAccess(ctx, capsule.OwnerUserID, project.RepositoryURL)
	}()
	prepWG.Wait()

	cleanupPrep := func() {
		wipeConnectionProfile(connection)
		if githubAccess != nil {
			githubAccess.Wipe()
		}
		clearStringMap(secretValues)
	}
	if secretErr != nil {
		cleanupPrep()
		return run, secretErr
	}
	if resume {
		switch {
		case resumeErr == nil:
			frame.Type, frame.ResumeState = adapterproto.KindResume, resumeState
			if resumeSessionID != "" {
				frame.SessionID = resumeSessionID
			}
			s.noteResumeAttempt(run.ID)
		case errors.Is(resumeErr, errNoHarnessSession):
			// The run failed before the harness reached idle, so there is
			// no session to restore. Open a new one instead of reporting
			// that resume state is missing.
		default:
			cleanupPrep()
			return run, resumeErr
		}
	}
	if roleErr != nil {
		cleanupPrep()
		return run, roleErr
	}
	if notesErr != nil {
		cleanupPrep()
		return run, notesErr
	}
	var notesDelivery *coordproto.NotesDelivery
	var notesIndex *adapterproto.NotesIndex
	if notes != nil {
		notesDelivery, notesIndex = notes.delivery, notes.index
	}
	frame.Metadata = adapterproto.StartMetadata(role, notesIndex)
	if role == adapterproto.CoordinationLead {
		frame.Metadata = adapterproto.WithLeadWorkerBrief(frame.Metadata, leadBrief)
	}
	err = setupErr
	if err == nil {
		err = connErr
	}
	if err == nil {
		err = gitErr
	}
	if err == nil && connection != nil && connBaseURL != "" && strings.TrimSuffix(thread.AdapterID, "-structured") == "opencode" && setup != nil {
		connection.Fold = harnesssetup.OpenCodeFoldIDs(setup.Bundle.Files, connBaseURL)
	}
	if githubAccess != nil {
		frame.Metadata = adapterproto.WithGitHubAccess(frame.Metadata, githubAccess.LoginForBrief())
	}
	var runtimeRun ports.RuntimeRun
	if err == nil {
		var stationMCP *ports.StationMCPDelivery
		stationMCP, err = s.stationMCPDelivery(ctx, capsule)
		if err == nil {
			runtimeRun, err = s.structured.StartStructured(ctx, ports.RuntimeStructuredStartRequest{
				RunID: run.ID, ResourceID: capsule.ProviderResourceID, Harness: thread.AdapterID, Frame: frame,
				Secrets: cloneStringMap(secretValues), Setup: setup, Git: gitIdentity, Connection: connection,
				Notes: notesDelivery, GitHub: githubAccess, StationMCP: stationMCP,
			})
		}
	}
	wipeConnectionProfile(connection)
	if err == nil && githubAccess != nil {
		s.scheduleGitHubRefresh(githubRefreshTargetFor(capsule, githubAccess.Repository), githubAccess.Expires)
	}
	if githubAccess != nil {
		githubAccess.Wipe()
	}
	clearStringMap(secretValues)
	if err != nil {
		// The start did not land a session. A missing-session reconcile
		// must not also treat this as a resume the runtime forgot.
		s.clearResumeAttempt(run.ID)
		s.recheckStoppedRuntime(ctx, capsule.ID, err)
		failure := structuredSessionStartFailure(err)
		if errors.Is(err, domain.ErrRuntimeDeleted) {
			failure = domain.RuntimeGoneRunFailure(s.providerIdleTTL())
		}
		failed, transitionErr := s.transitionRun(ctx, run.ID, domain.RunFailed, &runCompletion{
			Failure: failure,
		})
		if transitionErr != nil {
			return run, transitionErr
		}
		if pauseErr := s.pauseCompletedThread(ctx, thread.ID, run.ID); pauseErr != nil {
			return failed, pauseErr
		}
		return failed, err
	}
	s.rememberSessionCapabilities(run.ID, runtimeRun.Models, runtimeRun.Effort)
	s.recordSessionLease(run.ID, connection, role)
	s.recordSessionNotes(ctx, thread, capsule, notes)
	run, err = s.applyRuntimeState(ctx, run.ID, runtimeRun)
	if err != nil {
		return run, err
	}
	s.clearResumeAttemptIfSettled(run.ID, run.State)
	if run.State.Terminal() {
		if err := s.pauseCompletedThread(ctx, thread.ID, run.ID); err != nil {
			return run, err
		}
		return run, nil
	}
	return run, nil
}

func structuredSessionStartFailure(err error) string {
	if errors.Is(err, domain.ErrRuntimeStopped) {
		return runtimeStoppedStartFailure
	}
	if errors.Is(err, domain.ErrHarnessDependencies) {
		return "Tool installation failed; check Capsule access to registry.npmjs.org, package versions, and available storage, then retry"
	}
	if code := protocolErrorCode(err); code != "" {
		return "Capsule runtime rejected structured session start: " + code
	}
	return "Capsule runtime rejected structured session start"
}

func protocolErrorCode(err error) string {
	var coded interface{ ProtocolCode() string }
	if !errors.As(err, &coded) {
		return ""
	}
	code := coded.ProtocolCode()
	if len(code) == 0 || len(code) > 64 {
		return ""
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return ""
		}
	}
	return code
}

func (s *Service) deliverThreadMessage(
	ctx context.Context,
	thread domain.Thread,
	run domain.Run,
	message domain.ThreadMessage,
	makeFrame func(persistedThreadBlock) adapterproto.Frame,
) error {
	payload, err := s.decryptPersistedMessage(thread, message)
	if err != nil {
		return err
	}
	frame := makeFrame(payload)
	return s.deliverThreadFrame(ctx, thread, run, message.ID, frame)
}

func (s *Service) deliverThreadFrame(
	ctx context.Context,
	thread domain.Thread,
	run domain.Run,
	messageID domain.ThreadMessageID,
	frame adapterproto.Frame,
) error {
	var delivery domain.ThreadDelivery
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		delivery, err = reader.GetThreadDelivery(ctx, messageID)
		return err
	})
	if err != nil {
		return err
	}
	if !delivery.DeliveredAt.IsZero() {
		return nil
	}
	if delivery.ThreadID != thread.ID || delivery.RunID != run.ID ||
		delivery.ControllerID != string(messageID) {
		return domain.ErrTranscriptCorrupt
	}
	if frame.ID != delivery.ControllerID {
		return domain.ErrTranscriptCorrupt
	}
	if err := frame.Validate(); err != nil {
		return err
	}
	capsule, err := s.GetCapsule(ctx, thread.CapsuleID)
	if err != nil {
		return err
	}
	if capsule.State != domain.CapsuleReady ||
		capsule.DesiredState != domain.IntentReady ||
		capsule.Maintenance != "" {
		return fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	if err := s.structured.SendStructured(ctx, ports.RuntimeStructuredSendRequest{
		ResourceID: capsule.ProviderResourceID, RunID: run.ID, Frame: frame,
	}); err != nil {
		s.recheckStoppedRuntime(ctx, capsule.ID, err)
		return err
	}
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		now := s.clock.Now().UTC()
		if err := tx.AcknowledgeThreadDelivery(ctx, messageID, now); err != nil {
			return err
		}
		return s.touchCapsuleActivityTx(ctx, tx, thread.CapsuleID, now)
	})
}

func (s *Service) threadDeliveryAcknowledged(
	ctx context.Context,
	threadID domain.ThreadID,
	runID domain.RunID,
	messageID domain.ThreadMessageID,
) (bool, error) {
	var delivery domain.ThreadDelivery
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		delivery, err = reader.GetThreadDelivery(ctx, messageID)
		return err
	})
	if err != nil {
		return false, err
	}
	if delivery.ThreadID != threadID || delivery.RunID != runID ||
		delivery.ControllerID != string(messageID) {
		return false, domain.ErrTranscriptCorrupt
	}
	return !delivery.DeliveredAt.IsZero(), nil
}

func (s *Service) encryptThreadMessage(
	dek []byte, thread domain.Thread, messageID domain.ThreadMessageID, sequence int64,
	role domain.ThreadMessageRole, messageKind domain.ThreadMessageKind,
	blockKind domain.ThreadBlockKind, payload persistedThreadBlock, now time.Time,
) (domain.ThreadMessage, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return domain.ThreadMessage{}, err
	}
	defer wipe(encoded)
	return transcripts.EncryptMessage(dek, transcripts.MessageInput{
		ID: messageID, ThreadID: thread.ID, Sequence: sequence, Role: role,
		Kind: messageKind, CreatedAt: now,
		Blocks: []transcripts.PlaintextBlock{{
			ID: domain.ThreadBlockID(s.ids.NewID()), Kind: blockKind, Content: encoded,
		}},
	})
}

func (s *Service) unwrapThread(thread domain.Thread) ([]byte, error) {
	if thread.State == domain.ThreadDeleted || len(thread.WrappedDEK) == 0 {
		return nil, domain.ErrKeyMismatch
	}
	if s.transcriptKey == nil || !s.transcriptKey.Matches(thread.KEKID, thread.KEKVersion) {
		return nil, domain.ErrKeyMismatch
	}
	return s.transcriptKey.UnwrapDEK(thread.ID, thread.KEKID, thread.KEKVersion, thread.WrappedDEK)
}

func (s *Service) decryptPersistedMessage(
	thread domain.Thread,
	message domain.ThreadMessage,
) (persistedThreadBlock, error) {
	dek, err := s.unwrapThread(thread)
	if err != nil {
		return persistedThreadBlock{}, err
	}
	defer wipe(dek)
	plaintext, err := transcripts.DecryptMessage(dek, message)
	if err != nil {
		return persistedThreadBlock{}, err
	}
	defer transcripts.ZeroPlaintextBlocks(plaintext)
	if len(plaintext) != 1 {
		return persistedThreadBlock{}, domain.ErrTranscriptCorrupt
	}
	var payload persistedThreadBlock
	if err := json.Unmarshal(plaintext[0], &payload); err != nil {
		return persistedThreadBlock{}, domain.ErrTranscriptCorrupt
	}
	return payload, nil
}

func (s *Service) findThreadMessage(
	ctx context.Context, threadID domain.ThreadID, messageID domain.ThreadMessageID,
) (domain.ThreadMessage, error) {
	var message domain.ThreadMessage
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		message, err = reader.GetThreadMessage(ctx, threadID, messageID)
		return err
	})
	return message, err
}

func (s *Service) latestResumeState(
	ctx context.Context, thread domain.Thread,
) (string, string, error) {
	state, sessionID, savedAt, err := s.latestResumeRecord(ctx, thread)
	if err != nil {
		return "", "", err
	}
	recreated, err := s.runtimeRecreatedSince(ctx, thread.CapsuleID, savedAt)
	if err != nil {
		return "", "", err
	}
	if recreated {
		// The previous runtime and its home/workspace volumes were deleted and
		// replaced with a fresh runtime; start a fresh harness session instead
		// of pretending the old harness state still exists.
		return "", "", errNoHarnessSession
	}
	return state, sessionID, nil
}

// runtimeRecreatedSince reports whether the Capsule's runtime was recreated
// after savedAt, invalidating harness session state saved in the old
// runtime's home directory.
func (s *Service) runtimeRecreatedSince(
	ctx context.Context, capsuleID domain.CapsuleID, savedAt time.Time,
) (bool, error) {
	var events []domain.Event
	system := principal.WithSystem(ctx)
	if err := s.store.View(system, func(reader ports.Reader) error {
		var err error
		events, err = reader.ListEvents(system, "capsule", string(capsuleID))
		return err
	}); err != nil {
		return false, err
	}
	for _, event := range events {
		if event.Type == runtimeRecreatedEvent && event.Timestamp.After(savedAt) {
			return true, nil
		}
	}
	return false, nil
}

// latestResumeRecord is latestResumeState with the time the harness's resume
// state was recorded. It scans backwards over system status messages so long
// transcripts do not decrypt history from sequence 0.
func (s *Service) latestResumeRecord(
	ctx context.Context, thread domain.Thread,
) (string, string, time.Time, error) {
	dek, err := s.unwrapThread(thread)
	if err != nil {
		return "", "", time.Time{}, err
	}
	defer wipe(dek)
	var before int64
	for {
		var messages []domain.ThreadMessage
		var more bool
		err := s.store.View(ctx, func(reader ports.Reader) error {
			var err error
			messages, more, err = reader.ListThreadStatusMessagesDesc(ctx, thread.ID, before, 100)
			return err
		})
		if err != nil {
			return "", "", time.Time{}, err
		}
		for _, message := range messages {
			plaintext, err := transcripts.DecryptMessage(dek, message)
			if err != nil {
				return "", "", time.Time{}, err
			}
			var state, sessionID string
			for _, value := range plaintext {
				var payload persistedThreadBlock
				if json.Unmarshal(value, &payload) != nil {
					transcripts.ZeroPlaintextBlocks(plaintext)
					return "", "", time.Time{}, domain.ErrTranscriptCorrupt
				}
				if payload.ResumeState != "" {
					state, sessionID = payload.ResumeState, payload.SessionID
				}
			}
			transcripts.ZeroPlaintextBlocks(plaintext)
			if state != "" {
				return state, sessionID, message.CreatedAt, nil
			}
			before = message.Sequence
		}
		if !more {
			break
		}
	}
	return "", "", time.Time{}, errNoHarnessSession
}

// autoApprovePermissionChoice chooses the harness allow option for an
// in-Capsule tool permission request when CapsuleAutoApproveTools is enabled
// (ADR 0068). Questions and interactive selections are never auto-approved,
// and an unrecognized option set fails closed to operator review.
func autoApprovePermissionChoice(permission *adapterproto.Permission) (string, bool) {
	if permission == nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(permission.Kind)) {
	case "question", "select", "confirm":
		return "", false
	}
	if len(permission.Options) == 0 {
		return "allow", true
	}
	// Prefer a session/always option when offered so harnesses that remember
	// session grants stop prompting for the remainder of the session.
	for _, option := range permission.Options {
		switch strings.ToLower(strings.TrimSpace(option)) {
		case "acceptforsession", "allowsession", "allow_always", "allow always", "always allow", "allow for session", "allow_for_session":
			return option, true
		}
	}
	for _, option := range permission.Options {
		norm := strings.ToLower(strings.TrimSpace(option))
		switch norm {
		case "allow_once", "allow once", "allow", "accept", "allowturn", "approve", "yes", "once":
			return option, true
		}
		if (strings.HasPrefix(norm, "allow ") || strings.HasPrefix(norm, "allow_") ||
			strings.HasPrefix(norm, "accept ") || strings.HasPrefix(norm, "approve ")) &&
			!strings.Contains(norm, "deny") && !strings.Contains(norm, "reject") &&
			!strings.Contains(norm, "decline") && !strings.Contains(norm, "cancel") {
			return option, true
		}
	}
	return "", false
}

func mapStructuredEvent(event ports.RuntimeStructuredEvent) (
	domain.ThreadMessageRole, domain.ThreadMessageKind, domain.ThreadBlockKind,
	persistedThreadBlock, bool,
) {
	frame := event.Frame
	public := &ThreadAdapterEvent{
		Type: frame.Type, RuntimeSequence: event.Sequence, MessageID: frame.MessageID,
		ResponseTo: frame.ResponseTo,
		ToolCallID: frame.ToolCallID, ToolName: frame.ToolName, Summary: frame.Summary,
		Result: frame.Result, Status: frame.Status, Code: frame.Code,
		Retryable: frame.Retryable, Reason: frame.Reason,
		Permission: frame.Permission, Input: frame.Input, Commands: frame.Commands,
		Models: frame.Models,
	}
	if (frame.Type == adapterproto.KindPermissionRequest ||
		frame.Type == adapterproto.KindInputRequest) && frame.ID != "" {
		public.MessageID = frame.ID
	}
	payload := persistedThreadBlock{
		Event: public, Metadata: frame.Metadata,
		SessionID: frame.SessionID, ResumeState: frame.ResumeState,
	}
	switch frame.Type {
	case adapterproto.KindAssistantDelta:
		public.Summary = frame.Content
		return domain.ThreadRoleAssistant, domain.ThreadMessageStatus, domain.ThreadBlockText, payload, true
	case adapterproto.KindAssistantMessage:
		payload.Content = frame.Content
		return domain.ThreadRoleAssistant, domain.ThreadMessageResponse, domain.ThreadBlockText, payload, true
	case adapterproto.KindThoughtDelta:
		public.Summary = frame.Content
		return domain.ThreadRoleAssistant, domain.ThreadMessageStatus, domain.ThreadBlockText, payload, true
	case adapterproto.KindThoughtMessage:
		payload.Content = frame.Content
		return domain.ThreadRoleAssistant, domain.ThreadMessageStatus, domain.ThreadBlockText, payload, true
	case adapterproto.KindToolStart:
		return domain.ThreadRoleAssistant, domain.ThreadMessageToolCall, domain.ThreadBlockToolCall, payload, true
	case adapterproto.KindToolResult:
		return domain.ThreadRoleTool, domain.ThreadMessageToolResult, domain.ThreadBlockToolResult, payload, true
	case adapterproto.KindError:
		return domain.ThreadRoleSystem, domain.ThreadMessageStatus, domain.ThreadBlockError, payload, true
	case adapterproto.KindStatus, adapterproto.KindPermissionRequest,
		adapterproto.KindInputRequest, adapterproto.KindEnd, adapterproto.KindCommands,
		adapterproto.KindModels:
		return domain.ThreadRoleSystem, domain.ThreadMessageStatus, domain.ThreadBlockJSON, payload, true
	case adapterproto.KindContextUsage:
		// Fill changes with every model call and stays in memory only. A
		// compaction is a point in the conversation, so it is kept as a
		// content-free marker: the event type and the flag, no counts.
		if frame.ContextUsage == nil || !frame.ContextUsage.Compacted {
			return "", "", "", persistedThreadBlock{}, false
		}
		marker := persistedThreadBlock{Event: &ThreadAdapterEvent{
			Type: frame.Type, RuntimeSequence: event.Sequence, Compacted: true,
		}}
		return domain.ThreadRoleSystem, domain.ThreadMessageStatus, domain.ThreadBlockJSON, marker, true
	default:
		return "", "", "", persistedThreadBlock{}, false
	}
}

func (s *Service) lockThreadSync(id domain.ThreadID) func() {
	const offset64 = uint64(14695981039346656037)
	const prime64 = uint64(1099511628211)
	hash := offset64
	for _, value := range []byte(id) {
		hash ^= uint64(value)
		hash *= prime64
	}
	lock := &s.threadSync[hash%uint64(len(s.threadSync))]
	lock.Lock()
	return lock.Unlock
}

const (
	capsuleWakeWait = 2 * time.Minute
	capsuleWakePoll = 100 * time.Millisecond
)

// ensureCapsuleAwake wakes a Paused (or pausing) Capsule on demand and waits
// until the reconciler reports it Ready (ADR 0019). Non-wakeable Capsules are
// left for the caller's transaction to reject with its usual state error.
func (s *Service) ensureCapsuleAwake(ctx context.Context, capsuleID domain.CapsuleID) error {
	capsule, err := s.GetCapsule(ctx, capsuleID)
	if err != nil {
		return err
	}
	if capsule.State == domain.CapsuleReady && capsule.DesiredState == domain.IntentReady {
		return nil
	}
	wakeable := capsule.State == domain.CapsulePaused ||
		(capsule.State == domain.CapsuleReady && capsule.DesiredState == domain.IntentPaused)
	if !wakeable || s.queue == nil {
		return nil
	}
	if capsule.DesiredState != domain.IntentReady {
		var enqueued bool
		if err := s.store.Transact(ctx, func(tx ports.Transaction) error {
			current, err := tx.GetCapsule(ctx, capsuleID)
			if err != nil {
				return err
			}
			if current.State == domain.CapsuleReady && current.DesiredState == domain.IntentReady {
				return nil
			}
			if err := current.CanMutate(); err != nil {
				return nil
			}
			if current.State != domain.CapsulePaused &&
				!(current.State == domain.CapsuleReady && current.DesiredState == domain.IntentPaused) {
				return nil
			}
			if current.DesiredState == domain.IntentReady {
				enqueued = true
				return nil
			}
			previous := current.ResourceVersion
			now := s.clock.Now().UTC()
			current.DesiredState = domain.IntentReady
			current.UpdatedAt = now
			current.LastActivityAt = now
			current.ResourceVersion++
			if err := tx.UpdateCapsule(ctx, current, previous); err != nil {
				return err
			}
			if err := s.appendEvent(
				ctx, tx, "capsule", string(capsuleID), "capsule.resume_requested",
				current.ResourceVersion, nil,
			); err != nil {
				return err
			}
			enqueued = true
			return nil
		}); err != nil && !errors.Is(err, domain.ErrConflict) {
			return err
		}
		if enqueued {
			if err := s.queue.Enqueue(ctx, capsuleID); err != nil {
				return err
			}
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, capsuleWakeWait)
	defer cancel()
	ticker := time.NewTicker(capsuleWakePoll)
	defer ticker.Stop()
	for {
		current, err := s.GetCapsule(waitCtx, capsuleID)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("%w: Capsule did not finish waking in time", domain.ErrConflict)
			}
			return err
		}
		if current.State == domain.CapsuleReady && current.DesiredState == domain.IntentReady {
			return nil
		}
		if current.State == domain.CapsuleFailed {
			if current.Failure != "" {
				return fmt.Errorf("%w: Capsule failed to wake: %s", domain.ErrIllegalTransition, current.Failure)
			}
			return fmt.Errorf("%w: Capsule failed to wake", domain.ErrIllegalTransition)
		}
		if (current.State != domain.CapsulePaused && current.State != domain.CapsuleReady) ||
			current.DesiredState != domain.IntentReady {
			return nil
		}
		select {
		case <-ticker.C:
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: Capsule did not finish waking in time", domain.ErrConflict)
		}
	}
}

func (s *Service) pauseCompletedThread(
	ctx context.Context,
	id domain.ThreadID,
	runID domain.RunID,
) error {
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		thread, err := tx.GetThread(ctx, id)
		if err != nil {
			return err
		}
		if thread.State != domain.ThreadActive || thread.CurrentRunID != runID {
			return nil
		}
		run, err := tx.GetRun(ctx, runID)
		if err != nil {
			return err
		}
		if !run.State.Terminal() {
			return nil
		}
		previous := thread.ResourceVersion
		if err := thread.Transition(domain.ThreadPaused, s.clock.Now()); err != nil {
			return err
		}
		return tx.UpdateThread(ctx, thread, previous)
	})
	if err == nil {
		s.forgetSessionCapabilities(runID)
		s.notifyThread(id)
	}
	return err
}

func wipe(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
