package screengateway

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OrlojHQ/meridian/internal/dialpolicy"
)

var errEgressBlocked = errors.New("destination address is blocked by screen egress policy")

const (
	maxEgressRequestBody  = 32 << 20
	maxEgressResponseBody = 256 << 20
	// maxEgressTunnelLife bounds one CONNECT tunnel; stopping the screen
	// closes its tunnels sooner.
	maxEgressTunnelLife = time.Hour
)

// EgressProxy is the SSRF-guarded HTTP/HTTPS forward proxy for public-egress
// meridian-screen browsers (ADR 0078). It has no listener: meridiand serves it
// only over the tunnel of a screen that started with public egress, so the
// tunnel stream is the credential and a Capsule-only screen cannot reach it.
// Every outbound TCP connect validates the resolved IP via dialpolicy.Blocked
// inside net.Dialer.Control so loopback, RFC 1918 private networks,
// link-local / cloud metadata (169.254.169.254), CGNAT (100.64.0.0/10), and
// DNS rebinding targets are refused at dial time. Only ports 80 and 443 are
// reachable.
type EgressProxy struct {
	blocked   func(netip.Addr) bool
	allowPort func(int) bool
	dialer    *net.Dialer
	transport *http.Transport
}

// NewEgressProxy creates an SSRF-guarded proxy handler. When blocked is nil it
// defaults to dialpolicy.Blocked.
func NewEgressProxy(blocked func(netip.Addr) bool) *EgressProxy {
	if blocked == nil {
		blocked = dialpolicy.Blocked
	}
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			parsed, err := netip.ParseAddrPort(address)
			if err != nil || blocked(parsed.Addr()) {
				return errEgressBlocked
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &EgressProxy{
		blocked:   blocked,
		allowPort: allowedEgressPort,
		dialer:    dialer,
		transport: transport,
	}
}

// Close drops idle upstream connections.
func (p *EgressProxy) Close() error {
	p.transport.CloseIdleConnections()
	return nil
}

// ServeHTTP handles both HTTP CONNECT tunnels and plain HTTP forward proxy
// requests without following redirects (each redirect hop from Chromium is
// re-checked independently).
func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *EgressProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, portStr, err := net.SplitHostPort(r.Host)
	if err != nil || host == "" {
		http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || !p.allowPort(port) {
		http.Error(w, "port blocked by egress policy", http.StatusForbidden)
		return
	}
	upstream, err := p.dialer.DialContext(r.Context(), "tcp", net.JoinHostPort(host, portStr))
	if err != nil {
		if errors.Is(err, errEgressBlocked) {
			http.Error(w, "destination blocked by egress policy", http.StatusForbidden)
			return
		}
		http.Error(w, "upstream dial failed", http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, buf, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	deadline := time.Now().Add(maxEgressTunnelLife)
	_ = clientConn.SetDeadline(deadline)
	_ = upstream.SetDeadline(deadline)
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = upstream.Close()
		_ = clientConn.Close()
		return
	}
	// The screen's tunnel closing ends the request context; close both
	// sides so no tunnel outlives the screen.
	stop := context.AfterFunc(r.Context(), func() {
		_ = upstream.Close()
		_ = clientConn.Close()
	})
	defer stop()

	done := make(chan struct{}, 2)
	go func() {
		if buf != nil && buf.Reader.Buffered() > 0 {
			_, _ = io.CopyN(upstream, buf, int64(buf.Reader.Buffered()))
		}
		_, _ = io.Copy(upstream, clientConn)
		closeWrite(upstream)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, upstream)
		closeWrite(clientConn)
		done <- struct{}{}
	}()
	<-done
	_ = upstream.Close()
	_ = clientConn.Close()
	<-done
}

func (p *EgressProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "proxy request requires an absolute http URL", http.StatusBadRequest)
		return
	}
	port := 80
	if portStr := r.URL.Port(); portStr != "" {
		parsed, err := strconv.Atoi(portStr)
		if err != nil {
			http.Error(w, "port blocked by egress policy", http.StatusForbidden)
			return
		}
		port = parsed
	}
	if !p.allowPort(port) {
		http.Error(w, "port blocked by egress policy", http.StatusForbidden)
		return
	}
	if r.ContentLength > maxEgressRequestBody {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.Body = http.MaxBytesReader(w, r.Body, maxEgressRequestBody)
	stripHopByHop(outReq.Header)

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case errors.Is(err, errEgressBlocked):
			http.Error(w, "destination blocked by egress policy", http.StatusForbidden)
		case errors.As(err, &tooLarge):
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		default:
			http.Error(w, "upstream request failed", http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()
	stripHopByHop(resp.Header)
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, maxEgressResponseBody))
}

// allowedEgressPort admits the HTTP and HTTPS ports only: a screen browser
// gets the web, not raw TCP to arbitrary services.
func allowedEgressPort(port int) bool {
	return port == 80 || port == 443
}

func stripHopByHop(h http.Header) {
	if conn := h.Get("Connection"); conn != "" {
		for _, token := range strings.Split(conn, ",") {
			if t := strings.TrimSpace(token); t != "" {
				h.Del(t)
			}
		}
	}
	for _, key := range []string{
		"Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"Proxy-Connection",
		"Te",
		"Trailers",
		"Transfer-Encoding",
		"Upgrade",
	} {
		h.Del(key)
	}
	for key := range h {
		if strings.HasPrefix(strings.ToLower(key), "x-meridian-") {
			delete(h, key)
		}
	}
}

func closeWrite(conn net.Conn) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}
