// Package grokauth implements the client side of Grok Build's RFC 8628
// device-code OAuth2 sign-in, single-use refresh-token rotation, and token
// revocation against SpaceXAI's authorization server (ADR 0072).
//
// Tokens returned by this package are credentials. Callers keep them on the
// control plane, seal them at rest, and never log them or send them to a
// Capsule, browser, or CLI.
package grokauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultAuthBase is SpaceXAI's production OAuth2 issuer.
	DefaultAuthBase = "https://auth.x.ai"
	// ClientID is Grok Build's published OAuth2 public client ID.
	ClientID = "b1a00492-073a-47ea-816f-4c329264a828"
	// AuthScopeKey is the key Grok Build reads in ~/.grok/auth.json.
	AuthScopeKey = DefaultAuthBase + "::" + ClientID
	// DeviceGrantType is the RFC 8628 grant type.
	DeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"
	// Scopes matches Grok Build's frozen OAuth2 scope list.
	Scopes = "openid profile email offline_access grok-cli:access api:access conversations:read conversations:write workspaces:read workspaces:write"

	maxBody               = 64 << 10
	maxToken              = 16 << 10
	defaultPollInterval   = 5
	defaultTokenLifetime  = time.Hour
	minDeviceExpirySecs   = 60
	maxDeviceExpirySecs   = 30 * 60
	defaultDeviceReferrer = "grok-build"
)

var (
	// ErrPending means the user has not yet approved the device code.
	ErrPending = errors.New("authorization pending")
	// ErrSlowDown asks the poller to increase its polling interval.
	ErrSlowDown = errors.New("slow down")
	// ErrDenied means the user declined consent.
	ErrDenied = errors.New("Grok sign-in was declined")
	// ErrExpired means the device code expired before approval.
	ErrExpired = errors.New("Grok sign-in code expired")
	// ErrInvalidGrant means the refresh token or client is no longer valid.
	ErrInvalidGrant = errors.New("Grok sign-in is no longer valid")

	userCodePattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

// Client talks to SpaceXAI's OAuth2 authorization server.
type Client struct {
	AuthBase     string
	ClientID     string
	AllowedHosts []string
	HTTP         *http.Client
	Now          func() time.Time
}

// New returns a Client for SpaceXAI's production OAuth2 server.
func New() *Client {
	return &Client{
		AuthBase:     DefaultAuthBase,
		ClientID:     ClientID,
		AllowedHosts: []string{"auth.x.ai", "accounts.x.ai"},
		HTTP: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		Now: time.Now,
	}
}

// DeviceCode is the RFC 8628 response from /oauth2/device/code. DeviceCode
// itself stays in daemon memory; only UserCode and the verification URIs are
// returned to the operator.
type DeviceCode struct {
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	Interval                time.Duration
	ExpiresIn               time.Duration
}

// TokenSet is everything Meridian keeps for one Grok account connection.
type TokenSet struct {
	AccessToken  string    `json:"accessToken"`
	RefreshToken string    `json:"refreshToken"`
	ExpiresAt    time.Time `json:"expiresAt"`
	Subject      string    `json:"subject,omitempty"`
	Email        string    `json:"email,omitempty"`
}

type deviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"`
	Error                   string `json:"error"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

func (c *Client) base() string {
	base := strings.TrimRight(c.AuthBase, "/")
	if base == "" {
		return DefaultAuthBase
	}
	return base
}

func (c *Client) clientID() string {
	if c.ClientID != "" {
		return c.ClientID
	}
	return ClientID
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

func (c *Client) checkVerificationURI(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("Grok returned an invalid sign-in link")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("Grok returned an invalid sign-in link")
	}
	hosts := c.AllowedHosts
	if len(hosts) == 0 {
		hosts = []string{"auth.x.ai", "accounts.x.ai"}
	}
	// Production links must be HTTPS; tests may point AuthBase at a local server.
	if u.Scheme != "https" {
		base, baseErr := url.Parse(c.base())
		if baseErr != nil || u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) {
			return errors.New("Grok sign-in link must use HTTPS")
		}
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if !slices.Contains(hosts, host) {
		return errors.New("Grok sign-in link points to an unexpected host")
	}
	return nil
}

// RequestDeviceCode starts an RFC 8628 device-code flow.
func (c *Client) RequestDeviceCode(ctx context.Context, surface string) (DeviceCode, error) {
	if surface != "cli" {
		surface = "ui"
	}
	form := url.Values{
		"client_id": {c.clientID()},
		"scope":     {Scopes},
		"referrer":  {defaultDeviceReferrer},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/oauth2/device/code", strings.NewReader(form.Encode()))
	if err != nil {
		return DeviceCode{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("x-grok-client-surface", surface)

	response, err := c.httpClient().Do(request)
	if err != nil {
		return DeviceCode{}, errors.New("could not reach auth.x.ai to start Grok sign-in")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return DeviceCode{}, errors.New("could not read Grok sign-in response")
	}
	var payload deviceCodeResponse
	_ = json.Unmarshal(raw, &payload)
	if response.StatusCode != http.StatusOK {
		if code := boundedCode(payload.Error); code != "" {
			return DeviceCode{}, fmt.Errorf("Grok sign-in request failed (%s)", code)
		}
		return DeviceCode{}, fmt.Errorf("Grok sign-in request failed (HTTP %d)", response.StatusCode)
	}
	if payload.DeviceCode == "" || len(payload.DeviceCode) > maxToken || !userCodePattern.MatchString(payload.UserCode) {
		return DeviceCode{}, errors.New("Grok returned an invalid device code")
	}
	if err := c.checkVerificationURI(payload.VerificationURI); err != nil {
		return DeviceCode{}, err
	}
	if payload.VerificationURIComplete != "" {
		if err := c.checkVerificationURI(payload.VerificationURIComplete); err != nil {
			return DeviceCode{}, err
		}
	}
	interval := payload.Interval
	if interval < 1 || interval > 60 {
		interval = defaultPollInterval
	}
	expires := payload.ExpiresIn
	if expires < minDeviceExpirySecs {
		expires = minDeviceExpirySecs
	}
	if expires > maxDeviceExpirySecs {
		expires = maxDeviceExpirySecs
	}
	return DeviceCode{
		DeviceCode:              payload.DeviceCode,
		UserCode:                payload.UserCode,
		VerificationURI:         payload.VerificationURI,
		VerificationURIComplete: payload.VerificationURIComplete,
		Interval:                time.Duration(interval) * time.Second,
		ExpiresIn:               time.Duration(expires) * time.Second,
	}, nil
}

// PollDeviceToken polls /oauth2/token once for a pending device code.
func (c *Client) PollDeviceToken(ctx context.Context, deviceCode, surface string) (TokenSet, error) {
	if surface != "cli" {
		surface = "ui"
	}
	form := url.Values{
		"grant_type":  {DeviceGrantType},
		"device_code": {deviceCode},
		"client_id":   {c.clientID()},
	}
	return c.exchangeToken(ctx, form, surface, TokenSet{})
}

// Refresh rotates a refresh token into a fresh TokenSet. Because auth.x.ai
// issues single-use refresh tokens, callers must serialize refreshes per
// connection and persist the returned TokenSet before releasing the lock.
func (c *Client) Refresh(ctx context.Context, current TokenSet) (TokenSet, error) {
	if current.RefreshToken == "" {
		return TokenSet{}, ErrInvalidGrant
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {c.clientID()},
		"refresh_token": {current.RefreshToken},
	}
	return c.exchangeToken(ctx, form, "ui", current)
}

func (c *Client) exchangeToken(ctx context.Context, form url.Values, surface string, previous TokenSet) (TokenSet, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return TokenSet{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("x-grok-client-surface", surface)

	response, err := c.httpClient().Do(request)
	if err != nil {
		return TokenSet{}, errors.New("could not reach auth.x.ai")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return TokenSet{}, errors.New("could not read Grok token response")
	}
	var payload tokenResponse
	_ = json.Unmarshal(raw, &payload)
	if response.StatusCode != http.StatusOK {
		switch payload.Error {
		case "authorization_pending":
			return TokenSet{}, ErrPending
		case "slow_down":
			return TokenSet{}, ErrSlowDown
		case "access_denied":
			return TokenSet{}, ErrDenied
		case "expired_token":
			return TokenSet{}, ErrExpired
		case "invalid_grant", "invalid_client":
			return TokenSet{}, fmt.Errorf("%w: %s", ErrInvalidGrant, boundedCode(payload.Error))
		}
		if code := boundedCode(payload.Error); code != "" {
			return TokenSet{}, fmt.Errorf("Grok token exchange failed (%s)", code)
		}
		return TokenSet{}, fmt.Errorf("Grok token exchange failed (HTTP %d)", response.StatusCode)
	}
	if payload.AccessToken == "" || len(payload.AccessToken) > maxToken || len(payload.RefreshToken) > maxToken {
		return TokenSet{}, errors.New("Grok returned an invalid token response")
	}
	refresh := payload.RefreshToken
	if refresh == "" {
		refresh = previous.RefreshToken
	}
	if refresh == "" {
		return TokenSet{}, errors.New("Grok did not return a refresh token")
	}
	lifetime := defaultTokenLifetime
	if payload.ExpiresIn > 0 {
		lifetime = time.Duration(payload.ExpiresIn) * time.Second
	}
	subject, email := previous.Subject, previous.Email
	if sub, mail := idTokenClaims(payload.IDToken); sub != "" || mail != "" {
		if sub != "" {
			subject = sub
		}
		if mail != "" {
			email = mail
		}
	}
	if email == "" {
		if sub, mail := c.fetchUserInfo(ctx, payload.AccessToken); sub != "" || mail != "" {
			if subject == "" && sub != "" {
				subject = sub
			}
			if mail != "" {
				email = mail
			}
		}
	}
	return TokenSet{
		AccessToken:  payload.AccessToken,
		RefreshToken: refresh,
		ExpiresAt:    c.now().UTC().Add(lifetime),
		Subject:      subject,
		Email:        email,
	}, nil
}

// Revoke revokes the refresh token at SpaceXAI's revocation endpoint.
func (c *Client) Revoke(ctx context.Context, set TokenSet) error {
	if set.RefreshToken == "" {
		return nil
	}
	form := url.Values{
		"token":           {set.RefreshToken},
		"client_id":       {c.clientID()},
		"token_type_hint": {"refresh_token"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/oauth2/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := c.httpClient().Do(request)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Grok revocation returned HTTP %d", response.StatusCode)
	}
	return nil
}

// fetchUserInfo retrieves display identity (email/sub) best-effort when the
// token response did not carry an id_token email claim.
func (c *Client) fetchUserInfo(ctx context.Context, accessToken string) (string, string) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+"/oauth2/userinfo", nil)
	if err != nil {
		return "", ""
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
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
		Sub   string `json:"sub"`
		Email string `json:"email"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return "", ""
	}
	return cleanClaim(claims.Sub), cleanClaim(claims.Email)
}

// idTokenClaims extracts the display email and subject from an ID token
// returned directly by our TLS token exchange with auth.x.ai.
func idTokenClaims(raw string) (string, string) {
	if raw == "" || len(raw) > maxToken {
		return "", ""
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(payload) > 16<<10 {
		return "", ""
	}
	var claims struct {
		Sub   string `json:"sub"`
		Email string `json:"email"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", ""
	}
	return cleanClaim(claims.Sub), cleanClaim(claims.Email)
}

func cleanClaim(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 256 || strings.ContainsAny(value, "\r\n\x00") {
		return ""
	}
	return value
}

func boundedCode(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 64 {
		return ""
	}
	for _, r := range raw {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return ""
		}
	}
	return raw
}
