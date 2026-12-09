package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"go.opentelemetry.io/otel"
)

type Reconciler struct {
	store        ports.Store
	provider     ports.CapsuleProvider
	clock        ports.Clock
	ids          ports.IDSource
	done         chan struct{}
	retryDelay   time.Duration
	maxRetries   int
	snapshotter  ports.WorkspaceSnapshotter
	artifacts    ports.ArtifactStore
	observer     ports.Observer
	providerName string
	isolation    domain.IsolationClass
	secretKey    *secrets.InstallationKey
	// installationClone mints a one-repository token when a GitHub App covers
	// the repository (ADR 0061). Nil keeps the GitHub connection path.
	installationClone func(context.Context, string) (string, bool, error)
	// stopGitHubRefresh cancels a Capsule's installation-token refresh when
	// the runtime is going away.
	stopGitHubRefresh func(string)
	// ensureGitHubRefresh re-arms the refresh when a Capsule is Ready again
	// with its runtime running, so every stop above is paired with a restart.
	ensureGitHubRefresh func(context.Context, domain.Capsule) error
	repoProbe           RepositoryProbe
	sessionReady        func(context.Context, domain.Capsule) error
	launcherReady       func(context.Context, domain.Capsule) error
	revokeMCP           func(domain.CapsuleID)
	stopScreen          func(domain.CapsuleID)
	serviceRuntime      ports.ServiceRuntime
	onSettled           func(context.Context, domain.Capsule)
	// runtimeStopped fails the Runs a stopped runtime lost, before the
	// reconciler starts that runtime again.
	runtimeStopped func(context.Context, domain.Capsule) error
	// runtimeGone fails any started Runs on a Capsule whose provider runtime
	// expired or was deleted, before the reconciler marks the Capsule Failed.
	runtimeGone   func(context.Context, domain.Capsule) error
	restartLimit  int
	restartWindow time.Duration

	mu          sync.Mutex
	cond        *sync.Cond
	workers     int
	queue       []domain.CapsuleID
	pending     map[domain.CapsuleID]struct{}
	inFlight    map[domain.CapsuleID]bool
	requeue     map[domain.CapsuleID]bool
	closed      bool
	idleStarted bool
	wg          sync.WaitGroup

	startupMu   sync.Mutex
	startupSeen map[domain.CapsuleID]startupMark

	restartMu sync.Mutex
	restarts  map[domain.CapsuleID][]time.Time
}

// ConfigureRuntimeRecovery sets the hook that fails a stopped runtime's lost
// Runs before the reconciler restarts it. Set it before Start.
func (r *Reconciler) ConfigureRuntimeRecovery(
	failRuns func(context.Context, domain.Capsule) error,
) {
	r.runtimeStopped = failRuns
}

// ConfigureRuntimeGone sets the hook that fails started Runs when a Capsule's
// underlying provider runtime expired or was removed. Set it before Start.
func (r *Reconciler) ConfigureRuntimeGone(
	failRuns func(context.Context, domain.Capsule) error,
) {
	r.runtimeGone = failRuns
}

// ConfigureIsolation records the isolation class the provider verified (ADR
// 0050). The daemon sets it once from Capabilities, after its own
// installation-wide floor check refused to start on a weaker provider.
func (r *Reconciler) ConfigureIsolation(class domain.IsolationClass) {
	r.isolation = class
}

func (r *Reconciler) ConfigureSecrets(key *secrets.InstallationKey) {
	r.secretKey = key
}

// UseInstallationClone mints a repository-scoped token for clone when a
// GitHub App covers the repository. Nil keeps the connection path.
func (r *Reconciler) UseInstallationClone(mint func(context.Context, string) (string, bool, error)) {
	r.installationClone = mint
}

// OnGitHubRefreshStop cancels installation-token refresh for a runtime that
// is paused, failed, sealed, or deleted.
func (r *Reconciler) OnGitHubRefreshStop(stop func(string)) {
	r.stopGitHubRefresh = stop
}

// OnGitHubRefreshStart re-arms installation-token refresh for a Capsule
// that is Ready again: resumed, recovered from Failed, or restarted.
func (r *Reconciler) OnGitHubRefreshStart(ensure func(context.Context, domain.Capsule) error) {
	r.ensureGitHubRefresh = ensure
}

// ConfigureRepositoryProbe lets the reconciler refuse a GitHub clone that
// has no credential and that GitHub says it cannot read. A probe error does
// not fail the Capsule; the clone still runs and is classified from git.
func (r *Reconciler) ConfigureRepositoryProbe(probe RepositoryProbe) {
	r.repoProbe = probe
}

func (r *Reconciler) ConfigureProjectThreads(
	coordinator func(context.Context, domain.Capsule) error,
) {
	r.sessionReady = coordinator
}

func (r *Reconciler) ConfigureLauncher(
	coordinator func(context.Context, domain.Capsule) error,
) {
	r.launcherReady = coordinator
}

// OnCapsuleSettled is invoked after a Capsule reaches Deleted or fails while
// its desired state is Deleted. Set it before Start.
func (r *Reconciler) OnCapsuleSettled(fn func(context.Context, domain.Capsule)) {
	r.onSettled = fn
}

func (r *Reconciler) ConfigureObserver(observer ports.Observer, providerName string) {
	r.observer = observer
	r.providerName = providerName
}

func (r *Reconciler) ConfigureTemporal(
	snapshotter ports.WorkspaceSnapshotter,
	artifacts ports.ArtifactStore,
) {
	r.snapshotter = snapshotter
	r.artifacts = artifacts
}

// ConfigureArtifacts gives the reconciler the CAS store without snapshots, so
// deleting a Capsule also collects its proof-of-work media (ADR 0078).
func (r *Reconciler) ConfigureArtifacts(artifacts ports.ArtifactStore) { r.artifacts = artifacts }

// SetMCPRevoker drops Station MCP leases when a Capsule pauses or is deleted.
func (r *Reconciler) SetMCPRevoker(fn func(domain.CapsuleID)) { r.revokeMCP = fn }

// SetScreenStopper stops any active ephemeral screen when a Capsule pauses, seals, or is deleted (ADR 0078).
func (r *Reconciler) SetScreenStopper(fn func(domain.CapsuleID)) { r.stopScreen = fn }

// ConfigureServices attaches the companion service runtime to the reconciler (ADR 0077).
func (r *Reconciler) ConfigureServices(rt ports.ServiceRuntime) { r.serviceRuntime = rt }

func NewReconciler(
	store ports.Store,
	provider ports.CapsuleProvider,
	clock ports.Clock,
	ids ports.IDSource,
) *Reconciler {
	r := &Reconciler{
		store:      newScopedStore(store, clock),
		provider:   provider,
		clock:      clock,
		ids:        ids,
		done:       make(chan struct{}),
		retryDelay: 25 * time.Millisecond,
		maxRetries: 5,
		workers:    4,
		pending:    make(map[domain.CapsuleID]struct{}),
		inFlight:   make(map[domain.CapsuleID]bool),
		requeue:    make(map[domain.CapsuleID]bool),
		// A runtime that needs a fourth restart within ten minutes is
		// crash looping, not recovering from an engine restart.
		restartLimit:  3,
		restartWindow: 10 * time.Minute,
		restarts:      make(map[domain.CapsuleID][]time.Time),
	}
	r.cond = sync.NewCond(&r.mu)
	return r
}

func (r *Reconciler) Enqueue(ctx context.Context, id domain.CapsuleID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return context.Canceled
	}
	if r.inFlight[id] {
		r.requeue[id] = true
		return nil
	}
	if _, exists := r.pending[id]; exists {
		return nil
	}
	r.pending[id] = struct{}{}
	r.queue = append(r.queue, id)
	r.cond.Signal()
	return nil
}

func (r *Reconciler) dequeue(ctx context.Context) (domain.CapsuleID, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.queue) == 0 && !r.closed && ctx.Err() == nil {
		r.cond.Wait()
	}
	if r.closed || ctx.Err() != nil {
		return "", false
	}
	id := r.queue[0]
	r.queue[0] = ""
	r.queue = r.queue[1:]
	if len(r.queue) == 0 {
		r.queue = nil
	}
	delete(r.pending, id)
	r.inFlight[id] = true
	return id, true
}

func (r *Reconciler) endWork(id domain.CapsuleID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.inFlight, id)
	if r.requeue[id] {
		delete(r.requeue, id)
		if !r.closed {
			if _, exists := r.pending[id]; !exists {
				r.pending[id] = struct{}{}
				r.queue = append(r.queue, id)
				r.cond.Signal()
			}
		}
	}
}

// Start runs the bounded reconcile worker pool as the system principal: each
// CapsuleID remains strictly single-writer via inFlight serialization while
// distinct Capsules reconcile concurrently.
func (r *Reconciler) Start(ctx context.Context) {
	ctx = principal.WithSystem(ctx)
	go func() {
		select {
		case <-ctx.Done():
			r.mu.Lock()
			r.cond.Broadcast()
			r.mu.Unlock()
		case <-r.done:
		}
	}()
	count := r.workers
	if count <= 0 {
		count = 1
	}
	for i := 0; i < count; i++ {
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			for {
				id, ok := r.dequeue(ctx)
				if !ok {
					return
				}
				r.process(ctx, id)
				r.endWork(id)
			}
		}()
	}
}

func (r *Reconciler) Recover(ctx context.Context) error {
	ctx = principal.WithSystem(ctx)
	var capsules []domain.Capsule
	if err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		capsules, err = reader.ListRecoverableCapsules(ctx)
		return err
	}); err != nil {
		return err
	}
	for _, capsule := range capsules {
		if skip, err := r.heldForSpawnApproval(ctx, capsule); err != nil {
			return err
		} else if skip {
			continue
		}
		if err := r.Enqueue(ctx, capsule.ID); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.done)
		r.cond.Broadcast()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *Reconciler) process(ctx context.Context, id domain.CapsuleID) {
	ctx, span := otel.Tracer("github.com/OrlojHQ/meridian").Start(ctx, "capsule.reconcile")
	defer span.End()
	started := time.Now()
	var err error
	defer func() {
		if r.observer != nil {
			r.observer.ObserveReconcile(time.Since(started), operationResult(err))
		}
	}()
	for attempt := 0; attempt < r.maxRetries; attempt++ {
		err = r.reconcile(ctx, id)
		if err == nil || errors.Is(err, domain.ErrNotFound) {
			return
		}
		if errors.Is(err, errProjectSetup) || errors.Is(err, domain.ErrStartTimeout) ||
			errors.Is(err, domain.ErrRepositoryAccess) {
			break
		}
		var unmet *isolationUnmet
		if errors.As(err, &unmet) {
			break
		}
		var startup *domain.StartupFailure
		if errors.As(err, &startup) {
			break
		}
		var restart *restartFailure
		if errors.As(err, &restart) {
			break
		}
		var gone *runtimeGoneFailure
		if errors.As(err, &gone) {
			break
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case <-r.done:
			return
		default:
		}
		if errors.Is(err, context.Canceled) {
			if current, getErr := r.getCapsule(ctx, id); getErr == nil &&
				current.DesiredState == domain.IntentDeleted {
				return
			}
		}
		if r.observer != nil {
			r.observer.Retry("reconcile")
		}
		timer := time.NewTimer(r.retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.done:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	_ = r.recordFailure(ctx, id, err)
}

func (r *Reconciler) heldForSpawnApproval(ctx context.Context, capsule domain.Capsule) (bool, error) {
	if capsule.LinkID == "" || capsule.ProviderResourceID != "" {
		return false, nil
	}
	var link domain.ThreadLink
	err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		link, err = reader.GetThreadLink(ctx, capsule.LinkID)
		return err
	})
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return link.State != domain.LinkActive, nil
}

func (r *Reconciler) reconcile(ctx context.Context, id domain.CapsuleID) error {
	capsule, err := r.getCapsule(ctx, id)
	if err != nil {
		return err
	}
	if skip, err := r.heldForSpawnApproval(ctx, capsule); err != nil {
		return err
	} else if skip {
		return nil
	}
	if r.sessionReady != nil {
		switch capsule.State {
		case domain.CapsuleReady, domain.CapsuleFailed, domain.CapsuleSealed, domain.CapsuleDeleted:
			if err := r.sessionReady(ctx, capsule); err != nil {
				return err
			}
		}
	}
	if r.launcherReady != nil && capsule.State == domain.CapsuleReady {
		if err := r.launcherReady(ctx, capsule); err != nil {
			return err
		}
	}
	if capsule.State.Terminal() {
		if capsule.State == domain.CapsuleSealed && capsule.DesiredState == domain.IntentDeleted {
			return r.reconcileDelete(ctx, capsule)
		}
		return nil
	}
	if capsule.State == domain.CapsuleReady &&
		(capsule.Maintenance == "capture" || capsule.Maintenance == "seal" ||
			capsule.Maintenance == maintenanceServiceReset) {
		previous := capsule.ResourceVersion
		capsule.Maintenance = ""
		capsule.UpdatedAt = r.clock.Now().UTC()
		capsule.ResourceVersion++
		return r.saveCapsule(ctx, capsule, previous, "capsule.maintenance_recovered")
	}
	if capsule.Maintenance == "upgrading" {
		// An image upgrade owns the runtime until it ends, and enqueues the
		// Capsule then (ADR 0064). Starting a runtime it stopped would put a
		// second capsuled on the Capsule's volumes; a daemon restart settles
		// an interrupted upgrade before the reconciler recovers Capsules.
		return nil
	}
	if capsule.DesiredState == domain.IntentDeleted {
		return r.reconcileDelete(ctx, capsule)
	}
	if capsule.State == domain.CapsuleCreating || capsule.State == domain.CapsulePreparing {
		var cancel context.CancelFunc
		ctx, cancel = r.preparationContext(ctx, capsule.ID)
		defer cancel()
	}
	var (
		resource    ports.ProviderResource
		hasResource bool
	)
	if capsule.ProviderResourceID == "" {
		if err := r.removeReplacedRuntime(ctx, capsule); err != nil {
			return err
		}
		var project domain.Project
		if err := r.store.View(ctx, func(reader ports.Reader) error {
			var err error
			project, err = reader.GetProject(ctx, capsule.ProjectID)
			return err
		}); err != nil {
			return err
		}
		_, staged := r.provider.(ports.WorkspacePreparer)
		preCloneResolve := false
		var spec domain.Preparation
		if staged && capsule.OriginMomentID == "" {
			var err error
			spec, err = r.preparationSpec(ctx, capsule, project)
			if err != nil {
				return err
			}
			project.RepositoryURL, project.ImageReference, project.GitSecretName = spec.RepositoryURL, spec.ImageReference, spec.GitSecretName
			capsule.ImageReference = spec.ImageReference
			project.Setup = nil // Checkout first; setup runs after exact identity and cache lookup.
			if _, canResolve := r.provider.(ports.PreClonePreparationResolver); canResolve &&
				!spec.ReuseDisabled && spec.RepositoryURL != "" && r.setupCacheEnabled(ctx) {
				var hasCache bool
				cutoff := r.clock.Now().Add(-72 * time.Hour)
				if err := r.store.View(ctx, func(reader ports.Reader) error {
					var err error
					hasCache, err = reader.HasValidSetupMomentCache(ctx, capsule.ProjectID, cutoff)
					return err
				}); err == nil && hasCache {
					preCloneResolve = true
				}
			}
		}
		createRequest := r.startupRequest(ctx, capsule.ID, ports.CreateCapsuleRequest{
			CapsuleID:      capsule.ID,
			RepositoryURL:  project.RepositoryURL,
			Setup:          append([]string(nil), project.Setup...),
			ImageReference: capsule.WorkspaceImage(project),
		})
		if launches, svcEnv, excludedPorts, svcErr := r.loadCapsuleServiceLaunches(ctx, capsule.ID); svcErr != nil {
			return svcErr
		} else if len(launches) > 0 {
			createRequest.Services = launches
			createRequest.ServiceEnv = svcEnv
			createRequest.ExcludedPreviewPorts = excludedPorts
		}
		if preCloneResolve {
			// Skip Pass 1 git clone: resolve remote HEAD inside the Capsule
			// and restore directly from the setup cache on hit (ADR 0019).
			createRequest.RepositoryURL = ""
			createRequest.Setup = nil
			createRequest.Restore = true
			spec.Stage = "resolve"
			if err := r.savePreparation(ctx, spec); err != nil {
				return err
			}
		} else {
			if staged && capsule.OriginMomentID == "" && spec.Stage == "resolve" {
				spec.Stage = "checkout"
				if err := r.savePreparation(ctx, spec); err != nil {
					return err
				}
			}
			credential, err := openCloneCredential(ctx, r.store, r.secretKey, project.OwnerUserID, project.RepositoryURL, project.GitSecretName, r.installationClone)
			if err != nil {
				return fmt.Errorf("resolve project Git secret: %w", err)
			}
			createRequest.GitCredential = credential
			if credential == nil && !createRequest.Restore && createRequest.RepositoryURL != "" {
				if err := r.denyInaccessibleGitHub(ctx, createRequest.RepositoryURL); err != nil {
					return err
				}
			}
		}
		if capsule.OriginMomentID != "" {
			var origin domain.Moment
			if err := r.store.View(ctx, func(reader ports.Reader) error {
				var err error
				origin, err = reader.GetMoment(ctx, capsule.OriginMomentID)
				return err
			}); err != nil {
				return err
			}
			if origin.ProjectID != capsule.ProjectID {
				return fmt.Errorf("%w: origin Moment project mismatch", domain.ErrInvalid)
			}
			createRequest.RepositoryURL = ""
			createRequest.Setup = nil
			createRequest.ImageReference = origin.ImageDigest
			createRequest.Restore = true
		}
		started := time.Now()
		resource, err = r.createBehindIsolation(ctx, capsule, createRequest)
		if createRequest.GitCredential != nil {
			createRequest.GitCredential.Username = ""
			createRequest.GitCredential.Password = ""
			createRequest.GitCredential = nil
		}
		r.observeProvider("create", started, err)
		if err != nil {
			if len(createRequest.Services) > 0 {
				r.markAllCapsuleServices(ctx, capsule.ID, domain.CapsuleServiceFailed, err.Error())
			}
			return err
		}
		if len(createRequest.Services) > 0 {
			r.markAllCapsuleServices(ctx, capsule.ID, domain.CapsuleServiceReady, "")
		}
		capsule.ProviderResourceID = resource.ID
		if capsule.State != domain.CapsulePreparing {
			if err := capsule.Transition(domain.CapsulePreparing, r.clock.Now()); err != nil {
				return err
			}
		} else {
			capsule.ResourceVersion++
			capsule.UpdatedAt = r.clock.Now().UTC()
		}
		if err := r.saveCapsule(ctx, capsule, capsule.ResourceVersion-1, "capsule.preparing"); err != nil {
			return err
		}
		// Collapse Pass 1 -> Pass 2 -> Pass 3 in the same reconcile turn when
		// the newly created resource is already Ready and intent is unchanged.
		if resource.State != ports.ProviderReady {
			return r.Enqueue(ctx, id)
		}
		current, getErr := r.getCapsule(ctx, id)
		if getErr != nil {
			return getErr
		}
		capsule = current
		if capsule.DesiredState != domain.IntentReady || capsule.State.Terminal() || capsule.Maintenance == "upgrading" {
			return r.Enqueue(ctx, id)
		}
		// Reuse resource directly when Create returned its image identity
		// (Docker and AgentSandbox always do); otherwise fetch once via Get.
		if !staged || resource.ImageDigest != "" {
			hasResource = true
		}
	}

	if !hasResource {
		started := time.Now()
		resource, err = r.provider.Get(ctx, capsule.ProviderResourceID)
		r.observeProvider("get", started, err)
		if err != nil {
			if isProviderResourceGone(err) {
				return r.handleRuntimeGone(ctx, capsule)
			}
			return err
		}
	}
	if resource.State == ports.ProviderDeleted {
		return r.handleRuntimeGone(ctx, capsule)
	}
	switch capsule.DesiredState {
	case domain.IntentReady:
		if resource.State == ports.ProviderStopped {
			return r.restartStopped(ctx, capsule, resource)
		}
		if resource.State == ports.ProviderPaused {
			started := time.Now()
			resource, err = r.provider.Resume(ctx, resource.ID)
			r.observeProvider("resume", started, err)
			if err != nil {
				if isProviderResourceGone(err) {
					return r.handleRuntimeGone(ctx, capsule)
				}
				return err
			}
			if resource.State == ports.ProviderDeleted {
				return r.handleRuntimeGone(ctx, capsule)
			}
		}
		// Companion services stop with a pause. Start them again while the
		// Capsule is coming back: on the Resume itself, and on a retry after
		// a Resume whose runtime came back but whose services did not.
		if resource.State == ports.ProviderReady && capsule.State != domain.CapsuleReady {
			needStart, err := r.capsuleServicesNeedStart(ctx, capsule.ID)
			if err != nil {
				return err
			}
			if needStart {
				if err := r.startCapsuleServicesOnResume(ctx, capsule.ID, resource.ID); err != nil {
					return err
				}
			}
		}
		if resource.State == ports.ProviderPreparing && capsule.State == domain.CapsuleReady {
			// A provider whose control plane restarts runtimes itself
			// (agent-sandbox) reports a Ready Capsule's runtime as not ready
			// while it comes back. The workspace is intact, so the Capsule
			// stays Ready; Runs the restart lost fail when they are checked.
			return nil
		}
		if resource.State != ports.ProviderReady {
			return fmt.Errorf("provider resource %s is %s", resource.ID, resource.State)
		}
		if capsule.OriginMomentID != "" && !capsule.RestoreComplete {
			restored, err := r.reconcileRestore(ctx, capsule)
			if err != nil {
				if errors.Is(err, domain.ErrRuntimeDeleted) {
					return r.handleRuntimeGone(ctx, capsule)
				}
				return err
			}
			capsule = restored
		}
		if capsule.State != domain.CapsuleReady {
			if requeue, err := r.completePreparation(ctx, capsule, resource); err != nil {
				if errors.Is(err, domain.ErrRuntimeDeleted) {
					return r.handleRuntimeGone(ctx, capsule)
				}
				return err
			} else if requeue {
				return r.Enqueue(ctx, id)
			}
			previous := capsule.ResourceVersion
			if err := capsule.Transition(domain.CapsuleReady, r.clock.Now()); err != nil {
				return err
			}
			return r.saveCapsule(ctx, capsule, previous, "capsule.ready")
		}
	case domain.IntentPaused:
		capabilities, err := r.provider.Capabilities(ctx)
		if err != nil {
			return err
		}
		if !capabilities.Pause {
			return domain.ErrUnsupported
		}
		// A stopped runtime runs nothing and keeps its workspace, which is
		// all Paused promises; resuming starts it again.
		if resource.State != ports.ProviderPaused && resource.State != ports.ProviderStopped {
			started := time.Now()
			resource, err = r.provider.Pause(ctx, resource.ID)
			r.observeProvider("pause", started, err)
			if err != nil {
				if isProviderResourceGone(err) {
					return r.handleRuntimeGone(ctx, capsule)
				}
				return err
			}
			if resource.State == ports.ProviderDeleted {
				return r.handleRuntimeGone(ctx, capsule)
			}
		}
		if resource.State != ports.ProviderPaused && resource.State != ports.ProviderStopped {
			return fmt.Errorf("provider resource %s did not pause", resource.ID)
		}
		if err := stopCapsuleServices(ctx, r.serviceRuntime, r.store, r.clock, capsule.ID, resource.ID); err != nil {
			return fmt.Errorf("stop companion services: %w", err)
		}
		if capsule.State != domain.CapsulePaused {
			previous := capsule.ResourceVersion
			if err := capsule.Transition(domain.CapsulePaused, r.clock.Now()); err != nil {
				return err
			}
			return r.saveCapsule(ctx, capsule, previous, "capsule.paused")
		}
	}
	return nil
}

// runtimeGoneFailure ends reconcile retries when a non-deleted Capsule's
// underlying provider resource expired or was removed outside Meridian. It
// deliberately does not unwrap to domain.ErrNotFound so process records the
// Capsule failure instead of treating the Capsule itself as deleted.
type runtimeGoneFailure struct {
	message string
	// resourceID is the provider resource the reconcile found gone. A
	// failure is recorded only while the Capsule still names it, so a
	// reconcile that started before Start fresh cannot fail the new runtime.
	resourceID string
}

func (e *runtimeGoneFailure) Error() string { return e.message }

func isProviderResourceGone(err error) bool {
	return errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrRuntimeDeleted)
}

func (r *Reconciler) providerIdleTTL() time.Duration {
	if lifetime, ok := r.provider.(ports.RuntimeLifetime); ok {
		return lifetime.IdleTTL()
	}
	return 0
}

func (r *Reconciler) handleRuntimeGone(ctx context.Context, capsule domain.Capsule) error {
	if r.runtimeGone != nil {
		if err := r.runtimeGone(ctx, capsule); err != nil {
			return err
		}
	}
	return &runtimeGoneFailure{
		message:    domain.RuntimeGoneMessage(r.providerIdleTTL()),
		resourceID: capsule.ProviderResourceID,
	}
}

// restartFailure ends reconcile retries for a stopped runtime that could not be
// started again or keeps stopping. Its message becomes the Capsule failure.
type restartFailure struct {
	message string
	cause   error
}

func (e *restartFailure) Error() string { return e.message }
func (e *restartFailure) Unwrap() error { return e.cause }

// restartStopped starts a stopped runtime of a Capsule that should be Ready,
// such as a container stopped by an engine restart (ADR 0044). Runs the stop
// lost fail first. Restarts are bounded: a runtime that keeps stopping, or
// that cannot start, fails the Capsule instead of being restarted forever.
func (r *Reconciler) restartStopped(
	ctx context.Context,
	capsule domain.Capsule,
	resource ports.ProviderResource,
) error {
	reason := resource.Reason
	if reason == "" {
		reason = "no exit status"
	}
	if !r.reserveRestart(capsule.ID) {
		return &restartFailure{message: fmt.Sprintf(
			"Capsule runtime keeps stopping (%s); it was restarted %d times within %d minutes",
			reason, r.restartLimit, int(r.restartWindow.Minutes()),
		)}
	}
	if r.runtimeStopped != nil {
		if err := r.runtimeStopped(ctx, capsule); err != nil {
			return err
		}
	}
	started := time.Now()
	restarted, err := r.provider.Resume(ctx, resource.ID)
	r.observeProvider("restart", started, err)
	if err != nil && ctx.Err() != nil {
		return err
	}
	if err != nil {
		if isProviderResourceGone(err) {
			return r.handleRuntimeGone(ctx, capsule)
		}
		return &restartFailure{message: "Capsule runtime could not be started again: " + err.Error(), cause: err}
	}
	if restarted.State == ports.ProviderDeleted {
		return r.handleRuntimeGone(ctx, capsule)
	}
	if restarted.State != ports.ProviderReady {
		return &restartFailure{message: fmt.Sprintf(
			"Capsule runtime is %s after being started again", restarted.State,
		)}
	}
	if err := r.startCapsuleServicesOnResume(ctx, capsule.ID, restarted.ID); err != nil {
		return &restartFailure{message: "Capsule companion services could not be started again: " + err.Error(), cause: err}
	}
	previous := capsule.ResourceVersion
	capsule.UpdatedAt = r.clock.Now().UTC()
	capsule.ResourceVersion++
	if err := r.saveCapsule(ctx, capsule, previous, "capsule.runtime_restarted"); err != nil {
		return err
	}
	return r.Enqueue(ctx, capsule.ID)
}

// reserveRestart records one restart of a Capsule's runtime unless the
// runtime already used its restarts within the window. Counts live in memory:
// a daemon restart grants a fresh budget, which stays bounded per run.
func (r *Reconciler) reserveRestart(id domain.CapsuleID) bool {
	r.restartMu.Lock()
	defer r.restartMu.Unlock()
	now := r.clock.Now()
	recent := r.restarts[id][:0]
	for _, at := range r.restarts[id] {
		if now.Sub(at) < r.restartWindow {
			recent = append(recent, at)
		}
	}
	if len(recent) >= r.restartLimit {
		r.restarts[id] = recent
		return false
	}
	r.restarts[id] = append(recent, now)
	return true
}

func (r *Reconciler) forgetRestarts(id domain.CapsuleID) {
	r.restartMu.Lock()
	delete(r.restarts, id)
	r.restartMu.Unlock()
}

func (r *Reconciler) reconcileRestore(ctx context.Context, capsule domain.Capsule) (domain.Capsule, error) {
	if r.snapshotter == nil || r.artifacts == nil {
		return capsule, domain.ErrUnsupported
	}
	var moment domain.Moment
	if err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		moment, err = reader.GetMoment(ctx, capsule.OriginMomentID)
		return err
	}); err != nil {
		return capsule, err
	}
	if moment.ProjectID != capsule.ProjectID {
		return capsule, fmt.Errorf("%w: restore Moment project mismatch", domain.ErrInvalid)
	}
	var (
		archive io.ReadCloser
		size    int64
		err     error
	)
	if streaming, ok := r.artifacts.(ports.StreamingArtifactStore); ok {
		archive, size, err = streaming.OpenStreaming(ctx, moment.ArchiveSHA256)
	} else {
		archive, size, err = r.artifacts.Open(ctx, moment.ArchiveSHA256)
	}
	if err != nil {
		if r.observer != nil {
			kind := "missing"
			if errors.Is(err, domain.ErrCorrupt) {
				kind = "corrupt"
			}
			r.observer.ArtifactFailure(kind)
		}
		return capsule, err
	}
	if size != moment.ArchiveSize {
		_ = archive.Close()
		if r.observer != nil {
			r.observer.ArtifactFailure("corrupt")
		}
		return capsule, fmt.Errorf("%w: restore archive size mismatch", domain.ErrCorrupt)
	}
	started := time.Now()
	restoreErr := r.snapshotter.RestoreWorkspace(
		ctx, capsule.ProviderResourceID, moment.ArchiveSHA256, size, archive,
	)
	r.observeProvider("restore", started, restoreErr)
	closeErr := archive.Close()
	if restoreErr != nil {
		if r.observer != nil && (errors.Is(restoreErr, domain.ErrCorrupt) || errors.Is(closeErr, domain.ErrCorrupt)) {
			r.observer.ArtifactFailure("corrupt")
		}
		return capsule, restoreErr
	}
	if closeErr != nil {
		if r.observer != nil && errors.Is(closeErr, domain.ErrCorrupt) {
			r.observer.ArtifactFailure("corrupt")
		}
		return capsule, closeErr
	}
	previous := capsule.ResourceVersion
	capsule.RestoreComplete = true
	capsule.Maintenance = ""
	capsule.UpdatedAt = r.clock.Now().UTC()
	capsule.ResourceVersion++
	if err := r.saveCapsule(ctx, capsule, previous, "capsule.restore_completed"); err != nil {
		return capsule, err
	}
	return capsule, nil
}

func (r *Reconciler) reconcileDelete(ctx context.Context, capsule domain.Capsule) error {
	if capsule.State != domain.CapsuleDeleting {
		previous := capsule.ResourceVersion
		if err := capsule.Transition(domain.CapsuleDeleting, r.clock.Now()); err != nil {
			return err
		}
		if err := r.saveCapsule(ctx, capsule, previous, "capsule.deleting"); err != nil {
			return err
		}
		return r.Enqueue(ctx, capsule.ID)
	}
	// A Create that failed during setup leaves its resources running without
	// a recorded ID, so fall back to the name Create derives from the Capsule.
	resourceID := capsule.ProviderResourceID
	if resourceID == "" {
		resourceID = r.provider.ResourceID(capsule.ID)
	}
	started := time.Now()
	if err := r.provider.Delete(ctx, resourceID); err != nil {
		r.observeProvider("delete", started, err)
		if r.observer != nil {
			r.observer.Cleanup(r.providerName, operationResult(err))
		}
		return err
	}
	r.observeProvider("delete", started, nil)
	if r.observer != nil {
		r.observer.Cleanup(r.providerName, "ok")
	}
	// The provider removed the companion containers with the runtime.
	r.markAllCapsuleServices(ctx, capsule.ID, domain.CapsuleServiceStopped, "")
	if r.stopScreen != nil {
		r.stopScreen(capsule.ID)
	}
	previous := capsule.ResourceVersion
	if err := capsule.Transition(domain.CapsuleDeleted, r.clock.Now()); err != nil {
		return err
	}
	if err := r.saveCapsule(ctx, capsule, previous, "capsule.deleted"); err != nil {
		return err
	}
	r.deleteCapsuleMedia(ctx, capsule.ID)
	r.forgetRestarts(capsule.ID)
	r.settle(ctx, capsule)
	return nil
}

func (r *Reconciler) deleteCapsuleMedia(ctx context.Context, capsuleID domain.CapsuleID) {
	var digests []string
	if err := r.store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		digests, err = tx.DeleteCapsuleMediaArtifactsByCapsule(ctx, capsuleID)
		return err
	}); err != nil || len(digests) == 0 {
		return
	}
	_ = releaseUnreferencedArtifacts(ctx, r.store, r.artifacts, digests)
}

func (r *Reconciler) getCapsule(ctx context.Context, id domain.CapsuleID) (domain.Capsule, error) {
	var capsule domain.Capsule
	err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		capsule, err = reader.GetCapsule(ctx, id)
		return err
	})
	return capsule, err
}

func (r *Reconciler) saveCapsule(
	ctx context.Context,
	capsule domain.Capsule,
	expected domain.ResourceVersion,
	eventType string,
) error {
	if err := r.store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.UpdateCapsule(ctx, capsule, expected); err != nil {
			return err
		}
		if capsule.State == domain.CapsuleReady || capsule.State == domain.CapsuleDeleted {
			if err := tx.DeleteStartup(ctx, capsule.ID); err != nil {
				return err
			}
		}
		return tx.AppendEvent(ctx, domain.Event{
			ID:              domain.EventID(r.ids.NewID()),
			AggregateType:   "capsule",
			AggregateID:     string(capsule.ID),
			Type:            eventType,
			Timestamp:       r.clock.Now().UTC(),
			ResourceVersion: capsule.ResourceVersion,
		})
	}); err != nil {
		return err
	}
	if capsule.State == domain.CapsuleReady || capsule.State == domain.CapsuleDeleted {
		r.clearStartupMark(capsule.ID)
	}
	if r.revokeMCP != nil && (capsule.State == domain.CapsulePaused || capsule.State == domain.CapsuleDeleted || capsule.DesiredState == domain.IntentDeleted) {
		r.revokeMCP(capsule.ID)
	}
	if r.stopScreen != nil && (capsule.State == domain.CapsulePaused || capsule.State == domain.CapsuleSealed ||
		capsule.State == domain.CapsuleDeleted || capsule.State == domain.CapsuleFailed ||
		capsule.State == domain.CapsuleDeleting || capsule.DesiredState == domain.IntentDeleted) {
		r.stopScreen(capsule.ID)
	}
	if r.stopGitHubRefresh != nil && capsule.ProviderResourceID != "" &&
		(capsule.State == domain.CapsulePaused || capsule.State == domain.CapsuleSealed ||
			capsule.State == domain.CapsuleDeleted || capsule.State == domain.CapsuleFailed ||
			capsule.State == domain.CapsuleDeleting) {
		r.stopGitHubRefresh(capsule.ProviderResourceID)
	}
	if r.ensureGitHubRefresh != nil && capsule.State == domain.CapsuleReady {
		// Best effort: a refresh that cannot be re-armed here is re-armed
		// by the next session start or daemon start.
		_ = r.ensureGitHubRefresh(ctx, capsule)
	}
	if r.sessionReady != nil {
		if err := r.sessionReady(ctx, capsule); err != nil {
			return err
		}
	}
	if r.launcherReady != nil && capsule.State == domain.CapsuleReady {
		return r.launcherReady(ctx, capsule)
	}
	return nil
}

func (r *Reconciler) recordFailure(ctx context.Context, id domain.CapsuleID, cause error) error {
	capsule, err := r.getCapsule(ctx, id)
	if err != nil || capsule.State.Terminal() {
		return err
	}
	var gone *runtimeGoneFailure
	if errors.As(cause, &gone) {
		return r.recordRuntimeGone(ctx, capsule, gone)
	}
	if capsule.State == domain.CapsuleFailed {
		return nil
	}
	previous := capsule.ResourceVersion
	if err := capsule.Transition(domain.CapsuleFailed, r.clock.Now()); err != nil {
		return err
	}
	var pull *domain.StartupFailure
	if errors.As(cause, &pull) {
		capsule.Failure = pull.Error()
		capsule.FailureCode = pull.Code
	} else if errors.Is(cause, domain.ErrRepositoryAccess) {
		capsule.Failure = r.repositoryAccessFailure(ctx, capsule)
		capsule.FailureCode = domain.RepositoryAccess
	} else {
		capsule.Failure = domain.RedactFailureText(cause.Error())
		capsule.FailureCode = ""
	}
	r.clearStartupMark(id)
	if err := r.saveCapsule(ctx, capsule, previous, "capsule.failed"); err != nil {
		return err
	}
	if capsule.DesiredState == domain.IntentDeleted {
		r.settle(ctx, capsule)
	}
	return nil
}

// recordRuntimeGone fails a Capsule whose provider resource expired or was
// removed. A Capsule that already failed for another reason while naming the
// same resource is rewritten too: its runtime is gone, so Start fresh is the
// only recovery left. A Capsule that no longer names the resource was started
// fresh after this reconcile began, and is left alone.
func (r *Reconciler) recordRuntimeGone(
	ctx context.Context, capsule domain.Capsule, gone *runtimeGoneFailure,
) error {
	if gone.resourceID == "" || capsule.ProviderResourceID != gone.resourceID || capsule.IsRuntimeGone() {
		return nil
	}
	previous := capsule.ResourceVersion
	if capsule.State == domain.CapsuleFailed {
		capsule.ResourceVersion++
		capsule.UpdatedAt = r.clock.Now().UTC()
	} else if err := capsule.Transition(domain.CapsuleFailed, r.clock.Now()); err != nil {
		return err
	}
	capsule.Failure = gone.Error()
	capsule.FailureCode = domain.RuntimeGone
	r.clearStartupMark(capsule.ID)
	if err := r.saveCapsule(ctx, capsule, previous, "capsule.failed"); err != nil {
		return err
	}
	if capsule.DesiredState == domain.IntentDeleted {
		r.settle(ctx, capsule)
	}
	return nil
}

func (r *Reconciler) settle(ctx context.Context, capsule domain.Capsule) {
	if r.onSettled != nil {
		r.onSettled(ctx, capsule)
	}
}

func (r *Reconciler) observeProvider(operation string, started time.Time, err error) {
	if r.observer != nil {
		r.observer.ProviderOperation(r.providerName, operation, operationResult(err), time.Since(started))
	}
}

func operationResult(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	default:
		return "error"
	}
}
