package capsuleproto

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScreenPreviewPreservesCookiesAndRedirectsAndExcludesServicePorts(t *testing.T) {
	// Mock app server inside the Capsule that sets a cookie and returns a 302 redirect.
	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "capsule-session-123", Path: "/"})
			w.Header().Set("Location", "/dashboard")
			w.WriteHeader(http.StatusFound)
		case "/dashboard":
			cookie, err := r.Cookie("sid")
			if err != nil || cookie.Value != "capsule-session-123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("welcome-dashboard"))
		}
	}))
	defer appSrv.Close()
	appPort := uint16(appSrv.Listener.Addr().(*net.TCPAddr).Port)

	token := strings.Repeat("s", 32)
	server, err := NewServer(ServerConfig{
		Token:     token,
		Workspace: t.TempDir(),
		PreviewPortDiscovery: func() ([]uint16, error) {
			return []uint16{appPort, 5432}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client, err := NewClient(ts.URL, token, ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := client.ConfigureServices(ctx, ServicesConfigRequest{ExcludedPreviewPorts: []uint16{5432}}); err != nil {
		t.Fatal(err)
	}

	// 1. Login preserves Set-Cookie and 302 Location.
	req1, _ := http.NewRequest(http.MethodPost, "http://localhost/login", nil)
	status, hdr, _, err := client.ForwardScreenPreviewHTTP(ctx, appPort, req1)
	if err != nil {
		t.Fatalf("ForwardScreenPreviewHTTP login: %v", err)
	}
	if status != http.StatusFound || hdr.Get("Location") != "/dashboard" || !strings.Contains(hdr.Get("Set-Cookie"), "sid=capsule-session-123") {
		t.Fatalf("expected 302 + Location + Set-Cookie preserved, got status=%d loc=%q set-cookie=%q",
			status, hdr.Get("Location"), hdr.Get("Set-Cookie"))
	}

	// 2. Follow-up request preserves Cookie header.
	req2, _ := http.NewRequest(http.MethodGet, "http://localhost/dashboard", nil)
	req2.Header.Set("Cookie", "sid=capsule-session-123")
	status, _, body, err := client.ForwardScreenPreviewHTTP(ctx, appPort, req2)
	if err != nil || status != http.StatusOK || string(body) != "welcome-dashboard" {
		t.Fatalf("expected 200 welcome-dashboard, got status=%d body=%q err=%v", status, body, err)
	}

	// 3. Excluded companion service port (5432) is rejected.
	req3, _ := http.NewRequest(http.MethodGet, "http://localhost/", nil)
	status, _, _, err = client.ForwardScreenPreviewHTTP(ctx, 5432, req3)
	if err != nil || (status != http.StatusBadRequest && status != http.StatusNotFound) {
		t.Fatalf("expected excluded service port 5432 to be rejected (400/404), got status=%d err=%v", status, err)
	}
}
