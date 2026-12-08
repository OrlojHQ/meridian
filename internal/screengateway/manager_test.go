package screengateway

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/screend"
	"github.com/OrlojHQ/meridian/internal/screentunnel"
	"github.com/hashicorp/yamux"
)

// fakeScreen is one fake screend: a yamux server over the screen's tunnel
// serving a stand-in screen API, and able to open streams back to meridiand.
type fakeScreen struct {
	launch  ports.ScreenLaunch
	session *yamux.Session
	server  *http.Server
}

type fakeScreenRuntime struct {
	mu           sync.Mutex
	startCount   atomic.Int32
	closeCount   atomic.Int32
	startDelay   time.Duration
	startGate    chan struct{}
	startEntered chan struct{}
	lastLaunches []ports.ScreenLaunch
	screens      []*fakeScreen
}

func (f *fakeScreenRuntime) ResolveImage(_ context.Context, ref string, _ bool) (string, error) {
	return ref + "@sha256:" + strings.Repeat("a", 64), nil
}

func fakeScreenAPI() http.Handler {
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			// The tunnel stream is the credential; no bearer token crosses it.
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/healthz", "/v1/preview-ports":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/recording/start":
			_, _ = w.Write([]byte(`{"recording":true}`))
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
	})
}

func (f *fakeScreenRuntime) Start(ctx context.Context, launch ports.ScreenLaunch) (ports.ScreenInstance, error) {
	if f.startEntered != nil {
		select {
		case f.startEntered <- struct{}{}:
		default:
		}
	}
	if f.startGate != nil {
		select {
		case <-f.startGate:
		case <-ctx.Done():
			return ports.ScreenInstance{}, ctx.Err()
		}
	}
	if f.startDelay > 0 {
		time.Sleep(f.startDelay)
	}
	f.startCount.Add(1)

	stationEnd, screenEnd := net.Pipe()
	session, err := screentunnel.Server(screenEnd)
	if err != nil {
		return ports.ScreenInstance{}, err
	}
	srv := &http.Server{Handler: fakeScreenAPI(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(session) }()

	f.mu.Lock()
	f.lastLaunches = append(f.lastLaunches, launch)
	f.screens = append(f.screens, &fakeScreen{launch: launch, session: session, server: srv})
	f.mu.Unlock()

	var once sync.Once
	return ports.ScreenInstance{
		InstanceID: launch.InstanceID,
		Conn:       stationEnd,
		Close: func() error {
			once.Do(func() {
				f.closeCount.Add(1)
				_ = srv.Close()
				_ = session.Close()
				_ = stationEnd.Close()
			})
			return nil
		},
	}, nil
}

func (f *fakeScreenRuntime) Stop(_ context.Context, _ string) error { return nil }

func (f *fakeScreenRuntime) CleanupOrphans(_ context.Context) error { return nil }

func (f *fakeScreenRuntime) screen(t *testing.T, idx int) *fakeScreen {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if idx >= len(f.screens) {
		t.Fatalf("screen %d was never started", idx)
	}
	return f.screens[idx]
}

// openStream opens a screend-initiated stream with a raw header line.
func (s *fakeScreen) openStream(t *testing.T, header string) net.Conn {
	t.Helper()
	stream, err := s.session.Open()
	if err != nil {
		t.Fatalf("open tunnel stream: %v", err)
	}
	_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(stream, header); err != nil {
		t.Fatalf("write stream header: %v", err)
	}
	return stream
}

// get sends one HTTP request over a screend-initiated stream.
func (s *fakeScreen) get(t *testing.T, header, target string) (*http.Response, error) {
	t.Helper()
	stream := s.openStream(t, header)
	t.Cleanup(func() { _ = stream.Close() })
	if _, err := io.WriteString(stream, "GET "+target+" HTTP/1.1\r\nHost: preview\r\nAuthorization: Bearer app-token\r\n\r\n"); err != nil {
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(stream), nil)
	if err != nil {
		return nil, err
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(strings.NewReader(string(body)))
	return resp, nil
}

type fakePreviewRuntime struct {
	mu           sync.Mutex
	calls        int
	lastResource string
	lastPort     uint16
	lastPath     string
	lastAuth     string
}

func (f *fakePreviewRuntime) ForwardScreenPreviewHTTP(_ context.Context, resourceID string, port uint16, req *http.Request) (ports.PreviewResponse, error) {
	f.mu.Lock()
	f.calls++
	f.lastResource = resourceID
	f.lastPort = port
	f.lastPath = req.URL.RequestURI()
	f.lastAuth = req.Header.Get("Authorization")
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

type capsulePolicy struct {
	mu      sync.Mutex
	enabled bool
	ready   bool
	egress  domain.ScreenEgress
	owner   domain.UserID
}

func newCapsulePolicy() *capsulePolicy {
	return &capsulePolicy{enabled: true, ready: true, egress: domain.ScreenEgressPublic, owner: "usr_1"}
}

func (p *capsulePolicy) set(fn func(*capsulePolicy)) {
	p.mu.Lock()
	fn(p)
	p.mu.Unlock()
}

func (p *capsulePolicy) lookup(_ context.Context, id domain.CapsuleID) (CapsuleContext, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return CapsuleContext{
		CapsuleID:      id,
		OwnerUserID:    p.owner,
		ResourceID:     "res_" + string(id),
		EgressMode:     p.egress,
		PreviewPorts:   []uint16{3000},
		ScreenEnabled:  p.enabled,
		CapsuleIsReady: p.ready,
	}, nil
}

func TestManagerColdStartCoalescingLimitAndReap(t *testing.T) {
	rt := &fakeScreenRuntime{startDelay: 40 * time.Millisecond}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	policy := newCapsulePolicy()

	mgr := NewManager(ManagerConfig{
		Runtime:        rt,
		ImageRef:       "ghcr.io/orlojhq/meridian-screen:dev",
		MaxWarmScreens: 1,
		IdleTimeout:    10 * time.Minute,
		Lookup:         policy.lookup,
	})
	mgr.SetClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	defer mgr.StopAll()

	// Concurrent Start calls for the same Capsule coalesce into one launch.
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
	// Without a Station egress proxy the screen gets Capsule-only egress.
	if got := rt.lastLaunches[0].EgressMode; got != domain.ScreenEgressCapsuleOnly {
		t.Fatalf("expected capsule_only launch without an egress proxy, got %q", got)
	}

	// A second Capsule exceeds MaxWarmScreens=1.
	if _, err := mgr.Start(context.Background(), "cap_2", ""); !errors.Is(err, domain.ErrResourceExhausted) {
		t.Fatalf("expected ErrResourceExhausted for cap_2, got %v", err)
	}

	advance(9 * time.Minute)
	mgr.Reap()
	if st := mgr.Status("cap_1"); st.State != domain.ScreenActive {
		t.Fatalf("expected active at 9m, got %s", st.State)
	}

	advance(2 * time.Minute)
	mgr.Reap()
	if st := mgr.Status("cap_1"); st.State != domain.ScreenSleeping {
		t.Fatalf("expected sleeping after 11m idle, got %s", st.State)
	}
	if rt.closeCount.Load() == 0 {
		t.Fatal("expected the screen to be closed on reap")
	}
}

func TestManagerInitialURLErrorIsReturned(t *testing.T) {
	rt := &fakeScreenRuntime{}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{Runtime: rt, ImageRef: "screen:dev", Lookup: policy.lookup})
	defer mgr.StopAll()

	if _, err := mgr.Start(context.Background(), "cap_1", "http://127.0.0.1:3000/"); err != nil {
		t.Fatalf("start with initial URL: %v", err)
	}
	if got := mgr.Status("cap_1").CurrentURL; got != "http://127.0.0.1:3000/" {
		t.Fatalf("expected current URL from navigation, got %q", got)
	}
}

func TestScreenTunnelPreviewStreamsReachOnlyOwnCapsule(t *testing.T) {
	rt := &fakeScreenRuntime{}
	preview := &fakePreviewRuntime{}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{
		Runtime:  rt,
		ImageRef: "screen:dev",
		Lookup:   policy.lookup,
		Preview:  preview,
	})
	defer mgr.StopAll()

	if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	screen := rt.screen(t, 0)

	resp, err := screen.get(t, "preview 3000\n", "/app?x=1")
	if err != nil {
		t.Fatalf("preview request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "hello-capsule" {
		t.Fatalf("unexpected preview response: code=%d body=%q", resp.StatusCode, body)
	}
	if resp.Header.Get("Set-Cookie") != "sid=abc; HttpOnly" {
		t.Fatalf("expected Set-Cookie preserved, got %q", resp.Header.Get("Set-Cookie"))
	}
	preview.mu.Lock()
	if preview.lastResource != "res_cap_1" || preview.lastPort != 3000 || preview.lastPath != "/app?x=1" {
		t.Fatalf("unexpected preview target: resource=%q port=%d path=%q", preview.lastResource, preview.lastPort, preview.lastPath)
	}
	if preview.lastAuth != "Bearer app-token" {
		t.Fatalf("expected the app's Authorization forwarded, got %q", preview.lastAuth)
	}
	preview.mu.Unlock()

	// Traversal in the escaped path is refused before it reaches the Capsule.
	resp, err = screen.get(t, "preview 3000\n", "/a/%2e%2e/secret")
	if err != nil {
		t.Fatalf("traversal request: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for an escaped traversal, got %d", resp.StatusCode)
	}

	// Control ports and an egress stream on a Capsule-only screen are refused:
	// the stream closes without an HTTP response.
	for _, header := range []string{"preview 7777\n", "preview 7778\n", "egress\n", "bogus\n"} {
		if _, err := screen.get(t, header, "/"); err == nil {
			t.Fatalf("expected stream %q to be refused", strings.TrimSpace(header))
		}
	}
	preview.mu.Lock()
	calls := preview.calls
	preview.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected exactly one forwarded preview request, got %d", calls)
	}
}

func TestScreenTunnelEgressStreamOnlyForPublicScreens(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("public-ok"))
	}))
	defer upstream.Close()

	// Permit the loopback upstream on its ephemeral port for this test only.
	egress := NewEgressProxy(func(netip.Addr) bool { return false })
	egress.allowPort = func(int) bool { return true }
	rt := &fakeScreenRuntime{}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{
		Runtime:        rt,
		ImageRef:       "screen:dev",
		MaxWarmScreens: 2,
		Lookup:         policy.lookup,
		Egress:         egress,
	})
	defer mgr.StopAll()

	if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
		t.Fatal(err)
	}
	public := rt.screen(t, 0)
	if public.launch.EgressMode != domain.ScreenEgressPublic {
		t.Fatalf("expected a public launch, got %q", public.launch.EgressMode)
	}
	resp, err := public.get(t, "egress\n", upstream.URL+"/")
	if err != nil {
		t.Fatalf("egress request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "public-ok" {
		t.Fatalf("unexpected egress response: code=%d body=%q", resp.StatusCode, body)
	}

	policy.set(func(p *capsulePolicy) { p.egress = domain.ScreenEgressCapsuleOnly })
	if _, err := mgr.Start(context.Background(), "cap_2", ""); err != nil {
		t.Fatal(err)
	}
	capsuleOnly := rt.screen(t, 1)
	if capsuleOnly.launch.EgressMode != domain.ScreenEgressCapsuleOnly {
		t.Fatalf("expected a capsule_only launch, got %q", capsuleOnly.launch.EgressMode)
	}
	if _, err := capsuleOnly.get(t, "egress\n", upstream.URL+"/"); err == nil {
		t.Fatal("a capsule_only screen reached the egress proxy")
	}

	// The policy change also stops cap_1, whose screen started public.
	mgr.Revalidate(context.Background())
	if mgr.Status("cap_1").State == domain.ScreenActive {
		t.Fatal("a public screen survived a switch to capsule_only egress")
	}
}

func TestManagerStopDuringColdStartClosesTheScreen(t *testing.T) {
	rt := &fakeScreenRuntime{startGate: make(chan struct{}), startEntered: make(chan struct{}, 1)}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{Runtime: rt, ImageRef: "screen:dev", Lookup: policy.lookup})
	defer mgr.StopAll()

	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.Start(context.Background(), "cap_1", "")
		errCh <- err
	}()
	<-rt.startEntered
	mgr.Stop("cap_1")
	close(rt.startGate)

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected the stopped start to fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("start did not return after Stop")
	}
	if st := mgr.Status("cap_1"); st.State == domain.ScreenActive {
		t.Fatal("a screen stopped while starting became warm")
	}
	// Whatever the runtime created must be closed.
	deadline := time.Now().Add(2 * time.Second)
	for rt.startCount.Load() != rt.closeCount.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rt.startCount.Load() != rt.closeCount.Load() {
		t.Fatalf("expected every started screen closed: started=%d closed=%d", rt.startCount.Load(), rt.closeCount.Load())
	}
}

func TestManagerCallerCancelDoesNotAbortCoalescedStart(t *testing.T) {
	rt := &fakeScreenRuntime{startGate: make(chan struct{}), startEntered: make(chan struct{}, 1)}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{Runtime: rt, ImageRef: "screen:dev", Lookup: policy.lookup})
	defer mgr.StopAll()

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := mgr.Start(firstCtx, "cap_1", "")
		firstErr <- err
	}()
	<-rt.startEntered
	secondErr := make(chan error, 1)
	go func() {
		_, err := mgr.Start(context.Background(), "cap_1", "")
		secondErr <- err
	}()
	cancelFirst()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected the first caller to see its own cancellation, got %v", err)
	}
	close(rt.startGate)
	select {
	case err := <-secondErr:
		if err != nil {
			t.Fatalf("second caller's start failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second caller did not finish")
	}
	if rt.startCount.Load() != 1 {
		t.Fatalf("expected one launch, got %d", rt.startCount.Load())
	}
}

func TestManagerStopByOwnerAndRevalidate(t *testing.T) {
	rt := &fakeScreenRuntime{}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{Runtime: rt, ImageRef: "screen:dev", MaxWarmScreens: 4, Lookup: policy.lookup})
	defer mgr.StopAll()

	if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
		t.Fatal(err)
	}
	mgr.StopByOwner("usr_other")
	if mgr.Status("cap_1").State != domain.ScreenActive {
		t.Fatal("another owner's revocation stopped the screen")
	}
	mgr.StopByOwner("usr_1")
	if mgr.Status("cap_1").State == domain.ScreenActive {
		t.Fatal("disabled owner's screen kept running")
	}

	if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
		t.Fatal(err)
	}
	mgr.Revalidate(context.Background())
	if mgr.Status("cap_1").State != domain.ScreenActive {
		t.Fatal("revalidation stopped a screen whose policy is unchanged")
	}
	policy.set(func(p *capsulePolicy) { p.enabled = false })
	mgr.Revalidate(context.Background())
	if mgr.Status("cap_1").State == domain.ScreenActive {
		t.Fatal("screen kept running after Browser Screen was disabled")
	}

	// A changed owner is caught when the warm screen is next used.
	policy.set(func(p *capsulePolicy) { p.enabled = true })
	if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
		t.Fatal(err)
	}
	policy.set(func(p *capsulePolicy) { p.owner = "usr_2" })
	if _, err := mgr.Action(context.Background(), "cap_1", screend.ActionRequest{Action: "snapshot"}, true, nil); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict after the owner changed, got %v", err)
	}
	if mgr.Status("cap_1").State == domain.ScreenActive {
		t.Fatal("screen kept running for a changed owner")
	}
}

func TestManagerAbandonedRecordingExpires(t *testing.T) {
	rt := &fakeScreenRuntime{}
	policy := newCapsulePolicy()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	mgr := NewManager(ManagerConfig{Runtime: rt, ImageRef: "screen:dev", IdleTimeout: time.Minute, Lookup: policy.lookup})
	mgr.SetClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	defer mgr.StopAll()

	if _, err := mgr.StartRecording(context.Background(), "cap_1", nil); err != nil {
		t.Fatalf("start recording: %v", err)
	}
	clockMu.Lock()
	now = now.Add(time.Duration(domain.MaxRecordingDurationMs)*time.Millisecond + recordingGrace - time.Second)
	clockMu.Unlock()
	mgr.Reap()
	if mgr.Status("cap_1").State != domain.ScreenActive {
		t.Fatal("a recording within its cap was reaped")
	}
	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()
	mgr.Reap()
	if mgr.Status("cap_1").State == domain.ScreenActive {
		t.Fatal("an abandoned recording pinned the warm slot")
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

func TestManagerDeadTunnelIsRestarted(t *testing.T) {
	rt := &fakeScreenRuntime{}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{Runtime: rt, ImageRef: "screen:dev", Lookup: policy.lookup})
	defer mgr.StopAll()

	if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
		t.Fatal(err)
	}
	if err := rt.screen(t, 0).session.Close(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	restarted := false
	for time.Now().Before(deadline) {
		if mgr.Status("cap_1").State != domain.ScreenActive {
			if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
				t.Fatalf("restart after tunnel close: %v", err)
			}
			restarted = true
			break
		}
		_, err := mgr.Action(context.Background(), "cap_1", screend.ActionRequest{Action: "snapshot"}, false, nil)
		if err == nil && rt.startCount.Load() >= 2 {
			restarted = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !restarted || rt.startCount.Load() < 2 || mgr.Status("cap_1").State != domain.ScreenActive {
		t.Fatalf("dead tunnel stayed warm: starts=%d state=%s", rt.startCount.Load(), mgr.Status("cap_1").State)
	}
}

func TestManagerRechecksPolicyBeforeBecomingWarm(t *testing.T) {
	rt := &fakeScreenRuntime{startGate: make(chan struct{}), startEntered: make(chan struct{}, 1)}
	policy := newCapsulePolicy()
	mgr := NewManager(ManagerConfig{Runtime: rt, ImageRef: "screen:dev", Lookup: policy.lookup})
	defer mgr.StopAll()

	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.Start(context.Background(), "cap_1", "")
		errCh <- err
	}()
	<-rt.startEntered
	policy.set(func(p *capsulePolicy) { p.egress = domain.ScreenEgressCapsuleOnly })
	close(rt.startGate)

	select {
	case err := <-errCh:
		if !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("expected ErrConflict after an egress change during start, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("start did not finish")
	}
	if mgr.Status("cap_1").State == domain.ScreenActive {
		t.Fatal("a public-to-capsule_only switch during start left a warm screen")
	}
	deadline := time.Now().Add(2 * time.Second)
	for rt.startCount.Load() != rt.closeCount.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rt.startCount.Load() != rt.closeCount.Load() {
		t.Fatalf("expected the refused screen to be closed: started=%d closed=%d", rt.startCount.Load(), rt.closeCount.Load())
	}
}

func TestInvalidEgressFailsClosed(t *testing.T) {
	rt := &fakeScreenRuntime{}
	egress := NewEgressProxy(func(netip.Addr) bool { return false })
	mgr := NewManager(ManagerConfig{
		Runtime:  rt,
		ImageRef: "screen:dev",
		Egress:   egress,
		Lookup: func(_ context.Context, id domain.CapsuleID) (CapsuleContext, error) {
			return CapsuleContext{
				CapsuleID:      id,
				OwnerUserID:    "usr_1",
				ResourceID:     "res_1",
				EgressMode:     "bogus",
				PreviewPorts:   []uint16{3000},
				ScreenEnabled:  true,
				CapsuleIsReady: true,
			}, nil
		},
	})
	defer mgr.StopAll()
	if _, err := mgr.Start(context.Background(), "cap_1", ""); err != nil {
		t.Fatal(err)
	}
	if got := rt.screen(t, 0).launch.EgressMode; got != domain.ScreenEgressCapsuleOnly {
		t.Fatalf("invalid egress launched as %q", got)
	}
}

func TestExtractURLPathStripsControls(t *testing.T) {
	got := ExtractURLPath("http://127.0.0.1:3000/a%00b/%E7%95%8C")
	if got != "/ab/界" {
		t.Fatalf("ExtractURLPath = %q", got)
	}
	got = ExtractURLPath("http://h/" + strings.Repeat("界", 200))
	if strings.ContainsRune(got, 0) || len(got) > domain.MaxMediaURLPathBytes {
		t.Fatalf("bounded path len=%d %q", len(got), got)
	}
}
