package screengateway

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/dialpolicy"
)

func TestEgressProxyBlocksPrivateAndMetadataAddresses(t *testing.T) {
	dialpolicy.SetAllowLoopbackHTTP(false)
	proxy := NewEgressProxy(nil)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	blockedTargets := []string{
		"http://127.0.0.1:8080/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1:80/",
		"http://100.64.0.1:80/",
		"http://192.168.1.1:80/",
		"http://[::1]:8080/",
		"http://example.com:22/",
	}
	for _, target := range blockedTargets {
		resp, err := client.Get(target)
		if err != nil {
			t.Fatalf("proxy request to %s failed at transport layer: %v", target, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("target %s: got status %d, want 403", target, resp.StatusCode)
		}
	}

	// Verify CONNECT tunnel also refuses private/metadata and SSH ports.
	for _, connectHost := range []string{"127.0.0.1:443", "169.254.169.254:443", "10.0.0.5:443", "example.com:22"} {
		conn, err := net.Dial("tcp", proxyURL.Host)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		_, _ = io.WriteString(conn, "CONNECT "+connectHost+" HTTP/1.1\r\nHost: "+connectHost+"\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		_ = conn.Close()
		if err != nil {
			t.Fatalf("CONNECT %s read response: %v", connectHost, err)
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("CONNECT %s: got status %d, want 403", connectHost, resp.StatusCode)
		}
	}
}

func TestEgressProxyForwardsAllowedTargetWithoutFollowingRedirects(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("public-ok"))
	}))
	defer upstream.Close()

	// Permit loopback for this synthetic upstream while still blocking 169.254.169.254.
	proxy := NewEgressProxy(func(addr netip.Addr) bool {
		if addr.IsLoopback() {
			return false
		}
		return dialpolicy.Blocked(addr)
	})
	// The synthetic upstream listens on an ephemeral port.
	proxy.allowPort = func(int) bool { return true }
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	proxyURL, _ := url.Parse(proxySrv.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Get(upstream.URL + "/ok")
	if err != nil {
		t.Fatalf("GET /ok through proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "public-ok" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
	}

	// Redirect response must be passed back untouched (not followed server-side).
	redirResp, err := client.Get(upstream.URL + "/redirect")
	if err != nil {
		t.Fatalf("GET /redirect through proxy: %v", err)
	}
	_ = redirResp.Body.Close()
	if redirResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 passed through, got %d", redirResp.StatusCode)
	}
	if loc := redirResp.Header.Get("Location"); !strings.Contains(loc, "169.254.169.254") {
		t.Fatalf("unexpected Location header: %q", loc)
	}
}
