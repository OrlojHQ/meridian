package screengateway

import (
	"context"
	"errors"
	"fmt"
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

// EgressProxy is an SSRF-guarded HTTP/HTTPS forward proxy for ephemeral
// meridian-screen containers (ADR 0078). Every outbound TCP connect validates
// the resolved IP via dialpolicy.Blocked inside net.Dialer.Control so loopback,
// RFC 1918 private networks, link-local / cloud metadata (169.254.169.254),
// CGNAT (100.64.0.0/10), and DNS rebinding targets are refused at dial time.
type EgressProxy struct {
	blocked   func(netip.Addr) bool
	dialer    *net.Dialer
	transport *http.Transport
	server    *http.Server
	listener  net.Listener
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
		dialer:    dialer,
		transport: transport,
	}
}

// Start binds an HTTP listener on listenAddr (e.g. "127.0.0.1:0" or ":0") and
// begins serving proxy requests in the background.
func (p *EgressProxy) Start(listenAddr string) (string, error) {
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return "", fmt.Errorf("listen screen egress proxy: %w", err)
	}
	p.listener = ln
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		_ = p.server.Serve(ln)
	}()
	return ln.Addr().String(), nil
}

// Close shuts down the listener and idle upstream connections.
func (p *EgressProxy) Close() error {
	p.transport.CloseIdleConnections()
	if p.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return p.server.Shutdown(ctx)
	}
	return nil
}

// Addr returns the listening address if Start was called.
func (p *EgressProxy) Addr() string {
	if p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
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
	if err != nil || !allowedEgressPort(port) {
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
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = upstream.Close()
		_ = clientConn.Close()
		return
	}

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
}

func (p *EgressProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || (r.URL.Scheme != "http" && r.URL.Scheme != "https") || r.URL.Host == "" {
		http.Error(w, "proxy request requires absolute http/https URL", http.StatusBadRequest)
		return
	}
	port := 80
	if r.URL.Scheme == "https" {
		port = 443
	}
	if portStr := r.URL.Port(); portStr != "" {
		parsed, err := strconv.Atoi(portStr)
		if err != nil || !allowedEgressPort(parsed) {
			http.Error(w, "port blocked by egress policy", http.StatusForbidden)
			return
		}
		port = parsed
	}
	if !allowedEgressPort(port) {
		http.Error(w, "port blocked by egress policy", http.StatusForbidden)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	stripHopByHop(outReq.Header)

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, errEgressBlocked) {
			http.Error(w, "destination blocked by egress policy", http.StatusForbidden)
			return
		}
		http.Error(w, "upstream request failed", http.StatusBadGateway)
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
	_, _ = io.Copy(w, resp.Body)
}

func allowedEgressPort(port int) bool {
	if port == 80 || port == 443 {
		return true
	}
	return port >= 1024 && port <= 65535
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
}

func closeWrite(conn net.Conn) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}
