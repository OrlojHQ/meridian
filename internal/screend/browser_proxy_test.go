package screend

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/screentunnel"
)

// fakeStation is meridiand's end of a screen tunnel: it answers preview
// streams as the Capsule app and egress streams as the Station proxy.
func fakeStation(t *testing.T, s *Server) {
	t.Helper()
	stationEnd, screenEnd := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = s.ServeTunnel(ctx, screenEnd) }()
	session, err := screentunnel.Client(stationEnd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	preview := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "preview-ok "+r.URL.RequestURI())
	})}
	egress := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
			line, _ := buffered.ReadString('\n')
			_, _ = io.WriteString(conn, "tunnel:"+line)
			_ = conn.Close()
			return
		}
		_, _ = io.WriteString(w, "egress-ok "+r.URL.String())
	})}
	previewLn, egressLn := screentunnel.NewConnListener(), screentunnel.NewConnListener()
	go func() { _ = preview.Serve(previewLn) }()
	go func() { _ = egress.Serve(egressLn) }()
	t.Cleanup(func() { _ = preview.Close(); _ = egress.Close() })
	go func() {
		for {
			stream, err := session.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				kind, _, err := screentunnel.ReadHeader(stream)
				switch {
				case err != nil:
					_ = stream.Close()
				case kind == screentunnel.KindPreview:
					previewLn.Deliver(stream)
				default:
					egressLn.Deliver(stream)
				}
			}()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if probe, err := s.openStream(); err == nil {
			_ = probe.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("screen tunnel never connected")
}

func proxyClient(t *testing.T, s *Server) (*http.Client, string) {
	t.Helper()
	srv := httptest.NewServer(newBrowserProxy(s))
	t.Cleanup(srv.Close)
	proxyURL, _ := url.Parse(srv.URL)
	return &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}, proxyURL.Host
}

func get(t *testing.T, client *http.Client, target string) (int, string) {
	t.Helper()
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func connect(t *testing.T, proxyHost, target string) (int, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyHost, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, ""
	}
	_, _ = io.WriteString(conn, "hello\n")
	line, _ := reader.ReadString('\n')
	return resp.StatusCode, line
}

func newProxyTestServer(t *testing.T, egress string) (*Server, uint16) {
	t.Helper()
	s, err := NewServer(ServerConfig{TempDir: t.TempDir(), EgressMode: egress, SkipSupervision: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	fakeStation(t, s)
	preview := freeLoopbackPort(t)
	s.SyncPorts([]uint16{preview})
	return s, preview
}

func TestBrowserProxyPublicScreen(t *testing.T) {
	s, preview := newProxyTestServer(t, "public")
	client, proxyHost := proxyClient(t, s)

	for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		code, body := get(t, client, "http://"+host+":"+itoa(preview)+"/app?x=1")
		if code != http.StatusOK || body != "preview-ok /app?x=1" {
			t.Fatalf("preview via %s: %d %q", host, code, body)
		}
	}
	code, body := get(t, client, "http://example.com/page")
	if code != http.StatusOK || !strings.HasPrefix(body, "egress-ok http://example.com/page") {
		t.Fatalf("public egress: %d %q", code, body)
	}

	// DevTools, the proxy itself, Meridian ports, privileged and unforwarded
	// loopback ports are never reachable, in any loopback spelling.
	unforwarded := freeLoopbackPort(t)
	for _, target := range []string{
		"http://127.0.0.1:9222/json/version",
		"http://localhost:9222/json/list",
		"http://127.1:9222/",
		"http://2130706433:9222/",
		"http://0x7f000001:9222/",
		"http://0x7f.0.0.1:9222/",
		"http://0.0.0.0:3128/",
		"http://127.0.0.1:7777/",
		"http://127.0.0.1/",
		"http://devtools.localhost:9222/",
		"http://127.0.0.1:" + itoa(unforwarded) + "/",
	} {
		if code, _ := get(t, client, target); code != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403", target, code)
		}
	}
	for _, target := range []string{"127.0.0.1:9222", "localhost:3128", "[::1]:7778"} {
		if code, _ := connect(t, proxyHost, target); code != http.StatusForbidden {
			t.Errorf("CONNECT %s: got %d, want 403", target, code)
		}
	}

	if code, line := connect(t, proxyHost, "example.com:443"); code != http.StatusOK || line != "tunnel:hello\n" {
		t.Fatalf("public CONNECT: %d %q", code, line)
	}
}

func TestBrowserProxyCapsuleOnlyScreen(t *testing.T) {
	s, preview := newProxyTestServer(t, "capsule_only")
	client, proxyHost := proxyClient(t, s)

	if code, body := get(t, client, "http://127.0.0.1:"+itoa(preview)+"/"); code != http.StatusOK || body != "preview-ok /" {
		t.Fatalf("capsule_only preview: %d %q", code, body)
	}
	for _, target := range []string{"http://example.com/", "http://10.0.0.1/", "http://169.254.169.254/latest/meta-data/"} {
		if code, _ := get(t, client, target); code != http.StatusForbidden {
			t.Errorf("capsule_only %s: got %d, want 403", target, code)
		}
	}
	if code, _ := connect(t, proxyHost, "example.com:443"); code != http.StatusForbidden {
		t.Fatalf("capsule_only CONNECT: got %d, want 403", code)
	}
}
