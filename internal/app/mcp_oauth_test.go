package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/mcpoauth"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestMCPOAuthInjectsAtSpawnAndNeverReturnsTheToken(t *testing.T) {
	mcpoauth.AllowLoopbackForTests(true)
	t.Cleanup(func() { mcpoauth.AllowLoopbackForTests(false) })
	const access = "access-token-value"
	const refresh = "refresh-token-value"
	ctx := context.Background()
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
	defer key.Zero()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), refresh) && strings.Contains(string(body), "refresh_token") {
			t.Errorf("refresh ran before the access token expired: %s", body)
		}
		fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, access, refresh)
	}))
	t.Cleanup(upstream.Close)
	pinned := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)
	runtime := &fakeMCPRuntime{pinned: pinned}
	service := app.NewService(store, &testClock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}, &testIDs{}, nopQueue{})
	service.ConfigureSecrets(key)
	broker := mcpgateway.NewBroker(store, runtime, 4)
	gateway := mcpgateway.NewGateway(broker)
	if err := service.ConfigureMCPGateway(gateway, runtime, "https://meridian.example", nil); err != nil {
		t.Fatal(err)
	}
	owner, _ := principal.User(domain.BootstrapOwnerID)
	user := principal.With(ctx, owner)
	view, err := service.CreateMCPServer(user, app.MCPServerInput{
		Name: "mail", Image: "ghcr.io/example/mcp-mail:1", IdleTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	started, err := service.BeginMCPOAuth(user, view.Server.ID, "127.0.0.1:8080", app.MCPOAuthInput{
		AuthorizeURL: "http://127.0.0.1:9/authorize", TokenURL: upstream.URL + "/token",
		ClientID: "public-client", Scopes: "tools", Mode: "env", Target: "MCP_TOKEN",
		ExpectedVersion: view.Server.ResourceVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(started.AuthorizeURL, "code_verifier") || started.LoginID == "" {
		t.Fatalf("start leaked the verifier: %+v", started)
	}
	other, _ := principal.User("usr_other")
	if _, err := service.BeginMCPOAuth(principal.With(ctx, other), view.Server.ID, "127.0.0.1:8080", app.MCPOAuthInput{
		AuthorizeURL: "http://127.0.0.1:9/authorize", TokenURL: upstream.URL + "/token",
		ClientID: "public-client", Mode: "env", Target: "MCP_TOKEN", ExpectedVersion: view.Server.ResourceVersion,
	}); err == nil {
		t.Fatal("another user started OAuth for this server")
	}
	parsed, err := url.Parse(started.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.FinishMCPOAuthCallback(context.Background(), parsed.Query().Get("state"), "authcode-1234"); err != nil {
		t.Fatal(err)
	}
	got, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(got)
	if got.Server.OAuthStatus != domain.MCPOAuthConnected || got.Server.OAuthInjection != "env:MCP_TOKEN" {
		t.Fatalf("status = %s injection = %s", got.Server.OAuthStatus, got.Server.OAuthInjection)
	}
	if strings.Contains(string(encoded), access) || strings.Contains(string(encoded), refresh) || strings.Contains(string(encoded), "authcode-1234") {
		t.Fatalf("API view leaked a token: %s", encoded)
	}
	if _, err := service.GetMCPServer(principal.With(ctx, other), view.Server.ID); err == nil {
		t.Fatal("another user read the connected server")
	}
	if _, err := service.ProbeMCPServer(user, view.Server.ID, false, got.Server.ResourceVersion); err != nil {
		t.Fatal(err)
	}
	if runtime.lastEnv["MCP_TOKEN"] != access {
		t.Fatalf("spawn env = %v", runtime.lastEnv)
	}
	if strings.Contains(fmt.Sprint(runtime.lastEnv), refresh) {
		t.Fatal("refresh token was injected")
	}
}

func TestMCPOAuthRefreshFailureNeedsReconnect(t *testing.T) {
	mcpoauth.AllowLoopbackForTests(true)
	t.Cleanup(func() { mcpoauth.AllowLoopbackForTests(false) })
	const access = "access-token-value"
	const refresh = "refresh-token-value"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":60}`, access, refresh)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"invalid_grant","error_description":%q}`, refresh)
	}))
	t.Cleanup(upstream.Close)
	ctx := context.Background()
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
	defer key.Zero()
	pinned := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("cd", 32)
	runtime := &fakeMCPRuntime{pinned: pinned}
	service := app.NewService(store, &testClock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}, &testIDs{}, nopQueue{})
	service.ConfigureSecrets(key)
	broker := mcpgateway.NewBroker(store, runtime, 4)
	if err := service.ConfigureMCPGateway(mcpgateway.NewGateway(broker), runtime, "https://meridian.example", nil); err != nil {
		t.Fatal(err)
	}
	owner, _ := principal.User(domain.BootstrapOwnerID)
	user := principal.With(ctx, owner)
	view, err := service.CreateMCPServer(user, app.MCPServerInput{
		Name: "mail", Image: "ghcr.io/example/mcp-mail:1", IdleTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	started, err := service.BeginMCPOAuth(user, view.Server.ID, "127.0.0.1:8080", app.MCPOAuthInput{
		AuthorizeURL: "http://127.0.0.1:9/authorize", TokenURL: upstream.URL + "/token",
		ClientID: "public-client", Mode: "file", Target: "/secrets/oauth",
		ExpectedVersion: view.Server.ResourceVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(started.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.FinishMCPOAuthCallback(context.Background(), parsed.Query().Get("state"), "authcode-1234"); err != nil {
		t.Fatal(err)
	}
	connected, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.ProbeMCPServer(user, view.Server.ID, false, connected.Server.ResourceVersion)
	if err == nil || strings.Contains(err.Error(), refresh) || strings.Contains(err.Error(), access) {
		t.Fatalf("refresh error = %v", err)
	}
	got, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Server.OAuthStatus != domain.MCPOAuthReconnect {
		t.Fatalf("status = %s", got.Server.OAuthStatus)
	}
	encoded, _ := json.Marshal(got)
	if strings.Contains(string(encoded), access) || strings.Contains(string(encoded), refresh) {
		t.Fatalf("reconnect view leaked a token: %s", encoded)
	}
	if _, err := service.ProbeMCPServer(user, view.Server.ID, false, got.Server.ResourceVersion); err == nil || strings.Contains(err.Error(), refresh) {
		t.Fatalf("second probe = %v", err)
	}
}

func TestMCPOAuthTransientRefreshDoesNotRequireReconnect(t *testing.T) {
	mcpoauth.AllowLoopbackForTests(true)
	t.Cleanup(func() { mcpoauth.AllowLoopbackForTests(false) })
	const access = "access-token-value"
	const refresh = "refresh-token-value"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":60}`, access, refresh)
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)
	service, runtime, user, view := oauthFixture(t, upstream.URL+"/token")
	started := beginOAuth(t, service, user, view, upstream.URL+"/token")
	parsed, _ := url.Parse(started.AuthorizeURL)
	if err := service.FinishMCPOAuthCallback(context.Background(), parsed.Query().Get("state"), "authcode-1234"); err != nil {
		t.Fatal(err)
	}
	connected, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ProbeMCPServer(user, view.Server.ID, false, connected.Server.ResourceVersion); err == nil || strings.Contains(err.Error(), refresh) {
		t.Fatalf("probe = %v", err)
	}
	got, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil || got.Server.OAuthStatus != domain.MCPOAuthConnected {
		t.Fatalf("status = %s %v", got.Server.OAuthStatus, err)
	}
	_ = runtime
}

func TestMCPOAuthRefreshIsSerialized(t *testing.T) {
	mcpoauth.AllowLoopbackForTests(true)
	t.Cleanup(func() { mcpoauth.AllowLoopbackForTests(false) })
	const access = "access-token-value"
	const refresh = "refresh-token-value"
	var refreshes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "refresh_token") {
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":60}`, access, refresh)
			return
		}
		if refreshes.Add(1) > 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":"invalid_grant","error_description":%q}`, refresh)
			return
		}
		fmt.Fprintf(w, `{"access_token":"access-token-renewed","refresh_token":"refresh-token-renewed","expires_in":3600}`)
	}))
	t.Cleanup(upstream.Close)
	service, _, user, view := oauthFixture(t, upstream.URL+"/token")
	started := beginOAuth(t, service, user, view, upstream.URL+"/token")
	parsed, _ := url.Parse(started.AuthorizeURL)
	if err := service.FinishMCPOAuthCallback(context.Background(), parsed.Query().Get("state"), "authcode-1234"); err != nil {
		t.Fatal(err)
	}
	connected, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			_, _ = service.ProbeMCPServer(user, view.Server.ID, false, connected.Server.ResourceVersion)
		}()
	}
	wg.Wait()
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes = %d", refreshes.Load())
	}
	got, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil || got.Server.OAuthStatus != domain.MCPOAuthConnected {
		t.Fatalf("status = %s %v", got.Server.OAuthStatus, err)
	}
}

func TestMCPOAuthRedirectUsesThePublicURL(t *testing.T) {
	mcpoauth.AllowLoopbackForTests(true)
	t.Cleanup(func() { mcpoauth.AllowLoopbackForTests(false) })
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(upstream.Close)
	service, _, user, view := oauthFixture(t, upstream.URL+"/token")
	if _, err := service.BeginMCPOAuth(user, view.Server.ID, "meridian.example", app.MCPOAuthInput{
		AuthorizeURL: "http://127.0.0.1:9/authorize", TokenURL: upstream.URL + "/token",
		ClientID: "public-client", Mode: "env", Target: "MCP_TOKEN", ExpectedVersion: view.Server.ResourceVersion,
	}); err == nil {
		t.Fatal("remote host was used as the redirect")
	}
	service.ConfigureMCPOAuthPublicURL("https://station.example")
	started, err := service.BeginMCPOAuth(user, view.Server.ID, "meridian.example", app.MCPOAuthInput{
		AuthorizeURL: "http://127.0.0.1:9/authorize", TokenURL: upstream.URL + "/token",
		ClientID: "public-client", Mode: "env", Target: "MCP_TOKEN", ExpectedVersion: view.Server.ResourceVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	redirect := url.QueryEscape("https://station.example/mcp-oauth/callback")
	if !strings.Contains(started.AuthorizeURL, redirect) || strings.Contains(started.AuthorizeURL, "meridian.example") {
		t.Fatalf("authorize = %s", started.AuthorizeURL)
	}
}

func TestMCPOAuthDisconnectStopsTheWarmServer(t *testing.T) {
	mcpoauth.AllowLoopbackForTests(true)
	t.Cleanup(func() { mcpoauth.AllowLoopbackForTests(false) })
	const access = "access-token-value"
	const refresh = "refresh-token-value"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, access, refresh)
	}))
	t.Cleanup(upstream.Close)
	service, runtime, user, view := oauthFixture(t, upstream.URL+"/token")
	gateway := service.MCPGateway()
	token, err := gateway.Issue(mcpgateway.Lease{
		OwnerUserID: domain.BootstrapOwnerID, CapsuleID: "capsule-mcp", ProjectID: "project-mcp",
		Allowed: []domain.MCPServerID{view.Server.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mcp-gateway/mail", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`,
	))
	request.Header.Set("Authorization", "Bearer "+token)
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("call = %d %s", recorder.Code, recorder.Body.String())
	}
	before := runtime.closes.Load()
	started := beginOAuth(t, service, user, view, upstream.URL+"/token")
	parsed, _ := url.Parse(started.AuthorizeURL)
	if err := service.FinishMCPOAuthCallback(context.Background(), parsed.Query().Get("state"), "authcode-1234"); err != nil {
		t.Fatal(err)
	}
	if runtime.closes.Load() == before {
		t.Fatal("connecting left the previous warm server running")
	}
	connected, err := service.GetMCPServer(user, view.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/mcp-gateway/mail", strings.NewReader(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list"}}`,
	))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	warm := runtime.closes.Load()
	if _, err := service.DisconnectMCPOAuth(user, view.Server.ID, connected.Server.ResourceVersion); err != nil {
		t.Fatal(err)
	}
	if runtime.closes.Load() == warm {
		t.Fatal("disconnect left the warm server running")
	}
}

func oauthFixture(t *testing.T, tokenURL string) (*app.Service, *fakeMCPRuntime, context.Context, app.MCPServerView) {
	t.Helper()
	ctx := context.Background()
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
	pinned := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)
	runtime := &fakeMCPRuntime{pinned: pinned}
	service := app.NewService(store, &testClock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}, &testIDs{}, nopQueue{})
	service.ConfigureSecrets(key)
	broker := mcpgateway.NewBroker(store, runtime, 4)
	if err := service.ConfigureMCPGateway(mcpgateway.NewGateway(broker), runtime, "https://meridian.example", nil); err != nil {
		t.Fatal(err)
	}
	owner, _ := principal.User(domain.BootstrapOwnerID)
	user := principal.With(ctx, owner)
	view, err := service.CreateMCPServer(user, app.MCPServerInput{
		Name: "mail", Image: "ghcr.io/example/mcp-mail:1", IdleTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = tokenURL
	return service, runtime, user, view
}

func beginOAuth(t *testing.T, service *app.Service, user context.Context, view app.MCPServerView, tokenURL string) app.MCPOAuthStart {
	t.Helper()
	started, err := service.BeginMCPOAuth(user, view.Server.ID, "127.0.0.1:8080", app.MCPOAuthInput{
		AuthorizeURL: "http://127.0.0.1:9/authorize", TokenURL: tokenURL,
		ClientID: "public-client", Mode: "env", Target: "MCP_TOKEN",
		ExpectedVersion: view.Server.ResourceVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	return started
}
