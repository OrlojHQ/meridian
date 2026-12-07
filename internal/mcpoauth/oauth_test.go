package mcpoauth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPostTokenUsesFormEncoding(t *testing.T) {
	AllowLoopbackForTests(true)
	t.Cleanup(func() { AllowLoopbackForTests(false) })
	var contentType, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = io.WriteString(w, `{"access_token":"access-token-value","refresh_token":"refresh-token-value","expires_in":3600}`)
	}))
	t.Cleanup(server.Close)
	secret, err := Exchange(context.Background(), server.URL+"/token", "public-client", "http://localhost:8080/mcp-oauth/callback", strings.Repeat("v", 32), "authcode-1234", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if secret.AccessToken() != "access-token-value" {
		t.Fatal(secret)
	}
	if contentType != "application/x-www-form-urlencoded" {
		t.Fatalf("content type %q", contentType)
	}
	values, err := url.ParseQuery(body)
	if err != nil || values.Get("grant_type") != "authorization_code" || values.Get("code") != "authcode-1234" {
		t.Fatalf("body %s", body)
	}
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		t.Fatalf("token request was JSON: %s", body)
	}
}

func TestLoopbackTokenURLIsTestOnly(t *testing.T) {
	AllowLoopbackForTests(false)
	if err := AllowedEndpoint("http://127.0.0.1:9/token"); err == nil {
		t.Fatal("production accepted a loopback token URL")
	}
	if err := AllowedEndpoint("https://10.1.2.3/token"); err == nil {
		t.Fatal("production accepted a private token URL")
	}
	if err := AllowedEndpoint("https://169.254.169.254/latest"); err == nil {
		t.Fatal("production accepted a link-local token URL")
	}
	if err := AllowedEndpoint("https://idp.example/token"); err != nil {
		t.Fatal(err)
	}
	AllowLoopbackForTests(true)
	t.Cleanup(func() { AllowLoopbackForTests(false) })
	if err := AllowedEndpoint("http://127.0.0.1:9/token"); err != nil {
		t.Fatal(err)
	}
}
