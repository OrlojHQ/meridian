package screengateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/screend"
	"github.com/coder/websocket"
)

// CapsuleContext supplies the active Capsule's runtime metadata needed when
// starting or refreshing a Capsule's ephemeral browser screen.
type CapsuleContext struct {
	CapsuleID      domain.CapsuleID
	OwnerUserID    domain.UserID
	ResourceID     string
	EgressMode     domain.ScreenEgress
	PreviewPorts   []uint16
	ScreenEnabled  bool
	CapsuleIsReady bool
}

// CapsuleLookup resolves a Capsule's live screen configuration and preview ports.
type CapsuleLookup func(ctx context.Context, capsuleID domain.CapsuleID) (CapsuleContext, error)

// ScreenStatus is the live state broadcast to the UI and returned by GET /capsules/{id}/screen.
type ScreenStatus struct {
	CapsuleID     domain.CapsuleID   `json:"capsuleId"`
	State         domain.ScreenState `json:"state"`
	CurrentURL    string             `json:"currentUrl,omitempty"`
	ActiveViewers int                `json:"activeViewers"`
	HasController bool               `json:"hasController"`
	AgentDriving  bool               `json:"agentDriving"`
	Recording     bool               `json:"recording"`
	LastError     string             `json:"lastError,omitempty"`
}

// RecordingCapture is the completed bounded WebM recording returned by StopRecording.
type RecordingCapture struct {
	Data       []byte
	MediaType  string
	DurationMs int64
	Width      int
	Height     int
	URL        string
}

// ManagerConfig configures the Station-side ephemeral screen manager.
type ManagerConfig struct {
	Runtime          ports.ScreenRuntime
	ImageRef         string
	MaxWarmScreens   int
	IdleTimeout      time.Duration
	PreviewBridgeURL string
	EgressProxyURL   string
	Lookup           CapsuleLookup
}

type bridgeBinding struct {
	capsuleID  domain.CapsuleID
	resourceID string
	token      []byte
}

type viewerSession struct {
	id     string
	mode   domain.ScreenMode
	cancel context.CancelFunc
}

type screenEntry struct {
	capsuleID    domain.CapsuleID
	ownerUserID  domain.UserID
	resourceID   string
	instance     ports.ScreenInstance
	bridgeToken  string
	bridgeHash   [sha256.Size]byte
	currentURL   string
	recording    bool
	agentDriving int
	inFlight     int
	lastUsed     time.Time
	viewers      map[string]*viewerSession
	controllerID string
}

type startSlot struct {
	done chan struct{}
	ent  *screenEntry
	err  error
}

// Manager owns scale-to-zero ephemeral meridian-screen containers/Sandboxes across
// Capsules (ADR 0078).
type Manager struct {
	runtime          ports.ScreenRuntime
	imageRef         string
	maxWarm          int
	idleTimeout      time.Duration
	previewBridgeURL string
	egressProxyURL   string
	lookup           CapsuleLookup

	clock atomic.Value // func() time.Time

	mu            sync.Mutex
	resolvedImage string
	warm          map[domain.CapsuleID]*screenEntry
	starting      map[domain.CapsuleID]*startSlot
	lastErrors    map[domain.CapsuleID]string
	bridgeTokens  map[[sha256.Size]byte]bridgeBinding
	subs          map[chan ScreenStatus]struct{}
}

func NewManager(cfg ManagerConfig) *Manager {
	if cfg.MaxWarmScreens <= 0 {
		cfg.MaxWarmScreens = domain.DefaultMaxWarmScreens
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = domain.DefaultScreenIdleTimeout
	}
	m := &Manager{
		runtime:          cfg.Runtime,
		imageRef:         strings.TrimSpace(cfg.ImageRef),
		maxWarm:          cfg.MaxWarmScreens,
		idleTimeout:      cfg.IdleTimeout,
		previewBridgeURL: strings.TrimRight(strings.TrimSpace(cfg.PreviewBridgeURL), "/"),
		egressProxyURL:   strings.TrimSpace(cfg.EgressProxyURL),
		lookup:           cfg.Lookup,
		warm:             make(map[domain.CapsuleID]*screenEntry),
		starting:         make(map[domain.CapsuleID]*startSlot),
		lastErrors:       make(map[domain.CapsuleID]string),
		bridgeTokens:     make(map[[sha256.Size]byte]bridgeBinding),
		subs:             make(map[chan ScreenStatus]struct{}),
	}
	m.clock.Store(time.Now)
	return m
}

// Enabled reports whether a screen runtime and image are configured.
func (m *Manager) Enabled() bool {
	return m != nil && m.runtime != nil && m.imageRef != ""
}

// SetClock overrides the idle clock (used in tests).
func (m *Manager) SetClock(now func() time.Time) {
	if now != nil {
		m.clock.Store(now)
	}
}

func (m *Manager) now() time.Time {
	return m.clock.Load().(func() time.Time)()
}

// Subscribe returns a channel of live screen status transitions.
func (m *Manager) Subscribe() (<-chan ScreenStatus, func()) {
	ch := make(chan ScreenStatus, 32)
	m.mu.Lock()
	m.subs[ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		if _, ok := m.subs[ch]; ok {
			delete(m.subs, ch)
			close(ch)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) publish(status ScreenStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.subs {
		select {
		case ch <- status:
		default:
		}
	}
}

// Status returns the current live screen state for one Capsule.
func (m *Manager) Status(capsuleID domain.CapsuleID) ScreenStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked(capsuleID)
}

func (m *Manager) statusLocked(capsuleID domain.CapsuleID) ScreenStatus {
	if ent, ok := m.warm[capsuleID]; ok {
		return ScreenStatus{
			CapsuleID:     capsuleID,
			State:         domain.ScreenActive,
			CurrentURL:    ent.currentURL,
			ActiveViewers: len(ent.viewers),
			HasController: ent.controllerID != "",
			AgentDriving:  ent.agentDriving > 0,
			Recording:     ent.recording,
		}
	}
	if _, ok := m.starting[capsuleID]; ok {
		return ScreenStatus{
			CapsuleID: capsuleID,
			State:     domain.ScreenStarting,
		}
	}
	if errMsg := m.lastErrors[capsuleID]; errMsg != "" {
		return ScreenStatus{
			CapsuleID: capsuleID,
			State:     domain.ScreenError,
			LastError: errMsg,
		}
	}
	return ScreenStatus{
		CapsuleID: capsuleID,
		State:     domain.ScreenSleeping,
	}
}

// Start wakes (or coalesces onto an in-progress wake for) a Capsule's ephemeral
// screen and optionally navigates to initialURL.
func (m *Manager) Start(ctx context.Context, capsuleID domain.CapsuleID, initialURL string) (ScreenStatus, error) {
	ent, _, err := m.ensureWarm(ctx, capsuleID, nil)
	if err != nil {
		return m.Status(capsuleID), err
	}
	if strings.TrimSpace(initialURL) != "" {
		_, _ = m.executeAction(ctx, ent, screend.ActionRequest{
			Action: "navigate",
			URL:    strings.TrimSpace(initialURL),
		}, false)
	}
	return m.Status(capsuleID), nil
}

// Stop terminates a Capsule's warm screen, disconnects all viewers immediately,
// and revokes its preview bridge token.
func (m *Manager) Stop(capsuleID domain.CapsuleID) {
	m.mu.Lock()
	ent, ok := m.warm[capsuleID]
	if ok {
		delete(m.warm, capsuleID)
		delete(m.bridgeTokens, ent.bridgeHash)
	}
	delete(m.lastErrors, capsuleID)
	m.mu.Unlock()

	if !ok {
		return
	}
	closeEntry(ent)
	m.publish(ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenSleeping})
}

// StopAll terminates every warm screen and cleans up orphans on shutdown.
func (m *Manager) StopAll() {
	m.mu.Lock()
	entries := m.warm
	m.warm = make(map[domain.CapsuleID]*screenEntry)
	m.bridgeTokens = make(map[[sha256.Size]byte]bridgeBinding)
	m.mu.Unlock()

	for _, ent := range entries {
		closeEntry(ent)
	}
	if m.runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = m.runtime.CleanupOrphans(ctx)
		cancel()
	}
}

// RunReaper runs Reap on a ticker until ctx is cancelled.
func (m *Manager) RunReaper(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.Reap()
		}
	}
}

// Reap stops idle screens that have zero active viewers and zero in-flight tool calls.
func (m *Manager) Reap() {
	now := m.now()
	var drop []*screenEntry
	m.mu.Lock()
	for id, ent := range m.warm {
		if len(ent.viewers) > 0 || ent.inFlight > 0 || ent.recording {
			continue
		}
		if now.Sub(ent.lastUsed) >= m.idleTimeout {
			drop = append(drop, ent)
			delete(m.warm, id)
			delete(m.bridgeTokens, ent.bridgeHash)
		}
	}
	m.mu.Unlock()

	for _, ent := range drop {
		closeEntry(ent)
		m.publish(ScreenStatus{CapsuleID: ent.capsuleID, State: domain.ScreenSleeping})
	}
}

// SyncPreviewPorts pushes the Capsule's currently discovered preview ports to
// the warm screen container if one is running.
func (m *Manager) SyncPreviewPorts(ctx context.Context, capsuleID domain.CapsuleID, ports []uint16) error {
	m.mu.Lock()
	ent, ok := m.warm[capsuleID]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return m.pushPreviewPorts(ctx, ent, ports)
}

// Action executes a CDP browser action on a Capsule's screen (waking it if needed).
func (m *Manager) Action(ctx context.Context, capsuleID domain.CapsuleID, req screend.ActionRequest, agentDriven bool, progress func(string)) (screend.ActionResponse, error) {
	ent, _, err := m.ensureWarm(ctx, capsuleID, progress)
	if err != nil {
		return screend.ActionResponse{}, err
	}
	return m.executeAction(ctx, ent, req, agentDriven)
}

// StartRecording starts a bounded WebM recording on the Capsule's screen.
func (m *Manager) StartRecording(ctx context.Context, capsuleID domain.CapsuleID, progress func(string)) (ScreenStatus, error) {
	ent, _, err := m.ensureWarm(ctx, capsuleID, progress)
	if err != nil {
		return m.Status(capsuleID), err
	}
	m.beginCall(ent, false)
	defer m.endCall(ent, false)

	var out struct {
		Recording bool   `json:"recording"`
		Error     string `json:"error"`
	}
	if err := m.postJSON(ctx, ent, "/v1/recording/start", map[string]any{}, &out); err != nil {
		return m.Status(capsuleID), err
	}
	m.mu.Lock()
	ent.recording = true
	status := m.statusLocked(capsuleID)
	m.mu.Unlock()
	m.publish(status)
	return status, nil
}

// StopRecording finishes the active WebM recording and returns the video bytes.
func (m *Manager) StopRecording(ctx context.Context, capsuleID domain.CapsuleID) (RecordingCapture, error) {
	m.mu.Lock()
	ent, ok := m.warm[capsuleID]
	m.mu.Unlock()
	if !ok {
		return RecordingCapture{}, fmt.Errorf("%w: screen is not active", domain.ErrConflict)
	}
	m.beginCall(ent, false)
	defer m.endCall(ent, false)

	var out struct {
		MediaType   string `json:"mediaType"`
		DurationMs  int64  `json:"durationMs"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		URL         string `json:"url"`
		VideoBase64 string `json:"videoBase64"`
		Error       string `json:"error"`
	}
	if err := m.postJSON(ctx, ent, "/v1/recording/stop", map[string]any{}, &out); err != nil {
		return RecordingCapture{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(out.VideoBase64)
	if err != nil {
		return RecordingCapture{}, fmt.Errorf("decode recording video: %w", err)
	}
	m.mu.Lock()
	ent.recording = false
	if out.URL != "" {
		ent.currentURL = out.URL
	}
	status := m.statusLocked(capsuleID)
	m.mu.Unlock()
	m.publish(status)

	return RecordingCapture{
		Data:       raw,
		MediaType:  out.MediaType,
		DurationMs: out.DurationMs,
		Width:      out.Width,
		Height:     out.Height,
		URL:        out.URL,
	}, nil
}

// AttachRFB connects an operator WebSocket to the Capsule's screen RFB stream,
// enforcing viewer limits and exclusive control ownership (with optional takeover).
func (m *Manager) AttachRFB(ctx context.Context, capsuleID domain.CapsuleID, mode domain.ScreenMode, takeover bool, clientConn *websocket.Conn) error {
	if !mode.Valid() {
		return domain.ErrInvalid
	}
	ent, _, err := m.ensureWarm(ctx, capsuleID, nil)
	if err != nil {
		return err
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	viewerID := randomHex(8)
	var displacedCancel context.CancelFunc

	m.mu.Lock()
	if cur, ok := m.warm[capsuleID]; !ok || cur != ent {
		m.mu.Unlock()
		return fmt.Errorf("%w: screen stopped", domain.ErrConflict)
	}
	if mode == domain.ScreenModeControl && ent.controllerID != "" {
		if !takeover {
			m.mu.Unlock()
			return fmt.Errorf("%w: another viewer currently controls this screen", domain.ErrConflict)
		}
		if prev := ent.viewers[ent.controllerID]; prev != nil {
			displacedCancel = prev.cancel
			delete(ent.viewers, ent.controllerID)
		}
		ent.controllerID = ""
	}
	if len(ent.viewers) >= domain.MaxScreenViewersPerCapsule {
		m.mu.Unlock()
		return fmt.Errorf("%w: maximum concurrent viewers (%d) reached", domain.ErrResourceExhausted, domain.MaxScreenViewersPerCapsule)
	}
	ent.viewers[viewerID] = &viewerSession{id: viewerID, mode: mode, cancel: cancel}
	if mode == domain.ScreenModeControl {
		ent.controllerID = viewerID
	}
	ent.lastUsed = m.now()
	status := m.statusLocked(capsuleID)
	m.mu.Unlock()

	if displacedCancel != nil {
		displacedCancel()
	}
	m.publish(status)

	defer func() {
		m.mu.Lock()
		if cur, ok := m.warm[capsuleID]; ok && cur == ent {
			delete(ent.viewers, viewerID)
			if ent.controllerID == viewerID {
				ent.controllerID = ""
			}
			ent.lastUsed = m.now()
			st := m.statusLocked(capsuleID)
			m.mu.Unlock()
			m.publish(st)
			return
		}
		m.mu.Unlock()
	}()

	upstreamURL, err := rfbWebsocketURL(ent.instance.BaseURL, mode)
	if err != nil {
		return err
	}
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+ent.instance.Token)

	dialOpts := &websocket.DialOptions{
		HTTPClient: ent.instance.HTTPClient,
		HTTPHeader: hdr,
	}
	upstream, _, err := websocket.Dial(sessionCtx, upstreamURL, dialOpts)
	if err != nil {
		return fmt.Errorf("dial screen rfb: %w", err)
	}
	defer upstream.Close(websocket.StatusNormalClosure, "")
	upstream.SetReadLimit(16 << 20)
	clientConn.SetReadLimit(4 << 20)

	errCh := make(chan error, 2)
	go func() {
		for {
			mt, data, err := upstream.Read(sessionCtx)
			if err != nil {
				errCh <- err
				return
			}
			if err := clientConn.Write(sessionCtx, mt, data); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		for {
			mt, data, err := clientConn.Read(sessionCtx)
			if err != nil {
				errCh <- err
				return
			}
			if err := upstream.Write(sessionCtx, mt, data); err != nil {
				errCh <- err
				return
			}
		}
	}()

	select {
	case <-sessionCtx.Done():
		return sessionCtx.Err()
	case err := <-errCh:
		cancel()
		return err
	}
}

func (m *Manager) ensureWarm(ctx context.Context, capsuleID domain.CapsuleID, progress func(string)) (*screenEntry, bool, error) {
	if !m.Enabled() {
		return nil, false, domain.ErrUnsupported
	}
	m.mu.Lock()
	if ent, ok := m.warm[capsuleID]; ok {
		ent.lastUsed = m.now()
		m.mu.Unlock()
		return ent, false, nil
	}
	if slot, ok := m.starting[capsuleID]; ok {
		m.mu.Unlock()
		if progress != nil {
			progress("Starting browser screen…")
		}
		select {
		case <-slot.done:
			return slot.ent, true, slot.err
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
	}
	if len(m.warm)+len(m.starting) >= m.maxWarm {
		m.mu.Unlock()
		return nil, false, fmt.Errorf("%w: maximum concurrent warm screens (%d) reached", domain.ErrResourceExhausted, m.maxWarm)
	}
	slot := &startSlot{done: make(chan struct{})}
	m.starting[capsuleID] = slot
	delete(m.lastErrors, capsuleID)
	m.mu.Unlock()

	m.publish(ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenStarting})
	if progress != nil {
		progress("Starting browser screen…")
	}

	ent, err := m.coldStart(ctx, capsuleID)

	m.mu.Lock()
	delete(m.starting, capsuleID)
	if err != nil {
		m.lastErrors[capsuleID] = err.Error()
		slot.err = err
		close(slot.done)
		st := m.statusLocked(capsuleID)
		m.mu.Unlock()
		m.publish(st)
		return nil, true, err
	}
	m.warm[capsuleID] = ent
	m.bridgeTokens[ent.bridgeHash] = bridgeBinding{
		capsuleID:  capsuleID,
		resourceID: ent.resourceID,
		token:      []byte(ent.bridgeToken),
	}
	slot.ent = ent
	close(slot.done)
	st := m.statusLocked(capsuleID)
	m.mu.Unlock()
	m.publish(st)
	return ent, true, nil
}

func (m *Manager) coldStart(ctx context.Context, capsuleID domain.CapsuleID) (*screenEntry, error) {
	if m.lookup == nil {
		return nil, fmt.Errorf("%w: screen capsule lookup unavailable", domain.ErrUnsupported)
	}
	cctx, err := m.lookup(ctx, capsuleID)
	if err != nil {
		return nil, err
	}
	if !cctx.CapsuleIsReady {
		return nil, fmt.Errorf("%w: capsule must be ready to start a browser screen", domain.ErrConflict)
	}
	if !cctx.ScreenEnabled {
		return nil, fmt.Errorf("%w: browser screen is disabled for this project", domain.ErrConflict)
	}
	egress := cctx.EgressMode
	if !egress.Valid() {
		egress = domain.ScreenEgressPublic
	}

	resolvedImage, err := m.resolveScreenImage(ctx)
	if err != nil {
		return nil, err
	}

	bearerToken := randomHex(32)
	bridgeToken := randomHex(32)
	instanceID := "s" + randomHex(6)

	egressProxyURL := ""
	if egress == domain.ScreenEgressPublic {
		egressProxyURL = m.egressProxyURL
	}

	startCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	inst, err := m.runtime.Start(startCtx, ports.ScreenLaunch{
		InstanceID:       instanceID,
		CapsuleID:        capsuleID,
		OwnerUserID:      cctx.OwnerUserID,
		Image:            resolvedImage,
		BearerToken:      bearerToken,
		PreviewBridgeURL: m.previewBridgeURL,
		PreviewToken:     bridgeToken,
		EgressMode:       egress,
		EgressProxyURL:   egressProxyURL,
		IdleTimeout:      m.idleTimeout,
	})
	if err != nil {
		return nil, err
	}
	if inst.HTTPClient == nil {
		inst.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}

	ent := &screenEntry{
		capsuleID:   capsuleID,
		ownerUserID: cctx.OwnerUserID,
		resourceID:  cctx.ResourceID,
		instance:    inst,
		bridgeToken: bridgeToken,
		bridgeHash:  sha256.Sum256([]byte(bridgeToken)),
		lastUsed:    m.now(),
		viewers:     make(map[string]*viewerSession),
	}

	if err := m.waitForHealth(startCtx, ent); err != nil {
		closeEntry(ent)
		return nil, err
	}
	if len(cctx.PreviewPorts) > 0 {
		_ = m.pushPreviewPorts(startCtx, ent, cctx.PreviewPorts)
	}
	return ent, nil
}

func (m *Manager) resolveScreenImage(ctx context.Context) (string, error) {
	m.mu.Lock()
	cached := m.resolvedImage
	m.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	resolved, err := m.runtime.ResolveImage(ctx, m.imageRef, false)
	if err != nil {
		return "", fmt.Errorf("resolve screen image: %w", err)
	}
	m.mu.Lock()
	m.resolvedImage = resolved
	m.mu.Unlock()
	return resolved, nil
}

func (m *Manager) waitForHealth(ctx context.Context, ent *screenEntry) error {
	target := strings.TrimRight(ent.instance.BaseURL, "/") + "/healthz"
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		resp, err := ent.instance.HTTPClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("screen container did not become healthy: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (m *Manager) executeAction(ctx context.Context, ent *screenEntry, req screend.ActionRequest, agentDriven bool) (screend.ActionResponse, error) {
	// Refresh discovered preview ports before navigating so newly started servers are reachable immediately.
	if req.Action == "navigate" && m.lookup != nil {
		if cctx, err := m.lookup(ctx, ent.capsuleID); err == nil && len(cctx.PreviewPorts) > 0 {
			_ = m.pushPreviewPorts(ctx, ent, cctx.PreviewPorts)
		}
	}
	m.beginCall(ent, agentDriven)
	defer m.endCall(ent, agentDriven)

	var resp screend.ActionResponse
	if err := m.postJSON(ctx, ent, "/v1/browser/action", req, &resp); err != nil {
		return screend.ActionResponse{}, err
	}
	if resp.URL != "" {
		m.mu.Lock()
		ent.currentURL = resp.URL
		status := m.statusLocked(ent.capsuleID)
		m.mu.Unlock()
		m.publish(status)
	}
	return resp, nil
}

func (m *Manager) pushPreviewPorts(ctx context.Context, ent *screenEntry, ports []uint16) error {
	var out map[string]any
	return m.postJSON(ctx, ent, "/v1/preview-ports", map[string]any{"ports": ports}, &out)
}

func (m *Manager) postJSON(ctx context.Context, ent *screenEntry, path string, payload any, dest any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	target := strings.TrimRight(ent.instance.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+ent.instance.Token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := ent.instance.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("screen daemon request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 24<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && errBody.Error != "" {
			return errors.New(errBody.Error)
		}
		return fmt.Errorf("screen daemon returned status %d", resp.StatusCode)
	}
	if dest != nil && len(body) > 0 {
		if err := json.Unmarshal(body, dest); err != nil {
			return fmt.Errorf("decode screen daemon response: %w", err)
		}
	}
	return nil
}

func (m *Manager) beginCall(ent *screenEntry, agentDriven bool) {
	m.mu.Lock()
	ent.inFlight++
	ent.lastUsed = m.now()
	if agentDriven {
		ent.agentDriving++
	}
	status := m.statusLocked(ent.capsuleID)
	m.mu.Unlock()
	if agentDriven {
		m.publish(status)
	}
}

func (m *Manager) endCall(ent *screenEntry, agentDriven bool) {
	m.mu.Lock()
	if ent.inFlight > 0 {
		ent.inFlight--
	}
	if agentDriven && ent.agentDriving > 0 {
		ent.agentDriving--
	}
	ent.lastUsed = m.now()
	status := m.statusLocked(ent.capsuleID)
	m.mu.Unlock()
	if agentDriven {
		m.publish(status)
	}
}

func (m *Manager) lookupBridgeToken(token string) (bridgeBinding, bool) {
	sum := sha256.Sum256([]byte(token))
	m.mu.Lock()
	binding, ok := m.bridgeTokens[sum]
	m.mu.Unlock()
	if !ok || subtle.ConstantTimeCompare(binding.token, []byte(token)) != 1 {
		return bridgeBinding{}, false
	}
	return binding, true
}

func (m *Manager) touchBridgeActivity(capsuleID domain.CapsuleID) {
	m.mu.Lock()
	if ent, ok := m.warm[capsuleID]; ok {
		ent.lastUsed = m.now()
	}
	m.mu.Unlock()
}

func closeEntry(ent *screenEntry) {
	if ent == nil {
		return
	}
	for _, viewer := range ent.viewers {
		if viewer != nil && viewer.cancel != nil {
			viewer.cancel()
		}
	}
	if ent.instance.Close != nil {
		_ = ent.instance.Close()
	}
}

func rfbWebsocketURL(baseURL string, mode domain.ScreenMode) (string, error) {
	parsed, err := url.Parse(strings.TrimRight(baseURL, "/") + "/v1/screen/rfb")
	if err != nil {
		return "", err
	}
	if parsed.Scheme == "https" {
		parsed.Scheme = "wss"
	} else {
		parsed.Scheme = "ws"
	}
	q := parsed.Query()
	q.Set("mode", string(mode))
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
