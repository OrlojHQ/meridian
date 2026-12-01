package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/grokauth"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/providergateway"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type fakeGrokAuth struct {
	t            *testing.T
	server       *httptest.Server
	mu           sync.Mutex
	pollErrors   []string
	email        string
	sub          string
	refreshCount int
	activeRef    string
	invalidGrant bool
	revoked      []string
	revokeStatus int
}

func newFakeGrokAuth(t *testing.T) *fakeGrokAuth {
	t.Helper()
	f := &fakeGrokAuth{
		t:            t,
		email:        "grok-dev@example.com",
		sub:          "user-grok-1",
		revokeStatus: http.StatusOK,
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeGrokAuth) client(now func() time.Time) *grokauth.Client {
	c := grokauth.New()
	c.AuthBase = f.server.URL
	c.AllowedHosts = []string{"127.0.0.1", "localhost"}
	c.HTTP = f.server.Client()
	if now != nil {
		c.Now = now
	}
	return c
}

func (f *fakeGrokAuth) idToken(sub, email string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	body, _ := json.Marshal(map[string]string{"sub": sub, "email": email})
	return header + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func (f *fakeGrokAuth) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	switch r.URL.Path {
	case "/oauth2/device/code":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code":               "dev-secret-code",
			"user_code":                 "GRK-4242",
			"verification_uri":          f.server.URL + "/device",
			"verification_uri_complete": f.server.URL + "/device?user_code=GRK-4242",
			"expires_in":                600,
			"interval":                  1,
		})
	case "/oauth2/token":
		if r.PostForm.Get("grant_type") == grokauth.DeviceGrantType {
			if len(f.pollErrors) > 0 {
				next := f.pollErrors[0]
				f.pollErrors = f.pollErrors[1:]
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": next})
				return
			}
			f.activeRef = "refresh-initial"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-initial",
				"refresh_token": f.activeRef,
				"id_token":      f.idToken(f.sub, f.email),
				"expires_in":    3600,
			})
			return
		}
		if r.PostForm.Get("grant_type") == "refresh_token" {
			if f.invalidGrant || (f.activeRef != "" && r.PostForm.Get("refresh_token") != f.activeRef) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			f.refreshCount++
			f.activeRef = fmt.Sprintf("refresh-r%d", f.refreshCount)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  fmt.Sprintf("access-r%d", f.refreshCount),
				"refresh_token": f.activeRef,
				"expires_in":    3600,
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	case "/oauth2/revoke":
		f.revoked = append(f.revoked, r.PostForm.Get("token"))
		w.WriteHeader(f.revokeStatus)
	default:
		http.NotFound(w, r)
	}
}

type mutableClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func grokService(t *testing.T) (*Service, ports.Store, *fakeGrokAuth, *mutableClock) {
	t.Helper()
	ctx := operatorContext()
	dataDir := t.TempDir()
	db, err := sqlite.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "keys", "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(key.Zero)
	clk := &mutableClock{now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := NewService(db, clk, &connectionIDs{}, connectionQueue{})
	s.ConfigureSecrets(key)
	if err := s.ConfigureProviderGateway("https://meridian.example", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.CloseProviderGateway)
	f := newFakeGrokAuth(t)
	s.ConfigureGrok(f.client(clk.Now))
	s.grok.pollInterval = 5 * time.Millisecond
	t.Cleanup(s.CloseGrok)
	return s, db, f, clk
}

func waitGrokSignIn(t *testing.T, s *Service, id string) GrokSignIn {
	t.Helper()
	ctx := operatorContext()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		view, err := s.GrokSignInStatus(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if view.State != GrokSignInPending {
			return view
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("Grok sign-in %s did not finish in time", id)
	return GrokSignIn{}
}

func TestGrokSignInStoresSealedTokensAndRotatesSingleUseRefresh(t *testing.T) {
	ctx := operatorContext()
	s, db, f, clk := grokService(t)
	if !s.GrokAvailable() {
		t.Fatal("Grok sign-in unavailable")
	}

	f.mu.Lock()
	f.pollErrors = []string{"authorization_pending", "slow_down"}
	f.mu.Unlock()

	started, err := s.StartGrokSignIn(ctx, "", "ui")
	if err != nil {
		t.Fatal(err)
	}
	if started.State != GrokSignInPending || started.UserCode != "GRK-4242" || !strings.HasSuffix(started.VerificationURIComplete, "user_code=GRK-4242") {
		t.Fatalf("started = %+v", started)
	}
	encoded, _ := json.Marshal(started)
	if bytes.Contains(encoded, []byte("dev-secret-code")) {
		t.Fatalf("device_code leaked into public view: %s", encoded)
	}

	done := waitGrokSignIn(t, s, started.ID)
	if done.State != GrokSignInCompleted || done.ConnectionID == "" || done.Account != "grok-dev@example.com" {
		t.Fatalf("done = %+v", done)
	}

	var stored domain.ProviderConnection
	if err := db.View(ctx, func(r ports.Reader) error {
		var err error
		stored, err = r.GetProviderConnection(ctx, done.ConnectionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored.Provider != providergateway.Grok || stored.Account != "grok-dev@example.com" || stored.CredentialGeneration != 1 ||
		bytes.Contains(stored.Ciphertext, []byte("refresh-initial")) || bytes.Contains(stored.Ciphertext, []byte("access-initial")) {
		t.Fatalf("stored = %+v", stored)
	}

	// Token is fresh: no refresh yet.
	token, err := s.grokAccess(ctx, stored.ID, false)
	if err != nil || token != "access-initial" {
		t.Fatalf("fresh access = %q, %v", token, err)
	}

	// Advance into the 5-minute refresh window and fire concurrent callers:
	// single-use refresh token must be rotated exactly once and persisted.
	clk.Advance(56 * time.Minute)
	var wg sync.WaitGroup
	tokens := make([]string, 6)
	errs := make([]error, 6)
	for i := range tokens {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tokens[idx], errs[idx] = s.grokAccess(ctx, stored.ID, false)
		}(i)
	}
	wg.Wait()
	for i := range tokens {
		if errs[i] != nil || tokens[i] != "access-r1" {
			t.Fatalf("concurrent access[%d] = %q, %v", i, tokens[i], errs[i])
		}
	}
	f.mu.Lock()
	refreshes := f.refreshCount
	f.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refreshCount = %d, want 1 (single-flight rotation)", refreshes)
	}

	// Rotation bumps CredentialGeneration without bumping ResourceVersion.
	var rotated domain.ProviderConnection
	_ = db.View(ctx, func(r ports.Reader) error {
		rotated, err = r.GetProviderConnection(ctx, stored.ID)
		return err
	})
	if rotated.CredentialGeneration != 2 || rotated.ResourceVersion != stored.ResourceVersion {
		t.Fatalf("rotated = gen %d rv %d, want gen 2 rv %d", rotated.CredentialGeneration, rotated.ResourceVersion, stored.ResourceVersion)
	}

	// Forced refresh (e.g. after upstream 401) uses rotated refresh-r1 -> refresh-r2.
	token, err = s.grokAccess(ctx, stored.ID, true)
	if err != nil || token != "access-r2" {
		t.Fatalf("forced refresh = %q, %v", token, err)
	}

	// Invalid grant marks NeedsSignIn and surfaces ErrSignInRequired.
	f.mu.Lock()
	f.invalidGrant = true
	f.mu.Unlock()
	if _, err := s.grokAccess(ctx, stored.ID, true); !errors.Is(err, providergateway.ErrSignInRequired) {
		t.Fatalf("invalid grant = %v, want ErrSignInRequired", err)
	}
	_ = db.View(ctx, func(r ports.Reader) error {
		stored, err = r.GetProviderConnection(ctx, stored.ID)
		return err
	})
	if !stored.NeedsSignIn {
		t.Fatal("expected NeedsSignIn=true after invalid_grant")
	}

	// Reauthorization clears NeedsSignIn and keeps the same connection ID.
	f.mu.Lock()
	f.invalidGrant = false
	f.email = "grok-reauth@example.com"
	f.mu.Unlock()
	reauth, err := s.StartGrokSignIn(ctx, stored.ID, "cli")
	if err != nil {
		t.Fatal(err)
	}
	reauthDone := waitGrokSignIn(t, s, reauth.ID)
	if reauthDone.State != GrokSignInCompleted || reauthDone.ConnectionID != stored.ID || reauthDone.Account != "grok-reauth@example.com" {
		t.Fatalf("reauthDone = %+v", reauthDone)
	}
	_ = db.View(ctx, func(r ports.Reader) error {
		stored, err = r.GetProviderConnection(ctx, stored.ID)
		return err
	})
	if stored.NeedsSignIn || stored.Account != "grok-reauth@example.com" {
		t.Fatalf("after reauth stored = %+v", stored)
	}
}

func TestGrokSignInCancelDeniedAndRevoke(t *testing.T) {
	ctx := operatorContext()
	s, _, f, _ := grokService(t)

	// Cancel stops a pending attempt.
	f.mu.Lock()
	f.pollErrors = []string{"authorization_pending", "authorization_pending", "authorization_pending", "authorization_pending"}
	f.mu.Unlock()
	pending, err := s.StartGrokSignIn(ctx, "", "ui")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CancelGrokSignIn(ctx, pending.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrokSignInStatus(ctx, pending.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("status after cancel = %v, want ErrNotFound", err)
	}

	// Access denied fails cleanly.
	f.mu.Lock()
	f.pollErrors = []string{"access_denied"}
	f.mu.Unlock()
	denied, err := s.StartGrokSignIn(ctx, "", "ui")
	if err != nil {
		t.Fatal(err)
	}
	deniedDone := waitGrokSignIn(t, s, denied.ID)
	if deniedDone.State != GrokSignInFailed || !strings.Contains(deniedDone.Failure, "declined") {
		t.Fatalf("deniedDone = %+v", deniedDone)
	}

	// Direct creation via PutProviderConnection is rejected.
	if _, err := s.PutProviderConnection(ctx, "", ConnectionInput{Name: "Grok", Provider: providergateway.Grok}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("direct put = %v, want ErrInvalid", err)
	}

	// Complete a sign-in, rename it, then revoke with confirmed upstream revocation.
	f.mu.Lock()
	f.pollErrors = nil
	f.mu.Unlock()
	started, err := s.StartGrokSignIn(ctx, "", "ui")
	if err != nil {
		t.Fatal(err)
	}
	done := waitGrokSignIn(t, s, started.ID)
	renamed, err := s.PutProviderConnection(ctx, done.ConnectionID, ConnectionInput{
		Name: "Work Grok", Provider: providergateway.Grok, ExpectedResourceVersion: 1,
	})
	if err != nil || renamed.Name != "Work Grok" {
		t.Fatalf("rename = %+v, %v", renamed, err)
	}
	revoked, err := s.PutProviderConnection(ctx, done.ConnectionID, ConnectionInput{
		Name: "Work Grok", Provider: providergateway.Grok, ExpectedResourceVersion: renamed.ResourceVersion, Revoked: true,
	})
	if err != nil || !revoked.Revoked || revoked.RevocationUnconfirmed {
		t.Fatalf("revoked = %+v, %v", revoked, err)
	}
	f.mu.Lock()
	gotRevoked := append([]string(nil), f.revoked...)
	f.mu.Unlock()
	if len(gotRevoked) != 1 || gotRevoked[0] != "refresh-initial" {
		t.Fatalf("upstream revoked tokens = %v, want [refresh-initial]", gotRevoked)
	}

	// Unconfirmed revocation records RevocationUnconfirmed=true while still wiping local tokens.
	f.mu.Lock()
	f.revokeStatus = http.StatusInternalServerError
	f.mu.Unlock()
	started2, err := s.StartGrokSignIn(ctx, "", "ui")
	if err != nil {
		t.Fatal(err)
	}
	done2 := waitGrokSignIn(t, s, started2.ID)
	revoked2, err := s.PutProviderConnection(ctx, done2.ConnectionID, ConnectionInput{
		Name: "Grok", Provider: providergateway.Grok, ExpectedResourceVersion: 1, Revoked: true,
	})
	if err != nil || !revoked2.Revoked || !revoked2.RevocationUnconfirmed {
		t.Fatalf("revoked2 = %+v, %v", revoked2, err)
	}
}
