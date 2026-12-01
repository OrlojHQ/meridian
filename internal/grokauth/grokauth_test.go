package grokauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func makeTestIDToken(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	body, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(body)
	return header + "." + payload + ".sig"
}

func TestDeviceCodePollRefreshAndRevoke(t *testing.T) {
	polls := 0
	revokedToken := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device/code":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.FormValue("client_id") != ClientID || r.FormValue("referrer") != "grok-build" {
				t.Errorf("unexpected device form %v", r.Form)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "dev-123",
				"user_code":                 "ABCD-1234",
				"verification_uri":          "https://auth.x.ai/device",
				"verification_uri_complete": "https://auth.x.ai/device?user_code=ABCD-1234",
				"expires_in":                600,
				"interval":                  2,
			})
		case "/oauth2/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			switch r.FormValue("grant_type") {
			case DeviceGrantType:
				polls++
				if polls == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
					return
				}
				if polls == 2 {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_down"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "acc-1",
					"refresh_token": "ref-1",
					"expires_in":    900,
					"id_token":      makeTestIDToken(map[string]any{"sub": "user-1", "email": "dev@example.com"}),
				})
			case "refresh_token":
				if r.FormValue("refresh_token") == "expired-ref" {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "acc-2",
					"refresh_token": "ref-2",
					"expires_in":    1800,
				})
			}
		case "/oauth2/revoke":
			_ = r.ParseForm()
			revokedToken = r.FormValue("token")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	client := New()
	client.AuthBase = server.URL
	client.HTTP = server.Client()
	client.Now = func() time.Time { return now }

	code, err := client.RequestDeviceCode(context.Background(), "ui")
	if err != nil {
		t.Fatal(err)
	}
	if code.UserCode != "ABCD-1234" || code.VerificationURI != "https://auth.x.ai/device" || code.Interval != 2*time.Second {
		t.Fatalf("unexpected device code %+v", code)
	}

	if _, err := client.PollDeviceToken(context.Background(), code.DeviceCode, "ui"); !errors.Is(err, ErrPending) {
		t.Fatalf("poll 1 err = %v, want ErrPending", err)
	}
	if _, err := client.PollDeviceToken(context.Background(), code.DeviceCode, "ui"); !errors.Is(err, ErrSlowDown) {
		t.Fatalf("poll 2 err = %v, want ErrSlowDown", err)
	}
	set, err := client.PollDeviceToken(context.Background(), code.DeviceCode, "ui")
	if err != nil {
		t.Fatal(err)
	}
	if set.AccessToken != "acc-1" || set.RefreshToken != "ref-1" || set.Email != "dev@example.com" || set.Subject != "user-1" {
		t.Fatalf("unexpected token set %+v", set)
	}

	rotated, err := client.Refresh(context.Background(), set)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.AccessToken != "acc-2" || rotated.RefreshToken != "ref-2" || rotated.Email != "dev@example.com" {
		t.Fatalf("unexpected rotated set %+v", rotated)
	}

	if _, err := client.Refresh(context.Background(), TokenSet{RefreshToken: "expired-ref"}); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("expired refresh err = %v, want ErrInvalidGrant", err)
	}

	if err := client.Revoke(context.Background(), rotated); err != nil {
		t.Fatal(err)
	}
	if revokedToken != "ref-2" {
		t.Fatalf("revoked token = %q, want ref-2", revokedToken)
	}
}

func TestRequestDeviceCodeRejectsUntrustedVerificationHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code":      "dev-1",
			"user_code":        "ABCD-1234",
			"verification_uri": "https://evil.example/phish",
			"expires_in":       600,
		})
	}))
	defer server.Close()
	client := New()
	client.AuthBase = server.URL
	client.HTTP = server.Client()
	if _, err := client.RequestDeviceCode(context.Background(), "ui"); err == nil || !strings.Contains(err.Error(), "unexpected host") {
		t.Fatalf("expected unexpected host error, got %v", err)
	}
}
