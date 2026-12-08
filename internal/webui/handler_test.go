package webui

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesSPAFallbackWithSecurityHeaders(t *testing.T) {
	handler := Handler()
	for _, requestPath := range []string{"/ui/", "/ui/capsules/capsule-1", "/ui/runs/run-1"} {
		request := httptest.NewRequest(http.MethodGet, requestPath, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status = %d", requestPath, response.Code)
		}
		if !strings.Contains(response.Body.String(), "<!doctype html>") {
			t.Fatalf("%s did not receive SPA index", requestPath)
		}
		for _, name := range []string{
			"Content-Security-Policy", "Referrer-Policy", "X-Content-Type-Options",
			"X-Frame-Options", "Cross-Origin-Opener-Policy", "Permissions-Policy",
		} {
			if response.Header().Get(name) == "" {
				t.Errorf("%s missing %s", requestPath, name)
			}
		}
		if csp := response.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") || !strings.Contains(csp, "media-src 'self'") || strings.Contains(csp, "github.com") {
			t.Errorf("%s csp = %q", requestPath, csp)
		}
		if response.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s cache control = %q", requestPath, response.Header().Get("Cache-Control"))
		}
		etag := response.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("%s missing ETag", requestPath)
		}

		// Conditional GET returns 304 Not Modified with empty body.
		condReq := httptest.NewRequest(http.MethodGet, requestPath, nil)
		condReq.Header.Set("If-None-Match", etag)
		condResp := httptest.NewRecorder()
		handler.ServeHTTP(condResp, condReq)
		if condResp.Code != http.StatusNotModified {
			t.Fatalf("%s conditional status = %d, want 304", requestPath, condResp.Code)
		}
		if condResp.Body.Len() != 0 {
			t.Fatalf("%s conditional body len = %d, want 0", requestPath, condResp.Body.Len())
		}
	}
}

func TestHandlerGzipCompression(t *testing.T) {
	handler := Handler()
	request := httptest.NewRequest(http.MethodGet, "/ui/", nil)
	request.Header.Set("Accept-Encoding", "gzip, deflate")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if response.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", response.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(response.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", response.Header().Get("Vary"))
	}
	reader, err := gzip.NewReader(response.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer reader.Close()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("gzip read: %v", err)
	}
	if !strings.Contains(string(decoded), "<!doctype html>") {
		t.Fatalf("decoded HTML missing doctype")
	}
}

func TestHandlerIsIsolatedToUIRoutes(t *testing.T) {
	response := httptest.NewRecorder()
	Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/capsules/capsule-1", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("API-shaped route status = %d", response.Code)
	}
}

func TestHandlerReturns404ForMissingAssets(t *testing.T) {
	response := httptest.NewRecorder()
	Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ui/assets/missing-chunk.js", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing asset status = %d, want 404", response.Code)
	}
}
