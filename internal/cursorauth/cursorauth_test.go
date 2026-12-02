package cursorauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	body, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func TestNewSignInAndPoll(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	exp := now.Add(2 * time.Hour).Unix()
	tok := testJWT(t, map[string]any{"sub": "auth0|cursor-user", "exp": exp})

	pollCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/poll":
			pollCount++
			var req struct {
				UUID     string `json:"uuid"`
				Verifier string `json:"verifier"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UUID == "" || req.Verifier == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if pollCount == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"accessToken":  tok,
				"refreshToken": "rt-cursor-1",
				"authId":       "auth0|cursor-user",
			})
		case "/aiserver.v1.DashboardService/GetMe":
			if r.Header.Get("Authorization") != "Bearer "+tok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"authId": "auth0|cursor-user",
				"email":  "ultra@example.com",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &Client{
		APIBase:     srv.URL,
		WebsiteBase: srv.URL,
		HTTP:        srv.Client(),
		Now:         func() time.Time { return now },
	}
	ch, err := client.NewSignIn()
	if err != nil {
		t.Fatalf("NewSignIn: %v", err)
	}
	u, err := url.Parse(ch.LoginURL)
	if err != nil {
		t.Fatalf("parse LoginURL: %v", err)
	}
	if u.Path != "/loginDeepControl" || u.Query().Get("mode") != "login" || u.Query().Get("redirectTarget") != "cli" {
		t.Fatalf("unexpected login URL: %s", ch.LoginURL)
	}
	digest := sha256.Sum256([]byte(ch.Verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(digest[:])
	if u.Query().Get("challenge") != wantChallenge || u.Query().Get("uuid") != ch.UUID {
		t.Fatalf("PKCE challenge/uuid mismatch")
	}

	if _, err := client.PollLogin(context.Background(), ch.UUID, ch.Verifier); !errors.Is(err, ErrPending) {
		t.Fatalf("first poll = %v, want ErrPending", err)
	}
	set, err := client.PollLogin(context.Background(), ch.UUID, ch.Verifier)
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if set.AccessToken != tok || set.RefreshToken != "rt-cursor-1" || set.Email != "ultra@example.com" || !set.ExpiresAt.Equal(time.Unix(exp, 0).UTC()) {
		t.Fatalf("unexpected token set: %+v", set)
	}
}

func TestExchangeAPIKeyAndRefresh(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tok1 := testJWT(t, map[string]any{"sub": "auth0|k1", "email": "key@example.com", "exp": now.Add(time.Hour).Unix()})
	tok2 := testJWT(t, map[string]any{"sub": "auth0|k1", "email": "key@example.com", "exp": now.Add(2 * time.Hour).Unix()})
	calls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/exchange_user_api_key":
			if r.Header.Get("Authorization") != "Bearer key_cursor_secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			calls++
			tok := tok1
			if calls > 1 {
				tok = tok2
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"accessToken":  tok,
				"refreshToken": "rt-key",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &Client{APIBase: srv.URL, WebsiteBase: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return now }}
	if _, err := client.ExchangeAPIKey(context.Background(), "wrong-key"); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("wrong key = %v, want ErrInvalidGrant", err)
	}
	set, err := client.ExchangeAPIKey(context.Background(), "key_cursor_secret")
	if err != nil {
		t.Fatalf("ExchangeAPIKey: %v", err)
	}
	if set.APIKey != "key_cursor_secret" || set.AccessToken != tok1 || set.Email != "key@example.com" {
		t.Fatalf("unexpected key set: %+v", set)
	}
	refreshed, err := client.Refresh(context.Background(), set)
	if err != nil {
		t.Fatalf("Refresh API key: %v", err)
	}
	if refreshed.AccessToken != tok2 || refreshed.APIKey != "key_cursor_secret" {
		t.Fatalf("unexpected refreshed key set: %+v", refreshed)
	}
}

func TestOAuthRefreshAndShouldLogout(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tok2 := testJWT(t, map[string]any{"sub": "auth0|u1", "exp": now.Add(3 * time.Hour).Unix()})
	logout := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["grant_type"] != "refresh_token" || req["client_id"] != OAuthClientID {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if logout {
			_ = json.NewEncoder(w).Encode(map[string]any{"shouldLogout": true, "error": "session_revoked"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":  tok2,
			"refresh_token": "rt-2",
		})
	}))
	defer srv.Close()

	client := &Client{APIBase: srv.URL, WebsiteBase: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return now }}
	next, err := client.Refresh(context.Background(), TokenSet{RefreshToken: "rt-1", Email: "u@example.com"})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if next.AccessToken != tok2 || next.RefreshToken != "rt-2" || next.Email != "u@example.com" {
		t.Fatalf("unexpected refreshed set: %+v", next)
	}
	logout = true
	if _, err := client.Refresh(context.Background(), next); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("shouldLogout refresh = %v, want ErrInvalidGrant", err)
	}
}
