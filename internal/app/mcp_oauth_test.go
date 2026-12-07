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
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestMCPOAuthInjectsAtSpawnAndNeverReturnsTheToken(t *testing.T) {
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
	started, err := service.BeginMCPOAuth(user, view.Server.ID, "127.0.0.1:8080", false, app.MCPOAuthInput{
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
	if _, err := service.BeginMCPOAuth(principal.With(ctx, other), view.Server.ID, "127.0.0.1:8080", false, app.MCPOAuthInput{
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
	started, err := service.BeginMCPOAuth(user, view.Server.ID, "127.0.0.1:8080", false, app.MCPOAuthInput{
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
