package screend

import (
	"errors"
	"net"
	"sort"
	"strconv"
	"sync"

	"github.com/OrlojHQ/meridian/internal/screentunnel"
)

// StreamOpener opens a stream toward meridiand over the screen tunnel.
type StreamOpener func() (net.Conn, error)

// PreviewForwarder listens on 127.0.0.1:<port> inside the screen workload for
// each Capsule preview port and carries every accepted connection, byte for
// byte, over a tunnel stream to meridiand's preview bridge. HTTP semantics,
// WebSocket subprotocols, and bodies pass through untouched; meridiand
// applies the bridge policy.
type PreviewForwarder struct {
	open StreamOpener

	mu        sync.Mutex
	closed    bool
	listeners map[uint16]net.Listener
}

func NewPreviewForwarder(open StreamOpener) *PreviewForwarder {
	return &PreviewForwarder{open: open, listeners: make(map[uint16]net.Listener)}
}

// reservedLoopbackPort reports ports inside the screen workload that belong
// to the screen itself and so are never Capsule previews or browser targets.
func reservedLoopbackPort(port uint16) bool {
	return port < 1024 || port == cdpPort || port == egressProxyPort || port == 7777 || port == 7778
}

// SyncPorts ensures a loopback forwarder is listening for every port in ports
// and stops forwarders for ports no longer active.
func (f *PreviewForwarder) SyncPorts(ports []uint16) error {
	want := make(map[uint16]bool, len(ports))
	for _, p := range ports {
		if !reservedLoopbackPort(p) {
			want[p] = true
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.open == nil {
		return nil
	}
	for p, ln := range f.listeners {
		if !want[p] {
			_ = ln.Close()
			delete(f.listeners, p)
		}
	}
	var errs []error
	for p := range want {
		if _, exists := f.listeners[p]; exists {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(p))))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		f.listeners[p] = ln
		go f.serve(ln, p)
	}
	return errors.Join(errs...)
}

// Ports returns the ports currently forwarded, in ascending order.
func (f *PreviewForwarder) Ports() []uint16 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]uint16, 0, len(f.listeners))
	for p := range f.listeners {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Forwarding reports whether port is a forwarded Capsule preview port.
func (f *PreviewForwarder) Forwarding(port uint16) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.listeners[port]
	return ok
}

func (f *PreviewForwarder) serve(ln net.Listener, port uint16) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			stream, err := f.open()
			if err != nil {
				_ = conn.Close()
				return
			}
			if err := screentunnel.WriteHeader(stream, screentunnel.KindPreview, port); err != nil {
				_ = conn.Close()
				_ = stream.Close()
				return
			}
			screentunnel.Join(conn, stream)
		}()
	}
}

func (f *PreviewForwarder) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for p, ln := range f.listeners {
		_ = ln.Close()
		delete(f.listeners, p)
	}
}
