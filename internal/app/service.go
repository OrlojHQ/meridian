// Package app implements Meridian use cases using only domain and port types.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/githubapp"
	"github.com/OrlojHQ/meridian/internal/githubci"
	"github.com/OrlojHQ/meridian/internal/localrepo"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/providergateway"
	"github.com/OrlojHQ/meridian/internal/screengateway"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

const defaultPageSize = 50

// requirePrincipal fails closed when ctx carries no principal (ADR 0046).
// Every exported Service method that takes a context calls it first, so a
// caller that skipped authentication reaches no state. The error is
// content-free: it names no object, caller, or credential.
func requirePrincipal(ctx context.Context) error {
	_, err := principal.Require(ctx)
	return err
}

// startedBy reports whether ctx's caller is the user that began a sign-in
// ceremony. Another user's ceremony reads as not found (ADR 0046).
func startedBy(ctx context.Context, starter principal.Principal) bool {
	caller, ok := principal.From(ctx)
	return ok && caller.Kind() == principal.KindUser && starter.Kind() == principal.KindUser &&
		caller.UserID() == starter.UserID()
}

// requireSystem fails closed unless ctx carries the system principal. It
// guards the Service methods only daemon-internal work calls: startup
// recovery, refresh, coordination, cleanup sweeps, and reconciler callbacks
// (ADR 0046). A user or Capsule reaching one is a server bug.
func requireSystem(ctx context.Context) error {
	caller, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	if caller.Kind() != principal.KindSystem {
		return principal.ErrMissing
	}
	return nil
}

// capsulePrincipal is capsule acting under its owner's authority.
func capsulePrincipal(capsule domain.Capsule) (principal.Principal, bool) {
	return principal.Capsule(capsule.OwnerUserID, capsule.ID)
}

// ownerOf is the user a root object (Project, secret, provider connection,
// harness setup) created by this call belongs to. Only a user creates one.
// The system and break-glass principals own nothing, and no gateway lease or
// Coordination Grant lets a Capsule create a root object (ADR 0046). Child
// rows take their parent's owner in the store instead.
func ownerOf(ctx context.Context) (domain.UserID, error) {
	caller, err := principal.Require(ctx)
	if err != nil {
		return "", err
	}
	if caller.Kind() != principal.KindUser || caller.UserID() == "" {
		return "", principal.ErrMissing
	}
	return caller.UserID(), nil
}

type Service struct {
	gateway      *providergateway.Gateway
	chatgpt      *chatGPTState
	grok         *grokState
	cursor       *cursorState
	antigravity  *antigravityState
	gatewayURL   string
	privateHTTP  bool
	gatewayTrust func() (string, error)

	gitGateway            GitGateway
	gitGatewayURL         string
	gitGatewayTrust       func() (string, error)
	mcpGateway            *mcpgateway.Gateway
	mcpRuntime            ports.MCPRuntime
	mcpURL                string
	mcpTrust              func() (string, error)
	serviceRuntime        ports.ServiceRuntime
	maxCapsuleServices    int
	screenManager         *screengateway.Manager
	deliveryPushInCapsule bool
	store                 ports.Store
	clock                 ports.Clock
	ids                   ports.IDSource
	queue                 ports.ReconcileQueue
	runtime               ports.CapsuleRuntime
	lifetime              ports.RuntimeLifetime
	preview               ports.PreviewRuntime
	snapshotter           ports.WorkspaceSnapshotter
	browser               ports.WorkspaceBrowser
	delivery              ports.DeliveryRuntime
	github                GitHubClient
	artifacts             ports.ArtifactStore
	observer              ports.Observer
	providerName          string
	isolation             domain.IsolationClass
	structured            ports.StructuredRuntime
	profiles              ports.HarnessProfileRuntime
	harnessPacks          []domain.HarnessPack
	transcriptKey         transcriptKey
	secretKey             *secrets.InstallationKey
	runSync               [64]sync.Mutex
	threadSync            [64]sync.Mutex
	deliverySync          [64]sync.Mutex
	threadHubOnce         sync.Once
	threadHub             *threadHub
	attentionMu           sync.Mutex
	attention             map[domain.ThreadID]cachedThreadAttention
	sessionLeasesMu       sync.Mutex
	sessionLeases         map[domain.RunID]sessionLease
	sessionCapsMu         sync.Mutex
	sessionCaps           map[domain.RunID]sessionCapabilities
	modelsMu              sync.Mutex
	models                map[domain.ThreadID]ThreadModelSummary
	modelSets             map[domain.ThreadID]cachedModelSet
	modelFingerprints     map[domain.ThreadID]string // dedupes lead mailbox refreshes
	sessionState          sessionStateIndex
	activityMu            sync.Mutex
	activityTouched       map[domain.CapsuleID]capsuleActivityTouch
	childGitMu            sync.Mutex
	childGitRefresh       map[domain.ThreadLinkID]childGitStamp
	contextMu             sync.Mutex
	contextUsage          map[domain.ThreadID]threadContextEntry
	endpointReasoningMu   sync.Mutex
	endpointReasoning     map[string]endpointReasoningCache
	coordination          ports.CoordinationRuntime
	// notesDirty holds Capsules whose Thread's note proposals changed, so
	// their mailbox's whoami is refreshed after the change commits.
	notesMu      sync.Mutex
	notesDirty   map[domain.CapsuleID]struct{}
	notesSweptAt time.Time
	coordMaxLive int
	coordMu      sync.Mutex
	coordPollers map[domain.CapsuleID]context.CancelFunc
	coordPushed  map[domain.ThreadID]string
	coordStopped map[domain.ThreadLinkID]bool
	// coordRemoving holds subagents the operator removed whose session was
	// still stopping; the coordination tick deletes their Capsule once it
	// has. A restart forgets it, and the cancelled link is paused instead.
	coordRemoving map[domain.ThreadLinkID]bool
	// coordConfigLocks serialize building and pushing one mailbox's config,
	// striped by provider resource so the set stays bounded.
	coordConfigLocks [coordConfigStripes]sync.Mutex

	// Image upgrades (ADR 0064).
	imageUpgrader  ports.ImageUpgrader
	imagePrepuller ports.ImagePrepuller
	upgradeMu      sync.Mutex
	upgradeScanMu  sync.Mutex
	upgrading      map[domain.CapsuleID]chan struct{}
	upgradeRebase  map[domain.CapsuleID]threadRebase
	// resumeFailed holds Runs whose harness reported it could not resume
	// its session, until the session's end is synced.
	resumeFailed map[domain.RunID]struct{}
	// resumeAttempts holds Runs whose start sent KindResume, until the
	// session is running or a missing runtime session falls back to a
	// fresh one. A fresh start is not recorded, so that fallback happens
	// once.
	resumeAttempts map[domain.RunID]struct{}
	// structuredStarts tracks StartStructured calls in this process. The
	// generation changes when a call begins or ends so a status read can
	// tell that the session may have been registered during the read.
	// Entries are kept after the call returns; a restart drops them with
	// the process.
	structuredStartMu sync.Mutex
	structuredStarts  map[domain.RunID]structuredStartTrack
	// upgradeRecovered holds sessions interrupted upgrades stopped, for
	// ResumeThreadsAfterUpgradeRecovery.
	upgradeRecovered map[domain.CapsuleID]domain.ThreadID
	upgradeHook      func(string) // stops GitHub refresh for upgraded resource
	checks           ports.CheckRuntime
	checkDebounce    time.Duration
	checkDebounceOn  bool
	checkMu          sync.Mutex
	checkCancel      map[domain.CheckRunID]context.CancelFunc
	checkOwners      map[domain.CheckRunID]domain.CapsuleID
	checkWake        chan struct{}
	remoteCI         githubci.Reader
	ciImmediate      bool
	ciWake           chan struct{}
	routineWake      chan struct{}
	routineMaxLive   int
	claudeMu         sync.Mutex
	claudeRefresh    sync.Mutex
	claudePending    map[string]*claudeCeremony
	claudeByState    map[string]string
	claudeTokenURL   string

	mcpOAuthMu        sync.Mutex
	mcpOAuth          map[string]*mcpOAuthCeremony
	mcpOAuthByState   map[string]string
	mcpOAuthPublicURL string
	mcpRefreshMu      sync.Mutex
	mcpRefresh        map[domain.MCPServerID]*sync.Mutex

	githubOAuthClientID string
	githubHost          GitHubHost
	githubOAuth         GitHubOAuth
	githubMu            sync.Mutex
	githubDevices       map[domain.UserID]*githubDeviceCeremony

	githubAppMu        sync.Mutex
	githubAppPublicURL string
	githubAppAPI       *githubapp.Client
	githubAppCtx       context.Context
	githubAppSetups    map[string]githubAppPending
	githubAppCache     map[string]githubCoverageHit
	githubTokenCache   map[string]cachedGitHubToken
	githubRefresh      map[string]githubRefreshSlot
	githubRefreshGen   uint64
	githubRefreshLog   *log.Logger
	githubAccessIssues map[domain.CapsuleID]githubAccessIssue
	githubPush         githubTokenPusher
}

func (s *Service) ConfigureSecrets(key *secrets.InstallationKey) {
	s.secretKey = key
}

// ConfigureChecks attaches the Capsule supervisor that runs Project checks.
func (s *Service) ConfigureChecks(runtime ports.CheckRuntime) {
	s.checks = runtime
}

// ConfigureRuntimeLifetime attaches a provider whose runtimes expire after an
// idle lifetime (such as Kubernetes Agent Sandbox), so activity and active
// Runs extend the runtime deadline and Capsule reads expose expiresAt.
func (s *Service) ConfigureRuntimeLifetime(lifetime ports.RuntimeLifetime) {
	s.lifetime = lifetime
}

func (s *Service) providerIdleTTL() time.Duration {
	if s.lifetime == nil {
		return 0
	}
	return s.lifetime.IdleTTL()
}

func (s *Service) extendRuntimeLifetime(ctx context.Context, capsuleID domain.CapsuleID, resourceID string) {
	if s.lifetime == nil || resourceID == "" {
		return
	}
	err := s.lifetime.ExtendLifetime(ctx, resourceID)
	if errors.Is(err, domain.ErrRuntimeDeleted) && s.queue != nil && capsuleID != "" {
		_ = s.queue.Enqueue(ctx, capsuleID)
	}
}

func (s *Service) attachCapsuleExpiry(capsule *domain.Capsule) {
	if s.lifetime == nil || capsule == nil || capsule.ProviderResourceID == "" {
		return
	}
	if capsule.State != domain.CapsuleReady && capsule.State != domain.CapsulePaused {
		return
	}
	ttl := s.lifetime.IdleTTL()
	if ttl <= 0 {
		return
	}
	if expiresAt, ok := s.lifetime.RuntimeExpiresAt(capsule.ProviderResourceID); ok && !expiresAt.IsZero() {
		capsule.ExpiresAt = expiresAt.UTC()
		return
	}
	base := capsule.LastActivityAt
	if base.IsZero() {
		base = capsule.UpdatedAt
	}
	if base.IsZero() {
		base = capsule.CreatedAt
	}
	if !base.IsZero() {
		capsule.ExpiresAt = base.UTC().Add(ttl)
	}
}

// SetCheckDebounce overrides how long an idle turn waits before checks run.
// Zero runs on the next tick. Tests use it; the daemon keeps the default.
func (s *Service) SetCheckDebounce(wait time.Duration) {
	s.checkDebounce = wait
	s.checkDebounceOn = true
}

// ConfigureGitHub sets the device-flow client id and the ways a login can be
// read. The client id is public. An empty id disables the device flow; host
// gh and an explicit token can still connect. host may be nil in tests.
func (s *Service) ConfigureGitHub(clientID string, host GitHubHost, oauth GitHubOAuth) {
	s.githubOAuthClientID = strings.TrimSpace(clientID)
	s.githubHost = host
	s.githubOAuth = oauth
	s.githubDevices = map[domain.UserID]*githubDeviceCeremony{}
}

type transcriptKey interface {
	NewDEK() ([]byte, error)
	WrapDEK(domain.ThreadID, []byte) ([]byte, error)
	UnwrapDEK(domain.ThreadID, string, uint32, []byte) ([]byte, error)
	Matches(string, uint32) bool
	Metadata() (string, uint32)
	// Notes keys use the same KEK with their own wrap binding (ADR 0060).
	WrapNotesDEK(transcripts.NoteKeyScope, []byte) ([]byte, error)
	UnwrapNotesDEK(transcripts.NoteKeyScope, string, uint32, []byte) ([]byte, error)
}

func (s *Service) ConfigureObserver(observer ports.Observer, providerName string) {
	s.observer = observer
	s.providerName = providerName
}

func (s *Service) ConfigurePreview(preview ports.PreviewRuntime) {
	s.preview = preview
}

func (s *Service) ConfigureBrowse(browser ports.WorkspaceBrowser) {
	s.browser = browser
}

func (s *Service) ConfigureDelivery(runtime ports.DeliveryRuntime, github GitHubClient) {
	s.delivery = runtime
	s.github = github
}

func (s *Service) ConfigureThreads(runtime ports.StructuredRuntime, key transcriptKey) {
	s.structured = runtime
	s.profiles = runtime
	s.transcriptKey = key
}

func (s *Service) ConfigureHarnessProfiles(runtime ports.HarnessProfileRuntime) {
	s.profiles = runtime
}

// ConfigureHarnessPacks sets the installation harness catalog, whose declared
// interaction modes let Project Thread spawn and createThread-with-Start
// refuse a native-only pack before provisioning.
func (s *Service) ConfigureHarnessPacks(packs []domain.HarnessPack) {
	s.harnessPacks = append([]domain.HarnessPack(nil), packs...)
}

// ConfigureIsolation records the isolation class the provider verified (ADR
// 0050). The daemon sets it once from Capabilities, after its own
// installation-wide floor check refused to start on a weaker provider.
func (s *Service) ConfigureIsolation(class domain.IsolationClass) {
	s.isolation = class
}

func (s *Service) ConfigureTemporal(
	snapshotter ports.WorkspaceSnapshotter,
	artifacts ports.ArtifactStore,
) {
	s.snapshotter = snapshotter
	s.artifacts = artifacts
}

// ConfigureArtifacts gives the service the CAS store without snapshots, so
// Browser Screen proof-of-work media works on every provider (ADR 0078).
func (s *Service) ConfigureArtifacts(artifacts ports.ArtifactStore) { s.artifacts = artifacts }

func NewService(
	store ports.Store,
	clock ports.Clock,
	ids ports.IDSource,
	queue ports.ReconcileQueue,
	runtime ...ports.CapsuleRuntime,
) *Service {
	service := &Service{
		store: newScopedStore(store, clock), clock: clock, ids: ids, queue: queue,
		attention:    make(map[domain.ThreadID]cachedThreadAttention),
		models:       make(map[domain.ThreadID]ThreadModelSummary),
		contextUsage: make(map[domain.ThreadID]threadContextEntry),
		checkCancel:  make(map[domain.CheckRunID]context.CancelFunc),
		checkOwners:  make(map[domain.CheckRunID]domain.CapsuleID),
		checkWake:    make(chan struct{}, 1),
		ciWake:       make(chan struct{}, 1),
		routineWake:  make(chan struct{}, 1),
	}
	if len(runtime) > 0 {
		service.runtime = runtime[0]
	}
	return service
}

type ProjectPage struct {
	Items      []domain.Project
	NextOffset int
}

type CapsulePage struct {
	Items      []domain.Capsule
	NextOffset int
}

func normalizePage(offset, limit int) ports.Page {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 100 {
		limit = defaultPageSize
	}
	return ports.Page{Offset: offset, Limit: limit}
}

func requireName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return "", fmt.Errorf("%w: name must be between 1 and 128 characters", domain.ErrInvalid)
	}
	return name, nil
}

func requireIdempotency(key string) error {
	if key == "" || len(key) > 200 {
		return fmt.Errorf("%w: Idempotency-Key must be between 1 and 200 characters", domain.ErrInvalid)
	}
	return nil
}

type ProjectConfiguration struct {
	RepositoryURL       string
	Setup               []string
	ImageReference      string
	HarnessImages       []domain.HarnessImage
	GitSecretName       string
	HarnessSecretNames  []string
	GitPushSecretName   string
	GitHubAPISecretName string
	CommitAuthorName    string
	CommitAuthorEmail   string
	DefaultBaseBranch   string
	// RequiredIsolation is the minimum isolation class every Capsule in the
	// Project must run behind (ADR 0050). It is set at creation and never
	// updated.
	RequiredIsolation domain.IsolationClass
}

func (s *Service) CreateProject(ctx context.Context, name, idempotencyKey string) (domain.Project, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Project{}, err
	}
	return s.CreateProjectConfigured(ctx, name, ProjectConfiguration{}, idempotencyKey)
}

func (s *Service) CreateProjectConfigured(
	ctx context.Context,
	name string,
	config ProjectConfiguration,
	idempotencyKey string,
) (domain.Project, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Project{}, err
	}
	name, err := requireName(name)
	if err != nil {
		return domain.Project{}, err
	}
	// Same rewrite the TUI and CLI use: owner/repo and GitHub SSH become HTTPS
	// before validation, so a private clone can use a git_https secret.
	config.RepositoryURL, err = localrepo.Normalize(config.RepositoryURL)
	if err != nil {
		return domain.Project{}, fmt.Errorf("%w: repository URL is invalid", domain.ErrInvalid)
	}
	if err := validateProjectConfiguration(config); err != nil {
		return domain.Project{}, err
	}
	if err := s.ensureGitHubRepositoryAccessible(ctx, config.RepositoryURL, config.GitSecretName); err != nil {
		return domain.Project{}, err
	}
	if err := requireIdempotency(idempotencyKey); err != nil {
		return domain.Project{}, err
	}
	scope := "project:create"
	var result domain.Project
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		if replay, ok, err := getReplay[domain.Project](ctx, tx, scope, idempotencyKey); err != nil {
			return err
		} else if ok {
			result = replay
			return nil
		}
		// A Project this installation could never serve is refused at
		// creation (ADR 0050): no weaker Project may exist to accept
		// Capsules the provider cannot isolate.
		if err := requireProjectIsolation(domain.Project{
			RequiredIsolation: config.RequiredIsolation,
		}, s.isolation); err != nil {
			return err
		}
		owner, err := ownerOf(ctx)
		if err != nil {
			return err
		}
		now := s.clock.Now().UTC()
		result = domain.Project{
			OwnerUserID:         owner,
			ID:                  domain.ProjectID(s.ids.NewID()),
			Name:                name,
			RepositoryURL:       config.RepositoryURL,
			Setup:               append([]string(nil), config.Setup...),
			ImageReference:      config.ImageReference,
			HarnessImages:       append([]domain.HarnessImage(nil), config.HarnessImages...),
			GitSecretName:       config.GitSecretName,
			HarnessSecretNames:  append([]string(nil), config.HarnessSecretNames...),
			GitPushSecretName:   config.GitPushSecretName,
			GitHubAPISecretName: config.GitHubAPISecretName,
			CommitAuthorName:    config.CommitAuthorName,
			CommitAuthorEmail:   config.CommitAuthorEmail,
			DefaultBaseBranch:   config.DefaultBaseBranch,
			RequiredIsolation:   config.RequiredIsolation,
			State:               domain.ProjectActive,
			CreatedAt:           now,
			UpdatedAt:           now,
			ResourceVersion:     1,
		}
		if err := tx.InsertProject(ctx, result); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "project", string(result.ID), "project.created", 1, nil); err != nil {
			return err
		}
		// A Project's secret names are its grant of those secrets, set
		// only at creation.
		if len(projectSecretNames(result)) > 0 {
			if err := s.audit(ctx, tx, domain.AuditProjectSecretsGrant, "project", string(result.ID)); err != nil {
				return err
			}
		}
		return putReplay(ctx, tx, scope, idempotencyKey, result, now)
	})
	return result, err
}

// projectSecretNames are the secrets a Project names, which it may use.
func projectSecretNames(project domain.Project) []string {
	var names []string
	for _, name := range append([]string{
		project.GitSecretName, project.GitPushSecretName, project.GitHubAPISecretName,
	}, project.HarnessSecretNames...) {
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func validateProjectConfiguration(config ProjectConfiguration) error {
	if len(config.RepositoryURL) > 4096 || strings.ContainsAny(config.RepositoryURL, "\x00\r\n") {
		return fmt.Errorf("%w: repository URL is invalid", domain.ErrInvalid)
	}
	if config.RepositoryURL != "" {
		parsed, err := url.Parse(config.RepositoryURL)
		if err != nil || parsed.User != nil {
			return fmt.Errorf("%w: repository URL is invalid", domain.ErrInvalid)
		}
		switch parsed.Scheme {
		case "http", "https", "git", "ssh", "file":
		case "":
			if !filepath.IsAbs(config.RepositoryURL) {
				return fmt.Errorf("%w: local repository path must be absolute", domain.ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: repository URL scheme is unsupported", domain.ErrInvalid)
		}
	}
	if config.GitSecretName != "" {
		if err := validateSecretName(config.GitSecretName); err != nil {
			return err
		}
		parsed, err := url.Parse(config.RepositoryURL)
		if err != nil || parsed.Scheme != "https" {
			return fmt.Errorf("%w: gitSecretName requires an HTTPS repository URL", domain.ErrInvalid)
		}
	}
	if config.GitPushSecretName != "" {
		if err := validateSecretName(config.GitPushSecretName); err != nil {
			return err
		}
		parsed, err := url.Parse(config.RepositoryURL)
		if err != nil || parsed.Scheme != "https" || parsed.User != nil {
			return fmt.Errorf("%w: gitPushSecretName requires a credential-free HTTPS repository URL", domain.ErrInvalid)
		}
	}
	if config.GitHubAPISecretName != "" {
		if err := validateSecretName(config.GitHubAPISecretName); err != nil {
			return err
		}
	}
	if (config.CommitAuthorName == "") != (config.CommitAuthorEmail == "") ||
		len(config.CommitAuthorName) > 320 || len(config.CommitAuthorEmail) > 320 ||
		strings.ContainsAny(config.CommitAuthorName+config.CommitAuthorEmail, "\x00\r\n<>") {
		return fmt.Errorf("%w: commit author name and email must be supplied together", domain.ErrInvalid)
	}
	if config.DefaultBaseBranch != "" && (!validBranch(config.DefaultBaseBranch) ||
		strings.HasPrefix(config.DefaultBaseBranch, "refs/")) {
		return fmt.Errorf("%w: default base branch is invalid", domain.ErrInvalid)
	}
	if config.RequiredIsolation != "" && !config.RequiredIsolation.Valid() {
		return fmt.Errorf("%w: unknown isolation class %q", domain.ErrInvalid, config.RequiredIsolation)
	}
	if len(config.HarnessSecretNames) > 64 {
		return fmt.Errorf("%w: too many authorized harness secrets", domain.ErrInvalid)
	}
	seenSecrets := make(map[string]struct{}, len(config.HarnessSecretNames))
	for _, name := range config.HarnessSecretNames {
		if err := validateSecretName(name); err != nil {
			return err
		}
		if _, exists := seenSecrets[name]; exists {
			return fmt.Errorf("%w: duplicate authorized harness secret", domain.ErrInvalid)
		}
		seenSecrets[name] = struct{}{}
	}
	if len(config.Setup) > 128 {
		return fmt.Errorf("%w: setup command has too many arguments", domain.ErrInvalid)
	}
	for _, argument := range config.Setup {
		if argument == "" || len(argument) > 4096 || strings.ContainsRune(argument, '\x00') {
			return fmt.Errorf("%w: setup arguments must be non-empty and bounded", domain.ErrInvalid)
		}
	}
	if len(config.ImageReference) > 1024 || strings.ContainsAny(config.ImageReference, "\x00\r\n") {
		return fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	if len(config.HarnessImages) > domain.MaxHarnessImages {
		return fmt.Errorf("%w: too many harness images", domain.ErrInvalid)
	}
	seenImages := make(map[string]struct{}, len(config.HarnessImages))
	for _, item := range config.HarnessImages {
		if !domain.ValidHarnessName(item.Name) {
			return fmt.Errorf("%w: harness image name is invalid", domain.ErrInvalid)
		}
		if !domain.ValidImageReference(item.ImageReference) {
			return fmt.Errorf("%w: harness image reference is invalid", domain.ErrInvalid)
		}
		if _, exists := seenImages[item.Name]; exists {
			return fmt.Errorf("%w: duplicate harness image %q", domain.ErrInvalid, item.Name)
		}
		seenImages[item.Name] = struct{}{}
	}
	return nil
}

func (s *Service) UpdateProjectHarnessImages(
	ctx context.Context,
	id domain.ProjectID,
	images []domain.HarnessImage,
	expected domain.ResourceVersion,
) (domain.Project, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Project{}, err
	}
	if err := validateProjectConfiguration(ProjectConfiguration{HarnessImages: images}); err != nil {
		return domain.Project{}, err
	}
	if expected <= 0 {
		return domain.Project{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	var result domain.Project
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		project, err := tx.GetProject(ctx, id)
		if err != nil {
			return err
		}
		if err := projectAcceptsWork(project); err != nil {
			return err
		}
		if project.ResourceVersion != expected {
			return domain.ErrConflict
		}
		now := s.clock.Now().UTC()
		project.HarnessImages = append([]domain.HarnessImage(nil), images...)
		project.UpdatedAt = now
		project.ResourceVersion++
		if err := tx.UpdateProject(ctx, project, expected); err != nil {
			return err
		}
		if err := s.appendEvent(
			ctx, tx, "project", string(project.ID), "project.harness_images_updated",
			project.ResourceVersion, nil,
		); err != nil {
			return err
		}
		result = project
		return nil
	})
	return result, err
}

// SetProjectLazyNpx opts a Project into the in-Capsule lazy npx wrapper.
func (s *Service) SetProjectLazyNpx(ctx context.Context, id domain.ProjectID, enabled bool, expected domain.ResourceVersion) (domain.Project, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Project{}, err
	}
	if expected <= 0 {
		return domain.Project{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	var result domain.Project
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		project, err := tx.GetProject(ctx, id)
		if err != nil {
			return err
		}
		if err := projectAcceptsWork(project); err != nil {
			return err
		}
		if project.ResourceVersion != expected {
			return domain.ErrConflict
		}
		project.LazyNpxMCP = enabled
		project.UpdatedAt = s.clock.Now().UTC()
		project.ResourceVersion++
		if err := tx.UpdateProject(ctx, project, expected); err != nil {
			return err
		}
		result = project
		return nil
	})
	return result, err
}

func (s *Service) GetProject(ctx context.Context, id domain.ProjectID) (domain.Project, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Project{}, err
	}
	var result domain.Project
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		result, err = reader.GetProject(ctx, id)
		return err
	})
	return result, err
}

func (s *Service) ListProjects(ctx context.Context, offset, limit int) (ProjectPage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ProjectPage{}, err
	}
	page := normalizePage(offset, limit)
	var result ProjectPage
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var more bool
		scope, err := scopeOf(ctx)
		if err != nil {
			return err
		}
		result.Items, more, err = reader.ListProjects(ctx, scope.keyOwner(), page)
		if more {
			result.NextOffset = page.Offset + len(result.Items)
		}
		return err
	})
	return result, err
}

func (s *Service) CreateCapsule(
	ctx context.Context,
	projectID domain.ProjectID,
	name, idempotencyKey string,
) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	return s.CreateCapsuleForHarness(ctx, projectID, name, "", idempotencyKey)
}

func (s *Service) CreateCapsuleForHarness(
	ctx context.Context,
	projectID domain.ProjectID,
	name, harness, idempotencyKey string,
	setupSelection ...string,
) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	selection := ""
	if len(setupSelection) > 0 {
		selection = setupSelection[0]
	}
	name, err := requireName(name)
	if err != nil {
		return domain.Capsule{}, err
	}
	harness = strings.TrimSpace(harness)
	if harness != "" && !domain.ValidHarnessName(harness) {
		return domain.Capsule{}, fmt.Errorf("%w: harness pack is invalid", domain.ErrInvalid)
	}
	if err := requireIdempotency(idempotencyKey); err != nil {
		return domain.Capsule{}, err
	}
	scope := "capsule:create:" + string(projectID)
	var result domain.Capsule
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		if replay, ok, err := getReplay[domain.Capsule](ctx, tx, scope, idempotencyKey); err != nil {
			return err
		} else if ok {
			savedSelection, _, selectionErr := getReplay[string](ctx, tx, scope+":setup", idempotencyKey)
			if selectionErr != nil {
				return selectionErr
			}
			if replay.Name != name || replay.LauncherHarness != harness || savedSelection != selection {
				return fmt.Errorf(
					"%w: Idempotency-Key was used with a different request",
					domain.ErrConflict,
				)
			}
			if err := matchServiceSelectionReplay(ctx, tx, replay.ID, serviceSelectionFrom(ctx)); err != nil {
				return err
			}
			result = replay
			return nil
		}
		project, err := tx.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		if err := projectAcceptsWork(project); err != nil {
			return err
		}
		if err := requireProjectIsolation(project, s.isolation); err != nil {
			return err
		}
		image := ""
		if harness != "" {
			if len(project.HarnessImages) == 0 {
				return fmt.Errorf(
					"%w: Project has no allowlisted harness packs",
					domain.ErrInvalid,
				)
			}
			image, err = s.harnessImage(project, harness)
			if err != nil {
				return err
			}
			if domain.NativeUnsupported(s.harnessPacks, domain.HarnessImage{
				Name: harness, ImageReference: image,
			}) {
				return fmt.Errorf(
					"%w: harness pack %q has no terminal session; start a Thread instead",
					domain.ErrUnsupported, harness,
				)
			}
		}
		now := s.clock.Now().UTC()
		timelineID := domain.TimelineID(s.ids.NewID())
		result = domain.Capsule{
			OwnerUserID:     project.OwnerUserID,
			ID:              domain.CapsuleID(s.ids.NewID()),
			ProjectID:       projectID,
			TimelineID:      timelineID,
			Name:            name,
			LauncherHarness: harness,
			State:           domain.CapsuleCreating,
			DesiredState:    domain.IntentReady,
			RestoreComplete: true,
			ImageReference:  image,
			LastActivityAt:  now,
			CreatedAt:       now,
			UpdatedAt:       now,
			ResourceVersion: 1,
		}
		if err := tx.InsertCapsule(ctx, result); err != nil {
			return err
		}

		if err := s.pinHarnessSetups(ctx, tx, result.ID, selection); err != nil {
			return err
		}
		if err := s.pinCapsuleMCP(ctx, tx, result, mcpSelectionFrom(ctx)); err != nil {
			return err
		}
		if err := s.pinCapsuleServices(ctx, tx, result, serviceSelectionFrom(ctx)); err != nil {
			return err
		}
		if err := tx.InsertTimeline(ctx, domain.Timeline{
			ID: timelineID, ProjectID: projectID, CapsuleID: result.ID,
			Reason: domain.TimelineRoot, CreatedAt: now,
		}); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, "capsule", string(result.ID), "capsule.create_requested", 1, nil); err != nil {
			return err
		}
		if err := putReplay(ctx, tx, scope+":setup", idempotencyKey, selection, now); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, idempotencyKey, result, now)
	})
	if err == nil {
		err = s.queue.Enqueue(ctx, result.ID)
	}
	return result, err
}

func (s *Service) GetCapsule(ctx context.Context, id domain.CapsuleID) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	var result domain.Capsule
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		result, err = reader.GetCapsule(ctx, id)
		if err == nil {
			if p, loadErr := reader.GetPreparation(ctx, id); loadErr == nil {
				result.Preparation = p.Progress()
			} else if !errors.Is(loadErr, domain.ErrNotFound) {
				return loadErr
			}
			if loadErr := loadStartup(ctx, reader, &result); loadErr != nil {
				return loadErr
			}
		}
		return err
	})
	if err != nil {
		return domain.Capsule{}, err
	}
	s.attachCapsuleExpiry(&result)
	return result, nil
}

func (s *Service) ListCapsules(
	ctx context.Context,
	projectID domain.ProjectID,
	role domain.CapsuleRole,
	offset, limit int,
) (CapsulePage, error) {
	if err := requirePrincipal(ctx); err != nil {
		return CapsulePage{}, err
	}
	if role != "" && !role.Valid() {
		return CapsulePage{}, fmt.Errorf("%w: role must be main or sub", domain.ErrInvalid)
	}
	page := normalizePage(offset, limit)
	var result CapsulePage
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var more bool
		var err error
		result.Items, more, err = reader.ListCapsules(ctx, projectID, role, page)
		if err == nil {
			for i := range result.Items {
				p, loadErr := reader.GetPreparation(ctx, result.Items[i].ID)
				if loadErr == nil {
					result.Items[i].Preparation = p.Progress()
				} else if !errors.Is(loadErr, domain.ErrNotFound) {
					return loadErr
				}
				if loadErr := loadStartup(ctx, reader, &result.Items[i]); loadErr != nil {
					return loadErr
				}
			}
		}
		if more {
			result.NextOffset = page.Offset + len(result.Items)
		}
		return err
	})
	if err != nil {
		return CapsulePage{}, err
	}
	for i := range result.Items {
		s.attachCapsuleExpiry(&result.Items[i])
	}
	return result, nil
}

func (s *Service) PauseCapsule(
	ctx context.Context,
	id domain.CapsuleID,
	expected domain.ResourceVersion,
	key string,
) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	capsule, err := s.mutateCapsule(ctx, id, expected, key, "pause", domain.IntentPaused, domain.CapsuleReady)
	if err == nil {
		s.RevokeCapsuleScreen(id)
		_ = s.InterruptChecks(ctx, id)
	}
	return capsule, err
}

func (s *Service) ResumeCapsule(
	ctx context.Context,
	id domain.CapsuleID,
	expected domain.ResourceVersion,
	key string,
) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	return s.mutateCapsule(ctx, id, expected, key, "resume", domain.IntentReady, domain.CapsulePaused)
}

func (s *Service) RetryCapsule(ctx context.Context, id domain.CapsuleID, expected domain.ResourceVersion, key string) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	return s.mutateCapsule(ctx, id, expected, key, "retry", domain.IntentReady, domain.CapsuleFailed)
}

func (s *Service) DeleteCapsule(
	ctx context.Context,
	id domain.CapsuleID,
	expected domain.ResourceVersion,
	key string,
) (domain.Capsule, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.Capsule{}, err
	}
	capsule, err := s.mutateCapsule(ctx, id, expected, key, "delete", domain.IntentDeleted)
	if err == nil {
		s.RevokeCapsuleScreen(id)
	}
	return capsule, err
}

func (s *Service) mutateCapsule(
	ctx context.Context,
	id domain.CapsuleID,
	expected domain.ResourceVersion,
	key, operation string,
	intent domain.CapsuleIntent,
	allowedStates ...domain.CapsuleState,
) (domain.Capsule, error) {
	if expected <= 0 {
		return domain.Capsule{}, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	if err := requireIdempotency(key); err != nil {
		return domain.Capsule{}, err
	}
	scope := "capsule:" + string(id) + ":" + operation
	var result domain.Capsule
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		if replay, ok, err := getReplay[domain.Capsule](ctx, tx, scope, key); err != nil {
			return err
		} else if ok {
			result = replay
			return nil
		}
		current, err := tx.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		if current.ResourceVersion != expected {
			return domain.ErrConflict
		}
		if err := current.CanMutate(); err != nil {
			return err
		}
		if operation == "delete" {
			active, err := tx.HasActiveRun(ctx, id)
			if err != nil {
				return err
			}
			if active {
				return fmt.Errorf("%w: cancel the active Run or Thread before deleting the Capsule", domain.ErrConflict)
			}
		}
		if operation == "resume" {
			if current.State != domain.CapsulePaused &&
				!(current.State == domain.CapsuleReady && current.DesiredState == domain.IntentPaused) {
				return fmt.Errorf("%w: cannot %s capsule in %s", domain.ErrIllegalTransition, operation, current.State)
			}
		} else if len(allowedStates) > 0 {
			allowed := false
			for _, state := range allowedStates {
				allowed = allowed || current.State == state
			}
			if !allowed {
				return fmt.Errorf("%w: cannot %s capsule in %s", domain.ErrIllegalTransition, operation, current.State)
			}
		}
		var recreated bool
		var previousRuntime string
		if operation == "retry" {
			preparation, err := tx.GetPreparation(ctx, id)
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			hasPreparation := err == nil
			runtimeGone := current.IsRuntimeGone()
			if !runtimeGone {
				if hasPreparation && preparation.Stage == "ready" {
					return fmt.Errorf("%w: only failed preparation can be retried", domain.ErrIllegalTransition)
				}
				if !hasPreparation && current.ProviderResourceID != "" {
					return fmt.Errorf("%w: only failed preparation can be retried", domain.ErrIllegalTransition)
				}
			}
			active, err := tx.HasActiveRun(ctx, id)
			if err != nil {
				return err
			}
			if active {
				return domain.ErrConflict
			}
			if runtimeGone {
				project, projErr := tx.GetProject(ctx, current.ProjectID)
				if projErr != nil {
					return projErr
				}
				if err := projectAcceptsWork(project); err != nil {
					return err
				}
				if err := requireProjectIsolation(project, s.isolation); err != nil {
					return err
				}
				// The previous runtime and its workspace are gone. Clear the
				// old resource reference so the reconciler allocates a fresh
				// runtime and workspace for this Capsule and its Thread(s).
				recreated = true
				previousRuntime = current.ProviderResourceID
				current.ProviderResourceID = ""
				current.RestoreComplete = current.OriginMomentID == ""
				if hasPreparation {
					preparation.Stage = "checkout"
					preparation.CacheKey = ""
					preparation.Reused = false
					preparation.CacheMiss = ""
					preparation.SourceRevision = ""
					preparation.Legacy = false
					preparation.UpdatedAt = s.clock.Now().UTC()
					if err := tx.PutPreparation(ctx, preparation); err != nil {
						return err
					}
				}
				if activeThread, threadErr := tx.GetActiveThread(ctx, id); threadErr == nil {
					now := s.clock.Now().UTC()
					prevThread := activeThread.ResourceVersion
					if err := activeThread.Transition(domain.ThreadPaused, now); err == nil {
						if err := tx.UpdateThread(ctx, activeThread, prevThread); err != nil {
							return err
						}
					}
				} else if !errors.Is(threadErr, domain.ErrNotFound) {
					return threadErr
				}
			}
			intent, err := tx.GetProjectThreadIntentByCapsule(ctx, id)
			if err == nil && intent.State == domain.ProjectThreadFailed &&
				(intent.FailureCode == "capsule_failed" || intent.FailureCode == string(domain.RepositoryAccess)) {
				previous := intent.ResourceVersion
				intent.State = domain.ProjectThreadProvisioning
				intent.FailureCode = ""
				intent.FailureMessage = ""
				intent.UpdatedAt = s.clock.Now().UTC()
				intent.ResourceVersion++
				if err := tx.UpdateProjectThreadIntent(ctx, intent, previous); err != nil {
					return err
				}
			} else if err != nil && !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			if !runtimeGone && current.ProviderResourceID != "" && hasPreparation {
				preparation.Stage = "reclone"
				if preparation.Legacy {
					preparation.Stage = "preparing"
				}
				preparation.CacheMiss = "Retry requested; preparing fresh"
				preparation.UpdatedAt = s.clock.Now().UTC()
				if err := tx.PutPreparation(ctx, preparation); err != nil {
					return err
				}
			}
			current.State = domain.CapsulePreparing
			if current.ProviderResourceID == "" {
				current.State = domain.CapsuleCreating
			}
			current.Failure = ""
			current.FailureCode = ""
			if err := tx.DeleteStartup(ctx, id); err != nil {
				return err
			}
		}
		previousVersion := current.ResourceVersion
		current.DesiredState = intent
		current.UpdatedAt = s.clock.Now().UTC()
		if operation == "resume" || recreated {
			current.LastActivityAt = current.UpdatedAt
		}
		current.ResourceVersion++
		if err := tx.UpdateCapsule(ctx, current, previousVersion); err != nil {
			return err
		}
		if err := s.appendEvent(
			ctx, tx, "capsule", string(id), "capsule."+operation+"_requested",
			current.ResourceVersion, nil,
		); err != nil {
			return err
		}
		if recreated {
			data, err := json.Marshal(runtimeRecreatedData{PreviousResourceID: previousRuntime})
			if err != nil {
				return err
			}
			if err := s.appendEvent(
				ctx, tx, "capsule", string(id), runtimeRecreatedEvent,
				current.ResourceVersion, data,
			); err != nil {
				return err
			}
		}
		result = current
		return putReplay(ctx, tx, scope, key, result, current.UpdatedAt)
	})
	if err == nil {
		err = s.queue.Enqueue(ctx, id)
		if operation == "pause" || operation == "delete" {
			s.RevokeCapsuleMCP(id)
		}
	}
	if err == nil {
		s.attachCapsuleExpiry(&result)
	}
	return result, err
}

func (s *Service) appendEvent(
	ctx context.Context,
	tx ports.Transaction,
	aggregateType, aggregateID, eventType string,
	version domain.ResourceVersion,
	data []byte,
) error {
	return tx.AppendEvent(ctx, domain.Event{
		ID:              domain.EventID(s.ids.NewID()),
		AggregateType:   aggregateType,
		AggregateID:     aggregateID,
		Type:            eventType,
		Timestamp:       s.clock.Now().UTC(),
		ResourceVersion: version,
		Data:            data,
	})
}

func getReplay[T any](
	ctx context.Context,
	reader ports.Reader,
	scope, key string,
) (T, bool, error) {
	var zero T
	owner, err := idempotencyOwner(ctx)
	if err != nil {
		return zero, false, err
	}
	record, err := reader.GetIdempotency(ctx, owner, scope, key)
	if errors.Is(err, domain.ErrNotFound) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	var result T
	if err := json.Unmarshal(record.Outcome, &result); err != nil {
		return zero, false, fmt.Errorf("decode idempotency outcome: %w", err)
	}
	return result, true, nil
}

func putReplay[T any](
	ctx context.Context,
	tx ports.Transaction,
	scope, key string,
	outcome T,
	now time.Time,
) error {
	owner, err := idempotencyOwner(ctx)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(outcome)
	if err != nil {
		return fmt.Errorf("encode idempotency outcome: %w", err)
	}
	return tx.PutIdempotency(ctx, ports.IdempotencyRecord{
		Owner:     owner,
		Scope:     scope,
		Key:       key,
		Outcome:   encoded,
		CreatedAt: now.UTC(),
	})
}
