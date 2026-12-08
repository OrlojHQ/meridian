package screengateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	Runtime        ports.ScreenRuntime
	ImageRef       string
	MaxWarmScreens int
	IdleTimeout    time.Duration
	Lookup         CapsuleLookup
	// Preview reaches a Capsule's preview ports for its screen's browser.
	// Nil leaves the screen without Capsule previews.
	Preview ports.ScreenPreviewRuntime
	// Egress serves public-egress screens' browser traffic. Nil gives every
	// screen Capsule-only egress.
	Egress *EgressProxy
}

const (
	// recordingGrace is how long past the recording cap a recording may keep
	// a screen awake before the manager stops treating it as busy.
	recordingGrace   = 30 * time.Second
	screenAPITimeout = 30 * time.Second
	coldStartTimeout = 90 * time.Second
	maxLastErrorLen  = 240
)

var errScreenStopped = fmt.Errorf("%w: screen was stopped", domain.ErrConflict)

type viewerSession struct {
	id     string
	mode   domain.ScreenMode
	cancel context.CancelFunc
}

type screenEntry struct {
	capsuleID         domain.CapsuleID
	ownerUserID       domain.UserID
	resourceID        string
	egress            domain.ScreenEgress
	instance          ports.ScreenInstance
	tunnel            *screenTunnel
	currentURL        string
	recording         bool
	recordingDeadline time.Time
	agentDriving      int
	inFlight          int
	lastUsed          time.Time
	viewers           map[string]*viewerSession
	controllerID      string
}

type startSlot struct {
	done        chan struct{}
	ownerUserID domain.UserID
	cancel      context.CancelFunc
	aborted     bool
	ent         *screenEntry
	err         error
}

// Manager owns scale-to-zero ephemeral meridian-screen containers/Sandboxes across
// Capsules (ADR 0078).
type Manager struct {
	runtime     ports.ScreenRuntime
	imageRef    string
	maxWarm     int
	idleTimeout time.Duration
	lookup      CapsuleLookup
	bridge      *PreviewBridge
	egress      *EgressProxy

	clock atomic.Value // func() time.Time

	// baseCtx bounds cold starts: a start belongs to the manager, not to its
	// first caller, so one caller leaving does not abort another's wait.
	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu            sync.Mutex
	closed        bool
	resolvedImage string
	warm          map[domain.CapsuleID]*screenEntry
	starting      map[domain.CapsuleID]*startSlot
	lastErrors    map[domain.CapsuleID]string
	subs          map[chan ScreenStatus]struct{}
}

func NewManager(cfg ManagerConfig) *Manager {
	if cfg.MaxWarmScreens <= 0 {
		cfg.MaxWarmScreens = domain.DefaultMaxWarmScreens
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = domain.DefaultScreenIdleTimeout
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	m := &Manager{
		runtime:     cfg.Runtime,
		imageRef:    strings.TrimSpace(cfg.ImageRef),
		maxWarm:     cfg.MaxWarmScreens,
		idleTimeout: cfg.IdleTimeout,
		lookup:      cfg.Lookup,
		egress:      cfg.Egress,
		baseCtx:     baseCtx,
		baseCancel:  baseCancel,
		warm:        make(map[domain.CapsuleID]*screenEntry),
		starting:    make(map[domain.CapsuleID]*startSlot),
		lastErrors:  make(map[domain.CapsuleID]string),
		subs:        make(map[chan ScreenStatus]struct{}),
	}
	if cfg.Preview != nil {
		m.bridge = NewPreviewBridge(cfg.Preview)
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
		return ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenStarting}
	}
	if errMsg := m.lastErrors[capsuleID]; errMsg != "" {
		return ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenError, LastError: errMsg}
	}
	return ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenSleeping}
}

// Start wakes (or coalesces onto an in-progress wake for) a Capsule's ephemeral
// screen and optionally navigates to initialURL.
func (m *Manager) Start(ctx context.Context, capsuleID domain.CapsuleID, initialURL string) (ScreenStatus, error) {
	ent, _, err := m.ensureWarm(ctx, capsuleID, nil)
	if err != nil {
		return m.Status(capsuleID), err
	}
	if strings.TrimSpace(initialURL) != "" {
		if _, err := m.executeAction(ctx, ent, screend.ActionRequest{
			Action: "navigate",
			URL:    strings.TrimSpace(initialURL),
		}, false); err != nil {
			return m.Status(capsuleID), fmt.Errorf("%w: open initial URL: %v", domain.ErrInvalid, err)
		}
	}
	return m.Status(capsuleID), nil
}

// Stop terminates a Capsule's warm screen, aborts a start in progress,
// disconnects all viewers immediately, and closes its tunnel.
func (m *Manager) Stop(capsuleID domain.CapsuleID) {
	m.mu.Lock()
	ent, ok := m.warm[capsuleID]
	if ok {
		delete(m.warm, capsuleID)
	}
	aborted := m.abortStartLocked(capsuleID)
	delete(m.lastErrors, capsuleID)
	m.mu.Unlock()

	if ok {
		closeEntry(ent)
	}
	if ok || aborted {
		m.publish(ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenSleeping})
	}
}

// abortStartLocked marks a start in progress as aborted and cancels it; the
// starter closes whatever it created instead of making it warm.
func (m *Manager) abortStartLocked(capsuleID domain.CapsuleID) bool {
	slot, ok := m.starting[capsuleID]
	if !ok {
		return false
	}
	slot.aborted = true
	if slot.cancel != nil {
		slot.cancel()
	}
	return true
}

// StopByOwner stops every screen, warm or starting, that belongs to owner.
// It runs when a member is disabled (ADR 0046).
func (m *Manager) StopByOwner(owner domain.UserID) {
	if m == nil || owner == "" {
		return
	}
	m.mu.Lock()
	var ids []domain.CapsuleID
	for id, ent := range m.warm {
		if ent.ownerUserID == owner {
			ids = append(ids, id)
		}
	}
	for id, slot := range m.starting {
		if slot.ownerUserID == owner {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.Stop(id)
	}
}

// Revalidate stops every screen whose Capsule no longer permits it: the
// Capsule left Ready, its Project disabled Browser Screen, or the Project's
// egress policy no longer matches the one the screen started with.
func (m *Manager) Revalidate(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	entries := make([]*screenEntry, 0, len(m.warm))
	for _, ent := range m.warm {
		entries = append(entries, ent)
	}
	starting := make([]domain.CapsuleID, 0, len(m.starting))
	for id := range m.starting {
		starting = append(starting, id)
	}
	m.mu.Unlock()
	for _, ent := range entries {
		if err := m.checkPolicy(ctx, ent); err != nil {
			m.stopEntry(ent)
		}
	}
	for _, id := range starting {
		// A start in progress re-reads policy when it finishes; stopping it
		// here covers a Project that disabled Browser Screen meanwhile.
		if _, err := m.allowedContext(ctx, id); err != nil {
			m.Stop(id)
		}
	}
}

// stopEntry stops ent only if it is still the Capsule's warm screen.
func (m *Manager) stopEntry(ent *screenEntry) {
	m.mu.Lock()
	cur, ok := m.warm[ent.capsuleID]
	if !ok || cur != ent {
		m.mu.Unlock()
		return
	}
	delete(m.warm, ent.capsuleID)
	m.mu.Unlock()
	closeEntry(ent)
	m.publish(ScreenStatus{CapsuleID: ent.capsuleID, State: domain.ScreenSleeping})
}

// StopAll terminates every warm screen and start in progress, refuses new
// starts, and cleans up orphans on shutdown.
func (m *Manager) StopAll() {
	m.mu.Lock()
	m.closed = true
	entries := m.warm
	m.warm = make(map[domain.CapsuleID]*screenEntry)
	for id := range m.starting {
		m.abortStartLocked(id)
	}
	m.mu.Unlock()
	m.baseCancel()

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

// Reap stops idle screens that have zero active viewers and zero in-flight
// tool calls. A recording keeps a screen awake only until its cap plus a
// grace period, so an abandoned recording cannot pin a warm slot forever.
func (m *Manager) Reap() {
	now := m.now()
	var drop []*screenEntry
	m.mu.Lock()
	for id, ent := range m.warm {
		if ent.recording && !now.Before(ent.recordingDeadline) {
			ent.recording = false
		}
		if len(ent.viewers) > 0 || ent.inFlight > 0 || ent.recording {
			continue
		}
		if now.Sub(ent.lastUsed) >= m.idleTimeout {
			drop = append(drop, ent)
			delete(m.warm, id)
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
		Recording bool `json:"recording"`
	}
	if err := m.postJSON(ctx, ent, "/v1/recording/start", map[string]any{}, &out); err != nil {
		return m.Status(capsuleID), err
	}
	m.mu.Lock()
	ent.recording = true
	ent.recordingDeadline = m.now().Add(time.Duration(domain.MaxRecordingDurationMs)*time.Millisecond + recordingGrace)
	status := m.statusLocked(capsuleID)
	m.mu.Unlock()
	m.publish(status)
	return status, nil
}

// StopRecording finishes the active WebM recording and returns the video bytes.
// The screen stops counting as recording whether or not this succeeds.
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
	}
	postErr := m.postJSON(ctx, ent, "/v1/recording/stop", map[string]any{}, &out)
	m.mu.Lock()
	ent.recording = false
	if postErr == nil && out.URL != "" {
		ent.currentURL = out.URL
	}
	status := m.statusLocked(capsuleID)
	m.mu.Unlock()
	m.publish(status)
	if postErr != nil {
		return RecordingCapture{}, postErr
	}
	raw, err := base64.StdEncoding.DecodeString(out.VideoBase64)
	if err != nil {
		return RecordingCapture{}, fmt.Errorf("decode recording video: %w", err)
	}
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
// A screen admits MaxScreenViewersPerCapsule view-mode viewers plus one controller.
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
		return errScreenStopped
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
	if mode == domain.ScreenModeView {
		viewing := 0
		for id := range ent.viewers {
			if id != ent.controllerID {
				viewing++
			}
		}
		if viewing >= domain.MaxScreenViewersPerCapsule {
			m.mu.Unlock()
			return fmt.Errorf("%w: maximum concurrent viewers (%d) reached", domain.ErrResourceExhausted, domain.MaxScreenViewersPerCapsule)
		}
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

	upstream, _, err := websocket.Dial(sessionCtx, "ws://screend/v1/screen/rfb?mode="+string(mode), &websocket.DialOptions{
		HTTPClient: ent.tunnel.client,
	})
	if err != nil {
		return fmt.Errorf("dial screen rfb: %w", err)
	}
	defer upstream.CloseNow()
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

// ensureWarm returns the Capsule's warm screen, starting it if needed. A warm
// screen is re-checked against the Capsule's current policy first.
func (m *Manager) ensureWarm(ctx context.Context, capsuleID domain.CapsuleID, progress func(string)) (*screenEntry, bool, error) {
	if !m.Enabled() {
		return nil, false, domain.ErrUnsupported
	}
	m.mu.Lock()
	if ent, ok := m.warm[capsuleID]; ok {
		m.mu.Unlock()
		if err := m.checkPolicy(ctx, ent); err != nil {
			m.stopEntry(ent)
			return nil, false, err
		}
		m.mu.Lock()
		ent.lastUsed = m.now()
		m.mu.Unlock()
		return ent, false, nil
	}
	if m.closed {
		m.mu.Unlock()
		return nil, false, errScreenStopped
	}
	slot, coalesced := m.starting[capsuleID]
	if !coalesced {
		if len(m.warm)+len(m.starting) >= m.maxWarm {
			m.mu.Unlock()
			return nil, false, fmt.Errorf("%w: maximum concurrent warm screens (%d) reached", domain.ErrResourceExhausted, m.maxWarm)
		}
		startCtx, cancel := context.WithTimeout(m.baseCtx, coldStartTimeout)
		slot = &startSlot{done: make(chan struct{}), cancel: cancel}
		m.starting[capsuleID] = slot
		delete(m.lastErrors, capsuleID)
		go m.runStart(startCtx, cancel, capsuleID, slot)
	}
	m.mu.Unlock()

	if !coalesced {
		m.publish(ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenStarting})
	}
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

// runStart performs one cold start under the manager's context and either
// makes it warm or, if the screen was stopped meanwhile, closes it.
func (m *Manager) runStart(ctx context.Context, cancel context.CancelFunc, capsuleID domain.CapsuleID, slot *startSlot) {
	defer cancel()
	ent, err := m.coldStart(ctx, capsuleID, slot)

	m.mu.Lock()
	delete(m.starting, capsuleID)
	if err == nil && (slot.aborted || m.closed) {
		err = errScreenStopped
		m.mu.Unlock()
		closeEntry(ent)
		m.mu.Lock()
	}
	if err != nil {
		if !slot.aborted && !m.closed {
			m.lastErrors[capsuleID] = boundError(err)
		}
		slot.err = err
		close(slot.done)
		st := m.statusLocked(capsuleID)
		m.mu.Unlock()
		m.publish(st)
		return
	}
	m.warm[capsuleID] = ent
	slot.ent = ent
	close(slot.done)
	st := m.statusLocked(capsuleID)
	m.mu.Unlock()
	m.publish(st)
}

func boundError(err error) string {
	msg := strings.ToValidUTF8(err.Error(), "")
	if len(msg) > maxLastErrorLen {
		msg = msg[:maxLastErrorLen]
		for len(msg) > 0 && !utf8.ValidString(msg) {
			msg = msg[:len(msg)-1]
		}
	}
	return msg
}

func (m *Manager) lookupCapsule(ctx context.Context, capsuleID domain.CapsuleID) (CapsuleContext, error) {
	if m.lookup == nil {
		return CapsuleContext{}, fmt.Errorf("%w: screen capsule lookup unavailable", domain.ErrUnsupported)
	}
	return m.lookup(ctx, capsuleID)
}

// allowedContext returns the Capsule's context if it may run a screen now.
func (m *Manager) allowedContext(ctx context.Context, capsuleID domain.CapsuleID) (CapsuleContext, error) {
	cctx, err := m.lookupCapsule(ctx, capsuleID)
	if err != nil {
		return CapsuleContext{}, err
	}
	if !cctx.CapsuleIsReady {
		return CapsuleContext{}, fmt.Errorf("%w: capsule must be ready to start a browser screen", domain.ErrConflict)
	}
	if !cctx.ScreenEnabled {
		return CapsuleContext{}, fmt.Errorf("%w: browser screen is disabled for this project", domain.ErrConflict)
	}
	if !cctx.EgressMode.Valid() {
		cctx.EgressMode = domain.ScreenEgressPublic
	}
	return cctx, nil
}

// checkPolicy reports whether a warm screen still matches its Capsule.
func (m *Manager) checkPolicy(ctx context.Context, ent *screenEntry) error {
	cctx, err := m.allowedContext(ctx, ent.capsuleID)
	if err != nil {
		return err
	}
	if cctx.EgressMode != ent.egress || cctx.OwnerUserID != ent.ownerUserID || cctx.ResourceID != ent.resourceID {
		return fmt.Errorf("%w: browser screen settings changed; start the screen again", domain.ErrConflict)
	}
	return nil
}

func (m *Manager) coldStart(ctx context.Context, capsuleID domain.CapsuleID, slot *startSlot) (*screenEntry, error) {
	cctx, err := m.allowedContext(ctx, capsuleID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	slot.ownerUserID = cctx.OwnerUserID
	m.mu.Unlock()
	egress := cctx.EgressMode
	if m.egress == nil {
		// Without a Station egress proxy there is nowhere for public
		// traffic to go; the screen reaches its Capsule's previews only.
		egress = domain.ScreenEgressCapsuleOnly
	}

	resolvedImage, err := m.resolveScreenImage(ctx)
	if err != nil {
		return nil, err
	}

	inst, err := m.runtime.Start(ctx, ports.ScreenLaunch{
		InstanceID:  "s" + randomHex(6),
		CapsuleID:   capsuleID,
		OwnerUserID: cctx.OwnerUserID,
		Image:       resolvedImage,
		EgressMode:  egress,
		IdleTimeout: m.idleTimeout,
	})
	if err != nil {
		return nil, err
	}
	if inst.Conn == nil {
		if inst.Close != nil {
			_ = inst.Close()
		}
		return nil, fmt.Errorf("%w: screen runtime returned no tunnel", domain.ErrUnsupported)
	}

	ent := &screenEntry{
		capsuleID:   capsuleID,
		ownerUserID: cctx.OwnerUserID,
		resourceID:  cctx.ResourceID,
		egress:      cctx.EgressMode,
		instance:    inst,
		lastUsed:    m.now(),
		viewers:     make(map[string]*viewerSession),
	}
	var egressProxy *EgressProxy
	if egress == domain.ScreenEgressPublic {
		egressProxy = m.egress
	}
	tunnel, err := newScreenTunnel(inst.Conn, ent.resourceID, m.bridge, egressProxy)
	if err != nil {
		closeEntry(ent)
		return nil, err
	}
	ent.tunnel = tunnel

	if err := m.waitForHealth(ctx, ent); err != nil {
		closeEntry(ent)
		return nil, err
	}
	if len(cctx.PreviewPorts) > 0 {
		if err := m.pushPreviewPorts(ctx, ent, cctx.PreviewPorts); err != nil {
			closeEntry(ent)
			return nil, err
		}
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
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://screend/healthz", nil)
		if err != nil {
			cancel()
			return err
		}
		resp, err := ent.tunnel.client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
		}
		cancel()
		if err == nil && resp.StatusCode == http.StatusOK {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("screen did not become healthy: %w", ctx.Err())
		case <-ent.tunnel.closed():
			return errors.New("screen tunnel closed before the screen became healthy")
		case <-ticker.C:
		}
	}
}

func (m *Manager) executeAction(ctx context.Context, ent *screenEntry, req screend.ActionRequest, agentDriven bool) (screend.ActionResponse, error) {
	// Refresh discovered preview ports before navigating so newly started servers are reachable immediately.
	if req.Action == "navigate" && m.lookup != nil {
		if cctx, err := m.lookup(ctx, ent.capsuleID); err == nil {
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
	if ports == nil {
		ports = []uint16{}
	}
	var out map[string]any
	return m.postJSON(ctx, ent, "/v1/preview-ports", map[string]any{"ports": ports}, &out)
}

func (m *Manager) postJSON(ctx context.Context, ent *screenEntry, path string, payload any, dest any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, screenAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://screend"+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := ent.tunnel.client.Do(req)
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
			return fmt.Errorf("%w: %s", domain.ErrInvalid, boundError(errors.New(errBody.Error)))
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

func closeEntry(ent *screenEntry) {
	if ent == nil {
		return
	}
	for _, viewer := range ent.viewers {
		if viewer != nil && viewer.cancel != nil {
			viewer.cancel()
		}
	}
	if ent.tunnel != nil {
		ent.tunnel.close()
	}
	if ent.instance.Conn != nil {
		_ = ent.instance.Conn.Close()
	}
	if ent.instance.Close != nil {
		_ = ent.instance.Close()
	}
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
