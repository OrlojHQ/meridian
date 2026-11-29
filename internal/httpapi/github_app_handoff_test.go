package httpapi_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/githubapp"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestGitHubAppHandoffPostsOnlyToGitHub(t *testing.T) {
	ctx := principal.With(context.Background(), principal.Owner())
	dir := t.TempDir()
	db, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key, err := secrets.OpenOrCreateKey(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service := app.NewService(db, clock{}, &ids{}, discardQueue{})
	service.ConfigureSecrets(key)
	setup, err := service.BeginGitHubAppSetup(ctx, "", "http://127.0.0.1:7777", "127.0.0.1:7777")
	if err != nil {
		t.Fatal(err)
	}
	const bearer = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	token, err := apiauth.ParseToken(bearer)
	if err != nil {
		t.Fatal(err)
	}
	handler := httpapi.New(service, token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, setup.HandoffURL, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.Code, response.Body.String())
	}
	csp := response.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action https://github.com") || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "form-action 'self'") || strings.Contains(csp, "form-action *") {
		t.Fatalf("csp = %q", csp)
	}
	body := response.Body.String()
	if !strings.Contains(body, `action="https://github.com/settings/apps/new?state=`) || strings.Contains(body, "PRIVATE KEY") {
		t.Fatalf("body = %s", body)
	}
	complete := httptest.NewRecorder()
	handler.ServeHTTP(complete, httptest.NewRequest(http.MethodGet, "/github/app/setup-complete", nil))
	if complete.Code != http.StatusOK || !strings.Contains(complete.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("setup-complete status=%d csp=%q", complete.Code, complete.Header().Get("Content-Security-Policy"))
	}
	if !strings.Contains(complete.Body.String(), "Close this tab and return to Meridian") ||
		!strings.Contains(complete.Body.String(), "/ui/settings/account?github_app=installed#github-app") {
		t.Fatalf("setup-complete body = %s", complete.Body.String())
	}
	large := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/github/app/webhook", strings.NewReader(strings.Repeat("x", 1<<20+1)))
	handler.ServeHTTP(large, request)
	if large.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized webhook = %d", large.Code)
	}
}

func TestGitHubAppCallbackContinuesToInstallStep(t *testing.T) {
	ctx := principal.With(context.Background(), principal.Owner())
	dir := t.TempDir()
	db, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key, err := secrets.OpenOrCreateKey(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	appKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(appKey)}))
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app-manifests/one-time-code/conversions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 99, "slug": "meridian-demo", "name": "Meridian-demo",
			"client_id": "Iv1.demo", "client_secret": "cs", "webhook_secret": "ws",
			"pem": pemKey, "html_url": "https://github.com/apps/meridian-demo",
			"owner": map[string]any{"login": "octocat", "type": "User"},
		})
	}))
	defer github.Close()

	service := app.NewService(db, clock{}, &ids{}, discardQueue{})
	service.ConfigureSecrets(key)
	service.ConfigureGitHubApp("", githubapp.NewClient(github.Client()).WithBase(github.URL))
	setup, err := service.BeginGitHubAppSetup(ctx, "", "http://127.0.0.1:7777", "127.0.0.1:7777")
	if err != nil {
		t.Fatal(err)
	}
	state := strings.TrimPrefix(setup.HandoffURL, "/github/app/handoff?ticket=")
	const bearer = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	token, err := apiauth.ParseToken(bearer)
	if err != nil {
		t.Fatal(err)
	}
	handler := httpapi.New(service, token)
	callback := httptest.NewRecorder()
	handler.ServeHTTP(callback, httptest.NewRequest(http.MethodGet, "/github/app/callback?code=one-time-code&state="+state, nil))
	if callback.Code != http.StatusOK {
		t.Fatalf("callback status = %d body = %s", callback.Code, callback.Body.String())
	}
	csp := callback.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("callback csp = %q", csp)
	}
	body := callback.Body.String()
	if !strings.Contains(body, `href="https://github.com/apps/meridian-demo/installations/new"`) ||
		!strings.Contains(body, "Step 1 of 2 complete") ||
		strings.Contains(body, "PRIVATE KEY") {
		t.Fatalf("callback body = %s", body)
	}
}
