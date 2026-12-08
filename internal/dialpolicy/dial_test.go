package dialpolicy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestBlockedRejectsMetadataLoopbackAndPrivate(t *testing.T) {
	SetAllowLoopbackHTTP(false)
	t.Cleanup(func() { SetAllowLoopbackHTTP(false) })
	for _, raw := range []string{"169.254.169.254", "127.0.0.1", "::1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "100.64.0.1", "fe80::1", "fd00::1"} {
		addr := netip.MustParseAddr(raw)
		if !Blocked(addr) {
			t.Errorf("%s was dialable", raw)
		}
	}
	if Blocked(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("public address was blocked")
	}
	SetAllowLoopbackHTTP(true)
	if Blocked(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("loopback stayed blocked after the test opt-in")
	}
	if !Blocked(netip.MustParseAddr("10.1.2.3")) || !Blocked(netip.MustParseAddr("169.254.169.254")) {
		t.Fatal("test opt-in allowed a private or link-local address")
	}
}

func TestPublicClientDoesNotFollowRedirectsOrDialBlockedAddresses(t *testing.T) {
	SetAllowLoopbackHTTP(true)
	t.Cleanup(func() { SetAllowLoopbackHTTP(false) })
	client := PublicClient()
	var followed bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/landed" {
			followed = true
		}
		http.Redirect(w, r, "/landed", http.StatusFound)
	}))
	t.Cleanup(server.Close)
	response, err := client.Get(server.URL)
	if response != nil {
		response.Body.Close()
	}
	if err == nil || followed {
		t.Fatalf("err %v followed %t", err, followed)
	}
	if !strings.Contains(err.Error(), "redirects are not followed") {
		t.Fatal(err)
	}
	SetAllowLoopbackHTTP(false)
	ctx := context.Background()
	for _, address := range []string{"169.254.169.254:80", "10.1.2.3:443", net.JoinHostPort("127.0.0.1", "1")} {
		_, err = client.Transport.(*http.Transport).DialContext(ctx, "tcp", address)
		if err == nil || !errors.Is(err, errBlocked) {
			t.Fatalf("dial %s = %v", address, err)
		}
	}
}
