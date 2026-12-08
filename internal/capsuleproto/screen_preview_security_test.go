package capsuleproto

import (
	"net/http"
	"testing"
)

func TestValidateScreenPreviewPath(t *testing.T) {
	valid := []struct{ path, query string }{
		{"/", ""},
		{"/app/dashboard", "tab=1&x=%2F"},
		{"/assets/main.%40v2.js", ""},
		{"/files/a%2Fb", ""},
	}
	for _, tc := range valid {
		if err := ValidateScreenPreviewPath(tc.path, tc.query); err != nil {
			t.Errorf("ValidateScreenPreviewPath(%q, %q) = %v, want nil", tc.path, tc.query, err)
		}
	}
	invalid := []struct{ path, query string }{
		{"", ""},
		{"app", ""},
		{"//evil.example/x", ""},
		{"/a/../healthz", ""},
		{"/a/./b", ""},
		{"/a/%2e%2e/healthz", ""},
		{"/a/%2E%2e/healthz", ""},
		{"/%2e%2e%2fhealthz", ""},
		{"/a%2f..%2fhealthz", ""},
		{"/a\\b", ""},
		{"/a%5c..%5cb", ""},
		{"/a%00b", ""},
		{"/a", "x=\r\nInjected: 1"},
		{"/a%zz", ""},
	}
	for _, tc := range invalid {
		if err := ValidateScreenPreviewPath(tc.path, tc.query); err == nil {
			t.Errorf("ValidateScreenPreviewPath(%q, %q) = nil, want error", tc.path, tc.query)
		}
	}
}

func TestScreenPreviewAuthorizationNeverReachesAppAsSupervisorToken(t *testing.T) {
	// meridiand side: the browser's own Authorization moves to the preview
	// header, and Meridian headers from the browser are dropped.
	browser := http.Header{}
	browser.Set("Authorization", "Bearer app-token")
	browser.Set("Cookie", "sid=abc")
	browser.Set("X-Meridian-Version", "spoofed")
	browser.Set(ScreenPreviewAuthorizationHeader, "Bearer smuggled")
	client := screenPreviewClientHeader(browser)
	if client.Get("Authorization") != "" {
		t.Fatalf("browser Authorization left on the capsuled hop: %q", client.Get("Authorization"))
	}
	if got := client.Values(ScreenPreviewAuthorizationHeader); len(got) != 1 || got[0] != "Bearer app-token" {
		t.Fatalf("expected the app token in the preview header only, got %q", got)
	}
	if client.Get("X-Meridian-Version") != "" {
		t.Fatal("browser-supplied Meridian header crossed to capsuled")
	}

	// capsuled side: the supervisor token on Authorization is dropped and the
	// app's own Authorization restored from the preview header.
	onWire := client.Clone()
	onWire.Set("Authorization", "Bearer supervisor-token")
	upstream, err := screenPreviewUpstreamHeader(onWire)
	if err != nil {
		t.Fatal(err)
	}
	if got := upstream.Get("Authorization"); got != "Bearer app-token" {
		t.Fatalf("expected the app's Authorization upstream, got %q", got)
	}
	if upstream.Get(ScreenPreviewAuthorizationHeader) != "" || upstream.Get("Cookie") != "sid=abc" {
		t.Fatalf("unexpected upstream header: %v", upstream)
	}

	// Without a preview header the app sees no Authorization at all.
	bare := http.Header{}
	bare.Set("Authorization", "Bearer supervisor-token")
	upstream, err = screenPreviewUpstreamHeader(bare)
	if err != nil {
		t.Fatal(err)
	}
	if upstream.Get("Authorization") != "" {
		t.Fatalf("supervisor token forwarded to a preview app: %q", upstream.Get("Authorization"))
	}

	// A repeated or malformed preview header is refused.
	repeated := http.Header{}
	repeated.Add(ScreenPreviewAuthorizationHeader, "Bearer a")
	repeated.Add(ScreenPreviewAuthorizationHeader, "Bearer b")
	if _, err := screenPreviewUpstreamHeader(repeated); err == nil {
		t.Fatal("expected a repeated preview authorization header to be refused")
	}
}
