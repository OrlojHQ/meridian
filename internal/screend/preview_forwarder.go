package screend

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// PreviewForwarder listens on requested 127.0.0.1:<port> sockets inside the
// screen container and forwards HTTP + WebSocket requests through meridiand's
// authenticated Capsule screen-preview bridge.
type PreviewForwarder struct {
	bridgeURL  string
	token      string
	httpClient *http.Client

	mu        sync.Mutex
	listeners map[uint16]*http.Server
}

func NewPreviewForwarder(bridgeURL, token string, client *http.Client) *PreviewForwarder {
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &PreviewForwarder{
		bridgeURL:  strings.TrimRight(bridgeURL, "/"),
		token:      token,
		httpClient: client,
		listeners:  make(map[uint16]*http.Server),
	}
}

// SyncPorts ensures a loopback forwarder is listening for every port in ports
// and stops forwarders for ports no longer active.
func (f *PreviewForwarder) SyncPorts(ports []uint16) error {
	if f.bridgeURL == "" {
		return nil
	}
	want := make(map[uint16]bool, len(ports))
	for _, p := range ports {
		if p < 1024 || p == 5900 || p == 7790 || p == 9222 {
			continue
		}
		want[p] = true
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	for p, srv := range f.listeners {
		if !want[p] {
			_ = srv.Close()
			delete(f.listeners, p)
		}
	}
	for p := range want {
		if _, exists := f.listeners[p]; exists {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(p))))
		if err != nil {
			continue
		}
		port := p
		srv := &http.Server{
			Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.handlePort(port, w, r) }),
			ReadHeaderTimeout: 10 * time.Second,
		}
		f.listeners[port] = srv
		go func() {
			_ = srv.Serve(ln)
		}()
	}
	return nil
}

func (f *PreviewForwarder) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for p, srv := range f.listeners {
		_ = srv.Close()
		delete(f.listeners, p)
	}
}

func (f *PreviewForwarder) handlePort(port uint16, w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		f.forwardWS(port, w, r)
		return
	}
	target := f.targetURL(port, r.URL.RequestURI())
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		http.Error(w, "bad preview request", http.StatusBadGateway)
		return
	}
	for k, vals := range r.Header {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			outReq.Header.Add(k, v)
		}
	}
	outReq.Header.Set("X-Meridian-Screen-Bridge", f.token)

	resp, err := f.httpClient.Do(outReq)
	if err != nil {
		http.Error(w, "preview bridge unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 16<<20))
}

func (f *PreviewForwarder) forwardWS(port uint16, w http.ResponseWriter, r *http.Request) {
	targetHTTP := f.targetURL(port, r.URL.RequestURI())
	parsed, err := url.Parse(targetHTTP)
	if err != nil {
		http.Error(w, "invalid preview target", http.StatusBadGateway)
		return
	}
	if parsed.Scheme == "https" {
		parsed.Scheme = "wss"
	} else {
		parsed.Scheme = "ws"
	}
	hdr := http.Header{}
	hdr.Set("X-Meridian-Screen-Bridge", f.token)
	if cookie := r.Header.Get("Cookie"); cookie != "" {
		hdr.Set("Cookie", cookie)
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		hdr.Set("Authorization", auth)
	}
	upstream, resp, err := websocket.Dial(r.Context(), parsed.String(), &websocket.DialOptions{
		HTTPClient: f.httpClient,
		HTTPHeader: hdr,
	})
	if err != nil {
		http.Error(w, "preview websocket bridge failed", http.StatusBadGateway)
		return
	}
	defer upstream.Close(websocket.StatusNormalClosure, "")

	var subprotos []string
	if resp != nil {
		if proto := resp.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
			subprotos = []string{proto}
		}
	}
	downstream, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       subprotos,
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer downstream.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	errCh := make(chan error, 2)
	pump := func(dst, src *websocket.Conn) {
		for {
			mt, data, err := src.Read(ctx)
			if err != nil {
				errCh <- err
				return
			}
			if err := dst.Write(ctx, mt, data); err != nil {
				errCh <- err
				return
			}
		}
	}
	go pump(upstream, downstream)
	go pump(downstream, upstream)
	<-errCh
	cancel()
}

func (f *PreviewForwarder) targetURL(port uint16, requestURI string) string {
	path := requestURI
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return fmt.Sprintf("%s/%d%s", f.bridgeURL, port, path)
}
