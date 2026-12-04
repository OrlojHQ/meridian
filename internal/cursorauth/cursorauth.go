// Package cursorauth implements standalone Cursor authentication (PKCE browser
// polling, Cursor User API key exchange, and OAuth token refresh) against
// Cursor's backend without triggering xAI/Grok account unification (ADR 0073).
//
// Tokens and API keys returned by this package are credentials. Callers keep
// them on the control plane, seal them at rest, and never log them or send
// them to a Capsule, browser, or CLI.
package cursorauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultAPIBase is Cursor's production backend API origin.
	DefaultAPIBase = "https://api2.cursor.sh"
	// DefaultWebsiteBase is Cursor's production web sign-in origin.
	DefaultWebsiteBase = "https://cursor.com"
	// OAuthClientID is Cursor CLI's OAuth client identifier for token refresh.
	OAuthClientID = "cli"
	// DefaultSignInLifetime bounds one PKCE browser sign-in attempt.
	DefaultSignInLifetime = 15 * time.Minute

	maxBody              = 64 << 10
	maxToken             = 16 << 10
	defaultTokenLifetime = time.Hour
)

var (
	// ErrPending means the user has not yet approved the browser sign-in.
	ErrPending = errors.New("authorization pending")
	// ErrDenied means Cursor rejected or forbade the sign-in.
	ErrDenied = errors.New("Cursor sign-in was declined")
	// ErrExpired means the sign-in attempt expired before approval.
	ErrExpired = errors.New("Cursor sign-in expired")
	// ErrInvalidGrant means the stored Cursor session or API key is no longer valid.
	ErrInvalidGrant = errors.New("Cursor sign-in is no longer valid")
)

// Client talks to Cursor's standalone authentication endpoints.
type Client struct {
	APIBase      string
	WebsiteBase  string
	AllowedHosts []string
	HTTP         *http.Client
	Now          func() time.Time
}

// New returns a Client for Cursor's production authentication endpoints.
func New() *Client {
	return &Client{
		APIBase:      DefaultAPIBase,
		WebsiteBase:  DefaultWebsiteBase,
		AllowedHosts: []string{"cursor.com", "www.cursor.com"},
		HTTP: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		Now: time.Now,
	}
}

// SignInChallenge is one PKCE browser polling attempt. Verifier stays on the
// daemon and is never returned to the browser or CLI.
type SignInChallenge struct {
	UUID      string
	Verifier  string
	Challenge string
	LoginURL  string
	ExpiresIn time.Duration
}

// TokenSet is everything Meridian seals for one Cursor connection. APIKey is
// populated only for Cursor API-key connections so refresh can re-exchange it;
// browser sign-ins leave APIKey empty and refresh through /oauth/token.
type TokenSet struct {
	AccessToken  string    `json:"accessToken"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	APIKey       string    `json:"apiKey,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt"`
	Subject      string    `json:"subject,omitempty"`
	Email        string    `json:"email,omitempty"`
}

func (c *Client) apiBase() string {
	base := strings.TrimRight(c.APIBase, "/")
	if base == "" {
		return DefaultAPIBase
	}
	return base
}

func (c *Client) websiteBase() string {
	base := strings.TrimRight(c.WebsiteBase, "/")
	if base == "" {
		return DefaultWebsiteBase
	}
	return base
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return New().HTTP
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) checkLoginURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("Cursor sign-in link is invalid")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("Cursor sign-in link is invalid")
	}
	hosts := c.AllowedHosts
	if len(hosts) == 0 {
		hosts = []string{"cursor.com", "www.cursor.com"}
	}
	if u.Scheme != "https" {
		base, baseErr := url.Parse(c.websiteBase())
		if baseErr != nil || u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) {
			return errors.New("Cursor sign-in link must use HTTPS")
		}
		return nil
	}
	if !slices.Contains(hosts, strings.ToLower(u.Hostname())) {
		return errors.New("Cursor sign-in link points to an unexpected host")
	}
	return nil
}

// NewSignIn generates a fresh PKCE verifier, S256 challenge, UUID, and
// standalone Cursor loginDeepControl URL.
func (c *Client) NewSignIn() (SignInChallenge, error) {
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return SignInChallenge{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])

	uuid, err := randomUUID()
	if err != nil {
		return SignInChallenge{}, err
	}

	u, err := url.Parse(c.websiteBase() + "/loginDeepControl")
	if err != nil {
		return SignInChallenge{}, err
	}
	q := u.Query()
	q.Set("challenge", challenge)
	q.Set("uuid", uuid)
	q.Set("mode", "login")
	q.Set("redirectTarget", "cli")
	u.RawQuery = q.Encode()
	loginURL := u.String()
	if err := c.checkLoginURL(loginURL); err != nil {
		return SignInChallenge{}, err
	}
	return SignInChallenge{
		UUID:      uuid,
		Verifier:  verifier,
		Challenge: challenge,
		LoginURL:  loginURL,
		ExpiresIn: DefaultSignInLifetime,
	}, nil
}

// PollLogin polls POST /auth/poll once for a pending PKCE browser sign-in.
func (c *Client) PollLogin(ctx context.Context, uuid, verifier string) (TokenSet, error) {
	body, err := json.Marshal(map[string]string{
		"uuid":     uuid,
		"verifier": verifier,
	})
	if err != nil {
		return TokenSet{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/auth/poll", bytes.NewReader(body))
	if err != nil {
		return TokenSet{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")

	response, err := c.httpClient().Do(request)
	if err != nil {
		return TokenSet{}, errors.New("could not reach api2.cursor.sh")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return TokenSet{}, errors.New("could not read Cursor sign-in response")
	}
	if response.StatusCode == http.StatusNotFound {
		return TokenSet{}, ErrPending
	}
	if response.StatusCode == http.StatusForbidden {
		return TokenSet{}, ErrDenied
	}
	if response.StatusCode != http.StatusOK {
		return TokenSet{}, fmt.Errorf("Cursor sign-in poll failed (HTTP %d)", response.StatusCode)
	}
	var payload struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		AuthID       string `json:"authId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return TokenSet{}, errors.New("Cursor returned an invalid sign-in response")
	}
	if payload.AccessToken == "" || len(payload.AccessToken) > maxToken || len(payload.RefreshToken) > maxToken {
		return TokenSet{}, errors.New("Cursor returned an invalid token response")
	}
	refresh := payload.RefreshToken
	if refresh == "" {
		refresh = payload.AccessToken
	}
	return c.hydrateTokenSet(ctx, TokenSet{
		AccessToken:  payload.AccessToken,
		RefreshToken: refresh,
		Subject:      cleanClaim(payload.AuthID),
	}), nil
}

// ExchangeAPIKey validates a Cursor User API key through
// POST /auth/exchange_user_api_key and returns the resulting token set with
// APIKey preserved for future refreshes.
func (c *Client) ExchangeAPIKey(ctx context.Context, apiKey string) (TokenSet, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || len(apiKey) > 4096 || strings.ContainsAny(apiKey, "\r\n\x00") {
		return TokenSet{}, ErrInvalidGrant
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/auth/exchange_user_api_key", bytes.NewReader([]byte("{}")))
	if err != nil {
		return TokenSet{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+apiKey)

	response, err := c.httpClient().Do(request)
	if err != nil {
		return TokenSet{}, errors.New("could not reach api2.cursor.sh")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return TokenSet{}, errors.New("could not read Cursor API key response")
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return TokenSet{}, ErrInvalidGrant
	}
	if response.StatusCode != http.StatusOK {
		return TokenSet{}, fmt.Errorf("Cursor API key exchange failed (HTTP %d)", response.StatusCode)
	}
	var payload struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.AccessToken == "" || len(payload.AccessToken) > maxToken || len(payload.RefreshToken) > maxToken {
		return TokenSet{}, errors.New("Cursor returned an invalid token response")
	}
	return c.hydrateTokenSet(ctx, TokenSet{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		APIKey:       apiKey,
	}), nil
}

// Refresh obtains a fresh access token. API-key connections re-exchange their
// stored API key; browser OAuth connections call POST /oauth/token.
func (c *Client) Refresh(ctx context.Context, current TokenSet) (TokenSet, error) {
	if current.APIKey != "" {
		next, err := c.ExchangeAPIKey(ctx, current.APIKey)
		if err != nil {
			return TokenSet{}, err
		}
		if next.Subject == "" {
			next.Subject = current.Subject
		}
		if next.Email == "" {
			next.Email = current.Email
		}
		return next, nil
	}
	if current.RefreshToken == "" {
		return TokenSet{}, ErrInvalidGrant
	}
	body, err := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     OAuthClientID,
		"refresh_token": current.RefreshToken,
	})
	if err != nil {
		return TokenSet{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/oauth/token", bytes.NewReader(body))
	if err != nil {
		return TokenSet{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")

	response, err := c.httpClient().Do(request)
	if err != nil {
		return TokenSet{}, errors.New("could not reach api2.cursor.sh")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return TokenSet{}, errors.New("could not read Cursor token refresh response")
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ShouldLogout bool   `json:"shouldLogout"`
		Error        string `json:"error"`
	}
	_ = json.Unmarshal(raw, &payload)
	if payload.ShouldLogout || payload.Error == "invalid_grant" || payload.Error == "invalid_client" {
		return TokenSet{}, ErrInvalidGrant
	}
	if response.StatusCode != http.StatusOK {
		return TokenSet{}, fmt.Errorf("Cursor token refresh failed (HTTP %d)", response.StatusCode)
	}
	if payload.AccessToken == "" || len(payload.AccessToken) > maxToken || len(payload.RefreshToken) > maxToken {
		return TokenSet{}, errors.New("Cursor returned an invalid refresh response")
	}
	refresh := payload.RefreshToken
	if refresh == "" {
		refresh = current.RefreshToken
	}
	sub, email, exp := jwtClaims(payload.AccessToken)
	if sub == "" {
		sub = current.Subject
	}
	if email == "" {
		email = current.Email
	}
	if exp.IsZero() {
		exp = c.now().UTC().Add(defaultTokenLifetime)
	}
	return TokenSet{
		AccessToken:  payload.AccessToken,
		RefreshToken: refresh,
		ExpiresAt:    exp,
		Subject:      sub,
		Email:        email,
	}, nil
}

func (c *Client) hydrateTokenSet(ctx context.Context, set TokenSet) TokenSet {
	sub, email, exp := jwtClaims(set.AccessToken)
	if set.Subject == "" && sub != "" {
		set.Subject = sub
	}
	if set.Email == "" && email != "" {
		set.Email = email
	}
	if exp.IsZero() {
		exp = c.now().UTC().Add(defaultTokenLifetime)
	}
	set.ExpiresAt = exp
	if set.Email == "" {
		if meSub, meEmail := c.fetchMe(ctx, set.AccessToken); meSub != "" || meEmail != "" {
			if set.Subject == "" && meSub != "" {
				set.Subject = meSub
			}
			if meEmail != "" {
				set.Email = meEmail
			}
		}
	}
	return set
}

// fetchMe retrieves the signed-in user's email best-effort via Cursor's
// read-only DashboardService/GetMe ConnectRPC endpoint.
func (c *Client) fetchMe(ctx context.Context, accessToken string) (string, string) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/aiserver.v1.DashboardService/GetMe", bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", ""
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := c.httpClient().Do(request)
	if err != nil {
		return "", ""
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", ""
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 16<<10))
	if err != nil {
		return "", ""
	}
	var claims struct {
		AuthID string `json:"authId"`
		UserID string `json:"userId"`
		Email  string `json:"email"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return "", ""
	}
	sub := cleanClaim(claims.AuthID)
	if sub == "" {
		sub = cleanClaim(claims.UserID)
	}
	return sub, cleanClaim(claims.Email)
}

func jwtClaims(raw string) (string, string, time.Time) {
	if raw == "" || len(raw) > maxToken {
		return "", "", time.Time{}
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", "", time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(payload) > 16<<10 {
		return "", "", time.Time{}
	}
	var claims struct {
		Sub   string `json:"sub"`
		Email string `json:"email"`
		Exp   int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", "", time.Time{}
	}
	var exp time.Time
	if claims.Exp > 0 {
		exp = time.Unix(claims.Exp, 0).UTC()
	}
	return cleanClaim(claims.Sub), cleanClaim(claims.Email), exp
}

func cleanClaim(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 256 || strings.ContainsAny(value, "\r\n\x00") {
		return ""
	}
	return value
}

func randomUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
