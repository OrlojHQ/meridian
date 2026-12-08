package screengateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/coder/websocket"
)

const (
	// PreviewBridgePrefix is the Station-internal endpoint reached only by a
	// Capsule's own ephemeral meridian-screen container to access that Capsule's
	// discovered preview ports with full browser semantics (cookies, redirects, WS).
	PreviewBridgePrefix = "/screen-preview-bridge/"

	maxScreenPreviewBody = 16 << 20
)

// PreviewBridge authenticates X-Meridian-Screen-Bridge tokens and forwards
// HTTP + WebSocket requests strictly to the bound Capsule's ScreenPreviewRuntime.
type PreviewBridge struct {
	manager *Manager
	preview ports.ScreenPreviewRuntime
}

func NewPreviewBridge(manager *Manager, preview ports.ScreenPreviewRuntime) *PreviewBridge {
	return &PreviewBridge{manager: manager, preview: preview}
}

func (b *PreviewBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if b == nil || b.manager == nil || b.preview == nil {
		http.Error(w, "screen preview bridge unavailable", http.StatusServiceUnavailable)
		return
	}
	token := strings.TrimSpace(r.Header.Get("X-Meridian-Screen-Bridge"))
	if token == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	binding, ok := b.manager.lookupBridgeToken(token)
	if !ok || binding.resourceID == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	port, forwardPath, ok := parseBridgePath(r.URL.Path, r.URL.RawQuery)
	if !ok || port < 1024 || port == 7777 || port == 7778 {
		http.Error(w, "invalid preview port", http.StatusBadRequest)
		return
	}

	b.manager.touchBridgeActivity(binding.capsuleID)

	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		b.handleWS(w, r, binding.resourceID, port, forwardPath)
		return
	}
	b.handleHTTP(w, r, binding.resourceID, port, forwardPath)
}

func (b *PreviewBridge) handleHTTP(w http.ResponseWriter, r *http.Request, resourceID string, port uint16, forwardPath string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxScreenPreviewBody+1))
	if err != nil {
		http.Error(w, "read request body failed", http.StatusBadRequest)
		return
	}
	if len(body) > maxScreenPreviewBody {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	outReq, err := http.NewRequestWithContext(ctx, r.Method, "http://127.0.0.1"+forwardPath, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	for k, vals := range r.Header {
		if strings.EqualFold(k, "X-Meridian-Screen-Bridge") || strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			outReq.Header.Add(k, v)
		}
	}

	resp, err := b.preview.ForwardScreenPreviewHTTP(ctx, resourceID, port, outReq)
	if err != nil {
		http.Error(w, "capsule preview unreachable", http.StatusBadGateway)
		return
	}
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(resp.Body)
}

func (b *PreviewBridge) handleWS(w http.ResponseWriter, r *http.Request, resourceID string, port uint16, forwardPath string) {
	hdr := http.Header{}
	for k, vals := range r.Header {
		if strings.EqualFold(k, "X-Meridian-Screen-Bridge") ||
			strings.EqualFold(k, "Host") ||
			strings.EqualFold(k, "Upgrade") ||
			strings.EqualFold(k, "Connection") ||
			strings.HasPrefix(strings.ToLower(k), "sec-websocket-") {
			continue
		}
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
		hdr.Set("Sec-WebSocket-Protocol", proto)
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	upstream, subproto, err := b.preview.AttachScreenPreview(ctx, resourceID, port, forwardPath, hdr)
	if err != nil {
		http.Error(w, "capsule preview websocket failed", http.StatusBadGateway)
		return
	}
	defer upstream.Close()

	var accepted []string
	if subproto != "" {
		accepted = []string{subproto}
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       accepted,
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxScreenPreviewBody)

	errCh := make(chan error, 2)
	go func() {
		for {
			binary, payload, err := upstream.Read(ctx)
			if err != nil {
				errCh <- err
				return
			}
			mt := websocket.MessageText
			if binary {
				mt = websocket.MessageBinary
			}
			if err := conn.Write(ctx, mt, payload); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		for {
			mt, payload, err := conn.Read(ctx)
			if err != nil {
				errCh <- err
				return
			}
			if err := upstream.Write(ctx, mt == websocket.MessageBinary, payload); err != nil {
				errCh <- err
				return
			}
		}
	}()
	<-errCh
}

func parseBridgePath(path, rawQuery string) (uint16, string, bool) {
	trimmed := strings.TrimPrefix(path, PreviewBridgePrefix)
	if trimmed == path || trimmed == "" {
		return 0, "", false
	}
	parts := strings.SplitN(trimmed, "/", 2)
	portNum, err := strconv.ParseUint(parts[0], 10, 16)
	if err != nil || portNum == 0 {
		return 0, "", false
	}
	rest := "/"
	if len(parts) == 2 && parts[1] != "" {
		rest = "/" + parts[1]
	}
	if rawQuery != "" {
		rest += "?" + rawQuery
	}
	return uint16(portNum), rest, true
}
