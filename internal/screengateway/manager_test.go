package screengateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/screend"
)

type fakeScreenRuntime struct {
	mu           sync.Mutex
	startCount   atomic.Int32
	stopCount    atomic.Int32
	startDelay   time.Duration
	lastLaunches []ports.ScreenLaunch
	servers      []*httptest.Server
}

func (f *fakeScreenRuntime) ResolveImage(_ context.Context, ref string, _ bool) (string, error) {
	return ref + "@sha256:" + strings.Repeat("a", 64), nil
}

func (f *fakeScreenRuntime) Start(_ context.Context, launch ports.ScreenLaunch) (ports.ScreenInstance, error) {
	if f.startDelay > 0 {
		time.Sleep(f.startDelay)
	}
	f.startCount.Add(1)
	f.mu.Lock()
	f.lastLaunches = append(f.lastLaunches, launch)
	f.mu.Unlock()

	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+launch.BearerToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/preview-ports":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/browser/action":
			var req screend.ActionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			resp := screend.ActionResponse{OK: true, URL: "http://127.0.0.1:3000/dashboard", Title: "App"}
			if req.Action == "navigate" && req.URL != "" {
				resp.URL = req.URL
			}
			if req.Action == "screenshot" {
				resp.ImageBase64 = base64.StdEncoding.EncodeToString(pngBytes)
				resp.MediaType = "image/png"
				resp.Width = 1280
				resp.Height = 800
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	f.mu.Lock()
	f.servers = append(f.servers, srv)
	f.mu.Unlock()

	return ports.ScreenInstance{
		InstanceID: launch.InstanceID,
		BaseURL:    srv.URL,
		Token:      launch.BearerToken,
		HTTPClient: srv.Client(),
		Close: func() error {
			f.stopCount.Add(1)
			srv.Close()
			return nil
		},
	}, nil
}

func (f *fakeScreenRuntime) Stop(_ context.Context, _ string) error {
	f.stopCount.Add(1)
	return nil
}

func (f *fakeScreenRuntime) CleanupOrphans(_ context.Context) error { return nil }

type fakePreviewRuntime struct {
	mu           sync.Mutex
	lastResource string
	lastPort     uint16
}

func (f *fakePreviewRuntime) ForwardScreenPreviewHTTP(_ context.Context, resourceID string, port uint16, _ *http.Request) (ports.PreviewResponse, error) {
	f.mu.Lock()
	f.lastResource = resourceID
	f.lastPort = port
	f.mu.Unlock()
	return ports.PreviewResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Set-Cookie": []string{"sid=abc; HttpOnly"}},
		Body:       []byte("hello-capsule"),
	}, nil
}

func (f *fakePreviewRuntime) AttachScreenPreview(_ context.Context, _ string, _ uint16, _ string, _ http.Header) (ports.RuntimeAttachment, string, error) {
	return nil, "", domain.ErrUnsupported
}

func TestManagerColdStartCoalescingLimitReapAndPreviewBridge(t *testing.T) {
	rt := &fakeScreenRuntime{startDelay: 40 * time.Millisecond}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	mgr := NewManager(ManagerConfig{
		Runtime:          rt,
		ImageRef:         "ghcr.io/orlojhq/meridian-screen:dev",
		MaxWarmScreens:   1,
		IdleTimeout:      10 * time.Minute,
		PreviewBridgeURL: "http://host.docker.internal:7777/screen-preview-bridge",
		Lookup: func(_ context.Context, id domain.CapsuleID) (CapsuleContext, error) {
			return CapsuleContext{
				CapsuleID:      id,
				OwnerUserID:    "usr_1",
				ResourceID:     "res_" + string(id),
				EgressMode:     domain.ScreenEgressPublic,
				PreviewPorts:   []uint16{3000},
				ScreenEnabled:  true,
				CapsuleIsReady: true,
			}, nil
		},
	})
	mgr.SetClock(func() time.Time { return now })
	defer mgr.StopAll()

	// Concurrent Start calls for the same Capsule coalesce into one container launch.
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = mgr.Start(context.Background(), "cap_1", "")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent start %d failed: %v", i, err)
		}
	}
	if got := rt.startCount.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced start, got %d", got)
	}

	// Second Capsule exceeds MaxWarmScreens=1.
	if _, err := mgr.Start(context.Background(), "cap_2", ""); !errors.Is(err, domain.ErrResourceExhausted) {
		t.Fatalf("expected ErrResourceExhausted for cap_2, got %v", err)
	}

	// Preview bridge authenticates per-screen token and routes strictly to res_cap_1.
	previewRT := &fakePreviewRuntime{}
	bridge := NewPreviewBridge(mgr, previewRT)

	unauthReq := httptest.NewRequest(http.MethodGet, "/screen-preview-bridge/3000/app", nil)
	unauthRec := httptest.NewRecorder()
	bridge.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bridge token, got %d", unauthRec.Code)
	}

	token := rt.lastLaunches[0].PreviewToken
	authReq := httptest.NewRequest(http.MethodGet, "/screen-preview-bridge/3000/app", nil)
	authReq.Header.Set("X-Meridian-Screen-Bridge", token)
	authRec := httptest.NewRecorder()
	bridge.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK || authRec.Body.String() != "hello-capsule" {
		t.Fatalf("unexpected bridge response: code=%d body=%q", authRec.Code, authRec.Body.String())
	}
	if authRec.Header().Get("Set-Cookie") != "sid=abc; HttpOnly" {
		t.Fatalf("expected Set-Cookie preserved, got %q", authRec.Header().Get("Set-Cookie"))
	}
	if previewRT.lastResource != "res_cap_1" || previewRT.lastPort != 3000 {
		t.Fatalf("unexpected bridge target: resource=%q port=%d", previewRT.lastResource, previewRT.lastPort)
	}

	// Forbidden control ports 7777/7778 are rejected.
	badPortReq := httptest.NewRequest(http.MethodGet, "/screen-preview-bridge/7777/healthz", nil)
	badPortReq.Header.Set("X-Meridian-Screen-Bridge", token)
	badPortRec := httptest.NewRecorder()
	bridge.ServeHTTP(badPortRec, badPortReq)
	if badPortRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for port 7777, got %d", badPortRec.Code)
	}

	// Advance clock by 9m: should still be active.
	now = now.Add(9 * time.Minute)
	mgr.Reap()
	if st := mgr.Status("cap_1"); st.State != domain.ScreenActive {
		t.Fatalf("expected active at 9m, got %s", st.State)
	}

	// Advance clock past 10m idle timeout: should sleep automatically.
	now = now.Add(2 * time.Minute)
	mgr.Reap()
	if st := mgr.Status("cap_1"); st.State != domain.ScreenSleeping {
		t.Fatalf("expected sleeping after 11m idle, got %s", st.State)
	}
	if rt.stopCount.Load() == 0 {
		t.Fatal("expected runtime Close to be called on reap")
	}
}

func TestVirtualBrowserMCPAdapterThroughGateway(t *testing.T) {
	rt := &fakeScreenRuntime{}
	mgr := NewManager(ManagerConfig{
		Runtime:        rt,
		ImageRef:       "ghcr.io/orlojhq/meridian-screen:dev",
		MaxWarmScreens: 2,
		Lookup: func(_ context.Context, id domain.CapsuleID) (CapsuleContext, error) {
			return CapsuleContext{
				CapsuleID:      id,
				OwnerUserID:    "usr_1",
				ResourceID:     "res_1",
				EgressMode:     domain.ScreenEgressPublic,
				ScreenEnabled:  true,
				CapsuleIsReady: true,
			}, nil
		},
	})
	defer mgr.StopAll()

	var saved []MediaSaveInput
	adapter := NewMCPAdapter(mgr, func(_ context.Context, in MediaSaveInput) (domain.CapsuleMediaArtifact, error) {
		saved = append(saved, in)
		return domain.CapsuleMediaArtifact{ID: "med_123"}, nil
	})

	broker := mcpgateway.NewBroker(nil, nil, 4)
	broker.RegisterVirtual(adapter)
	gw := mcpgateway.NewGateway(broker)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	// Lease WITHOUT AllowVirtual must receive 404.
	deniedToken, err := gw.Issue(mcpgateway.Lease{
		OwnerUserID: "usr_1",
		CapsuleID:   "cap_1",
		ProjectID:   "prj_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	reqDenied, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp-gateway/meridian-browser",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	reqDenied.Header.Set("Authorization", "Bearer "+deniedToken)
	respDenied, err := srv.Client().Do(reqDenied)
	if err != nil {
		t.Fatal(err)
	}
	_ = respDenied.Body.Close()
	if respDenied.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when lease does not allow meridian-browser, got %d", respDenied.StatusCode)
	}

	// Lease WITH AllowVirtual succeeds for tools/list and browser_screenshot.
	allowedToken, err := gw.Issue(mcpgateway.Lease{
		OwnerUserID:  "usr_1",
		CapsuleID:    "cap_1",
		ProjectID:    "prj_1",
		AllowVirtual: []string{domain.ScreenMCPServerName},
	})
	if err != nil {
		t.Fatal(err)
	}
	callRPC := func(payload string) map[string]any {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp-gateway/meridian-browser", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+allowedToken)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected RPC status %d", resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	listOut := callRPC(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := listOut["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 11 {
		t.Fatalf("expected 11 meridian-browser tools, got %d", len(tools))
	}

	shotOut := callRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"browser_screenshot","arguments":{"caption":"Dashboard verified"}}}`)
	if shotOut["error"] != nil {
		t.Fatalf("browser_screenshot returned error: %v", shotOut["error"])
	}
	if len(saved) != 1 || saved[0].Caption != "Dashboard verified" || saved[0].Kind != domain.MediaKindScreenshot {
		t.Fatalf("unexpected saved media: %+v", saved)
	}
}
