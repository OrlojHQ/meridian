package screengateway

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/screentunnel"
	"github.com/hashicorp/yamux"
)

type tunnelPortKey struct{}

// screenTunnel is meridiand's end of one screen's tunnel (ADR 0078). It
// reaches the screen API over streams it opens, and serves the streams the
// screen opens: preview connections bound to this screen's Capsule, and, for
// a public-egress screen only, egress-proxy connections. Closing it closes
// every stream, so no preview WebSocket or CONNECT tunnel outlives the screen.
type screenTunnel struct {
	session *yamux.Session
	client  *http.Client

	ctx    context.Context
	cancel context.CancelFunc

	previewLn  *screentunnel.ConnListener
	previewSrv *http.Server
	egressLn   *screentunnel.ConnListener
	egressSrv  *http.Server

	slots chan struct{}
	once  sync.Once
}

// tunnelConn is one screend-initiated stream. Closing it frees its slot.
type tunnelConn struct {
	net.Conn
	port    uint16
	release func()
	once    sync.Once
}

func (c *tunnelConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

func newScreenTunnel(conn io.ReadWriteCloser, resourceID string, bridge *PreviewBridge, egress *EgressProxy) (*screenTunnel, error) {
	session, err := screentunnel.Client(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &screenTunnel{
		session: session,
		ctx:     ctx,
		cancel:  cancel,
		slots:   make(chan struct{}, screentunnel.MaxStreams),
	}
	t.client = &http.Client{
		// No client Timeout: WebSocket dials over this client stay open.
		// Every API request carries its own deadline.
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return session.Open()
			},
			MaxIdleConns:          8,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	connContext := func(ctx context.Context, c net.Conn) context.Context {
		if tc, ok := c.(*tunnelConn); ok {
			return context.WithValue(ctx, tunnelPortKey{}, tc.port)
		}
		return ctx
	}
	baseContext := func(net.Listener) context.Context { return t.ctx }
	if bridge != nil {
		t.previewLn = screentunnel.NewConnListener()
		t.previewSrv = &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				port, _ := r.Context().Value(tunnelPortKey{}).(uint16)
				bridge.serve(w, r, resourceID, port)
			}),
			ConnContext:       connContext,
			BaseContext:       baseContext,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    64 << 10,
		}
		go func() { _ = t.previewSrv.Serve(t.previewLn) }()
	}
	if egress != nil {
		t.egressLn = screentunnel.NewConnListener()
		t.egressSrv = &http.Server{
			Handler:           egress,
			BaseContext:       baseContext,
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    64 << 10,
		}
		go func() { _ = t.egressSrv.Serve(t.egressLn) }()
	}
	go t.acceptLoop()
	return t, nil
}

func (t *screenTunnel) acceptLoop() {
	defer t.close()
	for {
		stream, err := t.session.AcceptStream()
		if err != nil {
			return
		}
		select {
		case t.slots <- struct{}{}:
		default:
			_ = stream.Close()
			continue
		}
		go t.dispatch(stream)
	}
}

func (t *screenTunnel) dispatch(stream net.Conn) {
	conn := &tunnelConn{Conn: stream, release: func() { <-t.slots }}
	_ = stream.SetReadDeadline(time.Now().Add(screentunnel.HeaderTimeout))
	kind, port, err := screentunnel.ReadHeader(stream)
	_ = stream.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return
	}
	switch {
	case kind == screentunnel.KindPreview && t.previewLn != nil && previewPortAllowed(port):
		conn.port = port
		t.previewLn.Deliver(conn)
	case kind == screentunnel.KindEgress && t.egressLn != nil:
		t.egressLn.Deliver(conn)
	default:
		// A Capsule-only screen has no egress listener: its stream is refused.
		_ = conn.Close()
	}
}

func (t *screenTunnel) closed() <-chan struct{} {
	return t.session.CloseChan()
}

func (t *screenTunnel) close() {
	t.once.Do(func() {
		t.cancel()
		if t.previewLn != nil {
			_ = t.previewLn.Close()
			_ = t.previewSrv.Close()
		}
		if t.egressLn != nil {
			_ = t.egressLn.Close()
			_ = t.egressSrv.Close()
		}
		_ = t.session.Close()
		if transport, ok := t.client.Transport.(*http.Transport); ok {
			transport.CloseIdleConnections()
		}
	})
}
