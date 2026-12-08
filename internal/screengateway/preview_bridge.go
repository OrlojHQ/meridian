package screengateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/coder/websocket"
)

const (
	maxScreenPreviewBody      = 16 << 20
	maxScreenPreviewWSMessage = 16 << 20
	screenPreviewTimeout      = 30 * time.Second
)

// PreviewBridge forwards a screen browser's HTTP and WebSocket requests to
// its own Capsule's preview ports (ADR 0078). It is reached only through the
// screen's tunnel, so the stream, not a token, identifies the Capsule. Bridge
// traffic does not count as screen activity: a page's background polling
// cannot keep an unattended screen awake.
type PreviewBridge struct {
	preview ports.ScreenPreviewRuntime
}

func NewPreviewBridge(preview ports.ScreenPreviewRuntime) *PreviewBridge {
	return &PreviewBridge{preview: preview}
}

func previewPortAllowed(port uint16) bool {
	return port >= 1024 && port != 7777 && port != 7778
}

func (b *PreviewBridge) serve(w http.ResponseWriter, r *http.Request, resourceID string, port uint16) {
	if b == nil || b.preview == nil || resourceID == "" {
		http.Error(w, "screen preview bridge unavailable", http.StatusServiceUnavailable)
		return
	}
	if !previewPortAllowed(port) {
		http.Error(w, "invalid preview port", http.StatusBadRequest)
		return
	}
	if r.URL == nil || r.URL.IsAbs() || r.URL.Host != "" {
		http.Error(w, "invalid preview request target", http.StatusBadRequest)
		return
	}
	escapedPath := r.URL.EscapedPath()
	if escapedPath == "" {
		escapedPath = "/"
	}
	if err := capsuleproto.ValidateScreenPreviewPath(escapedPath, r.URL.RawQuery); err != nil {
		http.Error(w, "invalid preview path", http.StatusBadRequest)
		return
	}
	if isWebSocketRequest(r) {
		b.handleWS(w, r, resourceID, port, escapedPath)
		return
	}
	b.handleHTTP(w, r, resourceID, port, escapedPath)
}

func isWebSocketRequest(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, value := range r.Header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// bridgeHeader copies end-to-end request or response headers. It drops
// hop-by-hop headers, headers named by Connection, every X-Meridian-* header,
// and Host; WebSocket handshake headers are rebuilt by each hop.
func bridgeHeader(input http.Header) http.Header {
	listed := make(map[string]struct{})
	for _, value := range input.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if token = strings.TrimSpace(token); token != "" {
				listed[textproto.CanonicalMIMEHeaderKey(token)] = struct{}{}
			}
		}
	}
	output := make(http.Header, len(input))
	for name, values := range input {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if _, drop := listed[canonical]; drop || bridgeHeaderBlocked(canonical) {
			continue
		}
		output[canonical] = append([]string(nil), values...)
	}
	return output
}

func bridgeHeaderBlocked(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "x-meridian-") || strings.HasPrefix(lower, "sec-websocket-") {
		return true
	}
	switch name {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Host",
		"Content-Length":
		return true
	}
	return false
}

func (b *PreviewBridge) handleHTTP(w http.ResponseWriter, r *http.Request, resourceID string, port uint16, escapedPath string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxScreenPreviewBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read request body failed", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), screenPreviewTimeout)
	defer cancel()

	target := "http://127.0.0.1" + escapedPath
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	outReq, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	outReq.Header = bridgeHeader(r.Header)

	resp, err := b.preview.ForwardScreenPreviewHTTP(ctx, resourceID, port, outReq)
	if err != nil {
		http.Error(w, "capsule preview unreachable", http.StatusBadGateway)
		return
	}
	for name, values := range bridgeHeader(resp.Header) {
		w.Header()[name] = values
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(resp.Body)
}

func (b *PreviewBridge) handleWS(w http.ResponseWriter, r *http.Request, resourceID string, port uint16, escapedPath string) {
	hdr := bridgeHeader(r.Header)
	// The provider dials with these subprotocols and returns the one chosen.
	for _, value := range r.Header.Values("Sec-WebSocket-Protocol") {
		hdr.Add("Sec-WebSocket-Protocol", value)
	}
	forwardPath := escapedPath
	if r.URL.RawQuery != "" {
		forwardPath += "?" + r.URL.RawQuery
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
		Subprotocols: accepted,
		// The browser's Origin is its own page on a loopback port inside the
		// screen workload; the tunnel stream already scopes the connection.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxScreenPreviewWSMessage)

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
