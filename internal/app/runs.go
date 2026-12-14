package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/OrlojHQ/meridian/internal/ports"
)

const maxPromptBytes = 256 << 10

type RunPage struct {
	Items      []domain.Run
	NextOffset int
}

type RunEventPage struct {
	Items      []domain.Event
	NextCursor int64
	More       bool
	RunState   domain.RunState
}

func (s *Service) StartRun(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	harnessName, prompt, idempotencyKey string,
	columns, rows uint16,
) (domain.Run, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Run{}, err
	}
	if s.runtime == nil {
		return domain.Run{}, domain.ErrUnsupported
	}
	harnessName = strings.TrimSpace(harnessName)
	if harnessName == "" || len(harnessName) > 128 || strings.ContainsAny(harnessName, "/\\\x00\r\n") {
		return domain.Run{}, fmt.Errorf("%w: harness name is invalid", domain.ErrInvalid)
	}
	if len(prompt) > maxPromptBytes {
		return domain.Run{}, fmt.Errorf("%w: prompt exceeds size limit", domain.ErrInvalid)
	}
	if err := requireIdempotency(idempotencyKey); err != nil {
		return domain.Run{}, err
	}
	scope := "run:start:" + string(capsuleID)
	var result domain.Run
	var replayed bool
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		replay, ok, err := getReplay[domain.Run](ctx, tx, scope, idempotencyKey)
		if err != nil {
			return err
		}
		if ok {
			result, err = tx.GetRun(ctx, replay.ID)
			replayed = true
			return err
		}
		capsule, err := tx.GetCapsule(ctx, capsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady {
			return fmt.Errorf("%w: Capsule must be Ready to start a Run", domain.ErrIllegalTransition)
		}
		if capsule.Maintenance != "" {
			return fmt.Errorf("%w: Capsule maintenance is active", domain.ErrConflict)
		}
		active, err := tx.HasActiveRun(ctx, capsuleID)
		if err != nil {
			return err
		}
		if active {
			return fmt.Errorf("%w: Capsule already has an active Run or Thread session", domain.ErrConflict)
		}
		now := s.clock.Now().UTC()
		result = domain.Run{
			ID: domain.RunID(s.ids.NewID()), CapsuleID: capsuleID, Harness: harnessName,
			State: domain.RunQueued, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertRun(ctx, result); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "run", string(result.ID), "run.queued", 1, nil); err != nil {
			return err
		}
		if err := s.touchCapsuleActivityTx(ctx, tx, capsuleID, now); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, idempotencyKey, result, now)
	})
	if err != nil || replayed {
		return result, err
	}
	if result, err = s.transitionRun(ctx, result.ID, domain.RunStarting, nil); err != nil {
		return domain.Run{}, err
	}
	capsule, err := s.GetCapsule(ctx, capsuleID)
	if err != nil {
		return domain.Run{}, err
	}
	project, err := s.GetProject(ctx, capsule.ProjectID)
	if err != nil {
		return domain.Run{}, err
	}
	secretValues, err := s.resolveHarnessSecrets(ctx, project)
	if err != nil {
		_, _ = s.transitionRun(ctx, result.ID, domain.RunFailed, &runCompletion{
			Failure: "Capsule runtime rejected Run start",
		})
		return domain.Run{}, err
	}
	setup, err := s.runtimeHarnessSetup(ctx, capsuleID, harnessName)
	if err != nil {
		clearStringMap(secretValues)
		return s.transitionRun(ctx, result.ID, domain.RunFailed, &runCompletion{Failure: "Saved harness setup could not be prepared"})
	}
	connection, connBaseURL, err := s.runtimeProviderConnectionCore(ctx, capsule, harnessName)
	if err != nil {
		clearStringMap(secretValues)
		return s.transitionRun(ctx, result.ID, domain.RunFailed, &runCompletion{Failure: "Provider connection unavailable; reconnect in Harness settings"})
	}
	if connection != nil && connBaseURL != "" && strings.TrimSuffix(harnessName, "-structured") == "opencode" && setup != nil {
		connection.Fold = harnesssetup.OpenCodeFoldIDs(setup.Bundle.Files, connBaseURL)
	}
	gitIdentity, err := s.runtimeGitIdentity(ctx, capsuleID)
	if err != nil {
		wipeConnectionProfile(connection)
		clearStringMap(secretValues)
		return s.transitionRun(ctx, result.ID, domain.RunFailed, &runCompletion{Failure: "Saved harness setup could not be prepared"})
	}
	githubAccess, _ := s.runtimeGitHubAccess(ctx, capsule.OwnerUserID, project.RepositoryURL)
	stationMCP, mcpErr := s.stationMCPDelivery(ctx, capsule)
	if mcpErr != nil {
		wipeConnectionProfile(connection)
		clearStringMap(secretValues)
		return s.transitionRun(ctx, result.ID, domain.RunFailed, &runCompletion{Failure: "Station MCP servers could not be prepared"})
	}
	started := time.Now()
	runtimeRun, err := s.runtime.StartRun(ctx, ports.RuntimeRunRequest{
		RunID: result.ID, ResourceID: capsule.ProviderResourceID, Harness: harnessName,
		Prompt: prompt, Columns: columns, Rows: rows,
		Secrets: cloneStringMap(secretValues), Setup: setup, Git: gitIdentity, Connection: connection,
		GitHub: githubAccess, StationMCP: stationMCP,
	})
	wipeConnectionProfile(connection)
	if err == nil && githubAccess != nil {
		s.scheduleGitHubRefresh(githubRefreshTargetFor(capsule, githubAccess.Repository), githubAccess.Expires)
	}
	if githubAccess != nil {
		githubAccess.Wipe()
	}
	clearStringMap(secretValues)
	if s.observer != nil {
		s.observer.ProviderOperation(s.providerName, "run", operationResult(err), time.Since(started))
	}
	if err != nil {
		failure := "Capsule runtime rejected Run start"
		if errors.Is(err, domain.ErrRuntimeDeleted) {
			failure = domain.RuntimeGoneRunFailure(s.providerIdleTTL())
			s.recheckStoppedRuntime(ctx, capsule.ID, err)
		} else if errors.Is(err, domain.ErrRuntimeStopped) {
			failure = runtimeStoppedStartFailure
			s.recheckStoppedRuntime(ctx, capsule.ID, err)
		} else if errors.Is(err, domain.ErrHarnessDependencies) {
			failure = "Tool installation failed; check Capsule access to registry.npmjs.org, package versions, and available storage, then retry"
		}
		return s.transitionRun(ctx, result.ID, domain.RunFailed, &runCompletion{Failure: failure})
	}
	return s.applyRuntimeState(ctx, result.ID, runtimeRun)
}

func (s *Service) GetRun(ctx context.Context, id domain.RunID) (domain.Run, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Run{}, err
	}
	// The inspector reads status alongside its event stream. Let that same
	// poller own runtime I/O; authorization still runs on every stored read.
	if s.runHub.watched(id) {
		return s.GetRunStored(ctx, id)
	}
	return s.refreshRun(ctx, id, false)
}

func (s *Service) refreshRun(ctx context.Context, id domain.RunID, activity bool) (domain.Run, error) {
	var run domain.Run
	var thread domain.Thread
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		run, err = reader.GetRun(ctx, id)
		if err != nil || s.runtime == nil || run.State.Terminal() {
			return err
		}
		// The supervisor numbers Run lifecycle events and structured frames
		// independently. Only SyncThread may advance a Thread's Run cursor.
		thread, err = reader.GetThreadForRun(ctx, run.CapsuleID, id)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		return err
	})
	if err != nil || s.runtime == nil || run.State.Terminal() {
		return run, err
	}
	capsule, err := s.GetCapsule(ctx, run.CapsuleID)
	if err != nil {
		return domain.Run{}, err
	}
	if capsule.State != domain.CapsuleReady ||
		capsule.DesiredState != domain.IntentReady ||
		capsule.Maintenance != "" {
		return run, fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	if thread.ID != "" {
		if s.structured == nil {
			return run, nil
		}
		if _, err := s.reconcileStructuredRunState(ctx, capsule, thread, run); err != nil {
			return domain.Run{}, err
		}
		return s.GetRunStored(ctx, id)
	}
	runtimeRun, err := s.runtime.GetRun(ctx, capsule.ProviderResourceID, id)
	if err != nil {
		return domain.Run{}, err
	}
	// Drain the last native events before publishing a terminal state.
	// An unavailable replay buffer must not prevent a Run from finishing.
	if activity || runtimeRun.State.Terminal() {
		err = s.syncRuntimeEvents(ctx, capsule, run)
		if err != nil && !errors.Is(err, domain.ErrNotFound) && !runtimeRun.State.Terminal() {
			return domain.Run{}, err
		}
	}
	return s.applyObservedRunState(ctx, run, runtimeRun)
}

// ForceDeleteCapsule ends the Capsule's sessions, then deletes it. A stale
// version, a missing idempotency key, or a Capsule that cannot be deleted is
// refused before any session is stopped. A replay of a delete that already
// succeeded does not stop anything again.
func (s *Service) ForceDeleteCapsule(
	ctx context.Context,
	id domain.CapsuleID,
	expected domain.ResourceVersion,
	key string,
) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	if expected <= 0 {
		return domain.Capsule{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(key); err != nil {
		return domain.Capsule{}, err
	}
	replayed := false
	err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, ok, err := getReplay[domain.Capsule](ctx, reader, "capsule:"+string(id)+":delete", key); err != nil {
			return err
		} else if ok {
			replayed = true
			return nil
		}
		current, err := reader.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		if current.ResourceVersion != expected {
			return domain.ErrConflict
		}
		return current.CanMutate()
	})
	if err != nil {
		return domain.Capsule{}, err
	}
	if !replayed {
		if err := s.EndCapsuleSessions(ctx, id); err != nil {
			return domain.Capsule{}, err
		}
	}
	return s.DeleteCapsule(ctx, id, expected, key)
}

// EndCapsuleSessions stops every active Run and Thread on a Capsule. A harness
// that does not answer is ended locally, so deletion cannot wait forever.
func (s *Service) EndCapsuleSessions(ctx context.Context, id domain.CapsuleID) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	runs, err := s.ListRuns(ctx, id, 0, 100)
	if err != nil {
		return err
	}
	threads, err := s.ListThreads(ctx, id, 0, 100)
	if err != nil {
		return err
	}
	byRun := map[domain.RunID]domain.Thread{}
	for _, thread := range threads.Items {
		if thread.State != domain.ThreadDeleted && thread.CurrentRunID != "" {
			byRun[thread.CurrentRunID] = thread
		}
	}
	for _, run := range runs.Items {
		if run.State.Terminal() {
			continue
		}
		thread, hasThread := byRun[run.ID]
		if hasThread && s.structured != nil {
			_, _ = s.CancelThread(ctx, thread.ID, thread.ResourceVersion, "force-stop-"+string(run.ID))
		} else if s.runtime != nil {
			_, _ = s.CancelRun(ctx, run.ID, run.ResourceVersion, "force-stop-run-"+string(run.ID))
		}
		stored, err := s.GetRunStored(ctx, run.ID)
		if err != nil {
			return err
		}
		if stored.State.Terminal() {
			continue
		}
		threadID := domain.ThreadID("")
		if hasThread {
			threadID = thread.ID
		}
		if _, err := s.forceEndRun(ctx, run.ID, threadID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ListRuns(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	offset, limit int,
) (RunPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return RunPage{}, err
	}
	page := normalizePage(offset, limit)
	var result RunPage
	err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, err := reader.GetCapsule(ctx, capsuleID); err != nil {
			return err
		}
		var more bool
		var err error
		result.Items, more, err = reader.ListRuns(ctx, capsuleID, page)
		if more {
			result.NextOffset = page.Offset + len(result.Items)
		}
		return err
	})
	return result, err
}

func (s *Service) CancelRun(
	ctx context.Context,
	id domain.RunID,
	expected domain.ResourceVersion,
	idempotencyKey string,
) (domain.Run, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Run{}, err
	}
	if s.runtime == nil {
		return domain.Run{}, domain.ErrUnsupported
	}
	if expected <= 0 {
		return domain.Run{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(idempotencyKey); err != nil {
		return domain.Run{}, err
	}
	scope := "run:cancel:" + string(id)
	var result domain.Run
	var capsule domain.Capsule
	var replayed bool
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		replay, ok, err := getReplay[domain.Run](ctx, tx, scope, idempotencyKey)
		if err != nil {
			return err
		}
		if ok {
			result, err = tx.GetRun(ctx, replay.ID)
			replayed = true
			return err
		}
		result, err = tx.GetRun(ctx, id)
		if err != nil {
			return err
		}
		if result.ResourceVersion != expected {
			return domain.ErrConflict
		}
		if result.State.Terminal() {
			return fmt.Errorf("%w: Run is already %s", domain.ErrIllegalTransition, result.State)
		}
		capsule, err = tx.GetCapsule(ctx, result.CapsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady ||
			capsule.DesiredState != domain.IntentReady ||
			capsule.Maintenance != "" {
			return fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
		}
		previous := result.ResourceVersion
		if err := result.Transition(domain.RunCancelling, s.clock.Now()); err != nil {
			return err
		}
		if err := tx.UpdateRun(ctx, result, previous); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "run", string(id), "run.cancelling", result.ResourceVersion, nil); err != nil {
			return err
		}
		if err := s.touchCapsuleActivityTx(ctx, tx, capsule.ID, result.UpdatedAt); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, idempotencyKey, result, result.UpdatedAt)
	})
	if err != nil || replayed {
		return result, err
	}
	_ = s.InterruptChecks(ctx, capsule.ID)
	cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), harnessCancelWait)
	defer stop()
	started := time.Now()
	runtimeRun, err := s.runtime.CancelRun(cancelCtx, capsule.ProviderResourceID, id)
	if s.observer != nil {
		s.observer.ProviderOperation(s.providerName, "cancel", operationResult(err), time.Since(started))
	}
	if errors.Is(err, domain.ErrRuntimeDeleted) {
		if failErr := s.failRemovedRuntimeRun(ctx, id, ""); failErr != nil {
			return result, failErr
		}
		s.recheckStoppedRuntime(ctx, capsule.ID, err)
		if fresh, getErr := s.GetRunStored(ctx, id); getErr == nil {
			return fresh, nil
		}
		return result, nil
	}
	if errors.Is(err, domain.ErrRuntimeStopped) {
		// The runtime is gone. Cancelling stays durable so recovery can
		// retry when it returns.
		return result, nil
	}
	if err == nil {
		if !runtimeRun.State.Terminal() {
			// Cancel was accepted and the session is still stopping.
			return result, nil
		}
		return s.applyRuntimeState(ctx, id, runtimeRun)
	}
	// The runtime failed or did not answer. End the run anyway so Stop
	// cannot sit on Running with no further event.
	run, endErr := s.forceEndRun(ctx, id, "")
	if endErr != nil {
		return run, endErr
	}
	return run, domain.ErrHarnessUnresponsive
}

func (s *Service) RunEvents(
	ctx context.Context,
	id domain.RunID,
	after int64,
	limit int,
) (RunEventPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return RunEventPage{}, err
	}
	return s.runEventPage(ctx, id, after, limit, false)
}

// RunEventsTail returns the newest events in ascending order. More indicates
// earlier history, and NextCursor can be used to follow new events.
func (s *Service) RunEventsTail(ctx context.Context, id domain.RunID, limit int) (RunEventPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return RunEventPage{}, err
	}
	return s.runEventPage(ctx, id, 0, limit, true)
}

func (s *Service) runEventPage(ctx context.Context, id domain.RunID, after int64, limit int, tail bool) (RunEventPage, error) {
	if !s.runHub.watched(id) {
		if _, err := s.refreshRun(ctx, id, true); err != nil {
			return RunEventPage{}, err
		}
	}
	var result RunEventPage
	err := s.store.View(ctx, func(reader ports.Reader) error {
		run, err := reader.GetRun(ctx, id)
		if err != nil {
			return err
		}
		result.RunState = run.State
		if tail {
			result.Items, result.More, err = reader.ListRunEventsTail(ctx, id, limit)
		} else {
			result.Items, result.More, err = reader.ListRunEvents(ctx, id, after, limit)
		}
		if len(result.Items) > 0 {
			result.NextCursor = result.Items[len(result.Items)-1].Sequence
		} else {
			result.NextCursor = after
		}
		return err
	})
	return result, err
}

// OpenShell starts the Capsule workspace shell if it is not already running.
// The audit record names the Capsule and not anything typed into the shell.
func (s *Service) OpenShell(ctx context.Context, id domain.CapsuleID, columns, rows uint16) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	shells, ok := s.runtime.(ports.ShellRuntime)
	if s.runtime == nil || !ok {
		return domain.ErrUnsupported
	}
	capsule, err := s.GetCapsule(ctx, id)
	if err != nil {
		return err
	}
	if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady || capsule.Maintenance != "" {
		return fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	project, err := s.GetProject(ctx, capsule.ProjectID)
	if err != nil {
		return err
	}
	githubAccess, _ := s.runtimeGitHubAccess(ctx, capsule.OwnerUserID, project.RepositoryURL)
	err = shells.StartShell(ctx, capsule.ProviderResourceID, columns, rows, githubAccess)
	if err == nil && githubAccess != nil {
		s.scheduleGitHubRefresh(githubRefreshTargetFor(capsule, githubAccess.Repository), githubAccess.Expires)
	}
	if githubAccess != nil {
		githubAccess.Wipe()
	}
	if err != nil {
		s.auditFailure(ctx, domain.AuditCapsuleShell, "capsule", string(id), err)
		return err
	}
	now := s.clock.Now().UTC()
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		if err := s.touchCapsuleActivityTx(ctx, tx, id, now); err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditCapsuleShell, "capsule", string(id))
	})
}

func (s *Service) AttachShell(ctx context.Context, id domain.CapsuleID) (ports.RuntimeAttachment, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	shells, ok := s.runtime.(ports.ShellRuntime)
	if s.runtime == nil || !ok {
		return nil, domain.ErrUnsupported
	}
	capsule, err := s.GetCapsule(ctx, id)
	if err != nil {
		return nil, err
	}
	if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady || capsule.Maintenance != "" {
		return nil, fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	attachment, err := shells.AttachShell(ctx, capsule.ProviderResourceID)
	if err == nil {
		err = s.TouchCapsuleActivity(ctx, capsule.ID)
		if err != nil {
			_ = attachment.Close()
			return nil, err
		}
	}
	return attachment, err
}

func (s *Service) GitStatus(ctx context.Context, capsuleID domain.CapsuleID) (ports.GitResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ports.GitResult{}, err
	}
	return s.git(ctx, capsuleID, false)
}

func (s *Service) GitDiff(ctx context.Context, capsuleID domain.CapsuleID) (ports.GitResult, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ports.GitResult{}, err
	}
	return s.git(ctx, capsuleID, true)
}

func (s *Service) git(ctx context.Context, capsuleID domain.CapsuleID, diff bool) (ports.GitResult, error) {
	if s.runtime == nil {
		return ports.GitResult{}, domain.ErrUnsupported
	}
	capsule, err := s.GetCapsule(ctx, capsuleID)
	if err != nil {
		return ports.GitResult{}, err
	}
	if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady ||
		capsule.Maintenance != "" {
		return ports.GitResult{}, fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	var result ports.GitResult
	if diff {
		result, err = s.runtime.GitDiff(ctx, capsule.ProviderResourceID)
	} else {
		result, err = s.runtime.GitStatus(ctx, capsule.ProviderResourceID)
	}
	if err == nil {
		err = s.TouchCapsuleActivity(ctx, capsuleID)
	}
	return result, err
}

func (s *Service) AttachRun(ctx context.Context, id domain.RunID, after uint64) (ports.RuntimeAttachment, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	if s.runtime == nil {
		return nil, domain.ErrUnsupported
	}
	run, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	capsule, err := s.GetCapsule(ctx, run.CapsuleID)
	if err != nil {
		return nil, err
	}
	if capsule.State != domain.CapsuleReady ||
		capsule.DesiredState != domain.IntentReady ||
		capsule.Maintenance != "" {
		return nil, fmt.Errorf("%w: Capsule must be Ready", domain.ErrIllegalTransition)
	}
	started := time.Now()
	attachment, err := s.runtime.AttachRun(ctx, capsule.ProviderResourceID, id, after)
	if s.observer != nil {
		s.observer.ProviderOperation(s.providerName, "attach", operationResult(err), time.Since(started))
	}
	if err == nil {
		err = s.TouchCapsuleActivity(ctx, capsule.ID)
	}
	return attachment, err
}

func (s *Service) RecoverRuns(ctx context.Context) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	if s.runtime == nil {
		return nil
	}
	var runs []domain.Run
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		runs, err = reader.ListRecoverableRuns(ctx)
		return err
	}); err != nil {
		return err
	}
	for _, run := range runs {
		if run.State == domain.RunQueued {
			if _, err := s.transitionRun(ctx, run.ID, domain.RunFailed, &runCompletion{
				Failure: "Run start was interrupted before reaching the Capsule runtime",
			}); err != nil && !errors.Is(err, domain.ErrConflict) {
				return err
			}
			continue
		}
		capsule, err := s.GetCapsule(ctx, run.CapsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady ||
			capsule.DesiredState != domain.IntentReady ||
			capsule.Maintenance != "" {
			continue
		}
		var runtimeRun ports.RuntimeRun
		var runtimeErr error
		if run.State == domain.RunCancelling {
			runtimeRun, runtimeErr = s.runtime.CancelRun(ctx, capsule.ProviderResourceID, run.ID)
		} else {
			runtimeRun, runtimeErr = s.runtime.GetRun(ctx, capsule.ProviderResourceID, run.ID)
		}
		switch {
		case runtimeErr == nil:
			_, err = s.applyRuntimeState(ctx, run.ID, runtimeRun)
		case errors.Is(runtimeErr, domain.ErrNotFound):
			_, err = s.transitionRun(ctx, run.ID, domain.RunFailed, &runCompletion{
				Failure: "Capsule runtime no longer knows this Run",
			})
		case errors.Is(runtimeErr, domain.ErrRuntimeDeleted):
			_, err = s.transitionRun(ctx, run.ID, domain.RunFailed, &runCompletion{
				Failure: domain.RuntimeGoneRunFailure(s.providerIdleTTL()),
			})
			s.recheckStoppedRuntime(ctx, capsule.ID, runtimeErr)
		case errors.Is(runtimeErr, domain.ErrIllegalTransition):
			// Meridian persists a Ready Capsule only while its runtime is
			// active, so an inactive runtime here was stopped outside the
			// control plane (for example by a host or engine restart). The
			// supervisor and its process registry are gone; record that loss
			// instead of aborting startup or fabricating continuity. The
			// Capsule reconciler owns the Capsule's own failure.
			_, err = s.transitionRun(ctx, run.ID, domain.RunFailed, &runCompletion{
				Failure: "Capsule runtime stopped while this Run was active",
			})
		case run.State == domain.RunCancelling:
			// Cancellation stays durable and is retried by a later recovery.
		default:
			err = runtimeErr
		}
		if err != nil && !errors.Is(err, domain.ErrConflict) {
			return err
		}
	}
	return nil
}

type runCompletion struct {
	ExitStatus *int
	Failure    string
}

// An unchanged observation needs no writer lock. Re-read the durable row
// because cancellation or event sync may have advanced it during the RPC.
func (s *Service) applyObservedRunState(ctx context.Context, run domain.Run, observed ports.RuntimeRun) (domain.Run, error) {
	if observed.State == run.State {
		return s.GetRunStored(ctx, run.ID)
	}
	return s.applyRuntimeState(ctx, run.ID, observed)
}

func (s *Service) applyRuntimeState(
	ctx context.Context,
	id domain.RunID,
	runtimeRun ports.RuntimeRun,
) (domain.Run, error) {
	completion := &runCompletion{Failure: runtimeRun.Failure}
	if runtimeRun.HasExit {
		completion.ExitStatus = &runtimeRun.ExitStatus
	}
	return s.transitionRun(ctx, id, runtimeRun.State, completion)
}

func (s *Service) transitionRun(
	ctx context.Context,
	id domain.RunID,
	state domain.RunState,
	completion *runCompletion,
) (domain.Run, error) {
	run, _, err := s.transitionRunFrom(ctx, id, nil, state, completion, nil)
	return run, err
}

// runSnapshot is the Run a guarded transition may replace. A concurrent
// update leaves that Run unchanged.
type runSnapshot struct {
	state   domain.RunState
	version domain.ResourceVersion
}

// transitionRunFrom applies state when the stored Run is still from and
// allow, if set, returns true. Both are checked inside the write
// transaction. A mismatch or a refused allow returns errStructuredStartPending
// and does not change the Run. changed reports whether the stored state moved.
func (s *Service) transitionRunFrom(
	ctx context.Context,
	id domain.RunID,
	from *runSnapshot,
	state domain.RunState,
	completion *runCompletion,
	allow func() bool,
) (domain.Run, bool, error) {
	var result domain.Run
	var previousState domain.RunState
	var changed bool
	var resourceID string
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		if allow != nil && !allow() {
			return errStructuredStartPending
		}
		current, err := tx.GetRun(ctx, id)
		if err != nil {
			return err
		}
		if from != nil && (current.State != from.state || current.ResourceVersion != from.version) {
			return errStructuredStartPending
		}
		if current.State == state {
			result = current
			return nil
		}
		previousState = current.State
		if current.State == domain.RunCancelling &&
			(state == domain.RunStarting || state == domain.RunRunning) {
			result = current
			return nil
		}
		previous := current.ResourceVersion
		if err := current.Transition(state, s.clock.Now()); err != nil {
			return err
		}
		changed = true
		if completion != nil {
			current.Failure = completion.Failure
			if completion.ExitStatus != nil {
				current.ExitStatus, current.HasExitStatus = *completion.ExitStatus, true
			}
		}
		if err := tx.UpdateRun(ctx, current, previous); err != nil {
			return err
		}
		if err := s.appendEvent(
			ctx, tx, "run", string(id), "run."+strings.ToLower(string(state)),
			current.ResourceVersion, nil,
		); err != nil {
			return err
		}
		resourceID, err = s.touchCapsuleActivityTxResource(
			ctx, tx, current.CapsuleID, current.UpdatedAt,
		)
		if err != nil {
			return err
		}
		result = current
		return nil
	})
	if err == nil && changed && state.Terminal() {
		s.forgetSessionLease(id)
	}
	if err == nil && changed && resourceID != "" &&
		(state == domain.RunRunning || state.Terminal()) &&
		(completion == nil || completion.Failure != domain.RuntimeGoneRunFailure(s.providerIdleTTL())) {
		s.extendRuntimeLifetime(ctx, result.CapsuleID, resourceID)
	}
	if err == nil && changed && s.observer != nil {
		s.observer.RunTransition(string(previousState), string(state))
	}
	return result, changed, err
}

func (s *Service) syncRuntimeEvents(ctx context.Context, capsule domain.Capsule, run domain.Run) error {
	events, err := s.runtime.RunEvents(ctx, capsule.ProviderResourceID, run.ID, run.EventCursor)
	if err != nil {
		return err
	}
	if len(events.Items) == 0 && events.NextCursor == run.EventCursor {
		return nil
	}
	unlock := s.lockRunEventSync(run.ID)
	defer unlock()
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetRun(ctx, run.ID)
		if err != nil {
			return err
		}
		cursor := current.EventCursor
		changed := false
		if events.Gap {
			if s.observer != nil {
				s.observer.EventGap()
			}
			availableFrom := uint64(0)
			for _, event := range events.Items {
				if event.Sequence > cursor && (availableFrom == 0 || event.Sequence < availableFrom) {
					availableFrom = event.Sequence
				}
			}
			if availableFrom == 0 && events.NextCursor > cursor {
				availableFrom = events.NextCursor + 1
			}
			if availableFrom > cursor+1 {
				metadata, _ := json.Marshal(map[string]any{
					"missingAfter":  cursor,
					"availableFrom": availableFrom,
				})
				if err := s.appendEvent(
					ctx, tx, "run", string(run.ID), "run.runtime_gap",
					current.ResourceVersion, metadata,
				); err != nil {
					return err
				}
				cursor = availableFrom - 1
				changed = true
			}
		}
		for _, event := range events.Items {
			if event.Sequence <= cursor {
				continue
			}
			metadata, _ := json.Marshal(map[string]any{
				"runtimeSequence": event.Sequence,
				"runtimeType":     event.Type,
			})
			if err := s.appendEvent(
				ctx, tx, "run", string(run.ID), "run.runtime_event",
				current.ResourceVersion, metadata,
			); err != nil {
				return err
			}
			cursor = event.Sequence
			changed = true
		}
		if events.NextCursor > cursor {
			cursor = events.NextCursor
			changed = true
		}
		if !changed {
			return nil
		}
		previous := current.ResourceVersion
		current.EventCursor = cursor
		current.UpdatedAt = s.clock.Now().UTC()
		current.ResourceVersion++
		if err := tx.UpdateRun(ctx, current, previous); err != nil {
			return err
		}
		return s.touchCapsuleActivityTx(ctx, tx, current.CapsuleID, current.UpdatedAt)
	})
}

func (s *Service) lockRunEventSync(id domain.RunID) func() {
	const offset64 = uint64(14695981039346656037)
	const prime64 = uint64(1099511628211)
	hash := offset64
	for _, value := range []byte(id) {
		hash ^= uint64(value)
		hash *= prime64
	}
	lock := &s.runSync[hash%uint64(len(s.runSync))]
	lock.Lock()
	return lock.Unlock
}
