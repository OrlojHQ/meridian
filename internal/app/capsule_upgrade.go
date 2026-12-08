package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
)

const (
	maintenanceUpgrading = "upgrading"
	upgradeScanBatchSize = 100
	// upgradeIdleGrace is how long a Ready Capsule must go without recorded
	// activity (a Run, a preview request, a file or terminal operation)
	// before a background pass upgrades it, so a dev server or background
	// process the operator is still using is not restarted (ADR 0064).
	upgradeIdleGrace = 15 * time.Minute
)

// capsuleUpgradeNotice is the image upgrade a Thread's harness session
// predates, from the Capsule's capsule.image_upgraded event.
type capsuleUpgradeNotice struct {
	FromRef string
	ToRef   string
}

// threadRebase records the Thread an upgrade stopped and resumed, and its
// version before and after, so a send that waited on the upgrade with the
// version from before it still applies (ADR 0064).
type threadRebase struct {
	thread domain.ThreadID
	// from is the version before the upgrade stopped the session, paused the
	// version while it was stopped, and to the version once it resumed.
	from, paused, to domain.ResourceVersion
}

// upgradeStartedEvent records an upgrade claiming a Capsule, and the idle
// Thread session it stopped, so startup recovery can resume that session
// after a restart (ADR 0064).
const upgradeStartedEvent = "capsule.upgrade_started"

// upgradedEvent records an upgrade a Capsule now runs, with the image it ran
// before; a harness session saved before it may need a fresh start.
const upgradedEvent = "capsule.image_upgraded"

// upgradeResendEvent records, on the Thread, the prompts the upgrade fallback
// copied for a fresh session, in order, so a later sync delivers any whose
// send failed, and copies again for the next session any stranded on a
// session that ended first (ADR 0064).
const upgradeResendEvent = "thread.upgrade_resend"

type upgradeResendData struct {
	Messages []domain.ThreadMessageID `json:"messages"`
	// Replaces lists copies stranded on a session that ended before they
	// were delivered; Messages copies them again.
	Replaces []domain.ThreadMessageID `json:"replaces,omitempty"`
}

type upgradeStartedData struct {
	StoppedThreadID domain.ThreadID `json:"stoppedThreadId,omitempty"`
}

// upgradeResumeWait bounds how long startup recovery waits for a settled
// Capsule's runtime to answer before resuming the session the upgrade
// stopped; past it the Thread stays Paused for the operator.
const upgradeResumeWait = 3 * time.Minute

// stoppedSession is the idle Thread session an upgrade stopped.
type stoppedSession struct {
	thread  domain.ThreadID
	version domain.ResourceVersion
}

type upgradeOwnerKey struct{}

// withUpgradeOwner marks ctx as the upgrade of capsule id itself, so its own
// Thread resume does not wait on it.
func withUpgradeOwner(ctx context.Context, id domain.CapsuleID) context.Context {
	return context.WithValue(ctx, upgradeOwnerKey{}, id)
}

// ConfigureImageUpgrade enables in-place official pack image upgrades
// (ADR 0064). prepuller may be nil (for providers like Agent Sandbox where
// node kubelets pull images).
func (s *Service) ConfigureImageUpgrade(
	upgrader ports.ImageUpgrader,
	prepuller ports.ImagePrepuller,
	stopGitHubRefresh func(string),
) {
	s.imageUpgrader = upgrader
	s.imagePrepuller = prepuller
	s.upgradeHook = stopGitHubRefresh
}

// RecoverUpgradingCapsules settles every Capsule a daemon restart left in the
// "upgrading" maintenance state (ADR 0064). The provider removes containers an
// interrupted swap left behind, so at most one runtime uses the Capsule's
// volumes, and reports which image the runtime now has. It runs before the
// reconciler recovers Capsules, which then restarts a stopped runtime.
func (s *Service) RecoverUpgradingCapsules(ctx context.Context) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	projects, err := s.listAllProjects(ctx)
	if err != nil {
		return err
	}
	for _, project := range projects {
		capsules, err := s.listAllProjectCapsules(ctx, project.ID)
		if err != nil {
			return err
		}
		for _, capsule := range capsules {
			if capsule.Maintenance != maintenanceUpgrading {
				continue
			}
			stopped, err := s.upgradeStoppedThread(ctx, capsule.ID)
			if err != nil {
				return err
			}
			if err := s.settleUpgrade(ctx, capsule.ID); err != nil {
				return err
			}
			if stopped != "" {
				s.upgradeMu.Lock()
				if s.upgradeRecovered == nil {
					s.upgradeRecovered = make(map[domain.CapsuleID]domain.ThreadID)
				}
				s.upgradeRecovered[capsule.ID] = stopped
				s.upgradeMu.Unlock()
			}
		}
	}
	return nil
}

// upgradeStoppedThread returns the Thread session the Capsule's latest
// upgrade stopped, from its upgrade_started event.
func (s *Service) upgradeStoppedThread(ctx context.Context, id domain.CapsuleID) (domain.ThreadID, error) {
	var events []domain.Event
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		events, err = reader.ListEvents(ctx, "capsule", string(id))
		return err
	}); err != nil {
		return "", err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != upgradeStartedEvent {
			continue
		}
		var data upgradeStartedData
		if json.Unmarshal(events[i].Data, &data) != nil {
			return "", nil
		}
		return data.StoppedThreadID, nil
	}
	return "", nil
}

// ResumeThreadsAfterUpgradeRecovery resumes the Thread sessions that upgrades
// interrupted by a daemon restart had stopped (ADR 0064). Startup recovery
// settles those upgrades first; the reconciler then brings each runtime back,
// so this waits, up to upgradeResumeWait, for the Capsule's runtime to answer
// before resuming. A Thread the operator resumed meanwhile is left alone. It
// returns when every session is resumed or given up on, or ctx ends.
func (s *Service) ResumeThreadsAfterUpgradeRecovery(ctx context.Context) {
	if requireSystem(ctx) != nil || s.structured == nil {
		return
	}
	s.upgradeMu.Lock()
	pending := s.upgradeRecovered
	s.upgradeRecovered = nil
	s.upgradeMu.Unlock()
	deadline := s.clock.Now().Add(upgradeResumeWait)
	for len(pending) > 0 && ctx.Err() == nil && s.clock.Now().Before(deadline) {
		for id, thread := range pending {
			capsule, err := s.GetCapsule(ctx, id)
			if err != nil || capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady {
				delete(pending, id)
				continue
			}
			if capsule.Maintenance != "" || capsule.ProviderResourceID == "" {
				continue
			}
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, probeErr := s.structured.HarnessProfiles(probeCtx, capsule.ProviderResourceID)
			cancel()
			if probeErr != nil {
				continue
			}
			s.resumeThreadAfterUpgrade(ctx, id, stoppedSession{thread: thread})
			delete(pending, id)
		}
		if len(pending) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// UpgradeCapsule performs an operator-requested in-place upgrade of an idle
// Capsule to the daemon's current official pack image (ADR 0064). The swap
// outlives the request: a client that disconnects mid-upgrade must not cancel
// the step that records the new image.
func (s *Service) UpgradeCapsule(
	ctx context.Context,
	id domain.CapsuleID,
	expected domain.ResourceVersion,
	key string,
) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	if s.imageUpgrader == nil {
		return domain.Capsule{}, domain.ErrUnsupported
	}
	if expected <= 0 {
		return domain.Capsule{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(key); err != nil {
		return domain.Capsule{}, err
	}
	scope := "capsule:" + string(id) + ":upgrade"
	var replay domain.Capsule
	var replayed bool
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		record, ok, err := getReplay[domain.Capsule](ctx, reader, scope, key)
		if err != nil {
			return err
		}
		if ok {
			replay, replayed = record, true
		}
		return nil
	}); err != nil {
		return domain.Capsule{}, err
	}
	if replayed {
		return s.GetCapsule(ctx, replay.ID)
	}
	ctx = context.WithoutCancel(ctx)
	updated, err := s.upgradeCapsule(ctx, id, expected, time.Time{})
	if err != nil {
		return domain.Capsule{}, err
	}
	_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
		return putReplay(ctx, tx, scope, key, updated, s.clock.Now().UTC())
	})
	return updated, nil
}

// ScanUpgradableCapsules upgrades Paused and strictly idle Ready Capsules that
// belong to an outdated official pack (ADR 0064). A Ready Capsule must also
// have had no recorded activity for upgradeIdleGrace. On Docker, a background
// pass upgrades only after the target image is already available locally.
// Passes do not overlap: one that starts while another runs returns at once.
func (s *Service) ScanUpgradableCapsules(ctx context.Context, logger *log.Logger) (int, error) {
	if err := requireSystem(ctx); err != nil {
		return 0, err
	}
	if s.imageUpgrader == nil || len(s.harnessPacks) == 0 {
		return 0, nil
	}
	if !s.upgradeScanMu.TryLock() {
		return 0, nil
	}
	defer s.upgradeScanMu.Unlock()
	projects, err := s.listAllProjects(ctx)
	if err != nil {
		return 0, err
	}
	upgraded := 0
	quietSince := s.clock.Now().UTC().Add(-upgradeIdleGrace)
	for _, project := range projects {
		if ctx.Err() != nil {
			return upgraded, ctx.Err()
		}
		capsules, err := s.listAllProjectCapsules(ctx, project.ID)
		if err != nil {
			return upgraded, err
		}
		for _, capsule := range capsules {
			if ctx.Err() != nil {
				return upgraded, ctx.Err()
			}
			if capsule.Maintenance != "" || capsule.ProviderResourceID == "" || !upgradableState(capsule) ||
				recentlyActive(capsule, quietSince) {
				continue
			}
			target, ok := domain.OfficialPackUpgradeTarget(s.harnessPacks, project, capsule.ImageReference)
			if !ok {
				continue
			}
			if s.imagePrepuller != nil {
				available, availErr := s.imagePrepuller.ImageAvailable(ctx, target.ImageReference)
				if availErr != nil || !available {
					continue
				}
			}
			if _, err := s.upgradeCapsule(ctx, capsule.ID, capsule.ResourceVersion, quietSince); err != nil {
				if !errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrIllegalTransition) && logger != nil && ctx.Err() == nil {
					logger.Printf("background Capsule upgrade skipped for %s: %v", capsule.ID, err)
				}
				continue
			}
			upgraded++
		}
	}
	return upgraded, nil
}

// upgradableState reports an idle Ready or Paused Capsule whose desired state
// matches.
func upgradableState(capsule domain.Capsule) bool {
	return capsule.State == domain.CapsulePaused && capsule.DesiredState == domain.IntentPaused ||
		capsule.State == domain.CapsuleReady && capsule.DesiredState == domain.IntentReady
}

// recentlyActive reports a Ready Capsule with activity after quietSince. A
// zero quietSince, for an operator's own upgrade, never counts.
func recentlyActive(capsule domain.Capsule, quietSince time.Time) bool {
	return !quietSince.IsZero() && capsule.State == domain.CapsuleReady && capsule.LastActivityAt.After(quietSince)
}

// upgradeTarget checks that capsule may upgrade and returns the catalog pack it
// upgrades to.
func (s *Service) upgradeTarget(
	ctx context.Context,
	reader ports.Reader,
	capsule domain.Capsule,
	expected domain.ResourceVersion,
	quietSince time.Time,
) (domain.HarnessPack, error) {
	if expected > 0 && capsule.ResourceVersion != expected {
		return domain.HarnessPack{}, domain.ErrConflict
	}
	if recentlyActive(capsule, quietSince) {
		return domain.HarnessPack{}, fmt.Errorf("%w: Capsule was used recently", domain.ErrConflict)
	}
	project, err := reader.GetProject(ctx, capsule.ProjectID)
	if err != nil {
		return domain.HarnessPack{}, err
	}
	target, ok := domain.OfficialPackUpgradeTarget(s.harnessPacks, project, capsule.ImageReference)
	if !ok {
		return domain.HarnessPack{}, fmt.Errorf("%w: Capsule is already current or does not use an official pack", domain.ErrIllegalTransition)
	}
	// Re-verify Project isolation class fail-closed (ADR 0050).
	if project.RequiredIsolation != "" && !s.isolation.Satisfies(project.RequiredIsolation) {
		return domain.HarnessPack{}, fmt.Errorf("%w: provider isolation %q cannot satisfy Project requirement %q",
			domain.ErrUnsupported, s.isolation, project.RequiredIsolation)
	}
	if !upgradableState(capsule) || capsule.Maintenance != "" || capsule.ProviderResourceID == "" {
		return domain.HarnessPack{}, fmt.Errorf("%w: Capsule must be idle Ready or Paused to upgrade", domain.ErrIllegalTransition)
	}
	return target, nil
}

func (s *Service) upgradeCapsule(
	ctx context.Context,
	id domain.CapsuleID,
	expected domain.ResourceVersion,
	quietSince time.Time,
) (domain.Capsule, error) {
	if s.imageUpgrader == nil {
		return domain.Capsule{}, domain.ErrUnsupported
	}
	// Check eligibility and every quiescence condition except the idle
	// Thread session itself before stopping that session, so a Capsule that
	// cannot upgrade never loses its session.
	var pack domain.HarnessPack
	precheck := func() error {
		return s.store.View(ctx, func(reader ports.Reader) error {
			current, err := reader.GetCapsule(ctx, id)
			if err != nil {
				return err
			}
			if pack, err = s.upgradeTarget(ctx, reader, current, expected, quietSince); err != nil {
				return err
			}
			_, err = checkUpgradeQuiescence(ctx, reader, current, true)
			return err
		})
	}
	if err := precheck(); err != nil {
		return domain.Capsule{}, err
	}
	// Pull the target image while the Capsule still runs as before, so a slow
	// or failed pull never keeps its session down or Thread sends waiting.
	if s.imagePrepuller != nil {
		if err := s.imagePrepuller.PrepullImage(ctx, pack.ImageReference); err != nil {
			return domain.Capsule{}, err
		}
	}
	// One upgrade per Capsule at a time. Thread sends and resumes wait on
	// this until the upgrade ends.
	doneCh, ok := s.beginUpgradeWait(id)
	if !ok {
		return domain.Capsule{}, fmt.Errorf("%w: Capsule upgrade is already in progress", domain.ErrConflict)
	}
	waitEnded := false
	finishWait := func() {
		if !waitEnded {
			waitEnded = true
			s.endUpgradeWait(id, doneCh)
		}
	}
	defer finishWait()
	if err := precheck(); err != nil {
		return domain.Capsule{}, err
	}

	// An open structured Thread session that is idle is stopped before the
	// swap and resumed on whatever runtime the Capsule has afterwards, on
	// success and on every failure, including a stop that did not finish
	// cleanly (ADR 0064). Waiting sends are released only once it is back.
	var stopped stoppedSession
	defer func() {
		if stopped.thread != "" {
			s.resumeThreadAfterUpgrade(ctx, id, stopped)
		}
		finishWait()
	}()
	var err error
	if stopped, err = s.stopIdleThreadForUpgrade(ctx, id); err != nil {
		return domain.Capsule{}, err
	}

	var capsule domain.Capsule
	var target domain.HarnessPack
	var leadThreadID domain.ThreadID
	if err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		capsule, err = tx.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		// The idle grace was checked before the session stopped; stopping it
		// records activity itself, so it is not checked again here.
		if target, err = s.upgradeTarget(ctx, tx, capsule, expected, time.Time{}); err != nil {
			return err
		}
		if leadThreadID, err = checkUpgradeQuiescence(ctx, tx, capsule, false); err != nil {
			return err
		}
		previous := capsule.ResourceVersion
		capsule.Maintenance = maintenanceUpgrading
		capsule.UpdatedAt = s.clock.Now().UTC()
		capsule.ResourceVersion++
		if err := tx.UpdateCapsule(ctx, capsule, previous); err != nil {
			return err
		}
		data, _ := json.Marshal(upgradeStartedData{StoppedThreadID: stopped.thread})
		return s.appendEvent(ctx, tx, "capsule", string(capsule.ID), upgradeStartedEvent, capsule.ResourceVersion, data)
	}); err != nil {
		return domain.Capsule{}, err
	}

	// From here on the runtime may be mid-swap. Unless the upgrade is
	// recorded, the provider settles it and the record follows what it
	// reports; a Capsule whose runtime cannot be settled fails instead of
	// claiming to be Ready. Either way the reconciler, which skips upgrading
	// Capsules, then checks the runtime and any request made meanwhile.
	recorded := false
	defer func() {
		cleanup := principal.WithSystem(context.WithoutCancel(ctx))
		if !recorded {
			_ = s.settleUpgrade(cleanup, id)
		}
		// The upgrade stopped the token refresh. A Capsule whose runtime
		// is running again gets it back.
		if settled, err := s.GetCapsule(cleanup, id); err == nil {
			_ = s.EnsureGitHubRefresh(cleanup, settled)
		}
		if s.queue != nil {
			_ = s.queue.Enqueue(cleanup, id)
		}
	}()

	if s.upgradeHook != nil {
		s.upgradeHook(capsule.ProviderResourceID)
	}
	previousRef := capsule.ImageReference
	res, err := s.imageUpgrader.UpgradeImage(ctx, ports.UpgradeCapsuleRequest{
		CapsuleID:              capsule.ID,
		ResourceID:             capsule.ProviderResourceID,
		ImageReference:         target.ImageReference,
		PreviousImageReference: previousRef,
		Paused:                 capsule.State == domain.CapsulePaused,
	})
	if err != nil {
		return domain.Capsule{}, err
	}

	var updated domain.Capsule
	recordCtx := context.WithoutCancel(ctx)
	if err := s.store.Transact(recordCtx, func(tx ports.Transaction) error {
		current, err := tx.GetCapsule(recordCtx, id)
		if err != nil {
			return err
		}
		if current.Maintenance != maintenanceUpgrading {
			return domain.ErrConflict
		}
		updated, err = s.recordImageUpgrade(recordCtx, tx, current, previousRef, target.ImageReference, res.ImageDigest)
		return err
	}); err != nil {
		return domain.Capsule{}, err
	}
	recorded = true
	s.afterImageUpgrade(leadThreadID)
	if capsule.State != domain.CapsulePaused {
		// A paused Capsule's services start with its Resume.
		s.restoreCapsuleServicesAfterUpgrade(recordCtx, updated.ID, updated.ProviderResourceID)
	}
	return updated, nil
}

// afterImageUpgrade prepares the upgraded runtime's next session once an
// upgrade is recorded: a lead's mailbox is pushed again to the new capsuled.
func (s *Service) afterImageUpgrade(leadThreadID domain.ThreadID) {
	if leadThreadID != "" {
		s.coordMu.Lock()
		delete(s.coordPushed, leadThreadID)
		s.coordMu.Unlock()
	}
}

// recordImageUpgrade ends the upgrading maintenance with capsule on ref and
// digest, and records the event. It saves the Capsule.
func (s *Service) recordImageUpgrade(
	ctx context.Context,
	tx ports.Transaction,
	capsule domain.Capsule,
	previousRef, ref, digest string,
) (domain.Capsule, error) {
	previous := capsule.ResourceVersion
	capsule.ImageReference = ref
	capsule.Maintenance = ""
	capsule.UpdatedAt = s.clock.Now().UTC()
	capsule.ResourceVersion++
	if err := tx.UpdateCapsule(ctx, capsule, previous); err != nil {
		return domain.Capsule{}, err
	}
	if digest != "" {
		prep, err := tx.GetPreparation(ctx, capsule.ID)
		switch {
		case err == nil:
			prep.ImageDigest = digest
			if err := tx.PutPreparation(ctx, prep); err != nil {
				return domain.Capsule{}, err
			}
		case !errors.Is(err, domain.ErrNotFound):
			return domain.Capsule{}, err
		}
	}
	metadata, _ := json.Marshal(map[string]any{
		"previousImageReference": previousRef,
		"imageReference":         ref,
		"imageDigest":            digest,
	})
	if err := s.appendEvent(ctx, tx, "capsule", string(capsule.ID), upgradedEvent, capsule.ResourceVersion, metadata); err != nil {
		return domain.Capsule{}, err
	}
	return capsule, nil
}

// settleUpgrade ends a Capsule's upgrading maintenance after an upgrade that
// failed or was interrupted (ADR 0064). The provider settles the runtime and
// reports whether it runs the upgrade target. A runtime the provider cannot
// settle fails the Capsule, so nothing restarts a second runtime on its
// volumes. It returns only store errors.
func (s *Service) settleUpgrade(ctx context.Context, id domain.CapsuleID) error {
	var capsule domain.Capsule
	var target domain.HarnessPack
	var hasTarget bool
	var leadThreadID domain.ThreadID
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		capsule, err = reader.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		project, err := reader.GetProject(ctx, capsule.ProjectID)
		if err != nil {
			return err
		}
		target, hasTarget = domain.OfficialPackUpgradeTarget(s.harnessPacks, project, capsule.ImageReference)
		grant, err := reader.GetCoordinationGrantByRootCapsule(ctx, id)
		switch {
		case err == nil:
			leadThreadID = grant.RootThreadID
		case !errors.Is(err, domain.ErrNotFound):
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	if capsule.Maintenance != maintenanceUpgrading {
		return nil
	}
	var resource ports.ProviderResource
	var onTarget bool
	var settleErr error
	if s.imageUpgrader == nil {
		settleErr = errors.New("provider no longer supports image upgrades")
	} else if capsule.ProviderResourceID != "" {
		request := ports.UpgradeCapsuleRequest{CapsuleID: capsule.ID, ResourceID: capsule.ProviderResourceID}
		if hasTarget {
			request.ImageReference = target.ImageReference
		}
		resource, onTarget, settleErr = s.imageUpgrader.RecoverUpgrade(ctx, request)
	}
	var upgradedFrom string
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		upgradedFrom = ""
		current, err := tx.GetCapsule(ctx, id)
		if err != nil || current.Maintenance != maintenanceUpgrading {
			return err
		}
		if settleErr == nil && onTarget && hasTarget {
			if _, err := s.recordImageUpgrade(ctx, tx, current, current.ImageReference, target.ImageReference, resource.ImageDigest); err != nil {
				return err
			}
			upgradedFrom = current.ImageReference
			return nil
		}
		previous := current.ResourceVersion
		current.Maintenance = ""
		if settleErr == nil {
			current.UpdatedAt = s.clock.Now().UTC()
			current.ResourceVersion++
			return tx.UpdateCapsule(ctx, current, previous)
		}
		if err := current.Transition(domain.CapsuleFailed, s.clock.Now()); err != nil {
			return err
		}
		current.Failure = domain.RedactFailureText("Capsule image upgrade could not be settled: " + settleErr.Error())
		current.FailureCode = ""
		if err := tx.UpdateCapsule(ctx, current, previous); err != nil {
			return err
		}
		return s.appendEvent(ctx, tx, "capsule", string(id), "capsule.failed", current.ResourceVersion, nil)
	})
	if err == nil && upgradedFrom != "" {
		s.afterImageUpgrade(leadThreadID)
	}
	return err
}

// onlyThreadRunActive reports whether the active Run on the Capsule is the
// active Thread session's own. A Capsule has at most one active Run.
func onlyThreadRunActive(ctx context.Context, reader ports.Reader, thread domain.Thread) (bool, error) {
	if thread.CurrentRunID == "" {
		return false, nil
	}
	run, err := reader.GetRun(ctx, thread.CurrentRunID)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !run.State.Terminal(), nil
}

// resumeThreadAfterUpgrade resumes the Thread session an upgrade stopped,
// when its Capsule is still Ready. It runs before the upgrade releases waiting
// sends, as the upgrade itself, and records the Thread's new version so a send
// made with the version from before the upgrade still applies.
func (s *Service) resumeThreadAfterUpgrade(ctx context.Context, id domain.CapsuleID, stopped stoppedSession) {
	sysCtx := withUpgradeOwner(principal.WithSystem(context.WithoutCancel(ctx)), id)
	capsule, err := s.GetCapsule(sysCtx, id)
	if err != nil || capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady {
		return
	}
	thread, err := s.GetThread(sysCtx, stopped.thread)
	if err != nil || thread.State != domain.ThreadPaused {
		return
	}
	result, err := s.ResumeThread(sysCtx, stopped.thread, thread.ResourceVersion,
		fmt.Sprintf("upgrade-resume-%s-%d", capsule.ID, capsule.ResourceVersion))
	if err != nil {
		return
	}
	s.upgradeMu.Lock()
	if s.upgradeRebase == nil {
		s.upgradeRebase = make(map[domain.CapsuleID]threadRebase)
	}
	s.upgradeRebase[id] = threadRebase{
		thread: stopped.thread, from: stopped.version, paused: thread.ResourceVersion, to: result.Thread.ResourceVersion,
	}
	s.upgradeMu.Unlock()
}

// rebaseAfterUpgrade returns the version a send to thread should expect: the
// resumed session's version when expected is one the Thread had before or
// while an upgrade stopped it, otherwise expected.
func (s *Service) rebaseAfterUpgrade(id domain.CapsuleID, thread domain.ThreadID, expected domain.ResourceVersion) domain.ResourceVersion {
	if expected == 0 {
		return expected
	}
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()
	rebase, ok := s.upgradeRebase[id]
	if !ok || rebase.thread != thread || expected != rebase.from && expected != rebase.paused {
		return expected
	}
	delete(s.upgradeRebase, id)
	return rebase.to
}

// resumedByUpgrade reports a resume request that waited on an upgrade which
// already resumed the same session itself, and returns that session, so the
// operator's Resume succeeds instead of failing on the changed version.
func (s *Service) resumedByUpgrade(
	ctx context.Context, id domain.CapsuleID, threadID domain.ThreadID, expected domain.ResourceVersion,
) (ThreadMutationResult, bool) {
	s.upgradeMu.Lock()
	rebase, ok := s.upgradeRebase[id]
	s.upgradeMu.Unlock()
	if !ok || rebase.thread != threadID || expected != rebase.from && expected != rebase.paused {
		return ThreadMutationResult{}, false
	}
	thread, err := s.GetThread(ctx, threadID)
	if err != nil || thread.State != domain.ThreadActive || thread.CurrentRunID == "" {
		return ThreadMutationResult{}, false
	}
	run, err := s.GetRunStored(ctx, thread.CurrentRunID)
	if err != nil || run.State.Terminal() {
		return ThreadMutationResult{}, false
	}
	return ThreadMutationResult{Thread: thread, Run: &run}, true
}

// stopIdleThreadForUpgrade stops an open structured Thread session on capsule
// id when it is genuinely idle: no active turn and no pending permission or
// input request. The caller already checked every other quiescence condition.
// It returns the stopped session so the caller can resume it, also with an
// error once stopping has begun, but not while the runtime may still run the
// old session.
func (s *Service) stopIdleThreadForUpgrade(ctx context.Context, id domain.CapsuleID) (stoppedSession, error) {
	if s.structured == nil {
		return stoppedSession{}, nil
	}
	var thread domain.Thread
	var capsule domain.Capsule
	var found bool
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		capsule, err = reader.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		thread, err = reader.GetActiveThread(ctx, id)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	}); err != nil || !found {
		return stoppedSession{}, err
	}
	if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady || capsule.Maintenance != "" {
		return stoppedSession{}, nil
	}
	if thread.CurrentRunID == "" {
		return stoppedSession{}, nil
	}

	sysCtx := principal.WithSystem(ctx)
	if err := s.SyncThread(sysCtx, thread.ID); err != nil {
		return stoppedSession{}, err
	}
	unlock := s.lockThreadSync(thread.ID)
	defer unlock()
	thread, err := s.GetThread(sysCtx, thread.ID)
	if err != nil || thread.State != domain.ThreadActive || thread.CurrentRunID == "" {
		return stoppedSession{}, err
	}
	attention, err := s.ThreadAttention(sysCtx, thread)
	if err != nil {
		return stoppedSession{}, err
	}
	if attention.Turn == ThreadTurnWorking || attention.Awaiting != nil {
		return stoppedSession{}, fmt.Errorf("%w: Capsule has an active Thread turn or pending prompt", domain.ErrConflict)
	}
	run, err := s.GetRunStored(sysCtx, thread.CurrentRunID)
	if err != nil || run.State.Terminal() {
		return stoppedSession{}, err
	}
	if _, err := s.transitionRun(sysCtx, run.ID, domain.RunCancelling, nil); err != nil {
		return stoppedSession{}, err
	}
	// From here the session is going away, so every return hands it back
	// to the caller to resume.
	stopped := stoppedSession{thread: thread.ID, version: thread.ResourceVersion}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(sysCtx), harnessCancelWait)
	runtimeRun, cancelErr := s.structured.CancelStructured(cancelCtx, capsule.ProviderResourceID, run.ID)
	cancel()
	if cancelErr != nil || !runtimeRun.State.Terminal() {
		_, _ = s.forceEndRun(sysCtx, run.ID, thread.ID)
		stopErr := fmt.Errorf("%w: could not stop idle Thread session cleanly before upgrade", domain.ErrConflict)
		// forceEndRun ends the Run only in the store. Resume only once the
		// runtime confirms the old session is gone, so a second harness
		// process never runs beside it on the same session; otherwise the
		// Thread stays Paused for the operator to resume.
		checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(sysCtx), harnessCancelWait)
		current, getErr := s.structured.GetStructured(checkCtx, capsule.ProviderResourceID, run.ID)
		checkCancel()
		if errors.Is(getErr, domain.ErrNotFound) || getErr == nil && current.State.Terminal() {
			return stopped, stopErr
		}
		return stoppedSession{}, stopErr
	}
	if _, err := s.transitionRun(sysCtx, run.ID, domain.RunCancelled, nil); err != nil {
		return stopped, err
	}
	if err := s.pauseCompletedThread(sysCtx, thread.ID, run.ID); err != nil {
		return stopped, err
	}
	return stopped, nil
}

// checkUpgradeQuiescence reports why capsule is not idle enough to upgrade: an
// active Run, an active Thread session (unless allowThread, for the check made
// before an idle session is stopped), an active Project check, or for a
// standing lead, subagents that are running, starting, or waiting to wake it
// with unread reports or operator messages (ADR 0064). It returns the lead's
// root Thread when capsule leads one. The session's own Run counts as active
// until it is stopped, so allowThread skips the Run check too.
func checkUpgradeQuiescence(
	ctx context.Context,
	reader ports.Reader,
	capsule domain.Capsule,
	allowThread bool,
) (domain.ThreadID, error) {
	thread, err := reader.GetActiveThread(ctx, capsule.ID)
	switch {
	case err == nil && !allowThread:
		return "", fmt.Errorf("%w: Capsule has an active Thread session", domain.ErrConflict)
	case err != nil && !errors.Is(err, domain.ErrNotFound):
		return "", err
	}
	activeRun, err := reader.HasActiveRun(ctx, capsule.ID)
	if err != nil {
		return "", err
	}
	if activeRun {
		sessionOnly, err := onlyThreadRunActive(ctx, reader, thread)
		if err != nil {
			return "", err
		}
		if !allowThread || !sessionOnly {
			return "", fmt.Errorf("%w: Capsule has an active Run", domain.ErrConflict)
		}
	}
	if _, err := reader.ActiveCheckRun(ctx, capsule.ID); err == nil {
		return "", fmt.Errorf("%w: Capsule has an active Project check run", domain.ErrConflict)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return "", err
	}
	grant, err := reader.GetCoordinationGrantByRootCapsule(ctx, capsule.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	links, err := reader.ListThreadLinksByParent(ctx, grant.RootThreadID)
	if err != nil {
		return "", err
	}
	for _, link := range links {
		if link.State == domain.LinkActive || link.State == domain.LinkPendingApproval {
			return "", fmt.Errorf("%w: lead has active or pending subagents", domain.ErrConflict)
		}
		if link.ReportSeq > link.ReportHeadlinedSeq || link.OperatorMessages > link.OperatorNoticed {
			return "", fmt.Errorf("%w: lead has pending subagent reports", domain.ErrConflict)
		}
	}
	return grant.RootThreadID, nil
}

func (s *Service) beginUpgradeWait(id domain.CapsuleID) (chan struct{}, bool) {
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()
	if s.upgrading[id] != nil {
		return nil, false
	}
	if s.upgrading == nil {
		s.upgrading = make(map[domain.CapsuleID]chan struct{})
	}
	ch := make(chan struct{})
	s.upgrading[id] = ch
	return ch, true
}

func (s *Service) endUpgradeWait(id domain.CapsuleID, ch chan struct{}) {
	s.upgradeMu.Lock()
	if s.upgrading[id] == ch {
		delete(s.upgrading, id)
	}
	s.upgradeMu.Unlock()
	close(ch)
}

// waitForCapsuleUpgrade pauses callers (such as Thread sends or resumes) while
// a background image upgrade is in flight so they proceed seamlessly instead of
// receiving a 409 Conflict (ADR 0064).
func (s *Service) waitForCapsuleUpgrade(ctx context.Context, id domain.CapsuleID) error {
	if owner, ok := ctx.Value(upgradeOwnerKey{}).(domain.CapsuleID); ok && owner == id {
		return nil
	}
	for {
		s.upgradeMu.Lock()
		ch := s.upgrading[id]
		s.upgradeMu.Unlock()
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// noteResumeAttempt records that run's start sent KindResume. A later
// missing-session failure can fall back to a fresh session the same way a
// harness resume-failure code does. The note is dropped once the session
// is running, so a live session the runtime later loses is left failed.
func (s *Service) noteResumeAttempt(run domain.RunID) {
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()
	if s.resumeAttempts == nil {
		s.resumeAttempts = make(map[domain.RunID]struct{})
	}
	s.resumeAttempts[run] = struct{}{}
}

// takeResumeAttempt reports whether run was a KindResume start and forgets it.
func (s *Service) takeResumeAttempt(run domain.RunID) bool {
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()
	_, ok := s.resumeAttempts[run]
	delete(s.resumeAttempts, run)
	return ok
}

// clearResumeAttempt forgets a KindResume note without acting on it.
func (s *Service) clearResumeAttempt(run domain.RunID) {
	s.upgradeMu.Lock()
	delete(s.resumeAttempts, run)
	s.upgradeMu.Unlock()
}

// clearResumeAttemptIfSettled forgets a KindResume note once the session
// has left the start window. A resume that is still Starting keeps the
// note so a runtime that never registered the session can fall back.
func (s *Service) clearResumeAttemptIfSettled(run domain.RunID, state domain.RunState) {
	if state == domain.RunRunning || state.Terminal() {
		s.clearResumeAttempt(run)
	}
}

// noteResumeFailure records that run's harness could not resume its
// session. The adapter reports that error and the session end as separate
// frames, which may reach separate syncs.
func (s *Service) noteResumeFailure(run domain.RunID) {
	s.upgradeMu.Lock()
	if s.resumeFailed == nil {
		s.resumeFailed = make(map[domain.RunID]struct{})
	}
	s.resumeFailed[run] = struct{}{}
	s.upgradeMu.Unlock()
}

// takeResumeFailure reports, once the session ended, whether run's harness
// could not resume its session, and forgets the Run.
func (s *Service) takeResumeFailure(run domain.RunID) bool {
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()
	_, failed := s.resumeFailed[run]
	delete(s.resumeFailed, run)
	return failed
}

// upgradeSinceSession reports the Capsule's latest image upgrade when it was
// recorded after the Thread's harness session last saved resume state, so
// that session was written under the previous image (ADR 0064). Both come
// from the store, so this holds across daemon restarts and for each Thread
// on the Capsule. The caller has already read thread as its principal;
// events are internal, so they are read as the system.
func (s *Service) upgradeSinceSession(ctx context.Context, thread domain.Thread) (capsuleUpgradeNotice, bool, error) {
	var events []domain.Event
	system := principal.WithSystem(ctx)
	if err := s.store.View(system, func(reader ports.Reader) error {
		var err error
		events, err = reader.ListEvents(system, "capsule", string(thread.CapsuleID))
		return err
	}); err != nil {
		return capsuleUpgradeNotice{}, false, err
	}
	var upgrades []domain.Event
	for _, event := range events {
		if event.Type == upgradedEvent {
			upgrades = append(upgrades, event)
		}
	}
	if len(upgrades) == 0 {
		return capsuleUpgradeNotice{}, false, nil
	}
	_, _, savedAt, err := s.latestResumeRecord(ctx, thread)
	if errors.Is(err, errNoHarnessSession) {
		return capsuleUpgradeNotice{}, false, nil
	}
	if err != nil {
		return capsuleUpgradeNotice{}, false, err
	}
	// The session was written by the image the first upgrade after it
	// replaced; the Capsule now runs the latest upgrade's.
	first := -1
	for i, event := range upgrades {
		if event.Timestamp.After(savedAt) {
			first = i
			break
		}
	}
	if first < 0 {
		return capsuleUpgradeNotice{}, false, nil
	}
	var from, to upgradedData
	if json.Unmarshal(upgrades[first].Data, &from) != nil ||
		json.Unmarshal(upgrades[len(upgrades)-1].Data, &to) != nil {
		return capsuleUpgradeNotice{}, false, nil
	}
	return capsuleUpgradeNotice{FromRef: from.PreviousImageReference, ToRef: to.ImageReference}, true, nil
}

type upgradedData struct {
	PreviousImageReference string `json:"previousImageReference"`
	ImageReference         string `json:"imageReference"`
}

// isHarnessResumeFailureCode reports an adapter failure that means the
// harness could not continue its earlier session: the harness rejected it, the
// adapter could not read its own resume state, or the agent cannot load
// sessions. An adapter from an older pack rejects resume state written by a
// newer one (ACP state decodes strictly), so after an upgrade or a Meridian
// downgrade each of these falls back to a fresh session (ADR 0064).
func isHarnessResumeFailureCode(code string) bool {
	switch code {
	case "claude_resume_failed", "claude_resume_invalid",
		"codex_resume_failed", "codex_resume_invalid",
		"acp_resume_failed", "acp_resume_invalid", "acp_resume_unsupported",
		"pi_resume_failed", "pi_resume_invalid":
		return true
	default:
		return false
	}
}

// retryFreshSessionAfterUpgrade recovers from the rare case where a harness
// refuses to resume a session saved before the Capsule's image upgrade (or
// before a legacy Capsule's first migration off tmpfs/EmptyDir). failed is the
// Run that could not resume. It appends a quiet transcript divider and starts
// a fresh KindStart Run on the same Thread, keeping the standing-lead grant,
// subagents, working notes, and transcript intact (ADR 0064). A resume
// failure on a session saved after the upgrade is left alone.
//
// The failed harness never ran a turn, so the prompts delivered to it are
// appended again after the divider and delivered to the fresh session, with
// any prompt not yet delivered. A Thread event lists them so later syncs
// finish what a failed send left (deliverUpgradeResend).
func (s *Service) retryFreshSessionAfterUpgrade(
	ctx context.Context,
	threadID domain.ThreadID,
	failed domain.RunID,
) error {
	current, err := s.GetThread(ctx, threadID)
	if err != nil {
		return err
	}
	if current.State != domain.ThreadPaused || current.CurrentRunID != failed {
		return nil
	}
	notice, ok, err := s.upgradeSinceSession(ctx, current)
	if err != nil || !ok {
		return err
	}
	var promptIDs []domain.ThreadMessageID
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		promptIDs, err = reader.ListRunPrompts(ctx, threadID, failed)
		return err
	}); err != nil {
		return err
	}
	prompts := make([]persistedThreadBlock, 0, len(promptIDs))
	for _, id := range promptIDs {
		message, err := s.findThreadMessage(ctx, threadID, id)
		if err != nil {
			return err
		}
		payload, err := s.decryptPersistedMessage(current, message)
		if err != nil {
			return err
		}
		prompts = append(prompts, payload)
	}
	fromLabel := domain.ImageReleaseTag(notice.FromRef)
	toLabel := domain.ImageReleaseTag(notice.ToRef)
	summary := fmt.Sprintf("Upgraded Capsule from %s to %s — harness started a fresh session", fromLabel, toLabel)

	var thread domain.Thread
	var run domain.Run
	var resend []domain.ThreadMessageID
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		run, resend = domain.Run{}, nil
		thread, err = tx.GetThread(ctx, threadID)
		if err != nil {
			return err
		}
		if thread.State != domain.ThreadPaused || thread.CurrentRunID != failed {
			return nil
		}
		dek, err := s.unwrapThread(thread)
		if err != nil {
			return err
		}
		defer wipe(dek)
		now := s.clock.Now().UTC()
		run = domain.Run{
			ID: domain.RunID(s.ids.NewID()), CapsuleID: thread.CapsuleID, Harness: thread.AdapterID,
			State: domain.RunQueued, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
		if err := tx.InsertRun(ctx, run); err != nil {
			return err
		}
		// The Thread becomes Active before the divider is written: the
		// transcript only accepts messages on an active Thread.
		previous := thread.ResourceVersion
		thread.CurrentRunID = run.ID
		if err := thread.Transition(domain.ThreadActive, now); err != nil {
			return err
		}
		if err := tx.UpdateThread(ctx, thread, previous); err != nil {
			return err
		}
		if err := s.unarchiveTx(ctx, tx, thread.ID, now); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "run", string(run.ID), "run.queued", 1, nil); err != nil {
			return err
		}
		// A prompt appended while the Thread was paused, never delivered,
		// predates the ones the failed session received.
		if message, msgErr := tx.FindUndeliveredUserMessage(ctx, threadID); msgErr == nil {
			if err := tx.InsertThreadDelivery(ctx, domain.ThreadDelivery{
				ThreadID: threadID, MessageID: message.ID, RunID: run.ID,
				ControllerID: string(message.ID), CreatedAt: now,
			}); err != nil {
				return err
			}
			resend = append(resend, message.ID)
		} else if !errors.Is(msgErr, domain.ErrNotFound) {
			return msgErr
		}
		sequence := thread.MessageCount
		divider := persistedThreadBlock{
			Event: &ThreadAdapterEvent{
				Type:    adapterproto.KindStatus,
				Summary: summary,
			},
		}
		sequence++
		dividerMsg, err := s.encryptThreadMessage(
			dek, thread, domain.ThreadMessageID(s.ids.NewID()), sequence,
			domain.ThreadRoleSystem, domain.ThreadMessageStatus, domain.ThreadBlockJSON, divider, now,
		)
		if err != nil {
			return err
		}
		if err := tx.AppendThreadMessage(ctx, dividerMsg); err != nil {
			return err
		}
		for _, prompt := range prompts {
			sequence++
			copied, err := s.encryptThreadMessage(
				dek, thread, domain.ThreadMessageID(s.ids.NewID()), sequence,
				domain.ThreadRoleUser, domain.ThreadMessagePrompt, domain.ThreadBlockText, prompt, now,
			)
			if err != nil {
				return err
			}
			if err := tx.AppendThreadMessage(ctx, copied); err != nil {
				return err
			}
			if err := tx.InsertThreadDelivery(ctx, domain.ThreadDelivery{
				ThreadID: threadID, MessageID: copied.ID, RunID: run.ID,
				ControllerID: string(copied.ID), CreatedAt: now,
			}); err != nil {
				return err
			}
			resend = append(resend, copied.ID)
		}
		if len(resend) > 0 {
			// The prompts copied here may be copies an earlier fallback
			// listed; these copies replace them.
			data, err := json.Marshal(upgradeResendData{Messages: resend, Replaces: promptIDs})
			if err != nil {
				return err
			}
			if err := s.appendEvent(ctx, tx, "thread", string(thread.ID), upgradeResendEvent, 1, data); err != nil {
				return err
			}
		}
		// Appending bumps the Thread's message count and version.
		thread, err = tx.GetThread(ctx, threadID)
		return err
	})
	if err != nil || run.ID == "" {
		return err
	}
	startedRun, err := s.startStructuredRuntime(ctx, thread, run, false)
	if err != nil {
		return err
	}
	s.deliverUpgradeResend(ctx, thread, startedRun)
	return nil
}

// deliverUpgradeResend gives run, the Thread's live session, the prompts
// upgrade fallbacks copied that no harness has acknowledged (ADR 0064). A
// copy stranded on a session that ended before it was delivered is copied
// again for run, since a delivery is immutable. SyncThread calls this, so a
// failed send or a daemon restart is retried. It is best effort: a failure
// is left for the next sync and never fails the sync or a transcript read.
func (s *Service) deliverUpgradeResend(ctx context.Context, thread domain.Thread, run domain.Run) {
	var pending bool
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		pending, err = reader.HasPendingThreadDeliveries(ctx, thread.ID)
		return err
	}); err != nil || !pending {
		return
	}
	// The caller has already read thread as its principal; events are
	// internal, so they are read as the system.
	var events []domain.Event
	system := principal.WithSystem(ctx)
	if err := s.store.View(system, func(reader ports.Reader) error {
		var err error
		events, err = reader.ListEvents(system, "thread", string(thread.ID))
		return err
	}); err != nil {
		return
	}
	var listed []domain.ThreadMessageID
	replaced := make(map[domain.ThreadMessageID]bool)
	for _, event := range events {
		if event.Type != upgradeResendEvent {
			continue
		}
		var data upgradeResendData
		if json.Unmarshal(event.Data, &data) != nil {
			continue
		}
		listed = append(listed, data.Messages...)
		for _, id := range data.Replaces {
			replaced[id] = true
		}
	}
	var order, stranded []domain.ThreadMessageID
	for _, id := range listed {
		if replaced[id] {
			continue
		}
		var delivery domain.ThreadDelivery
		if err := s.store.View(ctx, func(reader ports.Reader) error {
			var err error
			delivery, err = reader.GetThreadDelivery(ctx, id)
			return err
		}); err != nil {
			return
		}
		if !delivery.DeliveredAt.IsZero() {
			continue
		}
		if delivery.RunID != run.ID {
			stranded = append(stranded, id)
		}
		order = append(order, id)
	}
	if len(stranded) > 0 {
		copies, err := s.copyStrandedPrompts(ctx, thread.ID, run, stranded)
		if err != nil {
			return
		}
		for i, id := range order {
			if replacement, ok := copies[id]; ok {
				order[i] = replacement
			}
		}
	}
	_ = s.deliverInOrder(ctx, thread, run, order)
}

// copyStrandedPrompts appends a copy of each stranded prompt with a delivery
// to run, the Thread's live session, and records the copies in place of the
// stranded ones. It returns each stranded prompt's copy.
func (s *Service) copyStrandedPrompts(
	ctx context.Context, threadID domain.ThreadID, run domain.Run, stranded []domain.ThreadMessageID,
) (map[domain.ThreadMessageID]domain.ThreadMessageID, error) {
	current, err := s.GetThread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	payloads := make([]persistedThreadBlock, 0, len(stranded))
	for _, id := range stranded {
		message, err := s.findThreadMessage(ctx, threadID, id)
		if err != nil {
			return nil, err
		}
		payload, err := s.decryptPersistedMessage(current, message)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, payload)
	}
	var copies map[domain.ThreadMessageID]domain.ThreadMessageID
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		copies = make(map[domain.ThreadMessageID]domain.ThreadMessageID, len(stranded))
		thread, err := tx.GetThread(ctx, threadID)
		if err != nil {
			return err
		}
		if thread.State != domain.ThreadActive || thread.CurrentRunID != run.ID {
			return domain.ErrConflict
		}
		dek, err := s.unwrapThread(thread)
		if err != nil {
			return err
		}
		defer wipe(dek)
		now := s.clock.Now().UTC()
		var added []domain.ThreadMessageID
		for i, payload := range payloads {
			copied, err := s.encryptThreadMessage(
				dek, thread, domain.ThreadMessageID(s.ids.NewID()), thread.MessageCount+1+int64(i),
				domain.ThreadRoleUser, domain.ThreadMessagePrompt, domain.ThreadBlockText, payload, now,
			)
			if err != nil {
				return err
			}
			if err := tx.AppendThreadMessage(ctx, copied); err != nil {
				return err
			}
			if err := tx.InsertThreadDelivery(ctx, domain.ThreadDelivery{
				ThreadID: threadID, MessageID: copied.ID, RunID: run.ID,
				ControllerID: string(copied.ID), CreatedAt: now,
			}); err != nil {
				return err
			}
			copies[stranded[i]] = copied.ID
			added = append(added, copied.ID)
		}
		data, err := json.Marshal(upgradeResendData{Messages: added, Replaces: stranded})
		if err != nil {
			return err
		}
		return s.appendEvent(ctx, tx, "thread", string(threadID), upgradeResendEvent, 1, data)
	})
	return copies, err
}

// deliverInOrder delivers each Thread message to run, stopping at the first
// failure so later prompts never overtake an earlier one. A delivery already
// acknowledged is skipped.
func (s *Service) deliverInOrder(
	ctx context.Context, thread domain.Thread, run domain.Run, messages []domain.ThreadMessageID,
) error {
	for _, id := range messages {
		message, err := s.findThreadMessage(ctx, thread.ID, id)
		if err != nil {
			return err
		}
		if err := s.deliverThreadMessage(ctx, thread, run, message,
			func(saved persistedThreadBlock) adapterproto.Frame {
				return userMessageFrame(message.ID, thread.ID, saved)
			}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) listAllProjects(ctx context.Context) ([]domain.Project, error) {
	var all []domain.Project
	offset := 0
	for {
		var batch []domain.Project
		var more bool
		err := s.store.View(ctx, func(reader ports.Reader) error {
			var listErr error
			batch, more, listErr = reader.ListProjects(ctx, "", ports.Page{Offset: offset, Limit: upgradeScanBatchSize})
			return listErr
		})
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if !more || len(batch) == 0 {
			break
		}
		offset += len(batch)
	}
	return all, nil
}

func (s *Service) listAllProjectCapsules(ctx context.Context, projectID domain.ProjectID) ([]domain.Capsule, error) {
	var all []domain.Capsule
	offset := 0
	for {
		var batch []domain.Capsule
		var more bool
		err := s.store.View(ctx, func(reader ports.Reader) error {
			var listErr error
			batch, more, listErr = reader.ListCapsules(ctx, projectID, "", ports.Page{Offset: offset, Limit: upgradeScanBatchSize})
			return listErr
		})
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if !more || len(batch) == 0 {
			break
		}
		offset += len(batch)
	}
	return all, nil
}
