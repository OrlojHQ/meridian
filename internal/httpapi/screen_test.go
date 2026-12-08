package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/artifacts"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/screengateway"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type noopQueue struct{}

func (noopQueue) Enqueue(context.Context, domain.CapsuleID) error { return nil }

func TestScreenHTTPSettingsAndMediaSecurityHeaders(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	artStore, err := artifacts.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	svc := app.NewService(store, clock{}, &ids{}, noopQueue{})
	svc.ConfigureTemporal(nil, artStore)

	tokenPath := apiauth.DefaultTokenPath(dir)
	token, err := apiauth.OpenOrCreateToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	rawTokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	rawToken := strings.TrimSpace(string(rawTokenBytes))
	srv := httpapi.NewWithCapabilities(svc, ports.ProviderCapabilities{}, token)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var r *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		} else {
			r = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, ts.URL+path, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+rawToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Capabilities reports screen: false when no screen runtime is configured.
	capResp := doReq(http.MethodGet, "/capabilities", nil)
	var caps map[string]any
	_ = json.NewDecoder(capResp.Body).Decode(&caps)
	_ = capResp.Body.Close()
	if capResp.StatusCode != http.StatusOK {
		t.Fatalf("capabilities status=%d", capResp.StatusCode)
	}
	if caps["screen"] != false {
		t.Fatalf("expected screen=false, got %v", caps["screen"])
	}

	// Create project & capsule via service as owner.
	ownerCtx := principal.With(ctx, principal.Owner())
	proj, err := svc.CreateProject(ownerCtx, "ScreenHTTP", "idem-http-proj")
	if err != nil {
		t.Fatal(err)
	}
	capObj, err := svc.CreateCapsule(ownerCtx, proj.ID, "cap-1", "idem-http-cap")
	if err != nil {
		t.Fatal(err)
	}

	// GET & PUT /projects/{id}/screen.
	getScreen := doReq(http.MethodGet, "/projects/"+string(proj.ID)+"/screen", nil)
	var screenCfg struct {
		Enabled         bool   `json:"enabled"`
		Egress          string `json:"egress"`
		ResourceVersion int64  `json:"resourceVersion"`
	}
	_ = json.NewDecoder(getScreen.Body).Decode(&screenCfg)
	_ = getScreen.Body.Close()
	if getScreen.StatusCode != http.StatusOK || screenCfg.Enabled || screenCfg.Egress != "public" {
		t.Fatalf("unexpected GET project screen: code=%d cfg=%+v", getScreen.StatusCode, screenCfg)
	}

	putScreen := doReq(http.MethodPut, "/projects/"+string(proj.ID)+"/screen", map[string]any{
		"enabled":                 true,
		"egress":                  "capsule_only",
		"expectedResourceVersion": screenCfg.ResourceVersion,
	})
	_ = putScreen.Body.Close()
	if putScreen.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on PUT project screen, got %d", putScreen.StatusCode)
	}

	// Save a PNG media artifact and fetch it via HTTP.
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	saved, err := svc.SaveAgentMediaArtifact(principal.WithSystem(ctx), screengateway.MediaSaveInput{
		OwnerUserID: capObj.OwnerUserID,
		CapsuleID:   capObj.ID,
		Kind:        domain.MediaKindScreenshot,
		MediaType:   "image/png",
		Caption:     "Login screen",
		URLPath:     "/login",
		Data:        png,
		Width:       1280,
		Height:      800,
		CreatedBy:   domain.MediaCreatorAgent,
	})
	if err != nil {
		t.Fatal(err)
	}

	listResp := doReq(http.MethodGet, "/capsules/"+string(capObj.ID)+"/media", nil)
	var listed struct {
		Items []struct {
			ID         string `json:"id"`
			ContentURL string `json:"contentUrl"`
		} `json:"items"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listed)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || len(listed.Items) != 1 || listed.Items[0].ID != string(saved.ID) {
		t.Fatalf("unexpected media list: code=%d body=%+v", listResp.StatusCode, listed)
	}

	blobResp := doReq(http.MethodGet, listed.Items[0].ContentURL, nil)
	_ = blobResp.Body.Close()
	if blobResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on media fetch, got %d", blobResp.StatusCode)
	}
	if got := blobResp.Header.Get("Content-Security-Policy"); got != "default-src 'none'" {
		t.Fatalf("unexpected CSP header: %q", got)
	}
	if got := blobResp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("unexpected nosniff header: %q", got)
	}
	if got := blobResp.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("unexpected Cache-Control header: %q", got)
	}
	if got := blobResp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("unexpected Content-Type header: %q", got)
	}

	// Range requests are served (browsers seek recordings this way) and keep
	// the hardening headers.
	rangeReq, err := http.NewRequest(http.MethodGet, ts.URL+listed.Items[0].ContentURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	rangeReq.Header.Set("Authorization", "Bearer "+rawToken)
	rangeReq.Header.Set("Range", "bytes=1-3")
	rangeResp, err := ts.Client().Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	partial, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || string(partial) != "PNG" {
		t.Fatalf("expected 206 with bytes 1-3, got %d %q", rangeResp.StatusCode, partial)
	}
	if rangeResp.Header.Get("Content-Security-Policy") != "default-src 'none'" ||
		rangeResp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		rangeResp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("range response lost hardening headers: %v", rangeResp.Header)
	}

	delResp := doReq(http.MethodDelete, listed.Items[0].ContentURL, nil)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on DELETE media, got %d", delResp.StatusCode)
	}
}
