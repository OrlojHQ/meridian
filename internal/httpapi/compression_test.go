package httpapi_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	fake "github.com/OrlojHQ/meridian/internal/testutil/fakeprovider"
)

func TestHTTPCompressionAndConditionalGET(t *testing.T) {
	ctx := principal.With(context.Background(), principal.Owner())
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	idGen := &ids{}
	provider := fake.New(fake.Options{})
	reconciler := app.NewReconciler(store, provider, clock{}, idGen)
	service := app.NewService(store, clock{}, idGen, reconciler, &runtime{})
	tokenValue := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	token, err := apiauth.ParseToken(tokenValue)
	if err != nil {
		t.Fatal(err)
	}
	server := httpapi.NewWithCapabilities(service, ports.ProviderCapabilities{
		Version: "test/v1", Isolation: domain.IsolationContainer, Run: true, Structured: true,
	}, token)

	// Create enough projects so GET /projects exceeds the 1 KiB gzip threshold.
	var firstProject domain.Project
	for i := range 10 {
		project, err := service.CreateProject(ctx, "project-"+string(rune('a'+i))+"-with-a-descriptive-name", "project-key-"+string(rune('a'+i)))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstProject = project
		}
	}

	// 1. Large GET JSON response compresses with gzip.
	req := httptest.NewRequest(http.MethodGet, "/projects", nil)
	req.Header.Set("Authorization", "Bearer "+tokenValue)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /projects status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("GET /projects Content-Encoding = %q, want gzip (raw len=%d)", rec.Header().Get("Content-Encoding"), rec.Body.Len())
	}
	gz, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	body, err := io.ReadAll(gz)
	_ = gz.Close()
	if err != nil {
		t.Fatalf("gzip read: %v", err)
	}
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil || len(page.Items) != 10 {
		t.Fatalf("decoded projects = %d, err = %v", len(page.Items), err)
	}

	// 2. Auth & secret routes are never gzip-compressed (BREACH protection).
	for _, path := range []string{"/auth/mode", "/secrets"} {
		sreq := httptest.NewRequest(http.MethodGet, path, nil)
		sreq.Header.Set("Authorization", "Bearer "+tokenValue)
		sreq.Header.Set("Accept-Encoding", "gzip")
		srec := httptest.NewRecorder()
		server.ServeHTTP(srec, sreq)
		if srec.Header().Get("Content-Encoding") == "gzip" {
			t.Fatalf("%s was unexpectedly gzip-compressed", path)
		}
	}

	// 3. Conditional GET with If-None-Match returns 304 Not Modified.
	for _, path := range []string{"/projects/" + string(firstProject.ID), "/capabilities", "/board"} {
		firstReq := httptest.NewRequest(http.MethodGet, path, nil)
		firstReq.Header.Set("Authorization", "Bearer "+tokenValue)
		firstRec := httptest.NewRecorder()
		server.ServeHTTP(firstRec, firstReq)
		if firstRec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, firstRec.Code)
		}
		tag := firstRec.Header().Get("ETag")
		if tag == "" {
			t.Fatalf("GET %s missing ETag", path)
		}

		condReq := httptest.NewRequest(http.MethodGet, path, nil)
		condReq.Header.Set("Authorization", "Bearer "+tokenValue)
		condReq.Header.Set("If-None-Match", tag)
		condRec := httptest.NewRecorder()
		server.ServeHTTP(condRec, condReq)
		if condRec.Code != http.StatusNotModified {
			t.Fatalf("conditional GET %s status = %d, want 304", path, condRec.Code)
		}
		if condRec.Body.Len() != 0 {
			t.Fatalf("conditional GET %s body len = %d, want 0", path, condRec.Body.Len())
		}
	}

	// 4. Capabilities ETag does not match a different tag.
	missReq := httptest.NewRequest(http.MethodGet, "/capabilities", nil)
	missReq.Header.Set("Authorization", "Bearer "+tokenValue)
	missReq.Header.Set("If-None-Match", `"stale-tag"`)
	missRec := httptest.NewRecorder()
	server.ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusOK || !strings.Contains(missRec.Body.String(), "test/v1") {
		t.Fatalf("stale If-None-Match status = %d, body = %s", missRec.Code, missRec.Body.String())
	}
}
