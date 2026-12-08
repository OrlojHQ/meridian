package screend

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"time"

	"github.com/OrlojHQ/meridian/internal/screentunnel"
)

// browserProxy is Chromium's only route out of the screen (ADR 0078).
// Chromium sends every request to it, loopback included
// (--proxy-bypass-list=<-loopback>), so one policy covers every tab, frame,
// subresource, and WebSocket, whoever started it:
//
//   - a loopback host on a forwarded Capsule preview port goes to that
//     preview over a tunnel stream;
//   - any other loopback target (DevTools, this proxy, Meridian ports,
//     privileged ports) is refused;
//   - any other host goes to the Station egress proxy over an egress stream
//     on a public screen, and is refused on a Capsule-only screen.
type browserProxy struct {
	server  *Server
	preview *httputil.ReverseProxy
	egress  *httputil.ReverseProxy
}

type proxyRoute int

const (
	routeRefuse proxyRoute = iota
	routePreview
	routeEgress
)

const browserProxyHeaderTimeout = 30 * time.Second

func newBrowserProxy(s *Server) *browserProxy {
	p := &browserProxy{server: s}
	previewTransport := &http.Transport{
		Proxy: nil,
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			_, portValue, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			port, err := strconv.ParseUint(portValue, 10, 16)
			if err != nil || !s.previewPort(uint16(port)) {
				return nil, errors.New("preview port is not forwarded")
			}
			return s.openTypedStream(screentunnel.KindPreview, uint16(port))
		},
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
	}
	egressTransport := &http.Transport{
		// The Station egress proxy is reached over a stream, so the proxy
		// URL only selects absolute-form requests; its host is never dialed.
		Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "station-egress"}),
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return s.openTypedStream(screentunnel.KindEgress, 0)
		},
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
	}
	rewrite := func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme = "http"
		r.Out.URL.Host = r.In.URL.Host
		r.Out.Host = r.In.Host
		r.Out.Header.Del("Proxy-Authorization")
		r.Out.Header.Del("Proxy-Connection")
	}
	quiet := func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}
	p.preview = &httputil.ReverseProxy{Rewrite: rewrite, Transport: previewTransport, ErrorHandler: quiet}
	p.egress = &httputil.ReverseProxy{Rewrite: rewrite, Transport: egressTransport, ErrorHandler: quiet}
	return p
}

// route decides where a request for host:port may go.
func (p *browserProxy) route(host string, port uint16) proxyRoute {
	if loopbackHost(host) {
		if p.server.previewPort(port) {
			return routePreview
		}
		return routeRefuse
	}
	if p.server.config.EgressMode == egressPublic {
		return routeEgress
	}
	return routeRefuse
}

func (p *browserProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	if r.URL == nil || r.URL.Scheme != "http" || r.URL.Host == "" || r.URL.User != nil {
		http.Error(w, "only absolute http:// requests are proxied", http.StatusBadRequest)
		return
	}
	port := uint16(80)
	if value := r.URL.Port(); value != "" {
		parsed, err := strconv.ParseUint(value, 10, 16)
		if err != nil {
			http.Error(w, "invalid port", http.StatusBadRequest)
			return
		}
		port = uint16(parsed)
	}
	switch p.route(r.URL.Hostname(), port) {
	case routePreview:
		p.preview.ServeHTTP(w, r)
	case routeEgress:
		p.egress.ServeHTTP(w, r)
	default:
		http.Error(w, "blocked by screen policy", http.StatusForbidden)
	}
}

func (p *browserProxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	host, portValue, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
		return
	}
	parsed, err := strconv.ParseUint(portValue, 10, 16)
	if err != nil {
		http.Error(w, "invalid CONNECT port", http.StatusBadRequest)
		return
	}
	port := uint16(parsed)
	route := p.route(host, port)
	if route == routeRefuse {
		http.Error(w, "blocked by screen policy", http.StatusForbidden)
		return
	}
	var stream net.Conn
	if route == routePreview {
		stream, err = p.server.openTypedStream(screentunnel.KindPreview, port)
	} else {
		stream, err = p.server.openTypedStream(screentunnel.KindEgress, 0)
	}
	if err != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = stream.Close()
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = stream.Close()
		return
	}
	if route == routePreview {
		// A preview stream is the app's raw TCP connection.
		_, err = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
	} else {
		// The Station egress proxy answers the CONNECT itself, applying its
		// own port and address policy.
		_, err = fmt.Fprintf(stream, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", r.Host, r.Host)
	}
	if err != nil {
		_ = client.Close()
		_ = stream.Close()
		return
	}
	screentunnel.Join(bufferedConn(client, buffered), stream)
}

// bufferedConn keeps bytes the HTTP server already read from a hijacked
// connection.
func bufferedConn(conn net.Conn, buffered *bufio.ReadWriter) net.Conn {
	if buffered == nil || buffered.Reader.Buffered() == 0 {
		return conn
	}
	return &prefixedConn{Conn: conn, reader: io.MultiReader(buffered.Reader, conn)}
}

type prefixedConn struct {
	net.Conn
	reader io.Reader
}

func (c *prefixedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// CloseWrite lets screentunnel.Join half-close the underlying TCP connection.
func (c *prefixedConn) CloseWrite() error {
	if tcp, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return tcp.CloseWrite()
	}
	return c.Conn.Close()
}

// previewPort reports whether port is a forwarded Capsule preview port that
// the browser may reach.
func (s *Server) previewPort(port uint16) bool {
	return !reservedLoopbackPort(port) && s.forwarder.Forwarding(port)
}

// openTypedStream opens a tunnel stream toward meridiand and names it.
func (s *Server) openTypedStream(kind string, port uint16) (net.Conn, error) {
	stream, err := s.openStream()
	if err != nil {
		return nil, err
	}
	if err := screentunnel.WriteHeader(stream, kind, port); err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

// startBrowserProxy serves Chromium's proxy on loopback, for every egress mode.
func (s *Server) startBrowserProxy() error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(egressProxyPort)))
	if err != nil {
		return fmt.Errorf("listen browser proxy: %w", err)
	}
	s.proxySrv = &http.Server{
		Handler:           newBrowserProxy(s),
		ReadHeaderTimeout: browserProxyHeaderTimeout,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	go func() { _ = s.proxySrv.Serve(ln) }()
	return nil
}
