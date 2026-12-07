package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/githubapp"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

// countingPush records every token written into a Capsule. Its answer can
// be scripted per call.
type countingPush struct {
	mu     sync.Mutex
	tokens []string
	answer func(n int) error
	pushed chan string
}

func newCountingPush() *countingPush {
	return &countingPush{pushed: make(chan string, 64)}
}

func (p *countingPush) RefreshGitHubToken(_ context.Context, _, token string) error {
	p.mu.Lock()
	n := len(p.tokens) + 1
	answer := p.answer
	p.mu.Unlock()
	if answer != nil {
		if err := answer(n); err != nil {
			p.mu.Lock()
			p.tokens = append(p.tokens, "")
			p.mu.Unlock()
			return err
		}
	}
	p.mu.Lock()
	p.tokens = append(p.tokens, token)
	p.mu.Unlock()
	p.pushed <- token
	return nil
}

func (p *countingPush) delivered() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, token := range p.tokens {
		if token != "" {
			out = append(out, token)
		}
	}
	return out
}

func (p *countingPush) wait(t *testing.T) string {
	t.Helper()
	select {
	case token := <-p.pushed:
		return token
	case <-time.After(3 * time.Second):
		t.Fatalf("no token reached the Capsule; pushes = %d", len(p.tokens))
		return ""
	}
}

type refreshFixture struct {
	store     *sqlite.Store
	key       *secrets.InstallationKey
	api       *githubapp.Client
	now       time.Time
	project   domain.Project
	capsule   domain.Capsule
	mints     atomic.Int32
	failMints atomic.Int32
}

func fastGitHubRefresh(t *testing.T) {
	t.Helper()
	floor, gap, max, expiredMax := githubRefreshFloor, githubRefreshRetryGap, githubRefreshRetryMax, githubRefreshExpiredRetryMax
	githubRefreshFloor = 5 * time.Millisecond
	githubRefreshRetryGap = 2 * time.Millisecond
	githubRefreshRetryMax = 10 * time.Millisecond
	githubRefreshExpiredRetryMax = 20 * time.Millisecond
	t.Cleanup(func() {
		githubRefreshFloor, githubRefreshRetryGap = floor, gap
		githubRefreshRetryMax, githubRefreshExpiredRetryMax = max, expiredMax
	})
}

// newRefreshFixture is a Station with a GitHub App that covers
// octocat/hello and one Ready Capsule on that repository.
func newRefreshFixture(t *testing.T) *refreshFixture {
	t.Helper()
	fastGitHubRefresh(t)
	ctx := operatorContext()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key, err := secrets.OpenOrCreateKey(secrets.DefaultKeyPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(key.Zero)
	f := &refreshFixture{store: store, key: key, now: time.Date(2026, 12, 7, 0, 48, 0, 0, time.UTC)}
	pem := testAppKey(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/conversions"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 9, "slug": "meridian", "name": "Meridian", "client_id": "Iv1.public",
				"client_secret": "client-secret-value", "webhook_secret": "webhook-secret-value",
				"pem": pem, "html_url": "https://github.com/apps/meridian",
				"owner": map[string]string{"login": "octocat", "type": "User"},
			})
		case strings.Contains(r.URL.Path, "/access_tokens"):
			if f.failMints.Add(-1) >= 0 {
				http.Error(w, "unavailable", http.StatusBadGateway)
				return
			}
			n := f.mints.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": fmt.Sprintf("ghs_refreshedtokenvalue%d", n), "expires_at": time.Now().Add(time.Hour).UTC(),
			})
		case strings.Contains(r.URL.Path, "/installation"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 3, "repository_selection": "all",
				"account": map[string]string{"login": "octocat", "type": "User"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	f.api = githubapp.NewClient(server.Client()).WithBase(server.URL)
	setup := f.service(t, newCountingPush())
	begun, err := setup.BeginGitHubAppSetup(ctx, "", "http://127.0.0.1:7777", "127.0.0.1:7777")
	if err != nil {
		t.Fatal(err)
	}
	ticket := strings.TrimPrefix(begun.HandoffURL, "/github/app/handoff?ticket=")
	if _, err := setup.CompleteGitHubAppSetup(context.Background(), ticket, "code"); err != nil {
		t.Fatal(err)
	}
	f.failMints.Store(0)
	f.project = domain.Project{
		ID: "prj-refresh", OwnerUserID: domain.BootstrapOwnerID, Name: "hello",
		RepositoryURL: "https://github.com/octocat/hello", DefaultBaseBranch: "main",
		CreatedAt: f.now, UpdatedAt: f.now, ResourceVersion: 1,
	}
	f.capsule = f.insertCapsule(t, "cap-refresh", "provider-1", domain.CapsuleReady, domain.IntentReady)
	return f
}

func (f *refreshFixture) insertCapsule(
	t *testing.T, id domain.CapsuleID, resourceID string, state domain.CapsuleState, intent domain.CapsuleIntent,
) domain.Capsule {
	t.Helper()
	ctx := principal.WithSystem(context.Background())
	capsule := domain.Capsule{
		ID: id, ProjectID: f.project.ID, OwnerUserID: domain.BootstrapOwnerID,
		State: state, DesiredState: intent, ProviderResourceID: resourceID,
		CreatedAt: f.now, UpdatedAt: f.now, ResourceVersion: 1,
	}
	if err := f.store.Transact(ctx, func(tx ports.Transaction) error {
		if _, err := tx.GetProject(ctx, f.project.ID); errors.Is(err, domain.ErrNotFound) {
			if err := tx.InsertProject(ctx, f.project); err != nil {
				return err
			}
		}
		return tx.InsertCapsule(ctx, capsule)
	}); err != nil {
		t.Fatal(err)
	}
	return capsule
}

// service is one daemon lifetime on the fixture's store. Cancelling the
// returned Service's GitHub App context is a daemon stop.
func (f *refreshFixture) service(t *testing.T, push *countingPush) *Service {
	t.Helper()
	service := NewService(f.store, ghAppClock{now: f.now}, &ghAppIDs{}, ghAppQueue{})
	service.ConfigureSecrets(f.key)
	service.ConfigureGitHubApp("", f.api)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	service.StartGitHubApp(ctx)
	service.githubPush = push
	return service
}

func (f *refreshFixture) target() githubRefreshTarget {
	return githubRefreshTargetFor(f.capsule, f.project.RepositoryURL)
}

func refreshLoops(service *Service) int {
	service.githubAppMu.Lock()
	defer service.githubAppMu.Unlock()
	return len(service.githubRefresh)
}

func capsuleEventTypes(t *testing.T, store *sqlite.Store, id domain.CapsuleID) []string {
	t.Helper()
	ctx := principal.WithSystem(context.Background())
	var events []domain.Event
	if err := store.View(ctx, func(reader ports.Reader) error {
		var err error
		events, err = reader.ListEvents(ctx, "capsule", string(id))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, event := range events {
		if strings.HasPrefix(event.Type, "capsule.github_access_") {
			types = append(types, event.Type)
		}
		if strings.Contains(string(event.Data), "ghs_") {
			t.Fatalf("event %s holds a token", event.Type)
		}
	}
	return types
}

// The refresh used to try three times, fifteen seconds apart, and then stop
// for good. A short GitHub outage left a long session without a token.
func TestGitHubRefreshSurvivesFailedMintsAndStillDelivers(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	service := f.service(t, push)
	f.failMints.Store(4)
	service.scheduleGitHubRefresh(f.target(), f.now.Add(10*time.Minute))

	token := push.wait(t)
	if token != "ghs_refreshedtokenvalue1" {
		t.Fatalf("pushed %q", token)
	}
	if f.failMints.Load() >= 0 {
		t.Fatalf("mint failures left = %d", f.failMints.Load())
	}
	if refreshLoops(service) != 1 {
		t.Fatal("refresh loop did not continue after delivering")
	}
	waitFor(t, "restored event", func() bool {
		types := capsuleEventTypes(t, f.store, f.capsule.ID)
		return len(types) == 2
	})
	types := capsuleEventTypes(t, f.store, f.capsule.ID)
	if types[0] != githubAccessFailingEvent || types[1] != githubAccessRestoredEvent {
		t.Fatalf("events = %v", types)
	}
	issues, err := service.CapsuleGitHubAccessIssues(operatorContext(), []domain.CapsuleID{f.capsule.ID})
	if err != nil || len(issues) != 0 {
		t.Fatalf("issues after restore = %v %v", issues, err)
	}
}

// A push the Capsule rejects is retried too, and the expired state is
// visible while it fails.
func TestGitHubRefreshFailureIsSurfacedUntilAPushLands(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	release := make(chan struct{})
	push.answer = func(int) error {
		select {
		case <-release:
			return nil
		default:
			return errors.New("capsule unreachable")
		}
	}
	service := f.service(t, push)
	// The token in the Capsule has already expired.
	service.scheduleGitHubRefresh(f.target(), f.now.Add(-time.Minute))
	waitFor(t, "a failed attempt", func() bool {
		issues, _ := service.CapsuleGitHubAccessIssues(operatorContext(), []domain.CapsuleID{f.capsule.ID})
		return issues[f.capsule.ID].State == "expired"
	})
	issues, _ := service.CapsuleGitHubAccessIssues(operatorContext(), []domain.CapsuleID{f.capsule.ID})
	if issues[f.capsule.ID].ExpiresAt != f.now.Add(-time.Minute).Format(time.RFC3339) {
		t.Fatalf("issue = %+v", issues[f.capsule.ID])
	}
	// The event is written after the issue is published, so wait for it.
	waitFor(t, "failing event", func() bool {
		return len(capsuleEventTypes(t, f.store, f.capsule.ID)) > 0
	})
	// Later failed attempts must not add more events.
	time.Sleep(30 * time.Millisecond)
	if types := capsuleEventTypes(t, f.store, f.capsule.ID); len(types) != 1 || types[0] != githubAccessFailingEvent {
		t.Fatalf("events while failing = %v", types)
	}
	close(release)
	push.wait(t)
	waitFor(t, "issue cleared", func() bool {
		issues, _ := service.CapsuleGitHubAccessIssues(operatorContext(), []domain.CapsuleID{f.capsule.ID})
		return len(issues) == 0
	})
}

// Refresh loops live in memory. After a daemon restart, sessions that kept
// running get their refresh back; a Paused Capsule does not.
func TestGitHubRefreshIsReArmedAfterADaemonRestart(t *testing.T) {
	f := newRefreshFixture(t)
	paused := f.insertCapsule(t, "cap-paused", "provider-paused", domain.CapsulePaused, domain.IntentPaused)
	before := f.service(t, newCountingPush())
	before.scheduleGitHubRefresh(f.target(), f.now.Add(time.Hour))
	before.githubAppMu.Lock()
	stopDaemon := before.githubRefresh["provider-1"].cancel
	before.githubAppMu.Unlock()
	stopDaemon()

	push := newCountingPush()
	after := f.service(t, push)
	if err := after.RecoverGitHubRefresh(principal.WithSystem(context.Background())); err != nil {
		t.Fatal(err)
	}
	push.wait(t)
	after.githubAppMu.Lock()
	_, ready := after.githubRefresh["provider-1"]
	_, resumed := after.githubRefresh[paused.ProviderResourceID]
	after.githubAppMu.Unlock()
	if !ready || resumed {
		t.Fatalf("re-armed Ready=%v Paused=%v", ready, resumed)
	}
	if err := after.RecoverGitHubRefresh(principal.WithSystem(context.Background())); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if got := push.delivered(); len(got) != 1 {
		t.Fatalf("a second recovery started another loop: %v", got)
	}
}

// A Capsule that never received a token says so, and the re-armed refresh
// ends without giving it one.
func TestGitHubRefreshEndsForACapsuleWithoutAToken(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	push.answer = func(int) error { return fmt.Errorf("%w: conflict", domain.ErrNoGitHubToken) }
	service := f.service(t, push)
	if err := service.EnsureGitHubRefresh(principal.WithSystem(context.Background()), f.capsule); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "loop to end", func() bool { return refreshLoops(service) == 0 })
	issues, _ := service.CapsuleGitHubAccessIssues(operatorContext(), []domain.CapsuleID{f.capsule.ID})
	if len(issues) != 0 || len(capsuleEventTypes(t, f.store, f.capsule.ID)) != 0 {
		t.Fatalf("a Capsule without a token was reported as failing: %v", issues)
	}
}

// Pausing stops the refresh. Resuming re-arms it and writes a fresh token
// at once, so a Capsule whose old token expired while paused works again.
func TestGitHubRefreshIsReArmedAfterPauseAndResume(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	service := f.service(t, push)
	reconciler := &Reconciler{store: f.store, clock: ghAppClock{now: f.now}, ids: &ghAppIDs{}}
	reconciler.OnGitHubRefreshStop(service.StopGitHubRefresh)
	reconciler.OnGitHubRefreshStart(service.EnsureGitHubRefresh)
	service.scheduleGitHubRefresh(f.target(), f.now.Add(time.Hour))
	ctx := principal.WithSystem(context.Background())

	capsule := f.capsule
	previous := capsule.ResourceVersion
	capsule.ResourceVersion++
	if err := capsule.Transition(domain.CapsulePaused, f.now); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.saveCapsule(ctx, capsule, previous, "capsule.paused"); err != nil {
		t.Fatal(err)
	}
	if refreshLoops(service) != 0 {
		t.Fatal("pause left the refresh running")
	}
	previous = capsule.ResourceVersion
	capsule.ResourceVersion++
	if err := capsule.Transition(domain.CapsuleReady, f.now); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.saveCapsule(ctx, capsule, previous, "capsule.ready"); err != nil {
		t.Fatal(err)
	}
	push.wait(t)
	if refreshLoops(service) != 1 {
		t.Fatal("resume did not re-arm the refresh")
	}
}

// Two sessions in one Capsule each schedule a refresh. One loop survives.
func TestTwoSessionsInOneCapsuleKeepOneRefreshLoop(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	service := f.service(t, push)
	expires := f.now.Add(10 * time.Minute)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			service.scheduleGitHubRefresh(f.target(), expires)
		}()
	}
	wg.Wait()
	push.wait(t)
	time.Sleep(50 * time.Millisecond)
	if got := push.delivered(); len(got) != 1 {
		t.Fatalf("two loops refreshed: %v", got)
	}
	if refreshLoops(service) != 1 {
		t.Fatalf("live loops = %d", refreshLoops(service))
	}
	// A session that starts while a refresh is due replaces the loop; the
	// replaced loop does not take the new one's slot with it.
	service.scheduleGitHubRefresh(f.target(), expires)
	push.wait(t)
	time.Sleep(20 * time.Millisecond)
	if refreshLoops(service) != 1 {
		t.Fatalf("live loops after a new session = %d", refreshLoops(service))
	}
}

// A refresh never writes back a cached token that expires no later than the
// one it replaces.
func TestGitHubRefreshDoesNotReuseTheTokenItReplaces(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	service := f.service(t, push)
	expires := f.now.Add(10 * time.Minute)
	service.githubAppMu.Lock()
	service.githubTokenCache = map[string]cachedGitHubToken{"octocat/hello": {
		token: "ghs_replacedtokenvalue", expires: expires, slug: "meridian", until: f.now.Add(time.Hour),
	}}
	service.githubAppMu.Unlock()
	service.scheduleGitHubRefresh(f.target(), expires)
	if got := push.wait(t); got == "ghs_replacedtokenvalue" {
		t.Fatal("refresh pushed the token it was replacing")
	}
}

// Stopping while a push is in flight does not bring the loop back.
func TestGitHubRefreshDoesNotResurrectAfterStop(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	started := make(chan struct{})
	release := make(chan struct{})
	push.answer = func(int) error {
		close(started)
		<-release
		return nil
	}
	service := f.service(t, push)
	service.scheduleGitHubRefresh(f.target(), f.now.Add(10*time.Minute))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not reach push")
	}
	service.StopGitHubRefresh("provider-1")
	close(release)
	time.Sleep(30 * time.Millisecond)
	if refreshLoops(service) != 0 {
		t.Fatal("refresh was resurrected after stop")
	}
}

// Turning Capsule GitHub access off ends the refresh, so the token in the
// Capsule expires within the hour.
func TestGitHubRefreshEndsWhenCapsuleAccessIsTurnedOff(t *testing.T) {
	f := newRefreshFixture(t)
	push := newCountingPush()
	service := f.service(t, push)
	ctx := principal.WithSystem(context.Background())
	if err := f.store.Transact(ctx, func(tx ports.Transaction) error {
		profile, err := tx.GetUserProfile(ctx, domain.BootstrapOwnerID)
		if err != nil {
			return err
		}
		previous := profile.ResourceVersion
		profile.CapsuleGitHubAccess = false
		profile.ResourceVersion++
		return tx.PutUserProfile(ctx, profile, previous)
	}); err != nil {
		t.Fatal(err)
	}
	service.scheduleGitHubRefresh(f.target(), f.now.Add(10*time.Minute))
	waitFor(t, "loop to end", func() bool { return refreshLoops(service) == 0 })
	if got := push.delivered(); len(got) != 0 {
		t.Fatalf("pushed with access off: %v", got)
	}
}

func TestSSHRemoteGetsCapsuleGitHubAccess(t *testing.T) {
	f := newRefreshFixture(t)
	service := f.service(t, newCountingPush())
	access, err := service.runtimeGitHubAccess(operatorContext(), domain.BootstrapOwnerID, "git@github.com:octocat/hello.git")
	if err != nil || access == nil || access.Token == "" {
		t.Fatalf("ssh remote access = %+v %v", access, err)
	}
}
