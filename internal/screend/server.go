package screend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OrlojHQ/meridian/internal/screentunnel"
	"github.com/hashicorp/yamux"
)

const (
	DefaultDisplay = ":99"

	cdpPort         = 9222
	egressProxyPort = 3128

	egressPublic      = "public"
	egressCapsuleOnly = "capsule_only"

	processReadyTimeout = 20 * time.Second
)

// ServerConfig configures meridian-screend inside images/screen.
type ServerConfig struct {
	Display string
	// VNCSocket is the Unix socket Xvnc serves RFB on. Xvnc opens no TCP
	// port, so nothing in the browser can speak RFB around the view filter.
	VNCSocket  string
	CDPURL     string
	TempDir    string
	EgressMode string // "public" or "capsule_only"
	Width      int
	Height     int
	// SkipSupervision disables spawning Xvnc/openbox/chromium (used in unit tests).
	SkipSupervision bool
}

type managedProcess struct {
	name   string
	cmd    *exec.Cmd
	exited atomic.Bool
	done   chan struct{}
}

type Server struct {
	config    ServerConfig
	cdp       *CDPClient
	recorder  *Recorder
	forwarder *PreviewForwarder

	sessionMu sync.Mutex
	session   *yamux.Session

	proxySrv *http.Server

	procMu sync.Mutex
	procs  []*managedProcess
}

// NormalizeEgressMode maps an egress setting to a known mode. Empty means
// public; anything unknown is refused rather than treated as public.
func NormalizeEgressMode(value string) (string, error) {
	switch strings.TrimSpace(value) {
	case "", egressPublic:
		return egressPublic, nil
	case egressCapsuleOnly:
		return egressCapsuleOnly, nil
	default:
		return "", fmt.Errorf("unknown screen egress mode %q", value)
	}
}

func NewServer(cfg ServerConfig) (*Server, error) {
	mode, err := NormalizeEgressMode(cfg.EgressMode)
	if err != nil {
		return nil, err
	}
	cfg.EgressMode = mode
	if cfg.Display == "" {
		cfg.Display = DefaultDisplay
	}
	if cfg.TempDir == "" {
		cfg.TempDir = "/tmp"
	}
	if cfg.VNCSocket == "" {
		cfg.VNCSocket = filepath.Join(cfg.TempDir, "screen", "vnc.sock")
	}
	if cfg.CDPURL == "" {
		cfg.CDPURL = "http://127.0.0.1:" + strconv.Itoa(cdpPort)
	}
	if cfg.Width <= 0 {
		cfg.Width = 1280
	}
	if cfg.Height <= 0 {
		cfg.Height = 800
	}
	s := &Server{
		config:   cfg,
		cdp:      NewCDPClient(cfg.CDPURL),
		recorder: NewRecorder(cfg.Display, cfg.TempDir, cfg.Width, cfg.Height),
	}
	s.forwarder = NewPreviewForwarder(s.openStream)
	s.cdp.SetURLPolicy(s.validateNavigation)
	s.cdp.SetScreenSize(cfg.Width, cfg.Height)
	return s, nil
}

// openStream opens a stream toward meridiand on the current tunnel.
func (s *Server) openStream() (net.Conn, error) {
	s.sessionMu.Lock()
	session := s.session
	s.sessionMu.Unlock()
	if session == nil || session.IsClosed() {
		return nil, errors.New("screen tunnel is not connected")
	}
	return session.Open()
}

// ServeTunnel serves the screen API on a tunnel over conn until the tunnel
// closes. A new tunnel replaces the previous one.
func (s *Server) ServeTunnel(ctx context.Context, conn io.ReadWriteCloser) error {
	session, err := screentunnel.Server(conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	s.sessionMu.Lock()
	previous := s.session
	s.session = session
	s.sessionMu.Unlock()
	if previous != nil {
		_ = previous.Close()
	}
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	go func() {
		<-session.CloseChan()
		_ = srv.Close()
	}()
	err = srv.Serve(session)
	if errors.Is(err, http.ErrServerClosed) || session.IsClosed() {
		return nil
	}
	return err
}

// childEnvironment is the complete environment of every supervised process:
// nothing from meridian-screend's own environment is inherited.
func (s *Server) childEnvironment() []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/home/screen",
		"LANG=C.UTF-8",
		"DISPLAY=" + s.config.Display,
		"TMPDIR=" + s.config.TempDir,
		"XDG_CONFIG_HOME=" + filepath.Join(s.config.TempDir, "xdg-config"),
		"XDG_CACHE_HOME=" + filepath.Join(s.config.TempDir, "xdg-cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(s.config.TempDir, "xdg-runtime"),
	}
}

// StartProcesses boots Xvnc, openbox, and Chromium inside the screen workload
// and waits until the display and the DevTools endpoint answer.
func (s *Server) StartProcesses(ctx context.Context) error {
	if s.config.SkipSupervision {
		return nil
	}
	for _, dir := range []string{
		filepath.Join(s.config.TempDir, "xdg-config"),
		filepath.Join(s.config.TempDir, "xdg-cache"),
		filepath.Join(s.config.TempDir, "xdg-runtime"),
		filepath.Join(s.config.TempDir, "chrome-profile"),
		filepath.Dir(s.config.VNCSocket),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("restrict %s: %w", dir, err)
		}
	}
	if err := s.startBrowserProxy(); err != nil {
		return err
	}

	// 1. TigerVNC Xvnc: X11 display plus an RFB server on a Unix socket only.
	// -AcceptSetDesktopSize=0 pins the geometry the recorder captures.
	xvnc := exec.CommandContext(ctx, "Xvnc",
		s.config.Display,
		"-geometry", fmt.Sprintf("%dx%d", s.config.Width, s.config.Height),
		"-depth", "24",
		"-rfbunixpath", s.config.VNCSocket,
		"-rfbunixmode", "0600",
		"-rfbport", "-1",
		"-nolisten", "tcp",
		"-SecurityTypes", "None",
		"-AlwaysShared",
		"-AcceptSetDesktopSize=0",
	)
	if err := s.startManaged("Xvnc", xvnc); err != nil {
		return fmt.Errorf("start Xvnc: %w", err)
	}
	if err := waitFor(ctx, processReadyTimeout, func() bool {
		conn, err := net.DialTimeout("unix", s.config.VNCSocket, time.Second)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}); err != nil {
		return fmt.Errorf("Xvnc did not open its socket: %w", err)
	}

	// 2. Lightweight openbox window manager.
	if err := s.startManaged("openbox", exec.CommandContext(ctx, "openbox")); err != nil {
		return fmt.Errorf("start openbox: %w", err)
	}

	// 3. Chromium. Its sandbox needs user namespaces or a setuid helper, both
	// of which the hardened screen workload refuses (no capabilities,
	// no-new-privileges, RuntimeDefault seccomp); the workload is the
	// sandbox (ADR 0078). Every request, loopback included, goes to the
	// local browser proxy, which applies the screen's policy.
	chromeArgs := []string{
		"--no-sandbox",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-sync",
		"--disable-dev-shm-usage",
		"--disable-gpu",
		"--password-store=basic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--start-maximized",
		fmt.Sprintf("--window-size=%d,%d", s.config.Width, s.config.Height),
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=" + strconv.Itoa(cdpPort),
		"--user-data-dir=" + filepath.Join(s.config.TempDir, "chrome-profile"),
		"--proxy-server=http://127.0.0.1:" + strconv.Itoa(egressProxyPort),
		// <-loopback> removes Chromium's implicit loopback bypass, so a page
		// cannot reach DevTools or any unforwarded loopback port directly.
		"--proxy-bypass-list=<-loopback>",
		"about:blank",
	}
	if err := s.startManaged("chromium", exec.CommandContext(ctx, discoverChromiumBinary(), chromeArgs...)); err != nil {
		return fmt.Errorf("start chromium: %w", err)
	}
	if err := waitFor(ctx, processReadyTimeout, func() bool {
		return s.cdp.Reachable(ctx)
	}); err != nil {
		return fmt.Errorf("chromium DevTools did not answer: %w", err)
	}
	return nil
}

func waitFor(ctx context.Context, timeout time.Duration, ready func() bool) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ready() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func discoverChromiumBinary() string {
	for _, candidate := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	return "chromium"
}

func (s *Server) startManaged(name string, cmd *exec.Cmd) error {
	cmd.Env = s.childEnvironment()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	proc := &managedProcess{name: name, cmd: cmd, done: make(chan struct{})}
	s.procMu.Lock()
	s.procs = append(s.procs, proc)
	s.procMu.Unlock()
	go func() {
		_ = cmd.Wait()
		proc.exited.Store(true)
		close(proc.done)
	}()
	return nil
}

// Alive reports whether every supervised process is still running.
func (s *Server) Alive() (bool, string) {
	s.procMu.Lock()
	defer s.procMu.Unlock()
	for _, proc := range s.procs {
		if proc.exited.Load() {
			return false, proc.name
		}
	}
	return true, ""
}

func (s *Server) Close() {
	s.recorder.Close()
	s.forwarder.Close()
	_ = s.cdp.Close()
	if s.proxySrv != nil {
		_ = s.proxySrv.Close()
	}
	s.sessionMu.Lock()
	if s.session != nil {
		_ = s.session.Close()
	}
	s.sessionMu.Unlock()
	s.procMu.Lock()
	procs := s.procs
	s.procs = nil
	s.procMu.Unlock()
	for _, p := range procs {
		if p.cmd.Process != nil && !p.exited.Load() {
			_ = p.cmd.Process.Kill()
		}
	}
	for _, p := range procs {
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
	}
}

// Handler serves the screen API. It is reachable only over the tunnel, which
// meridiand alone can open, so it carries no token of its own.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /v1/status", s.handleStatus)
	mux.HandleFunc("GET /v1/screen/rfb", s.handleRFB)
	mux.HandleFunc("POST /v1/browser/action", s.handleAction)
	mux.HandleFunc("POST /v1/recording/start", s.handleRecordingStart)
	mux.HandleFunc("POST /v1/recording/stop", s.handleRecordingStop)
	mux.HandleFunc("POST /v1/preview-ports", s.handlePreviewPorts)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if alive, name := s.Alive(); !alive {
		writeJSONError(w, http.StatusServiceUnavailable, name+" exited")
		return
	}
	if !s.config.SkipSupervision && !s.cdp.Reachable(r.Context()) {
		writeJSONError(w, http.StatusServiceUnavailable, "chromium DevTools is not answering")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "active",
		"currentUrl": s.cdp.CurrentURL(),
		"recording":  s.recorder.IsRecording(),
	})
}

// validateNavigation admits http(s) URLs only. A loopback host must be a
// forwarded Capsule preview port: the screen's own DevTools, egress listener,
// and privileged ports are never targets. A Capsule-only screen may open
// nothing but its Capsule's preview ports.
func (s *Server) validateNavigation(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil {
		return errors.New("URL must use http:// or https:// with a valid host")
	}
	if !loopbackHost(parsed.Hostname()) {
		if s.config.EgressMode == egressCapsuleOnly {
			return errors.New("this screen may open only its Capsule's preview ports")
		}
		return nil
	}
	portValue := parsed.Port()
	if portValue == "" {
		portValue = "80"
		if parsed.Scheme == "https" {
			portValue = "443"
		}
	}
	port, err := strconv.ParseUint(portValue, 10, 16)
	if err != nil || reservedLoopbackPort(uint16(port)) || !s.forwarder.Forwarding(uint16(port)) {
		return errors.New("loopback URL must name one of the Capsule's preview ports")
	}
	return nil
}

func loopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	// Chromium accepts shorthand and numeric IPv4 forms that net.ParseIP
	// does not, such as 127.1 and 2130706433.
	if strings.Trim(host, "0123456789.x") == "" {
		return true
	}
	return false
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	var req ActionRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	resp, err := s.cdp.Execute(r.Context(), req)
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRecordingStart(w http.ResponseWriter, _ *http.Request) {
	if err := s.recorder.Start(); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recording": true})
}

func (s *Server) handleRecordingStop(w http.ResponseWriter, _ *http.Request) {
	data, durationMs, err := s.recorder.Stop()
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mediaType":   "video/webm",
		"durationMs":  durationMs,
		"width":       s.config.Width,
		"height":      s.config.Height,
		"url":         s.cdp.CurrentURL(),
		"videoBase64": base64.StdEncoding.EncodeToString(data),
	})
}

func (s *Server) handlePreviewPorts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ports []uint16 `json:"ports"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(req.Ports) > 64 {
		writeJSONError(w, http.StatusBadRequest, "too many preview ports")
		return
	}
	if err := s.forwarder.SyncPorts(req.Ports); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "some preview ports could not be forwarded")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
