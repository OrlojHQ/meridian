package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

type CreateProjectThreadInput struct {
	ProjectID      domain.ProjectID
	Name           string
	Harness        string
	Prompt         string
	IdempotencyKey string
	// Coordination, when set, makes the new Thread a lead holding a
	// Coordination Grant with this policy.
	Coordination *domain.CoordinationPolicy
	// NoteChoice is the "Include Project notes" choice (ADR 0060). Empty
	// follows the Project's notesDelivery.
	NoteChoice domain.NoteChoice
	// MCPServerIDs, when set, pins only these Project-authorized servers.
	// Nil pins every server the Project authorizes.
	MCPServerIDs *[]domain.MCPServerID
	// ServiceNames overrides which Project companion services pin onto this Capsule (ADR 0077).
	ServiceNames *[]string
}

// projectThreadSpec is everything needed to insert a provisioning Project
// Thread. Coordinated spawns set the sub-Capsule fields and an origin.
type projectThreadSpec struct {
	ProjectID      domain.ProjectID
	Name           string
	Harness        string
	Prompt         string
	IdempotencyKey string
	Role           domain.CapsuleRole
	LeadThreadID   domain.ThreadID
	LinkID         domain.ThreadLinkID
	Origin         *ThreadOrigin
	NoteChoice     domain.NoteChoice
	MCPServerIDs   *[]domain.MCPServerID
	ServiceNames   *[]string
}

type ProjectThreadResult struct {
	Intent domain.ProjectThreadIntent
	Thread *domain.Thread
	Run    *domain.Run
}

func (s *Service) CreateProjectThread(
	ctx context.Context,
	input CreateProjectThreadInput,
) (ProjectThreadResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ProjectThreadResult{}, err
	}
	if s.structured == nil || s.transcriptKey == nil {
		return ProjectThreadResult{}, domain.ErrUnsupported
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name != "" {
		if _, err := requireName(input.Name); err != nil {
			return ProjectThreadResult{}, err
		}
	}
	input.Harness = strings.TrimSpace(input.Harness)
	if input.ProjectID == "" || !domain.ValidHarnessName(input.Harness) {
		return ProjectThreadResult{}, fmt.Errorf("%w: structured harness is invalid", domain.ErrInvalid)
	}
	// Without a prompt the harness starts idle, so the operator can choose
	// its model before the first turn. A lead starts idle the same way; its
	// grant and mailbox do not depend on the first message.
	if len(input.Prompt) > adapterproto.MaxContentBytes {
		return ProjectThreadResult{}, fmt.Errorf("%w: message exceeds size limit", domain.ErrResourceExhausted)
	}
	if err := requireIdempotency(input.IdempotencyKey); err != nil {
		return ProjectThreadResult{}, err
	}

	var result ProjectThreadResult
	var replayed bool
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		existing, err := tx.GetProjectThreadIntentByKey(
			ctx, input.ProjectID, input.IdempotencyKey,
		)
		if err == nil {
			if err := s.matchProjectThreadReplay(ctx, tx, existing, input); err != nil {
				return err
			}
			result.Intent, replayed = existing, true
			return s.loadProjectThreadResult(ctx, tx, &result)
		}
		if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		var policy domain.CoordinationPolicy
		if input.Coordination != nil {
			if s.coordination == nil {
				return fmt.Errorf("%w: provider does not support Thread coordination", domain.ErrUnsupported)
			}
			policy, err = s.validateCoordinationPolicy(ctx, tx, input.ProjectID, input.Harness, *input.Coordination)
			if err != nil {
				return err
			}
		}
		result.Intent, err = s.insertProjectThreadTx(ctx, tx, projectThreadSpec{
			ProjectID: input.ProjectID, Name: input.Name, Harness: input.Harness,
			Prompt: input.Prompt, IdempotencyKey: input.IdempotencyKey, Role: domain.CapsuleMain,
			NoteChoice: input.NoteChoice, MCPServerIDs: input.MCPServerIDs, ServiceNames: input.ServiceNames,
		})
		if err != nil {
			return err
		}
		if input.Coordination != nil {
			_, err := s.insertCoordinationGrantTx(ctx, tx, result.Intent.ProjectID,
				result.Intent.ThreadID, result.Intent.CapsuleID, policy, nil)
			return err
		}
		return nil
	})
	if err != nil {
		return ProjectThreadResult{}, err
	}
	if result.Intent.State == domain.ProjectThreadProvisioning {
		if err := s.queue.Enqueue(ctx, result.Intent.CapsuleID); err != nil {
			return result, err
		}
	}
	if replayed && result.Intent.State == domain.ProjectThreadReady {
		err = s.retryProjectThreadDelivery(ctx, &result)
	}
	return result, err
}

func (s *Service) insertProjectThreadTx(
	ctx context.Context,
	tx ports.Transaction,
	spec projectThreadSpec,
) (domain.ProjectThreadIntent, error) {
	project, err := tx.GetProject(ctx, spec.ProjectID)
	if err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	if err := projectAcceptsWork(project); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	if err := requireProjectIsolation(project, s.isolation); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	image, err := s.structuredHarnessImage(project, spec.Harness)
	if err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	now := s.clock.Now().UTC()
	intentID := domain.ProjectThreadIntentID(s.ids.NewID())
	capsuleName := spec.Name
	if capsuleName == "" {
		suffix := string(intentID)
		if len(suffix) > 12 {
			suffix = suffix[:12]
		}
		capsuleName = "thread-" + suffix
	}
	threadID := domain.ThreadID(s.ids.NewID())
	capsuleID := domain.CapsuleID(s.ids.NewID())
	timelineID := domain.TimelineID(s.ids.NewID())
	runID := domain.RunID(s.ids.NewID())
	messageID := domain.ThreadMessageID(s.ids.NewID())
	dek, err := s.transcriptKey.NewDEK()
	if err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	defer wipe(dek)
	wrapped, err := s.transcriptKey.WrapDEK(threadID, dek)
	if err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	keyID, keyVersion := s.transcriptKey.Metadata()
	threadEnvelope := domain.Thread{
		ID: threadID, CapsuleID: capsuleID, State: domain.ThreadActive,
		AdapterID: spec.Harness, WrappedDEK: wrapped, KEKID: keyID,
		KEKVersion: keyVersion, EnvelopeVersion: transcripts.EnvelopeVersion,
		CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
	}
	message, err := s.encryptThreadMessage(
		dek, threadEnvelope, messageID, 1, domain.ThreadRoleUser,
		domain.ThreadMessagePrompt, domain.ThreadBlockText,
		persistedThreadBlock{Content: spec.Prompt, Origin: spec.Origin}, now,
	)
	if err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	capsule := domain.Capsule{
		OwnerUserID: project.OwnerUserID,
		ID:          capsuleID, ProjectID: spec.ProjectID, TimelineID: timelineID,
		Name: capsuleName, State: domain.CapsuleCreating,
		DesiredState: domain.IntentReady, RestoreComplete: true,
		ImageReference: image, Role: spec.Role, LeadThreadID: spec.LeadThreadID,
		LinkID: spec.LinkID, LastActivityAt: now, CreatedAt: now, UpdatedAt: now,
		ResourceVersion: 1,
	}
	if err := tx.InsertCapsule(ctx, capsule); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	if err := s.pinHarnessSetups(ctx, tx, capsule.ID, ""); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	if err := s.pinCapsuleMCP(ctx, tx, capsule, spec.MCPServerIDs); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	if err := s.pinCapsuleServices(ctx, tx, capsule, spec.ServiceNames); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	if err := tx.InsertTimeline(ctx, domain.Timeline{
		ID: timelineID, ProjectID: spec.ProjectID, CapsuleID: capsuleID,
		Reason: domain.TimelineRoot, CreatedAt: now,
	}); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	intent := domain.ProjectThreadIntent{
		ID: intentID, ProjectID: spec.ProjectID, CapsuleID: capsuleID,
		ThreadID: threadID, RunID: runID, MessageID: messageID,
		CapsuleName: capsuleName, RequestedName: spec.Name,
		Harness: spec.Harness, IdempotencyKey: spec.IdempotencyKey,
		State: domain.ProjectThreadProvisioning, WrappedDEK: wrapped,
		KEKID: keyID, KEKVersion: keyVersion,
		EnvelopeVersion: transcripts.EnvelopeVersion, PendingMessage: message,
		CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
	}
	if err := tx.InsertProjectThreadIntent(ctx, intent); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	if err := s.setThreadNoteChoiceTx(ctx, tx, project, threadID, spec.NoteChoice, now); err != nil {
		return domain.ProjectThreadIntent{}, err
	}
	return intent, s.appendEvent(
		ctx, tx, "capsule", string(capsuleID), "capsule.create_requested", 1, nil,
	)
}

// harnessImage is the image a new Capsule uses for a harness the Project
// allowlists. An official pack follows this daemon's release (ADR 0041).
func (s *Service) harnessImage(project domain.Project, harness string) (string, error) {
	image, err := project.ImageForHarness(harness)
	if err != nil {
		return "", err
	}
	return domain.ResolveHarnessImage(s.harnessPacks, domain.HarnessImage{Name: harness, ImageReference: image}), nil
}

// structuredHarnessImage resolves a harness the Project allowlists and whose
// pack can run a structured session.
func (s *Service) structuredHarnessImage(project domain.Project, harness string) (string, error) {
	image, err := s.harnessImage(project, harness)
	if err != nil {
		return "", err
	}
	if domain.StructuredUnsupported(s.harnessPacks, domain.HarnessImage{
		Name: harness, ImageReference: image,
	}) {
		return "", fmt.Errorf(
			"%w: harness pack %q runs only in a terminal and cannot start a structured session",
			domain.ErrUnsupported, harness,
		)
	}
	return image, nil
}

func (s *Service) GetProjectThreadIntent(
	ctx context.Context,
	id domain.ProjectThreadIntentID,
) (ProjectThreadResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ProjectThreadResult{}, err
	}
	var result ProjectThreadResult
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		result.Intent, err = reader.GetProjectThreadIntent(ctx, id)
		if err != nil {
			return err
		}
		return s.loadProjectThreadResult(ctx, reader, &result)
	})
	if err == nil && result.Intent.State == domain.ProjectThreadProvisioning {
		var held bool
		_ = s.store.View(ctx, func(reader ports.Reader) error {
			held, _ = s.spawnHeldForCapsule(ctx, reader, result.Intent.CapsuleID)
			return nil
		})
		if !held {
			_ = s.queue.Enqueue(ctx, result.Intent.CapsuleID)
		}
	}
	return result, err
}

func (s *Service) matchProjectThreadReplay(
	ctx context.Context,
	reader ports.Reader,
	intent domain.ProjectThreadIntent,
	input CreateProjectThreadInput,
) error {
	if intent.RequestedName != input.Name || intent.Harness != input.Harness {
		return fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
	}
	if err := s.matchCoordinationReplay(ctx, reader, intent, input.Coordination); err != nil {
		return err
	}
	if err := matchServiceSelectionReplay(ctx, reader, intent.CapsuleID, input.ServiceNames); err != nil {
		return err
	}
	prompt, err := s.pendingPrompt(ctx, reader, intent)
	if err != nil {
		return err
	}
	if len(prompt) != len(input.Prompt) ||
		subtle.ConstantTimeCompare([]byte(prompt), []byte(input.Prompt)) != 1 {
		return fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
	}
	return nil
}

// pendingPrompt decrypts a Project Thread intent's first prompt. An intent
// created without one holds an encrypted empty prompt, which is never
// appended to the transcript or delivered.
func (s *Service) pendingPrompt(
	ctx context.Context,
	reader ports.Reader,
	intent domain.ProjectThreadIntent,
) (string, error) {
	payload, err := s.pendingBlock(ctx, reader, intent)
	if err != nil {
		return "", err
	}
	return payload.Content, nil
}

// pendingBlock decrypts a Project Thread intent's first prompt, including
// the origin that marks a message Meridian wrote itself.
func (s *Service) pendingBlock(
	ctx context.Context,
	reader ports.Reader,
	intent domain.ProjectThreadIntent,
) (persistedThreadBlock, error) {
	var dek []byte
	var err error
	if len(intent.WrappedDEK) != 0 {
		if s.transcriptKey == nil || !s.transcriptKey.Matches(intent.KEKID, intent.KEKVersion) {
			return persistedThreadBlock{}, domain.ErrKeyMismatch
		}
		dek, err = s.transcriptKey.UnwrapDEK(
			intent.ThreadID, intent.KEKID, intent.KEKVersion, intent.WrappedDEK,
		)
	} else {
		thread, getErr := reader.GetThread(ctx, intent.ThreadID)
		if getErr != nil {
			return persistedThreadBlock{}, getErr
		}
		dek, err = s.unwrapThread(thread)
	}
	if err != nil {
		return persistedThreadBlock{}, err
	}
	defer wipe(dek)
	plaintext, err := transcripts.DecryptMessage(dek, intent.PendingMessage)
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

func (s *Service) loadProjectThreadResult(
	ctx context.Context,
	reader ports.Reader,
	result *ProjectThreadResult,
) error {
	if result.Intent.State != domain.ProjectThreadReady {
		return nil
	}
	thread, err := reader.GetThread(ctx, result.Intent.ThreadID)
	if err != nil {
		return err
	}
	run, err := reader.GetRun(ctx, result.Intent.RunID)
	if err != nil {
		return err
	}
	result.Thread, result.Run = &thread, &run
	return nil
}

// ReconcileProjectThreadCapsule is the narrow coordinator invoked after
// Capsule lifecycle persistence. It never performs provider lifecycle work.
func (s *Service) ReconcileProjectThreadCapsule(
	ctx context.Context,
	capsule domain.Capsule,
) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	switch capsule.State {
	case domain.CapsuleReady:
		_, err := s.promoteProjectThread(ctx, capsule.ID, true)
		return err
	case domain.CapsuleFailed:
		code, message := "capsule_failed", "Capsule provisioning failed"
		if capsule.FailureCode == domain.RepositoryAccess && capsule.Failure != "" {
			code, message = "repository_access", capsule.Failure
		}
		return s.failProjectThread(ctx, capsule.ID, code, message)
	case domain.CapsuleDeleted:
		return s.failProjectThread(ctx, capsule.ID, "capsule_deleted", "Capsule was deleted")
	case domain.CapsuleSealed:
		return s.failProjectThread(ctx, capsule.ID, "capsule_sealed", "Capsule was sealed")
	default:
		return nil
	}
}

func (s *Service) RecoverProjectThreads(ctx context.Context) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	var intents []domain.ProjectThreadIntent
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		intents, err = reader.ListProvisioningProjectThreadIntents(ctx)
		return err
	}); err != nil {
		return err
	}
	for _, intent := range intents {
		capsule, err := s.GetCapsule(ctx, intent.CapsuleID)
		if err != nil {
			return err
		}
		switch capsule.State {
		case domain.CapsuleReady:
			// Recovery may restore the durable runtime intent, but does not
			// resend the pending user message.
			if _, err := s.promoteProjectThread(ctx, capsule.ID, false); err != nil {
				return err
			}
		case domain.CapsuleFailed, domain.CapsuleDeleted, domain.CapsuleSealed:
			if err := s.ReconcileProjectThreadCapsule(ctx, capsule); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) promoteProjectThread(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	deliver bool,
) (ProjectThreadResult, error) {
	var result ProjectThreadResult
	var withPrompt bool
	var deferredLink *domain.ThreadLink
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		intents, err := tx.ListProvisioningProjectThreadIntents(ctx)
		if err != nil {
			return err
		}
		var intent domain.ProjectThreadIntent
		for _, candidate := range intents {
			if candidate.CapsuleID == capsuleID {
				intent = candidate
				break
			}
		}
		if intent.ID == "" {
			return nil
		}
		capsule, err := tx.GetCapsule(ctx, capsuleID)
		if err != nil {
			return err
		}
		if held, err := s.spawnHeldForCapsule(ctx, tx, capsuleID); err != nil {
			return err
		} else if held {
			return nil
		}
		if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady ||
			capsule.Maintenance != "" {
			return nil
		}
		if _, err := tx.GetActiveThread(ctx, capsuleID); err == nil {
			return fmt.Errorf("%w: Capsule already has an active Thread", domain.ErrConflict)
		} else if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		active, err := tx.HasActiveRun(ctx, capsuleID)
		if err != nil {
			return err
		}
		if active {
			return fmt.Errorf("%w: Capsule already has an active Run", domain.ErrConflict)
		}
		prompt, err := s.pendingPrompt(ctx, tx, intent)
		if err != nil {
			return err
		}
		withPrompt = prompt != ""
		now := s.clock.Now().UTC()
		var childLink domain.ThreadLink
		if link, err := tx.GetThreadLinkByChildThread(ctx, intent.ThreadID); err == nil &&
			link.State == domain.LinkActive && link.ModelState == domain.LinkModelPending {
			childLink = link
		}
		deferPrompt := childLink.ID != ""
		thread := domain.Thread{
			ID: intent.ThreadID, CapsuleID: capsuleID, State: domain.ThreadActive,
			AdapterID: intent.Harness, WrappedDEK: intent.WrappedDEK,
			KEKID: intent.KEKID, KEKVersion: intent.KEKVersion,
			EnvelopeVersion: intent.EnvelopeVersion, CreatedAt: intent.CreatedAt,
			UpdatedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertThread(ctx, thread); err != nil {
			return err
		}
		if withPrompt && !deferPrompt {
			if err := tx.AppendThreadMessage(ctx, intent.PendingMessage); err != nil {
				return err
			}
		}
		thread, err = tx.GetThread(ctx, intent.ThreadID)
		if err != nil {
			return err
		}
		run := domain.Run{
			ID: intent.RunID, CapsuleID: capsuleID, Harness: intent.Harness,
			State: domain.RunQueued, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertRun(ctx, run); err != nil {
			return err
		}
		previous := thread.ResourceVersion
		thread.CurrentRunID = run.ID
		thread.UpdatedAt = now
		thread.ResourceVersion++
		if err := tx.UpdateThread(ctx, thread, previous); err != nil {
			return err
		}
		if withPrompt && !deferPrompt {
			if err := tx.InsertThreadDelivery(ctx, domain.ThreadDelivery{
				ThreadID: thread.ID, MessageID: intent.MessageID, RunID: run.ID,
				ControllerID: string(intent.MessageID), CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		if deferPrompt {
			previousLink := childLink.ResourceVersion
			childLink.ModelSelectingSince = now
			childLink.UpdatedAt = now
			childLink.ResourceVersion++
			if err := tx.UpdateThreadLink(ctx, childLink, previousLink); err != nil {
				return err
			}
			copied := childLink
			deferredLink = &copied
		}
		previousIntent := intent.ResourceVersion
		intent.State = domain.ProjectThreadReady
		intent.WrappedDEK = nil
		intent.UpdatedAt = now
		intent.ResourceVersion++
		if err := tx.UpdateProjectThreadIntent(ctx, intent, previousIntent); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "run", string(run.ID), "run.queued", 1, nil); err != nil {
			return err
		}
		if err := s.touchCapsuleActivityTx(ctx, tx, capsuleID, now); err != nil {
			return err
		}
		result.Intent, result.Thread, result.Run = intent, &thread, &run
		return nil
	})
	if err != nil || result.Intent.ID == "" {
		return result, err
	}
	s.configureLeadMailbox(ctx, capsuleID, result.Thread.ID)
	run, startErr := s.startStructuredRuntime(ctx, *result.Thread, *result.Run, false)
	result.Run = &run
	if startErr != nil || !deliver {
		// Runtime failures are represented by the durable Run. A failed
		// provider-side start must not turn a healthy Capsule into Failed.
		return result, nil
	}
	if deferredLink != nil {
		s.advanceSubagentModel(ctx, *deferredLink)
		return result, nil
	}
	if !withPrompt {
		return result, nil
	}
	message := result.Intent.PendingMessage
	if err := s.deliverThreadMessage(ctx, *result.Thread, run, message,
		func(saved persistedThreadBlock) adapterproto.Frame {
			return adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
				ID: string(message.ID), SessionID: string(result.Thread.ID),
				Role: adapterproto.RoleUser, Content: saved.Content,
			}
		}); err != nil {
		return result, nil
	}
	return result, nil
}

func (s *Service) retryProjectThreadDelivery(
	ctx context.Context,
	result *ProjectThreadResult,
) error {
	if result.Thread == nil || result.Run == nil {
		return domain.ErrCorrupt
	}
	var prompt string
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		prompt, err = s.pendingPrompt(ctx, reader, result.Intent)
		return err
	}); err != nil {
		return err
	}
	// A Thread started without a prompt has no delivery to retry; a replay
	// only starts its runtime if that has not happened yet.
	withPrompt := prompt != ""
	if withPrompt {
		acknowledged, err := s.threadDeliveryAcknowledged(
			ctx, result.Thread.ID, result.Run.ID, result.Intent.MessageID,
		)
		if err != nil || acknowledged {
			return err
		}
	}
	run := *result.Run
	var err error
	if run.State == domain.RunQueued || run.State == domain.RunStarting {
		run, err = s.startStructuredRuntime(ctx, *result.Thread, run, false)
		result.Run = &run
	}
	if err != nil || run.State.Terminal() || !withPrompt {
		return err
	}
	var selecting bool
	_ = s.store.View(ctx, func(reader ports.Reader) error {
		if link, linkErr := reader.GetThreadLinkByChildThread(ctx, result.Thread.ID); linkErr == nil {
			selecting = link.ModelState == domain.LinkModelPending || link.ModelState == domain.LinkModelRequested
		}
		return nil
	})
	if selecting {
		return nil
	}
	message := result.Intent.PendingMessage
	return s.deliverThreadMessage(ctx, *result.Thread, run, message,
		func(saved persistedThreadBlock) adapterproto.Frame {
			return adapterproto.Frame{
				Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
				ID: string(message.ID), SessionID: string(result.Thread.ID),
				Role: adapterproto.RoleUser, Content: saved.Content,
			}
		})
}

func (s *Service) failProjectThread(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	code, message string,
) error {
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		intents, err := tx.ListProvisioningProjectThreadIntents(ctx)
		if err != nil {
			return err
		}
		for _, intent := range intents {
			if intent.CapsuleID != capsuleID {
				continue
			}
			previous := intent.ResourceVersion
			intent.State = domain.ProjectThreadFailed
			intent.FailureCode = code
			intent.FailureMessage = message
			intent.UpdatedAt = s.clock.Now().UTC()
			intent.ResourceVersion++
			return tx.UpdateProjectThreadIntent(ctx, intent, previous)
		}
		return nil
	})
}
