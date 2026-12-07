package app

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/githubapp"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

const (
	githubTokenRefreshLead = 10 * time.Minute
	githubTokenCacheTTL    = 45 * time.Minute
)

type cachedGitHubToken struct {
	token   string
	expires time.Time
	slug    string
	until   time.Time
}

// githubRefreshFloor is the shortest wait before a refresh. Tests shorten it.
var githubRefreshFloor = time.Minute

// githubRefreshRetryGap is the first pause after a failed mint or push.
// Each later pause doubles, up to githubRefreshRetryMax while the token in
// the Capsule is valid and githubRefreshExpiredRetryMax after it expired.
// The refresh never gives up while the Capsule is Ready.
var githubRefreshRetryGap = 15 * time.Second

var (
	githubRefreshRetryMax        = 2 * time.Minute
	githubRefreshExpiredRetryMax = 5 * time.Minute
)

// githubRefreshAttemptTimeout bounds one mint and push.
var githubRefreshAttemptTimeout = 2 * time.Minute

// coverage is whether the App can mint a token for a repository.
type appCoverage int

const (
	appMissing appCoverage = iota
	appNotInstalled
	appSuspended
	appCovered
	appUnknown
)

type openedGitHubApp struct {
	app     domain.GitHubApp
	key     *rsa.PrivateKey
	secrets secrets.GitHubAppSecrets
}

func (o *openedGitHubApp) close() {
	if o == nil {
		return
	}
	wipeString(&o.secrets.PrivateKey)
	wipeString(&o.secrets.WebhookSecret)
	wipeString(&o.secrets.ClientSecret)
	o.key = nil
}

func (s *Service) openGitHubApp(ctx context.Context, id string) (*openedGitHubApp, error) {
	if s.secretKey == nil {
		return nil, domain.ErrInvalid
	}
	var appRow domain.GitHubApp
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		appRow, err = reader.GetGitHubApp(ctx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.openGitHubAppRow(appRow)
}

func (s *Service) openGitHubAppRow(appRow domain.GitHubApp) (*openedGitHubApp, error) {
	if s.secretKey == nil {
		return nil, domain.ErrInvalid
	}
	sealed, err := s.secretKey.OpenGitHubApp(appRow)
	if err != nil {
		return nil, err
	}
	key, err := githubapp.ParsePrivateKey(sealed.PrivateKey)
	if err != nil {
		wipeString(&sealed.PrivateKey)
		wipeString(&sealed.WebhookSecret)
		wipeString(&sealed.ClientSecret)
		return nil, err
	}
	return &openedGitHubApp{app: appRow, key: key, secrets: sealed}, nil
}

// mintInstallationToken returns a repository-scoped installation token when
// the App covers repositoryURL. covered is false when the App is not
// configured or not installed. The private key stays in this process.
func (s *Service) mintInstallationToken(ctx context.Context, repositoryURL string) (token string, expires time.Time, slug string, covered bool, err error) {
	owner, repo, ok := gitHubAppRepository(repositoryURL)
	if !ok {
		return "", time.Time{}, "", false, nil
	}
	cacheKey := strings.ToLower(owner + "/" + repo)
	now := time.Now().UTC()
	if s.clock != nil {
		now = s.clock.Now()
	}
	s.githubAppMu.Lock()
	if s.githubTokenCache != nil {
		if hit, ok := s.githubTokenCache[cacheKey]; ok && now.Before(hit.until) && now.Before(hit.expires.Add(-githubTokenRefreshLead)) {
			s.githubAppMu.Unlock()
			return hit.token, hit.expires, hit.slug, true, nil
		}
		delete(s.githubTokenCache, cacheKey)
	}
	s.githubAppMu.Unlock()

	resolved, err := s.resolveGitHubApp(ctx, owner, repo)
	if err != nil {
		return "", time.Time{}, "", false, err
	}
	if resolved.opened == nil {
		if resolved.coverage == appUnknown && resolved.err != nil {
			return "", time.Time{}, "", false, resolved.err
		}
		return "", time.Time{}, "", false, nil
	}
	opened := resolved.opened
	defer opened.close()
	slug = opened.app.Slug
	installationID := resolved.installationID
	minted, err := s.githubAPI().CreateInstallationToken(ctx, opened.app.AppID, opened.key, installationID, repo, githubapp.TokenPermissions())
	if err != nil {
		return "", time.Time{}, slug, true, err
	}
	until := now.Add(githubTokenCacheTTL)
	if safeExpiry := minted.Expires.Add(-githubTokenRefreshLead); !minted.Expires.IsZero() && safeExpiry.Before(until) {
		until = safeExpiry
	}
	if until.After(now) {
		s.githubAppMu.Lock()
		if s.githubTokenCache == nil {
			s.githubTokenCache = map[string]cachedGitHubToken{}
		}
		s.githubTokenCache[cacheKey] = cachedGitHubToken{
			token:   minted.Value,
			expires: minted.Expires,
			slug:    slug,
			until:   until,
		}
		s.githubAppMu.Unlock()
	}
	return minted.Value, minted.Expires, slug, true, nil
}

// githubAppResolution is which stored App, if any, covers a repository.
// opened is set only when an App covers it; the caller closes it. Otherwise
// coverage is the strongest reason none does: suspended, then appUnknown
// when an App could not be opened or GitHub could not be asked, then not
// installed. ownerApp is the App owned by the repository's owner, if any.
type githubAppResolution struct {
	opened         *openedGitHubApp
	installationID int64
	coverage       appCoverage
	ownerApp       *domain.GitHubApp
	apps           []domain.GitHubApp
	err            error
}

// orderGitHubApps puts the App owned by owner first. A private App can be
// installed only on its owner's account, so that App is the one that
// normally covers the repository. The others follow, oldest first, so an
// App its owner has made public still works for other accounts (ADR 0074).
func orderGitHubApps(apps []domain.GitHubApp, owner string) ([]domain.GitHubApp, *domain.GitHubApp) {
	ordered := make([]domain.GitHubApp, 0, len(apps))
	var match *domain.GitHubApp
	for i := range apps {
		if match == nil && strings.EqualFold(apps[i].OwnerLogin, owner) {
			found := apps[i]
			match = &found
			ordered = append(ordered, found)
		}
	}
	for _, item := range apps {
		if match != nil && item.ID == match.ID {
			continue
		}
		ordered = append(ordered, item)
	}
	return ordered, match
}

// resolveGitHubApp finds the App that covers owner/repo. A store failure is
// returned as err; a failure to open one App or to ask GitHub about it is
// recorded and the next App is tried.
func (s *Service) resolveGitHubApp(ctx context.Context, owner, repo string) (githubAppResolution, error) {
	var apps []domain.GitHubApp
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		apps, err = reader.ListGitHubApps(ctx)
		return err
	}); err != nil {
		return githubAppResolution{}, err
	}
	ordered, ownerApp := orderGitHubApps(apps, owner)
	result := githubAppResolution{coverage: appMissing, ownerApp: ownerApp, apps: apps}
	// When no App covers the repository, report the strongest reason:
	// suspended, then could not ask, then not installed. An App that could
	// not be asked might cover the repository, so "not installed" would be a
	// guess.
	rank := map[appCoverage]int{appMissing: 0, appNotInstalled: 1, appUnknown: 2, appSuspended: 3}
	note := func(coverage appCoverage, err error) {
		if rank[coverage] > rank[result.coverage] {
			result.coverage, result.err = coverage, err
		}
	}
	for _, appRow := range ordered {
		opened, err := s.openGitHubAppRow(appRow)
		if err != nil {
			note(appUnknown, err)
			continue
		}
		coverage, installationID, err := s.coverageFor(ctx, opened, owner, repo)
		if err == nil && coverage == appCovered {
			result.opened, result.installationID, result.coverage, result.err = opened, installationID, appCovered, nil
			return result, nil
		}
		opened.close()
		switch {
		case err != nil || coverage == appUnknown:
			if err == nil {
				err = errors.New("github app coverage unknown")
			}
			note(appUnknown, err)
		case coverage == appSuspended:
			note(appSuspended, nil)
		case coverage == appNotInstalled:
			note(appNotInstalled, nil)
		}
	}
	return result, nil
}

func (s *Service) coverageFor(ctx context.Context, opened *openedGitHubApp, owner, repo string) (appCoverage, int64, error) {
	key := opened.app.ID + "\x00" + strings.ToLower(owner+"/"+repo)
	now := s.clock.Now()
	s.githubAppMu.Lock()
	if s.githubAppCache != nil {
		if hit, ok := s.githubAppCache[key]; ok && now.Before(hit.until) {
			s.githubAppMu.Unlock()
			return hit.coverage, hit.installationID, nil
		}
	}
	s.githubAppMu.Unlock()
	installation, err := s.githubAPI().RepositoryInstallation(ctx, opened.app.AppID, opened.key, owner, repo)
	if errors.Is(err, githubapp.ErrNotInstalled) {
		s.rememberCoverage(key, appNotInstalled, 0, now.Add(time.Minute))
		return appNotInstalled, 0, nil
	}
	if err != nil {
		return appUnknown, 0, err
	}
	if installation.Suspended {
		s.rememberCoverage(key, appSuspended, installation.ID, now.Add(time.Minute))
		return appSuspended, installation.ID, nil
	}
	s.rememberCoverage(key, appCovered, installation.ID, now.Add(10*time.Minute))
	return appCovered, installation.ID, nil
}

type githubCoverageHit struct {
	coverage       appCoverage
	installationID int64
	until          time.Time
}

func (s *Service) rememberCoverage(key string, coverage appCoverage, installationID int64, until time.Time) {
	s.githubAppMu.Lock()
	defer s.githubAppMu.Unlock()
	if s.githubAppCache == nil {
		s.githubAppCache = map[string]githubCoverageHit{}
	}
	s.githubAppCache[key] = githubCoverageHit{coverage: coverage, installationID: installationID, until: until}
}

// CloneInstallationToken is the one-shot clone grant from the App. covered
// is false when the App does not apply, and the caller keeps the existing
// credential. When covered is true the token is the only clone credential:
// a mint failure is returned instead of the user's login.
func (s *Service) CloneInstallationToken(ctx context.Context, repositoryURL string) (token string, covered bool, err error) {
	if err := requirePrincipal(ctx); err != nil {
		return "", false, err
	}
	token, _, _, covered, err = s.mintInstallationToken(ctx, repositoryURL)
	if err != nil && covered {
		wipeString(&token)
		return "", true, fmt.Errorf("%w: could not mint a GitHub App token for clone", domain.ErrInvalid)
	}
	if err != nil {
		wipeString(&token)
		return "", false, nil
	}
	return token, covered, nil
}

// runtimeGitHubAccess is the session token for a Capsule, or nil when the
// switch is off or the App does not cover the repository. It never returns
// the user's personal GitHub token.
func (s *Service) runtimeGitHubAccess(ctx context.Context, owner domain.UserID, repositoryURL string) (*harnesssetup.GitHubAccess, error) {
	var profile domain.UserProfile
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		profile, err = reader.GetUserProfile(ctx, owner)
		return err
	})
	if err != nil || !profile.CapsuleGitHubAccess {
		return nil, err
	}
	token, expires, slug, covered, err := s.mintInstallationToken(ctx, repositoryURL)
	if err != nil || !covered || token == "" {
		wipeString(&token)
		return nil, nil
	}
	return &harnesssetup.GitHubAccess{
		Login: slug, Token: token, Expires: expires, Repository: repositoryURL,
	}, nil
}

func gitHubAppRepository(repositoryURL string) (owner, name string, ok bool) {
	value := strings.TrimSpace(repositoryURL)
	if strings.HasPrefix(value, "git@github.com:") {
		rest := strings.TrimSuffix(strings.TrimPrefix(value, "git@github.com:"), ".git")
		parts := strings.Split(rest, "/")
		if len(parts) == 2 && validGitHubSlug(parts[0]) && validGitHubSlug(parts[1]) {
			return parts[0], parts[1], true
		}
		return "", "", false
	}
	owner, name, err := parseGitHubRepository(value)
	if err != nil {
		return "", "", false
	}
	return owner, name, true
}

func (s *Service) githubAppAccess(ctx context.Context, owner domain.UserID, repositoryURL string) (GitHubAppAccess, error) {
	repoOwner, repoName, ok := gitHubAppRepository(repositoryURL)
	if !ok {
		return GitHubAppAccess{State: "not_github"}, nil
	}
	var profile domain.UserProfile
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		profile, err = reader.GetUserProfile(ctx, owner)
		return err
	})
	if err != nil {
		return GitHubAppAccess{}, err
	}
	if !profile.CapsuleGitHubAccess {
		return GitHubAppAccess{
			State:   "off",
			Message: "GitHub access for Capsules is turned off. Turn it on under What Capsules inherit. Clone, push, and pull requests on the Station still use your GitHub login.",
		}, nil
	}
	resolved, err := s.resolveGitHubApp(ctx, repoOwner, repoName)
	if err != nil {
		return GitHubAppAccess{}, err
	}
	if resolved.opened != nil {
		defer resolved.opened.close()
		app := resolved.opened.app
		return GitHubAppAccess{State: "ready", AppSlug: app.Slug, AppOwner: app.OwnerLogin, InstallURL: githubAppInstallURL(app.Slug)}, nil
	}
	if len(resolved.apps) == 0 {
		return GitHubAppAccess{
			State:   "not_configured",
			Message: "This Station has no GitHub App, so Capsules cannot use gh. Create one in GitHub settings. Your GitHub login still works for clone, push, and pull requests on the Station.",
		}, nil
	}
	repository := repoOwner + "/" + repoName
	switch resolved.coverage {
	case appSuspended:
		access := GitHubAppAccess{State: "suspended",
			Message: fmt.Sprintf("The GitHub App installation that covers %s is suspended, so Capsules cannot use gh.", repository)}
		if resolved.ownerApp != nil {
			access.AppSlug, access.AppOwner, access.InstallURL = resolved.ownerApp.Slug, resolved.ownerApp.OwnerLogin, githubAppInstallURL(resolved.ownerApp.Slug)
		}
		return access, nil
	case appNotInstalled:
		if resolved.ownerApp == nil {
			return GitHubAppAccess{State: "no_app_for_owner", AppOwner: repoOwner,
				Message: fmt.Sprintf("No GitHub App on this Station belongs to %s, and a private App installs only on the account that owns it. Add a GitHub App for %s in GitHub App settings. Until then, Capsules cannot use gh. Clone, push, and pull requests on the Station still use your GitHub login.", repoOwner, repoOwner)}, nil
		}
		app := resolved.ownerApp
		return GitHubAppAccess{State: "not_installed", AppSlug: app.Slug, AppOwner: app.OwnerLogin, InstallURL: githubAppInstallURL(app.Slug),
			Message: fmt.Sprintf("The GitHub App %s is not installed on %s. Install it on %s and include this repository, or choose All repositories. Until then, Capsules cannot use gh. Clone, push, and pull requests on the Station still use your GitHub login.", app.Slug, repository, app.OwnerLogin)}, nil
	default:
		access := GitHubAppAccess{State: "unavailable",
			Message: fmt.Sprintf("Meridian could not ask GitHub whether a GitHub App is installed on %s. Capsules will not receive a token until that check succeeds.", repository)}
		if resolved.ownerApp != nil {
			access.AppSlug, access.AppOwner, access.InstallURL = resolved.ownerApp.Slug, resolved.ownerApp.OwnerLogin, githubAppInstallURL(resolved.ownerApp.Slug)
		}
		return access, nil
	}
}

type githubTokenPusher interface {
	RefreshGitHubToken(context.Context, string, string) error
}

func (s *Service) pushGitHubToken(ctx context.Context, resourceID, token string) error {
	if s.githubPush != nil {
		return s.githubPush.RefreshGitHubToken(ctx, resourceID, token)
	}
	if p, ok := s.runtime.(githubTokenPusher); ok {
		return p.RefreshGitHubToken(ctx, resourceID, token)
	}
	if p, ok := s.structured.(githubTokenPusher); ok {
		return p.RefreshGitHubToken(ctx, resourceID, token)
	}
	return errors.New("capsule cannot refresh a github token")
}

func githubRefreshWait(now, expires time.Time) time.Duration {
	wait := expires.Add(-githubTokenRefreshLead).Sub(now)
	floor := githubRefreshFloor
	if floor <= 0 {
		floor = time.Minute
	}
	if wait < floor {
		wait = floor
	}
	if wait > 50*time.Minute {
		wait = 50 * time.Minute
	}
	return wait
}

// githubRefreshTarget is the Capsule a refresh loop keeps a token in.
type githubRefreshTarget struct {
	capsuleID  domain.CapsuleID
	owner      domain.UserID
	resourceID string
	repository string
}

func githubRefreshTargetFor(capsule domain.Capsule, repositoryURL string) githubRefreshTarget {
	return githubRefreshTarget{
		capsuleID: capsule.ID, owner: capsule.OwnerUserID,
		resourceID: capsule.ProviderResourceID, repository: repositoryURL,
	}
}

type githubRefreshSlot struct {
	cancel     context.CancelFunc
	generation uint64
	capsuleID  domain.CapsuleID
}

// githubAccessIssue is a Capsule whose token refresh is failing. It lives
// in memory: after a daemon restart the re-armed refresh finds it again.
type githubAccessIssue struct {
	since    time.Time
	expires  time.Time // zero when the Capsule's token expiry is unknown
	recorded bool
}

type githubRefreshOutcome int

const (
	githubRefreshFailed githubRefreshOutcome = iota
	githubRefreshDelivered
	// githubRefreshEnded means nothing should be refreshed: the Capsule is
	// no longer Ready, holds no token, or the App or the switch no longer
	// gives it GitHub access.
	githubRefreshEnded
)

// ConfigureGitHubRefreshLog sets where token refresh failures are logged.
// The token is never logged.
func (s *Service) ConfigureGitHubRefreshLog(logger *log.Logger) {
	s.githubAppMu.Lock()
	defer s.githubAppMu.Unlock()
	s.githubRefreshLog = logger
}

// StopGitHubRefresh cancels a Capsule's token refresh. Call it when the
// Capsule stops, is sealed, or is deleted. A Capsule that is Ready again is
// re-armed by EnsureGitHubRefresh.
func (s *Service) StopGitHubRefresh(resourceID string) {
	if resourceID == "" {
		return
	}
	s.githubAppMu.Lock()
	defer s.githubAppMu.Unlock()
	slot, ok := s.githubRefresh[resourceID]
	if !ok {
		return
	}
	slot.cancel()
	delete(s.githubRefresh, resourceID)
	delete(s.githubAccessIssues, slot.capsuleID)
}

// scheduleGitHubRefresh is called after a session or shell start delivered
// a token that expires at expires. It replaces any refresh loop running for
// the Capsule, so each Capsule has one loop, and ends a recorded refresh
// failure, since the Capsule now holds a fresh token.
func (s *Service) scheduleGitHubRefresh(target githubRefreshTarget, expires time.Time) {
	if expires.IsZero() || !s.startGitHubRefresh(target, expires, false) {
		return
	}
	s.githubAccessDelivered(target.capsuleID)
}

// EnsureGitHubRefresh re-arms the token refresh of a Ready Capsule that has
// none, for example after a daemon restart, a resume, or an image upgrade.
// The first attempt runs now. A Capsule that never received a token answers
// that it holds none, and the loop ends without giving it one.
func (s *Service) EnsureGitHubRefresh(ctx context.Context, capsule domain.Capsule) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	if !githubRefreshable(capsule) {
		return nil
	}
	s.githubAppMu.Lock()
	_, running := s.githubRefresh[capsule.ProviderResourceID]
	s.githubAppMu.Unlock()
	if running {
		return nil
	}
	var project domain.Project
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		project, err = reader.GetProject(ctx, capsule.ProjectID)
		return err
	}); err != nil {
		return err
	}
	if _, _, ok := gitHubAppRepository(project.RepositoryURL); !ok {
		return nil
	}
	s.startGitHubRefresh(githubRefreshTargetFor(capsule, project.RepositoryURL), time.Time{}, true)
	return nil
}

// RecoverGitHubRefresh re-arms token refresh for every Ready Capsule after
// a daemon start. Refresh loops live in memory, and a session that kept
// running through the restart would otherwise keep a token that expires.
func (s *Service) RecoverGitHubRefresh(ctx context.Context) error {
	if err := requireSystem(ctx); err != nil {
		return err
	}
	projects, err := s.listAllProjects(ctx)
	if err != nil {
		return err
	}
	for _, project := range projects {
		if _, _, ok := gitHubAppRepository(project.RepositoryURL); !ok {
			continue
		}
		capsules, err := s.listAllProjectCapsules(ctx, project.ID)
		if err != nil {
			return err
		}
		for _, capsule := range capsules {
			if err := s.EnsureGitHubRefresh(ctx, capsule); err != nil {
				return err
			}
		}
	}
	return nil
}

func githubRefreshable(capsule domain.Capsule) bool {
	return capsule.ProviderResourceID != "" &&
		capsule.State == domain.CapsuleReady &&
		capsule.DesiredState == domain.IntentReady &&
		capsule.Maintenance != maintenanceUpgrading && capsule.Maintenance != "seal"
}

// startGitHubRefresh starts the Capsule's refresh loop. A zero expires
// refreshes now. With onlyIfIdle it leaves a running loop alone.
func (s *Service) startGitHubRefresh(target githubRefreshTarget, expires time.Time, onlyIfIdle bool) bool {
	if target.resourceID == "" || target.repository == "" {
		return false
	}
	s.githubAppMu.Lock()
	defer s.githubAppMu.Unlock()
	previous, running := s.githubRefresh[target.resourceID]
	if running && onlyIfIdle {
		return false
	}
	parent := s.githubAppCtx
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return false
	}
	ctx, cancel := context.WithCancel(principal.WithSystem(parent))
	if s.githubRefresh == nil {
		s.githubRefresh = map[string]githubRefreshSlot{}
	}
	if running {
		previous.cancel()
	}
	s.githubRefreshGen++
	generation := s.githubRefreshGen
	s.githubRefresh[target.resourceID] = githubRefreshSlot{cancel: cancel, generation: generation, capsuleID: target.capsuleID}
	go s.runGitHubRefresh(ctx, target, expires, generation)
	return true
}

// runGitHubRefresh keeps a token in the Capsule until it is cancelled or
// nothing should be refreshed. A failed attempt is retried with backoff,
// past the token's expiry, until access is restored.
func (s *Service) runGitHubRefresh(ctx context.Context, target githubRefreshTarget, expires time.Time, generation uint64) {
	defer s.dropGitHubRefresh(target.resourceID, generation)
	for {
		var wait time.Duration
		if !expires.IsZero() {
			wait = githubRefreshWait(s.clock.Now(), expires)
		}
		if !sleepContext(ctx, wait) {
			return
		}
		next, ok := s.refreshGitHubUntilDelivered(ctx, target, expires)
		if !ok {
			return
		}
		expires = next
	}
}

func (s *Service) refreshGitHubUntilDelivered(
	ctx context.Context, target githubRefreshTarget, expires time.Time,
) (time.Time, bool) {
	gap := githubRefreshRetryGap
	if gap <= 0 {
		gap = 15 * time.Second
	}
	for attempt := 1; ; attempt++ {
		next, outcome, err := s.refreshGitHubOnce(ctx, target)
		if ctx.Err() != nil {
			return time.Time{}, false
		}
		switch outcome {
		case githubRefreshDelivered:
			s.githubAccessDelivered(target.capsuleID)
			return next, true
		case githubRefreshEnded:
			s.githubAccessEnded(target.capsuleID)
			return time.Time{}, false
		}
		limit := githubRefreshRetryMax
		if !expires.IsZero() && !s.clock.Now().Before(expires) {
			limit = githubRefreshExpiredRetryMax
		}
		if limit > 0 && gap > limit {
			gap = limit
		}
		s.githubAccessFailed(target.capsuleID, expires, attempt, gap, err)
		if !sleepContext(ctx, gap) {
			return time.Time{}, false
		}
		gap *= 2
	}
}

// refreshGitHubOnce mints a token and writes it into the Capsule within one
// attempt deadline, so a GitHub request or Capsule connection that hangs
// cannot stall the loop. The token is wiped once it is pushed.
func (s *Service) refreshGitHubOnce(
	ctx context.Context, target githubRefreshTarget,
) (time.Time, githubRefreshOutcome, error) {
	timeout := githubRefreshAttemptTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	wanted, err := s.githubRefreshWanted(attemptCtx, target)
	if err != nil {
		return time.Time{}, githubRefreshFailed, fmt.Errorf("check Capsule: %w", err)
	}
	if !wanted {
		return time.Time{}, githubRefreshEnded, nil
	}
	token, expires, _, covered, err := s.mintInstallationToken(attemptCtx, target.repository)
	if err != nil {
		wipeString(&token)
		return time.Time{}, githubRefreshFailed, fmt.Errorf("mint installation token: %w", err)
	}
	if !covered {
		wipeString(&token)
		return time.Time{}, githubRefreshEnded, nil
	}
	if token == "" {
		return time.Time{}, githubRefreshFailed, errors.New("mint installation token: empty token")
	}
	err = s.pushGitHubToken(attemptCtx, target.resourceID, token)
	wipeString(&token)
	if errors.Is(err, domain.ErrNoGitHubToken) {
		return time.Time{}, githubRefreshEnded, nil
	}
	if err != nil {
		return time.Time{}, githubRefreshFailed, fmt.Errorf("write token into Capsule: %w", err)
	}
	return expires, githubRefreshDelivered, nil
}

// githubRefreshWanted is whether the Capsule is still Ready on the same
// runtime and its owner still gives Capsules GitHub access.
func (s *Service) githubRefreshWanted(ctx context.Context, target githubRefreshTarget) (bool, error) {
	var capsule domain.Capsule
	var profile domain.UserProfile
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		if capsule, err = reader.GetCapsule(ctx, target.capsuleID); err != nil {
			return err
		}
		profile, err = reader.GetUserProfile(ctx, target.owner)
		return err
	})
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return capsule.State == domain.CapsuleReady && capsule.ProviderResourceID == target.resourceID &&
		profile.CapsuleGitHubAccess, nil
}

func (s *Service) githubAccessFailed(
	capsuleID domain.CapsuleID, expires time.Time, attempt int, retry time.Duration, cause error,
) {
	now := s.clock.Now().UTC()
	s.githubAppMu.Lock()
	if s.githubAccessIssues == nil {
		s.githubAccessIssues = map[domain.CapsuleID]githubAccessIssue{}
	}
	issue, ok := s.githubAccessIssues[capsuleID]
	if !ok {
		issue.since = now
	}
	if !expires.IsZero() {
		issue.expires = expires
	}
	record := !issue.recorded
	issue.recorded = true
	s.githubAccessIssues[capsuleID] = issue
	logger := s.githubRefreshLog
	s.githubAppMu.Unlock()
	if logger != nil {
		logger.Printf("WARNING: GitHub token refresh for Capsule %s failed (attempt %d, next in %s): %v",
			capsuleID, attempt, retry, cause)
	}
	if record {
		var data []byte
		if !issue.expires.IsZero() {
			data, _ = json.Marshal(map[string]string{"expiresAt": issue.expires.UTC().Format(time.RFC3339)})
		}
		s.recordGitHubAccessEvent(capsuleID, githubAccessFailingEvent, data)
	}
}

func (s *Service) githubAccessDelivered(capsuleID domain.CapsuleID) {
	s.githubAppMu.Lock()
	issue, ok := s.githubAccessIssues[capsuleID]
	delete(s.githubAccessIssues, capsuleID)
	logger := s.githubRefreshLog
	s.githubAppMu.Unlock()
	if !ok || !issue.recorded {
		return
	}
	if logger != nil {
		logger.Printf("GitHub token refresh for Capsule %s succeeded again", capsuleID)
	}
	s.recordGitHubAccessEvent(capsuleID, githubAccessRestoredEvent, nil)
}

func (s *Service) githubAccessEnded(capsuleID domain.CapsuleID) {
	s.githubAppMu.Lock()
	defer s.githubAppMu.Unlock()
	delete(s.githubAccessIssues, capsuleID)
}

const (
	githubAccessFailingEvent  = "capsule.github_access_failing"
	githubAccessRestoredEvent = "capsule.github_access_restored"
)

// recordGitHubAccessEvent appends a Capsule event without changing the
// Capsule. Its data never holds the token.
func (s *Service) recordGitHubAccessEvent(capsuleID domain.CapsuleID, eventType string, data []byte) {
	s.githubAppMu.Lock()
	parent := s.githubAppCtx
	s.githubAppMu.Unlock()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(principal.WithSystem(context.WithoutCancel(parent)), 30*time.Second)
	defer cancel()
	_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
		capsule, err := tx.GetCapsule(ctx, capsuleID)
		if err != nil {
			return err
		}
		return s.appendEvent(ctx, tx, "capsule", string(capsuleID), eventType, capsule.ResourceVersion, data)
	})
}

// CapsuleGitHubAccessView is a Capsule whose GitHub token refresh is
// failing. State is "refresh_failing" while the token in the Capsule may
// still work and "expired" once it has expired.
type CapsuleGitHubAccessView struct {
	State     string `json:"state"`
	Since     string `json:"since"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// CapsuleGitHubAccessIssues returns the Capsules among ids whose token
// refresh is failing.
// The caller has already authorized reading those Capsules.
func (s *Service) CapsuleGitHubAccessIssues(
	ctx context.Context, ids []domain.CapsuleID,
) (map[domain.CapsuleID]CapsuleGitHubAccessView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	now := s.clock.Now()
	s.githubAppMu.Lock()
	defer s.githubAppMu.Unlock()
	if len(s.githubAccessIssues) == 0 {
		return nil, nil
	}
	out := map[domain.CapsuleID]CapsuleGitHubAccessView{}
	for _, id := range ids {
		issue, ok := s.githubAccessIssues[id]
		if !ok {
			continue
		}
		view := CapsuleGitHubAccessView{State: "refresh_failing", Since: issue.since.UTC().Format(time.RFC3339)}
		expired := !now.Before(issue.since.Add(time.Hour))
		if !issue.expires.IsZero() {
			view.ExpiresAt = issue.expires.UTC().Format(time.RFC3339)
			expired = !now.Before(issue.expires)
		}
		if expired {
			view.State = "expired"
		}
		out[id] = view
	}
	return out, nil
}

func sleepContext(ctx context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Service) dropGitHubRefresh(resourceID string, generation uint64) {
	s.githubAppMu.Lock()
	defer s.githubAppMu.Unlock()
	slot, ok := s.githubRefresh[resourceID]
	if ok && slot.generation == generation {
		delete(s.githubRefresh, resourceID)
	}
}
