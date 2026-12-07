// Package dialpolicy is the HTTP client for operator-supplied registry and
// OAuth token hosts. It does not follow redirects, and it refuses loopback,
// link-local, private, and shared-address destinations.
package dialpolicy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"syscall"
	"time"
)

var errBlocked = errors.New("address is not permitted")

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// allowLoopbackHTTP is false in production. Tests set it so a loopback token
// server can be reached. Link-local and private addresses stay blocked.
var allowLoopbackHTTP atomic.Bool

// SetAllowLoopbackHTTP permits dialing loopback and accepting http://localhost
// and http://127.0.0.1 endpoints. Production leaves this false.
func SetAllowLoopbackHTTP(allow bool) { allowLoopbackHTTP.Store(allow) }

// AllowLoopbackHTTP reports the test opt-in.
func AllowLoopbackHTTP() bool { return allowLoopbackHTTP.Load() }

// Blocked reports whether addr must not be dialed.
func Blocked(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsInterfaceLocalMulticast() || addr.IsLinkLocalMulticast() || addr.IsLinkLocalUnicast() {
		return true
	}
	if addr.IsPrivate() || sharedAddressSpace.Contains(addr) {
		return true
	}
	if addr.IsLoopback() {
		return !allowLoopbackHTTP.Load()
	}
	return false
}

// PublicClient does not follow redirects and refuses blocked addresses at dial time.
func PublicClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 15 * time.Second
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		parsed, err := netip.ParseAddrPort(address)
		if err != nil || Blocked(parsed.Addr()) {
			return errBlocked
		}
		return nil
	}}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, address)
	}
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not followed")
		},
	}
}
