package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/githubapp"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

// fakeGitHubApps is a GitHub that knows several private Apps. Each App is
// installed only on its owner's account, as GitHub requires.
type fakeGitHubApps struct {
	t      *testing.T
	pem    string
	mu     sync.Mutex
	byCode map[string]fakeApp // manifest code -> App GitHub creates
	owners map[string]string  // App id -> owner login
	lookup []string           // "<app id> <owner>/<repo>" in call order
	fail   map[string]bool    // App ids whose installation lookup errors
}

type fakeApp struct {
	id     int64
	slug   string
	owner  string
	kind   string
	secret string
}

func (f *fakeGitHubApps) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app-manifests/") && strings.HasSuffix(r.URL.Path, "/conversions"):
		code := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app-manifests/"), "/conversions")
		f.mu.Lock()
		app, ok := f.byCode[code]
		if ok {
			f.owners[fmt.Sprint(app.id)] = app.owner
		}
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": app.id, "slug": app.slug, "name": app.slug, "client_id": "Iv1." + app.slug,
			"client_secret": "client-" + app.slug, "webhook_secret": app.secret, "pem": f.pem,
			"html_url": "https://github.com/apps/" + app.slug,
			"owner":    map[string]string{"login": app.owner, "type": app.kind},
		})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/installation"):
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		owner, repo := parts[1], parts[2]
		issuer := jwtIssuer(f.t, r.Header.Get("Authorization"))
		f.mu.Lock()
		f.lookup = append(f.lookup, issuer+" "+owner+"/"+repo)
		appOwner := f.owners[issuer]
		failing := f.fail[issuer]
		f.mu.Unlock()
		if failing {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		if !strings.EqualFold(appOwner, owner) {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": json.Number(installationFor(issuer)), "repository_selection": "all",
			"account": map[string]string{"login": owner, "type": "User"},
		})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app/installations/") && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/installations/"), "/access_tokens")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "ghs_installation_" + id, "expires_at": time.Now().Add(time.Hour).UTC(),
		})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGitHubApps) lookups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lookup...)
}

func (f *fakeGitHubApps) resetLookups() {
	f.mu.Lock()
	f.lookup = nil
	f.mu.Unlock()
}

// installationFor gives each App one installation id derived from its id.
func installationFor(appID string) string { return "1" + appID }

func jwtIssuer(t *testing.T, header string) string {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(header, "Bearer "), ".")
	if len(parts) != 3 {
		t.Errorf("app jwt = %q", header)
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Errorf("jwt payload: %v", err)
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Errorf("jwt claims: %v", err)
		return ""
	}
	return fmt.Sprint(claims["iss"])
}

func createGitHubApp(t *testing.T, service *Service, organization, code string) GitHubAppCompletion {
	t.Helper()
	ctx := operatorContext()
	setup, err := service.BeginGitHubAppSetup(ctx, organization, "http://127.0.0.1:7777", "127.0.0.1:7777")
	if err != nil {
		t.Fatalf("begin %q: %v", organization, err)
	}
	action, _, err := service.GitHubAppHandoff(strings.TrimPrefix(setup.HandoffURL, "/github/app/handoff?ticket="))
	if err != nil {
		t.Fatal(err)
	}
	state := action[strings.Index(action, "?state=")+len("?state="):]
	completed, err := service.CompleteGitHubAppSetup(context.Background(), state, code)
	if err != nil {
		t.Fatalf("complete %q: %v", code, err)
	}
	return completed
}

func appByOwner(t *testing.T, view GitHubAppsView, owner string) GitHubAppView {
	t.Helper()
	for _, item := range view.Apps {
		if strings.EqualFold(item.OwnerLogin, owner) {
			return item
		}
	}
	t.Fatalf("no App on %s in %+v", owner, view.Apps)
	return GitHubAppView{}
}

func TestGitHubAppsRouteEachRepositoryToItsOwnersApp(t *testing.T) {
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
	github := &fakeGitHubApps{
		t: t, pem: testAppKey(t), owners: map[string]string{},
		byCode: map[string]fakeApp{
			"user":      {id: 42, slug: "meridian-user", owner: "octocat", kind: "User", secret: "user-hook"},
			"org":       {id: 77, slug: "meridian-org", owner: "acme", kind: "Organization", secret: "org-hook"},
			"org-again": {id: 78, slug: "meridian-org-2", owner: "Acme", kind: "Organization", secret: "org-hook-2"},
		},
	}
	server := httptest.NewServer(github)
	t.Cleanup(server.Close)
	service := NewService(store, ghAppClock{now: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}, &ghAppIDs{}, ghAppQueue{})
	service.ConfigureSecrets(key)
	service.ConfigureGitHubApp("", githubapp.NewClient(server.Client()).WithBase(server.URL))
	service.ConfigureGitHub("", nil, ghAppUser{})

	createGitHubApp(t, service, "", "user")
	createGitHubApp(t, service, "acme", "org")
	view, err := service.GitHubApps(ctx)
	if err != nil || len(view.Apps) != 2 {
		t.Fatalf("apps = %+v %v", view, err)
	}
	userApp, orgApp := appByOwner(t, view, "octocat"), appByOwner(t, view, "acme")
	if userApp.ID == orgApp.ID || userApp.AppID != 42 || orgApp.AppID != 77 {
		t.Fatalf("user = %+v org = %+v", userApp, orgApp)
	}

	// Each repository gets a token from the App its owner holds, and that App
	// is asked first.
	for _, tc := range []struct{ repo, appID string }{
		{"octocat/hello", "42"},
		{"acme/widgets", "77"},
		{"ACME/gadgets", "77"},
	} {
		github.resetLookups()
		access, err := service.runtimeGitHubAccess(ctx, domain.BootstrapOwnerID, "https://github.com/"+tc.repo)
		if err != nil || access == nil || access.Token != "ghs_installation_"+installationFor(tc.appID) {
			t.Fatalf("%s access = %+v %v", tc.repo, access, err)
		}
		if calls := github.lookups(); len(calls) != 1 || !strings.HasPrefix(calls[0], tc.appID+" ") {
			t.Fatalf("%s lookups = %v", tc.repo, calls)
		}
	}

	// A repository whose owner has no App: every App is asked, none covers it,
	// and the Project page says which account needs an App.
	github.resetLookups()
	if access, err := service.runtimeGitHubAccess(ctx, domain.BootstrapOwnerID, "https://github.com/someone/else"); err != nil || access != nil {
		t.Fatalf("uncovered access = %+v %v", access, err)
	}
	if calls := github.lookups(); len(calls) != 2 {
		t.Fatalf("uncovered lookups = %v", calls)
	}
	project, err := service.CreateProjectConfigured(ctx, "else", ProjectConfiguration{
		RepositoryURL: "https://github.com/someone/else", DefaultBaseBranch: "main",
		CommitAuthorName: "Octo", CommitAuthorEmail: "octo@example.test",
	}, "project-else")
	if err != nil {
		t.Fatal(err)
	}
	status, err := service.GitHubAppAccess(ctx, project.ID)
	if err != nil || status.State != "no_app_for_owner" || status.AppOwner != "someone" || status.InstallURL != "" ||
		!strings.Contains(status.Message, "belongs to someone") {
		t.Fatalf("no owner App access = %+v %v", status, err)
	}
	covered, err := service.CreateProjectConfigured(ctx, "widgets", ProjectConfiguration{
		RepositoryURL: "https://github.com/acme/widgets", DefaultBaseBranch: "main",
		CommitAuthorName: "Octo", CommitAuthorEmail: "octo@example.test",
	}, "project-widgets")
	if err != nil {
		t.Fatal(err)
	}
	status, err = service.GitHubAppAccess(ctx, covered.ID)
	if err != nil || status.State != "ready" || status.AppSlug != "meridian-org" || status.AppOwner != "acme" {
		t.Fatalf("covered access = %+v %v", status, err)
	}

	// Creating another App for an account that has one replaces it, keeping
	// the row, without regard to case. The other account's App is untouched.
	createGitHubApp(t, service, "ACME", "org-again")
	view, err = service.GitHubApps(ctx)
	if err != nil || len(view.Apps) != 2 {
		t.Fatalf("apps after replace = %+v %v", view, err)
	}
	replaced := appByOwner(t, view, "acme")
	if replaced.ID != orgApp.ID || replaced.AppID != 78 || replaced.ResourceVersion != orgApp.ResourceVersion+1 {
		t.Fatalf("replaced = %+v was %+v", replaced, orgApp)
	}
	if again := appByOwner(t, view, "octocat"); again.ID != userApp.ID || again.AppID != 42 {
		t.Fatalf("user App changed: %+v", again)
	}

	// Webhooks: the target id chooses whose secret is checked, and only that
	// App's installations change.
	body := []byte(`{"action":"created","installation":{"id":555,"repository_selection":"selected","account":{"login":"acme","type":"Organization"}}}`)
	orgSigned := githubappSignature("org-hook-2", body)
	for _, tc := range []struct {
		target, signature string
	}{
		{"42", orgSigned}, // the user App's secret does not match
		{"77", orgSigned}, // the replaced App is gone
		{"78", githubappSignature("org-hook", body)},  // the old secret is gone
		{"78", githubappSignature("user-hook", body)}, // another App's secret
		{"", orgSigned}, // no target
	} {
		if err := service.ReceiveGitHubAppWebhook(context.Background(), "installation", tc.target, tc.signature, body); !errors.Is(err, ErrGitHubAppSignature) {
			t.Fatalf("target %q = %v", tc.target, err)
		}
	}
	if err := service.ReceiveGitHubAppWebhook(context.Background(), "installation", "78", orgSigned, body); err != nil {
		t.Fatal(err)
	}
	view, err = service.GitHubApps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := appByOwner(t, view, "acme").Installations; len(got) != 1 || got[0].ID != 555 || got[0].RepositorySelection != "selected" {
		t.Fatalf("org installations = %+v", got)
	}
	if got := appByOwner(t, view, "octocat").Installations; len(got) != 0 {
		t.Fatalf("user installations = %+v", got)
	}

	// Removing one App leaves the other working.
	if err := service.DeleteGitHubApp(ctx, replaced.ID, domain.ResourceVersion(replaced.ResourceVersion-1)); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale delete = %v", err)
	}
	if err := service.DeleteGitHubApp(ctx, replaced.ID, domain.ResourceVersion(replaced.ResourceVersion)); err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteGitHubApp(ctx, replaced.ID, domain.ResourceVersion(replaced.ResourceVersion)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
	if access, err := service.runtimeGitHubAccess(ctx, domain.BootstrapOwnerID, "https://github.com/acme/widgets"); err != nil || access != nil {
		t.Fatalf("removed App access = %+v %v", access, err)
	}
	if access, err := service.runtimeGitHubAccess(ctx, domain.BootstrapOwnerID, "https://github.com/octocat/hello"); err != nil || access == nil {
		t.Fatalf("remaining App access = %+v %v", access, err)
	}
	status, err = service.GitHubAppAccess(ctx, covered.ID)
	if err != nil || status.State != "no_app_for_owner" || status.AppOwner != "acme" {
		t.Fatalf("after removal access = %+v %v", status, err)
	}
}

func TestGitHubAppsStopAtTheLimit(t *testing.T) {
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
	github := &fakeGitHubApps{t: t, pem: testAppKey(t), owners: map[string]string{}, byCode: map[string]fakeApp{}}
	for i := 0; i <= domain.MaxGitHubApps; i++ {
		github.byCode[fmt.Sprintf("org-%d", i)] = fakeApp{
			id: int64(100 + i), slug: fmt.Sprintf("meridian-%d", i), owner: fmt.Sprintf("org-%d", i),
			kind: "Organization", secret: fmt.Sprintf("hook-%d", i),
		}
	}
	github.byCode["me"] = fakeApp{id: 500, slug: "meridian-me", owner: "octocat", kind: "User", secret: "hook-me"}
	github.byCode["org-1-again"] = fakeApp{id: 501, slug: "meridian-1b", owner: "org-1", kind: "Organization", secret: "hook-1b"}
	server := httptest.NewServer(github)
	t.Cleanup(server.Close)
	service := NewService(store, ghAppClock{now: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}, &ghAppIDs{}, ghAppQueue{})
	service.ConfigureSecrets(key)
	service.ConfigureGitHubApp("", githubapp.NewClient(server.Client()).WithBase(server.URL))

	for i := 0; i < domain.MaxGitHubApps; i++ {
		createGitHubApp(t, service, fmt.Sprintf("org-%d", i), fmt.Sprintf("org-%d", i))
	}
	// A full Station refuses to start setup for a new organization.
	if _, err := service.BeginGitHubAppSetup(ctx, fmt.Sprintf("org-%d", domain.MaxGitHubApps), "http://127.0.0.1:7777", "127.0.0.1:7777"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("begin when full = %v", err)
	}
	// Replacing an account's App is still allowed.
	createGitHubApp(t, service, "ORG-1", "org-1-again")
	// The user's own account is learned only when GitHub returns the App, so
	// setup starts and completion refuses.
	setup, err := service.BeginGitHubAppSetup(ctx, "", "http://127.0.0.1:7777", "127.0.0.1:7777")
	if err != nil {
		t.Fatal(err)
	}
	action, _, err := service.GitHubAppHandoff(strings.TrimPrefix(setup.HandoffURL, "/github/app/handoff?ticket="))
	if err != nil {
		t.Fatal(err)
	}
	state := action[strings.Index(action, "?state=")+len("?state="):]
	if _, err := service.CompleteGitHubAppSetup(principal.WithSystem(context.Background()), state, "me"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("complete when full = %v", err)
	}
	view, err := service.GitHubApps(ctx)
	if err != nil || len(view.Apps) != domain.MaxGitHubApps || appByOwner(t, view, "org-1").AppID != 501 {
		t.Fatalf("apps = %d %v", len(view.Apps), err)
	}
}

func TestIsSelfAppAuthorKnowsEveryStationApp(t *testing.T) {
	slugs := []string{"meridian-user", "meridian-org"}
	for _, author := range []string{"meridian-user[bot]", "Meridian-Org[bot]", "meridian-org"} {
		if !isSelfAppAuthor(author, slugs) {
			t.Fatalf("%s is a Station App", author)
		}
	}
	for _, author := range []string{"octocat", "other-app[bot]", ""} {
		if isSelfAppAuthor(author, slugs) {
			t.Fatalf("%s is not a Station App", author)
		}
	}
	if isSelfAppAuthor("meridian[bot]", nil) {
		t.Fatal("no Apps means no self author")
	}
}

// When the owner's App cannot be asked, another App saying "not installed"
// does not make the Project page claim the App is not installed.
func TestGitHubAppsDoNotGuessNotInstalledWhenTheOwnersAppCannotBeAsked(t *testing.T) {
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
	github := &fakeGitHubApps{
		t: t, pem: testAppKey(t), owners: map[string]string{}, fail: map[string]bool{"77": true},
		byCode: map[string]fakeApp{
			"user": {id: 42, slug: "meridian-user", owner: "octocat", kind: "User", secret: "user-hook"},
			"org":  {id: 77, slug: "meridian-org", owner: "acme", kind: "Organization", secret: "org-hook"},
		},
	}
	server := httptest.NewServer(github)
	t.Cleanup(server.Close)
	service := NewService(store, ghAppClock{now: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}, &ghAppIDs{}, ghAppQueue{})
	service.ConfigureSecrets(key)
	service.ConfigureGitHubApp("", githubapp.NewClient(server.Client()).WithBase(server.URL))
	service.ConfigureGitHub("", nil, ghAppUser{})
	createGitHubApp(t, service, "", "user")
	createGitHubApp(t, service, "acme", "org")

	project, err := service.CreateProjectConfigured(ctx, "widgets", ProjectConfiguration{
		RepositoryURL: "https://github.com/acme/widgets", DefaultBaseBranch: "main",
		CommitAuthorName: "Octo", CommitAuthorEmail: "octo@example.test",
	}, "project-widgets")
	if err != nil {
		t.Fatal(err)
	}
	status, err := service.GitHubAppAccess(ctx, project.ID)
	if err != nil || status.State != "unavailable" || status.AppOwner != "acme" {
		t.Fatalf("access = %+v %v", status, err)
	}
	if _, _, _, covered, err := service.mintInstallationToken(ctx, "https://github.com/acme/widgets"); covered || err == nil {
		t.Fatalf("mint covered=%v err=%v", covered, err)
	}
}
