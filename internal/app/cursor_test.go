package app

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/cursorauth"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/providergateway"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type fakeCursorAuth struct {
	server       *httptest.Server
	mu           sync.Mutex
	pendingPolls int
	email        string
	sub          string
	refreshCount int
	shouldLogout bool
	validAPIKey  string
	now          func() time.Time
}

func newFakeCursorAuth(t *testing.T, now func() time.Time) *fakeCursorAuth {
	t.Helper()
	f := &fakeCursorAuth{
		email:       "ultra@example.com",
		sub:         "auth0|cursor-ultra-1",
		validAPIKey: "key_cursor_ultra_secret",
		now:         now,
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeCursorAuth) client() *cursorauth.Client {
	c := cursorauth.New()
	c.APIBase = f.server.URL
	c.WebsiteBase = f.server.URL
	c.AllowedHosts = []string{"127.0.0.1", "localhost"}
	c.HTTP = f.server.Client()
	c.Now = f.now
	return c
}

func (f *fakeCursorAuth) jwt(exp time.Time) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	body, _ := json.Marshal(map[string]any{"sub": f.sub, "exp": exp.Unix()})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func (f *fakeCursorAuth) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/auth/poll":
		if f.pendingPolls > 0 {
			f.pendingPolls--
			w.WriteHeader(http.StatusNotFound)
			return
		}
		tok := f.jwt(f.now().Add(time.Hour))
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  tok,
			"refreshToken": "cursor-rt-1",
			"authId":       f.sub,
		})
	case "/auth/exchange_user_api_key":
		if r.Header.Get("Authorization") != "Bearer "+f.validAPIKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.refreshCount++
		tok := f.jwt(f.now().Add(time.Hour))
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  tok,
			"refreshToken": fmt.Sprintf("cursor-key-rt-%d", f.refreshCount),
		})
	case "/oauth/token":
		if f.shouldLogout {
			_ = json.NewEncoder(w).Encode(map[string]any{"shouldLogout": true, "error": "revoked"})
			return
		}
		f.refreshCount++
		tok := f.jwt(f.now().Add(2 * time.Hour))
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":  tok,
			"refresh_token": fmt.Sprintf("cursor-rt-rotated-%d", f.refreshCount),
		})
	case "/aiserver.v1.DashboardService/GetMe":
		_ = json.NewEncoder(w).Encode(map[string]string{
			"authId": f.sub,
			"email":  f.email,
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newCursorTestService(t *testing.T) (*Service, *fakeCursorAuth, *mutableClock) {
	t.Helper()
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	clk := &mutableClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	s := NewService(store, clk, &connectionIDs{}, connectionQueue{})
	key, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "keys", "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(key.Zero)
	s.ConfigureSecrets(key)
	if err := s.ConfigureProviderGateway("https://meridian.example", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.CloseProviderGateway)
	f := newFakeCursorAuth(t, clk.Now)
	s.ConfigureCursor(f.client())
	s.cursor.pollInterval = 5 * time.Millisecond
	t.Cleanup(s.CloseCursor)
	return s, f, clk
}

func TestCursorSignInRefreshAndNeedsSignIn(t *testing.T) {
	s, f, clk := newCursorTestService(t)
	f.pendingPolls = 1
	ctx := operatorContext()

	if !s.CursorAvailable() {
		t.Fatal("expected CursorAvailable")
	}
	started, err := s.StartCursorSignIn(ctx, "")
	if err != nil {
		t.Fatalf("StartCursorSignIn: %v", err)
	}
	if started.State != CursorSignInPending || !strings.Contains(started.AuthorizationURL, "/loginDeepControl?") {
		t.Fatalf("unexpected start view: %+v", started)
	}

	var done CursorSignIn
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		done, err = s.CursorSignInStatus(ctx, started.ID)
		if err != nil {
			t.Fatal(err)
		}
		if done.State == CursorSignInCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if done.State != CursorSignInCompleted || done.Account != "ultra@example.com" || done.ConnectionID == "" {
		t.Fatalf("sign-in did not complete: %+v", done)
	}

	// Verify stored connection metadata and refresh near expiry.
	items, err := s.ListProviderConnections(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("ListProviderConnections = %+v, %v", items, err)
	}
	if items[0].Provider != providergateway.Cursor || items[0].CredentialKind != providergateway.CredentialOAuth || items[0].Account != "ultra@example.com" {
		t.Fatalf("unexpected stored connection: %+v", items[0])
	}

	// Advance near expiry -> triggers OAuth refresh.
	clk.Advance(58 * time.Minute)
	if _, err := s.cursorAccess(ctx, done.ConnectionID, false); err != nil {
		t.Fatalf("cursorAccess refresh: %v", err)
	}
	if f.refreshCount != 1 {
		t.Fatalf("refreshCount = %d, want 1", f.refreshCount)
	}

	// Server demands logout -> marks needsSignIn.
	f.shouldLogout = true
	if _, err := s.cursorAccess(ctx, done.ConnectionID, true); !errors.Is(err, providergateway.ErrSignInRequired) {
		t.Fatalf("forced refresh after logout = %v, want ErrSignInRequired", err)
	}
	items, _ = s.ListProviderConnections(ctx)
	if !items[0].NeedsSignIn {
		t.Fatal("expected NeedsSignIn=true after shouldLogout")
	}

	// Rename & revoke.
	renamed, err := s.PutProviderConnection(ctx, done.ConnectionID, ConnectionInput{
		Name: "Cursor Ultra", Provider: providergateway.Cursor, ExpectedResourceVersion: items[0].ResourceVersion,
	})
	if err != nil || renamed.Name != "Cursor Ultra" {
		t.Fatalf("rename = %+v, %v", renamed, err)
	}
	revoked, err := s.PutProviderConnection(ctx, done.ConnectionID, ConnectionInput{
		Name: "Cursor Ultra", Provider: providergateway.Cursor, ExpectedResourceVersion: renamed.ResourceVersion, Revoked: true,
	})
	if err != nil || !revoked.Revoked {
		t.Fatalf("revoke = %+v, %v", revoked, err)
	}
}

func TestCursorAPIKeyCreateAndRefresh(t *testing.T) {
	s, f, clk := newCursorTestService(t)
	ctx := operatorContext()

	// Invalid key rejected.
	if _, err := s.PutProviderConnection(ctx, "", ConnectionInput{
		Name: "Cursor Key", Provider: providergateway.Cursor, APIKey: "invalid",
	}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid key err = %v, want ErrInvalid", err)
	}

	// Valid key exchanged and sealed.
	saved, err := s.PutProviderConnection(ctx, "", ConnectionInput{
		Name: "Cursor Key", Provider: providergateway.Cursor, APIKey: f.validAPIKey,
	})
	if err != nil {
		t.Fatalf("save Cursor API key: %v", err)
	}
	if saved.Provider != providergateway.Cursor || saved.CredentialKind != "" || saved.Account != "ultra@example.com" {
		t.Fatalf("unexpected saved API key connection: %+v", saved)
	}

	// Refresh re-exchanges stored API key cleanly.
	clk.Advance(58 * time.Minute)
	if _, err := s.cursorAccess(ctx, saved.ID, false); err != nil {
		t.Fatalf("cursorAccess API key refresh: %v", err)
	}
	if f.refreshCount != 2 {
		t.Fatalf("refreshCount = %d, want 2 (initial exchange + refresh)", f.refreshCount)
	}
}

// TestCursorConnectionEnablesGrokThread is the server check behind Grok Build
// Thread mode. A Cursor browser sign-in and a Cursor API key can both be
// granted to grok and are delivered as a gateway lease. Other harnesses still
// reject cursor, and grok still rejects an OpenAI connection.
func TestCursorConnectionEnablesGrokThread(t *testing.T) {
	s, f, _ := newCursorTestService(t)
	ctx := operatorContext()
	project, err := s.CreateProject(ctx, "project", "project-cursor-grok")
	if err != nil {
		t.Fatal(err)
	}
	started, err := s.StartCursorSignIn(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var signedIn CursorSignIn
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		signedIn, err = s.CursorSignInStatus(ctx, started.ID)
		if err != nil {
			t.Fatal(err)
		}
		if signedIn.State == CursorSignInCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if signedIn.State != CursorSignInCompleted || signedIn.ConnectionID == "" {
		t.Fatalf("sign-in did not complete: %+v", signedIn)
	}
	apiKey, err := s.PutProviderConnection(ctx, "", ConnectionInput{
		Name: "Cursor Key", Provider: providergateway.Cursor, APIKey: f.validAPIKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if apiKey.CredentialKind != "" || apiKey.Provider != providergateway.Cursor {
		t.Fatalf("api key connection = %+v", apiKey)
	}

	for _, harness := range []string{"claude", "codex", "opencode", "pi", "dsh", "agy"} {
		for _, id := range []string{signedIn.ConnectionID, apiKey.ID} {
			if err := s.GrantProviderConnection(ctx, project.ID, harness, id); !errors.Is(err, domain.ErrInvalid) {
				t.Errorf("%s accepted cursor connection %s: %v", harness, id, err)
			}
		}
	}

	capsule := domain.Capsule{ID: "capsule-grok", ProjectID: project.ID, State: domain.CapsuleReady}
	for _, id := range []string{signedIn.ConnectionID, apiKey.ID} {
		if err := s.GrantProviderConnection(ctx, project.ID, "grok", id); err != nil {
			t.Fatalf("grant %s to grok: %v", id, err)
		}
		for _, harness := range []string{"grok", "grok-structured"} {
			runtime, err := s.runtimeProviderConnection(ctx, capsule, harness)
			if err != nil {
				t.Fatalf("runtime %s: %v", harness, err)
			}
			if runtime.Provider != providergateway.Cursor ||
				runtime.URL != "https://meridian.example/provider-gateway/cursor" ||
				len(runtime.Token) != 64 || strings.Contains(runtime.Token, f.validAPIKey) {
				t.Fatalf("runtime %s = %+v", harness, runtime)
			}
		}
	}

	xai, err := s.PutProviderConnection(ctx, "", ConnectionInput{
		Name: "xAI", Provider: providergateway.XAI, APIKey: "xai-test-key-value",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.GrantProviderConnection(ctx, project.ID, "grok", xai.ID); err != nil {
		t.Fatalf("xai grant: %v", err)
	}
	runtime, err := s.runtimeProviderConnection(ctx, capsule, "grok")
	if err != nil || runtime.Provider != providergateway.XAI || !strings.HasSuffix(runtime.URL, "/xai") {
		t.Fatalf("xai runtime = %+v %v", runtime, err)
	}
	openai, err := s.PutProviderConnection(ctx, "", ConnectionInput{
		Name: "OpenAI", Provider: providergateway.OpenAI, APIKey: "sk-test-openai-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.GrantProviderConnection(ctx, project.ID, "grok", openai.ID); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("grok accepted openai: %v", err)
	}
}
