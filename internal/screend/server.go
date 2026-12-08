package screend

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DefaultListenAddr = ":7790"
	DefaultDisplay    = ":99"
	DefaultVNCAddr    = "127.0.0.1:5900"
	DefaultCDPURL     = "http://127.0.0.1:9222"
)

// ServerConfig configures meridian-screend inside images/screen.
type ServerConfig struct {
	Token            string
	Display          string
	VNCAddress       string
	CDPURL           string
	TempDir          string
	PreviewBridgeURL string
	PreviewToken     string
	EgressMode       string // "public" or "capsule_only"
	EgressProxyURL   string
	Width            int
	Height           int
	// SkipSupervision disables spawning Xvnc/openbox/chromium (used in unit tests).
	SkipSupervision bool
}

type Server struct {
	config    ServerConfig
	tokenHash [sha256.Size]byte
	cdp       *CDPClient
	recorder  *Recorder
	forwarder *PreviewForwarder

	procMu sync.Mutex
	procs  []*exec.Cmd
}

func NewServer(cfg ServerConfig) (*Server, error) {
	if len(cfg.Token) < 32 {
		return nil, errors.New("screen token must contain at least 32 characters")
	}
	if cfg.Display == "" {
		cfg.Display = DefaultDisplay
	}
	if cfg.VNCAddress == "" {
		cfg.VNCAddress = DefaultVNCAddr
	}
	if cfg.CDPURL == "" {
		cfg.CDPURL = DefaultCDPURL
	}
	if cfg.TempDir == "" {
		cfg.TempDir = "/tmp"
	}
	if cfg.Width <= 0 {
		cfg.Width = 1280
	}
	if cfg.Height <= 0 {
		cfg.Height = 800
	}
	return &Server{
		config:    cfg,
		tokenHash: sha256.Sum256([]byte(cfg.Token)),
		cdp:       NewCDPClient(cfg.CDPURL),
		recorder:  NewRecorder(cfg.Display, cfg.TempDir, cfg.Width, cfg.Height),
		forwarder: NewPreviewForwarder(cfg.PreviewBridgeURL, cfg.PreviewToken, nil),
	}, nil
}

// StartProcesses boots Xvnc, openbox, and Chromium inside the screen container.
func (s *Server) StartProcesses(ctx context.Context) error {
	if s.config.SkipSupervision {
		return nil
	}
	profileDir := filepath.Join(s.config.TempDir, "chrome-profile")
	_ = os.MkdirAll(profileDir, 0o700)

	// 1. TigerVNC Xvnc combines X11 virtual display + RFB server in one process.
	xvnc := exec.CommandContext(ctx, "Xvnc",
		s.config.Display,
		"-geometry", fmt.Sprintf("%dx%d", s.config.Width, s.config.Height),
		"-depth", "24",
		"-rfbport", "5900",
		"-localhost",
		"-SecurityTypes", "None",
		"-AlwaysShared",
		"-AcceptSetDesktopSize=1",
	)
	if err := s.startManaged(xvnc); err != nil {
		return fmt.Errorf("start Xvnc: %w", err)
	}
	time.Sleep(400 * time.Millisecond)

	// 2. Lightweight openbox window manager.
	wm := exec.CommandContext(ctx, "openbox")
	wm.Env = append(os.Environ(), "DISPLAY="+s.config.Display)
	_ = s.startManaged(wm)

	// 3. Chromium with CDP on 127.0.0.1:9222 and strict egress proxy flags.
	chromeArgs := []string{
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-sync",
		"--disable-dev-shm-usage",
		"--disable-gpu",
		"--start-maximized",
		fmt.Sprintf("--window-size=%d,%d", s.config.Width, s.config.Height),
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=9222",
		"--user-data-dir=" + profileDir,
	}
	if s.config.EgressMode == "capsule_only" {
		// Force non-loopback hosts to fail closed via an unreachable proxy.
		chromeArgs = append(chromeArgs,
			"--proxy-server=http://127.0.0.1:1",
			"--proxy-bypass-list=127.0.0.1;localhost",
		)
	} else if s.config.EgressProxyURL != "" {
		chromeArgs = append(chromeArgs,
			"--proxy-server="+s.config.EgressProxyURL,
			"--proxy-bypass-list=127.0.0.1;localhost",
		)
	}
	chromeArgs = append(chromeArgs, "about:blank")

	chromeBin := discoverChromiumBinary()
	chrome := exec.CommandContext(ctx, chromeBin, chromeArgs...)
	chrome.Env = append(os.Environ(), "DISPLAY="+s.config.Display)
	if err := s.startManaged(chrome); err != nil {
		return fmt.Errorf("start chromium: %w", err)
	}
	return nil
}

func discoverChromiumBinary() string {
	for _, candidate := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	return "chromium"
}

func (s *Server) startManaged(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	s.procMu.Lock()
	s.procs = append(s.procs, cmd)
	s.procMu.Unlock()
	go func() { _ = cmd.Wait() }()
	return nil
}

func (s *Server) Close() {
	s.recorder.Close()
	s.forwarder.Close()
	_ = s.cdp.Close()
	s.procMu.Lock()
	procs := s.procs
	s.procs = nil
	s.procMu.Unlock()
	for _, p := range procs {
		if p != nil && p.Process != nil {
			_ = p.Process.Kill()
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.Handle("GET /v1/status", s.authenticate(http.HandlerFunc(s.handleStatus)))
	mux.Handle("GET /v1/screen/rfb", s.authenticate(http.HandlerFunc(s.handleRFB)))
	mux.Handle("POST /v1/browser/action", s.authenticate(http.HandlerFunc(s.handleAction)))
	mux.Handle("POST /v1/recording/start", s.authenticate(http.HandlerFunc(s.handleRecordingStart)))
	mux.Handle("POST /v1/recording/stop", s.authenticate(http.HandlerFunc(s.handleRecordingStop)))
	mux.Handle("POST /v1/preview-ports", s.authenticate(http.HandlerFunc(s.handlePreviewPorts)))
	return mux
}

func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		token, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || token == "" {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		sum := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "active",
		"currentUrl": s.cdp.CurrentURL(),
		"recording":  s.recorder.IsRecording(),
	})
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
	if err := s.forwarder.SyncPorts(req.Ports); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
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
