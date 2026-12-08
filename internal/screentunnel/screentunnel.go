// Package screentunnel carries every byte between meridiand and an ephemeral
// meridian-screen workload over one meridiand-initiated connection (ADR 0078).
//
// meridiand opens the connection: the attached stdio of a Docker container
// that has no network interface, or a pinned mutual-TLS connection to a
// Kubernetes screen pod. A yamux session runs over it. meridiand opens streams
// to reach the screen API and RFB; meridian-screend opens streams that start
// with a one-line header naming what they carry: Chromium's egress-proxy
// connections and its connections to Capsule preview ports. The screen
// workload therefore needs no route to meridiand, the Station, or the
// Internet, and the stream's origin identifies the screen without a token.
package screentunnel

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	// KindEgress is a Chromium connection to the Station's egress proxy.
	KindEgress = "egress"
	// KindPreview is a Chromium connection to one Capsule preview port.
	KindPreview = "preview"

	// MaxStreams bounds the streams one screen may hold open toward meridiand.
	MaxStreams = 128
	// HeaderTimeout bounds how long a peer may take to send a stream header.
	HeaderTimeout = 10 * time.Second

	maxHeaderBytes = 32
)

func config() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.AcceptBacklog = MaxStreams * 2
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.ConnectionWriteTimeout = 30 * time.Second
	cfg.StreamOpenTimeout = 30 * time.Second
	cfg.StreamCloseTimeout = 30 * time.Second
	return cfg
}

// Client starts meridiand's side of a tunnel over conn.
func Client(conn io.ReadWriteCloser) (*yamux.Session, error) {
	return yamux.Client(conn, config())
}

// Server starts meridian-screend's side of a tunnel over conn.
func Server(conn io.ReadWriteCloser) (*yamux.Session, error) {
	return yamux.Server(conn, config())
}

// WriteHeader names what a screend-initiated stream carries.
func WriteHeader(w io.Writer, kind string, port uint16) error {
	var line string
	switch kind {
	case KindEgress:
		line = KindEgress + "\n"
	case KindPreview:
		if port < 1024 {
			return errors.New("preview port is invalid")
		}
		line = KindPreview + " " + strconv.Itoa(int(port)) + "\n"
	default:
		return fmt.Errorf("unknown tunnel stream kind %q", kind)
	}
	_, err := io.WriteString(w, line)
	return err
}

// ReadHeader reads a stream header one byte at a time, so the bytes after it
// stay unread on the stream.
func ReadHeader(r io.Reader) (string, uint16, error) {
	var buf [maxHeaderBytes]byte
	var one [1]byte
	n := 0
	for {
		if _, err := io.ReadFull(r, one[:]); err != nil {
			return "", 0, err
		}
		if one[0] == '\n' {
			break
		}
		if n == len(buf) {
			return "", 0, errors.New("tunnel stream header is too long")
		}
		buf[n] = one[0]
		n++
	}
	line := string(buf[:n])
	if line == KindEgress {
		return KindEgress, 0, nil
	}
	value, ok := strings.CutPrefix(line, KindPreview+" ")
	if !ok {
		return "", 0, errors.New("tunnel stream header is invalid")
	}
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port < 1024 || strconv.FormatUint(port, 10) != value {
		return "", 0, errors.New("tunnel stream preview port is invalid")
	}
	return KindPreview, uint16(port), nil
}

// Join copies bytes both ways until either side finishes, then closes both.
func Join(left, right net.Conn) {
	done := make(chan struct{}, 2)
	copyHalf := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		closeWrite(dst)
		done <- struct{}{}
	}
	go copyHalf(left, right)
	go copyHalf(right, left)
	<-done
	_ = left.Close()
	_ = right.Close()
	<-done
}

func closeWrite(conn net.Conn) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// StreamConn joins a reader and a writer, such as a process's stdin and
// stdout, into the io.ReadWriteCloser a tunnel runs over.
type StreamConn struct {
	Reader io.Reader
	Writer io.Writer
	Closer func() error

	once sync.Once
	err  error
}

func (c *StreamConn) Read(p []byte) (int, error)  { return c.Reader.Read(p) }
func (c *StreamConn) Write(p []byte) (int, error) { return c.Writer.Write(p) }

// Close runs Closer once.
func (c *StreamConn) Close() error {
	c.once.Do(func() {
		if c.Closer != nil {
			c.err = c.Closer()
		}
	})
	return c.err
}

// ConnListener is a net.Listener fed by Deliver, so an http.Server can serve
// connections that arrive as tunnel streams.
type ConnListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

// NewConnListener returns an open listener.
func NewConnListener() *ConnListener {
	return &ConnListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// Deliver hands conn to the next Accept; it closes conn if the listener is closed.
func (l *ConnListener) Deliver(conn net.Conn) {
	select {
	case l.conns <- conn:
	case <-l.done:
		_ = conn.Close()
	}
}

// Accept implements net.Listener.
func (l *ConnListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener.
func (l *ConnListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr implements net.Listener.
func (l *ConnListener) Addr() net.Addr { return tunnelAddr{} }

type tunnelAddr struct{}

func (tunnelAddr) Network() string { return "screen-tunnel" }
func (tunnelAddr) String() string  { return "screen-tunnel" }
