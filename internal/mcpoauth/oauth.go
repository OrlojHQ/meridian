// Package mcpoauth runs an OAuth authorization-code login on the Station
// for one MCP server. The PKCE verifier stays in daemon memory. Token
// responses are returned to the caller to seal. This package does not store
// them, log them, or follow redirects.
package mcpoauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/dialpolicy"
)

const refreshSkew = time.Minute

var (
	// ErrMalformed is a code or token the daemon will not send.
	ErrMalformed = errors.New("oauth code was rejected")
	// ErrUnreachable is a token request that got no HTTP response.
	ErrUnreachable = errors.New("oauth token endpoint was unreachable")
	// ErrReconnect means the refresh token was refused. The caller marks
	// the server needs_reconnect and does not retry with the old token.
	ErrReconnect = errors.New("oauth refresh was refused")
)

// Secret is an OAuth grant. Formatting it never prints the tokens.
type Secret struct {
	access  string
	refresh string
	expires time.Time
}

func (s Secret) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "mcpoauth.Secret{}")
}

func (s Secret) AccessToken() string  { return s.access }
func (s Secret) RefreshToken() string { return s.refresh }
func (s Secret) Expiry() time.Time    { return s.expires }

// SecretFrom rebuilds a grant the Station just unsealed. The values are not logged.
func SecretFrom(access, refresh string, expiry time.Time) Secret {
	return Secret{access: access, refresh: refresh, expires: expiry}
}

// NeedsRefresh reports whether the access token should be renewed before it
// is injected. A secret with no expiry is due, so an undated record cannot
// be sent forever.
func (s Secret) NeedsRefresh(now time.Time) bool {
	return s.expires.IsZero() || !now.Add(refreshSkew).Before(s.expires)
}

// Challenge is the browser half of a sign-in. Verifier stays on the daemon.
type Challenge struct {
	Verifier string
	State    string
	URL      string
}

// Begin builds a PKCE authorization URL. redirectURI is chosen by the daemon.
func Begin(authorizeURL, clientID, scopes, redirectURI string) (Challenge, error) {
	if err := AllowedEndpoint(authorizeURL); err != nil || clientID == "" || len(clientID) > 256 {
		return Challenge{}, fmt.Errorf("%w: oauth authorization endpoint was rejected", ErrMalformed)
	}
	if err := validateRedirect(redirectURI); err != nil {
		return Challenge{}, err
	}
	verifier, err := randomToken(32)
	if err != nil {
		return Challenge{}, err
	}
	state, err := randomToken(32)
	if err != nil {
		return Challenge{}, err
	}
	sum := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	if scopes != "" {
		query.Set("scope", scopes)
	}
	return Challenge{Verifier: verifier, State: state, URL: authorizeURL + "?" + query.Encode()}, nil
}

// Exchange trades an authorization code for a grant. The error never includes
// the code, the verifier, or the response body.
func Exchange(ctx context.Context, tokenURL, clientID, redirectURI, verifier, code string, now time.Time) (Secret, error) {
	if !validMaterial(code) || !validMaterial(verifier) || clientID == "" {
		return Secret{}, ErrMalformed
	}
	body, err := postToken(ctx, tokenURL, map[string]string{
		"grant_type":    "authorization_code",
		"client_id":     clientID,
		"code":          code,
		"redirect_uri":  redirectURI,
		"code_verifier": verifier,
	})
	if err != nil {
		return Secret{}, err
	}
	return parseToken(body, "", now)
}

// Refresh trades a refresh token for a new access token. A refusal is
// ErrReconnect. The error never includes the token or the response body.
func Refresh(ctx context.Context, tokenURL, clientID string, current Secret, now time.Time) (Secret, error) {
	if !validMaterial(current.refresh) || clientID == "" {
		return Secret{}, ErrReconnect
	}
	body, err := postToken(ctx, tokenURL, map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     clientID,
		"refresh_token": current.refresh,
	})
	if err != nil {
		var token *TokenError
		if errors.As(err, &token) && (token.Status == http.StatusBadRequest || token.Status == http.StatusUnauthorized) {
			return Secret{}, ErrReconnect
		}
		return Secret{}, err
	}
	return parseToken(body, current.refresh, now)
}

func parseToken(body []byte, previousRefresh string, now time.Time) (Secret, error) {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil {
		return Secret{}, errors.New("oauth token response was unreadable")
	}
	var access string
	if json.Unmarshal(envelope["access_token"], &access) != nil || !validMaterial(access) {
		return Secret{}, errors.New("oauth token response was unreadable")
	}
	var expiresIn int64
	if json.Unmarshal(envelope["expires_in"], &expiresIn) != nil || expiresIn < 60 || expiresIn > 366*24*60*60 {
		return Secret{}, errors.New("oauth token response was unreadable")
	}
	refresh := previousRefresh
	if raw, ok := envelope["refresh_token"]; ok {
		var value string
		if json.Unmarshal(raw, &value) != nil || !validMaterial(value) {
			return Secret{}, errors.New("oauth token response was unreadable")
		}
		refresh = value
	}
	if !validMaterial(refresh) {
		return Secret{}, errors.New("oauth token response was unreadable")
	}
	return Secret{access: access, refresh: refresh, expires: now.Add(time.Duration(expiresIn) * time.Second)}, nil
}

func postToken(ctx context.Context, endpoint string, payload map[string]string) ([]byte, error) {
	if err := AllowedEndpoint(endpoint); err != nil {
		return nil, err
	}
	form := url.Values{}
	for key, value := range payload {
		form.Set(key, value)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := tokenClient.Do(request)
	if err != nil {
		return nil, ErrUnreachable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
		return nil, &TokenError{Status: response.StatusCode, Code: oauthErrorCode(body)}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if err != nil {
		return nil, errors.New("oauth token response was unreadable")
	}
	return body, nil
}

// TokenError is a refusal from the token endpoint. It carries the status and,
// when the body names one, a standard OAuth error code. It never carries the
// body or error_description.
type TokenError struct {
	Status int
	Code   string
}

func (e *TokenError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("oauth token endpoint returned HTTP %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("oauth token endpoint returned HTTP %d", e.Status)
}

var oauthErrors = map[string]bool{
	"invalid_request": true, "invalid_client": true, "invalid_grant": true,
	"unauthorized_client": true, "unsupported_grant_type": true, "invalid_scope": true,
}

func oauthErrorCode(body []byte) string {
	var envelope struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil || !oauthErrors[envelope.Error] {
		return ""
	}
	return envelope.Error
}

// AllowedEndpoint accepts an HTTPS URL with no user, query, or fragment, or
// an HTTP loopback URL used by tests.
func AllowedEndpoint(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path == "" {
		return errors.New("invalid oauth endpoint")
	}
	if literalBlocked(parsed.Hostname()) {
		return errors.New("invalid oauth endpoint")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if parsed.Scheme == "http" && loopback(parsed.Hostname()) && dialpolicy.AllowLoopbackHTTP() {
		return nil
	}
	return errors.New("invalid oauth endpoint")
}

func literalBlocked(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return ok && dialpolicy.Blocked(addr)
}

func validateRedirect(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "/mcp-oauth/callback" {
		return errors.New("invalid oauth redirect")
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if parsed.Hostname() == "localhost" || loopback(parsed.Hostname()) {
			return nil
		}
	}
	return errors.New("invalid oauth redirect")
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validMaterial(value string) bool {
	if len(value) < 8 || len(value) > 8192 || strings.ContainsAny(value, " \t\r\n") {
		return false
	}
	return true
}

func randomToken(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// AllowLoopbackForTests permits http://127.0.0.1 token endpoints. Production
// leaves this unset.
func AllowLoopbackForTests(allow bool) { dialpolicy.SetAllowLoopbackHTTP(allow) }

// tokenClient does not follow redirects and refuses private, link-local, and
// loopback addresses. A redirect would send the code or the refresh token to
// a host the operator did not name.
var tokenClient = dialpolicy.PublicClient()
