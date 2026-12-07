package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpoauth"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

const mcpOAuthTTL = 10 * time.Minute

// MCPOAuthInput is the public half of a connect. Tokens are not in it.
type MCPOAuthInput struct {
	AuthorizeURL    string
	TokenURL        string
	ClientID        string
	Scopes          string
	Mode            string
	Target          string
	ExpectedVersion domain.ResourceVersion
}

// MCPOAuthStart is safe to return. The PKCE verifier is not in it.
type MCPOAuthStart struct {
	LoginID      string
	AuthorizeURL string
	ExpiresAt    time.Time
	Manual       bool
}

type mcpOAuthCeremony struct {
	id           string
	server       domain.MCPServerID
	owner        domain.UserID
	state        string
	verifier     string
	redirect     string
	authorizeURL string
	tokenURL     string
	clientID     string
	scopes       string
	injection    string
	expected     domain.ResourceVersion
	expires      time.Time
	starter      principal.Principal
}

// BeginMCPOAuth starts a PKCE connect. host is the daemon host the browser
// used. The verifier stays in memory until it expires or the code is exchanged.
func (s *Service) BeginMCPOAuth(ctx context.Context, id domain.MCPServerID, host string, input MCPOAuthInput) (MCPOAuthStart, error) {
	starter, err := principal.Require(ctx)
	if err != nil {
		return MCPOAuthStart{}, err
	}
	if starter.Kind() != principal.KindUser || s.secretKey == nil {
		return MCPOAuthStart{}, domain.ErrUnsupported
	}
	owner := starter.UserID()
	injection := input.Mode + ":" + input.Target
	if !domain.ValidOAuthInjection(injection) || input.ExpectedVersion <= 0 {
		return MCPOAuthStart{}, fmt.Errorf("%w: MCP OAuth injection is invalid", domain.ErrInvalid)
	}
	if err := mcpoauth.AllowedEndpoint(input.AuthorizeURL); err != nil || mcpoauth.AllowedEndpoint(input.TokenURL) != nil {
		return MCPOAuthStart{}, fmt.Errorf("%w: MCP OAuth endpoint is invalid", domain.ErrInvalid)
	}
	if input.ClientID == "" || len(input.ClientID) > 256 || len(input.Scopes) > 512 || strings.ContainsAny(input.Scopes, "\r\n") {
		return MCPOAuthStart{}, fmt.Errorf("%w: MCP OAuth client is invalid", domain.ErrInvalid)
	}
	var server domain.MCPServer
	err = s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		server, err = reader.GetMCPServer(ctx, id)
		return err
	})
	if err != nil {
		return MCPOAuthStart{}, err
	}
	if server.OwnerUserID != owner {
		return MCPOAuthStart{}, domain.ErrNotFound
	}
	if server.ResourceVersion != input.ExpectedVersion {
		return MCPOAuthStart{}, domain.ErrConflict
	}
	redirect, manual := s.mcpOAuthRedirect(host)
	if redirect == "" {
		return MCPOAuthStart{}, fmt.Errorf("%w: MCP OAuth needs a loopback daemon or --public-url", domain.ErrInvalid)
	}
	challenge, err := mcpoauth.Begin(input.AuthorizeURL, input.ClientID, input.Scopes, redirect)
	if err != nil {
		return MCPOAuthStart{}, fmt.Errorf("%w: MCP OAuth could not start", domain.ErrInvalid)
	}
	loginID, err := mcpOAuthID()
	if err != nil {
		return MCPOAuthStart{}, err
	}
	now := s.clock.Now()
	item := &mcpOAuthCeremony{
		id: loginID, server: id, owner: owner, state: challenge.State, verifier: challenge.Verifier,
		redirect: redirect, authorizeURL: input.AuthorizeURL, tokenURL: input.TokenURL,
		clientID: input.ClientID, scopes: input.Scopes, injection: injection,
		expected: input.ExpectedVersion, expires: now.Add(mcpOAuthTTL), starter: starter,
	}
	s.mcpOAuthMu.Lock()
	defer s.mcpOAuthMu.Unlock()
	s.sweepMCPOAuth(now)
	if s.countMCPOAuth() >= 8 {
		return MCPOAuthStart{}, fmt.Errorf("%w: too many MCP OAuth connects are waiting", domain.ErrConflict)
	}
	if s.mcpOAuth == nil {
		s.mcpOAuth = map[string]*mcpOAuthCeremony{}
		s.mcpOAuthByState = map[string]string{}
	}
	s.mcpOAuth[loginID] = item
	s.mcpOAuthByState[item.state] = loginID
	return MCPOAuthStart{LoginID: loginID, AuthorizeURL: challenge.URL, ExpiresAt: item.expires, Manual: manual}, nil
}

// CompleteMCPOAuth exchanges a code the operator pasted. The code is not stored.
func (s *Service) CompleteMCPOAuth(ctx context.Context, id domain.MCPServerID, loginID, code string) (MCPServerView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return MCPServerView{}, err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return MCPServerView{}, err
	}
	item := s.takeMCPOAuth(loginID, "", owner, id)
	if item == nil {
		return MCPServerView{}, domain.ErrNotFound
	}
	return s.finishMCPOAuth(item, code)
}

// FinishMCPOAuthCallback exchanges a redirect. It is safe to call without an
// installation session: the single-use state is what authorizes it, and the
// grant is written as the principal that began the connect. The code is not
// stored and is not returned.
func (s *Service) FinishMCPOAuthCallback(ctx context.Context, state, code string) error {
	_ = ctx
	item := s.takeMCPOAuth("", state, "", "")
	if item == nil {
		return domain.ErrNotFound
	}
	_, err := s.finishMCPOAuth(item, code)
	return err
}

func (s *Service) finishMCPOAuth(item *mcpOAuthCeremony, code string) (MCPServerView, error) {
	ctx := principal.With(context.Background(), item.starter)
	secret, err := mcpoauth.Exchange(ctx, item.tokenURL, item.clientID, item.redirect, item.verifier, code, s.clock.Now())
	if err != nil {
		return MCPServerView{}, fmt.Errorf("%w: MCP OAuth connect failed", domain.ErrInvalid)
	}
	return s.storeMCPOAuth(ctx, item, secret)
}

// DisconnectMCPOAuth removes the sealed grant. Later spawns do not inject a token.
func (s *Service) DisconnectMCPOAuth(ctx context.Context, id domain.MCPServerID, expected domain.ResourceVersion) (MCPServerView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return MCPServerView{}, err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return MCPServerView{}, err
	}
	var stored domain.MCPServer
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		server, err := tx.GetMCPServer(ctx, id)
		if err != nil {
			return err
		}
		if server.OwnerUserID != owner {
			return domain.ErrNotFound
		}
		if server.ResourceVersion != expected {
			return domain.ErrConflict
		}
		clearMCPOAuth(&server)
		previous := server.ResourceVersion
		server.ResourceVersion++
		server.UpdatedAt = s.clock.Now().UTC()
		if err := server.Validate(); err != nil {
			return err
		}
		if err := tx.UpdateMCPServer(ctx, server, previous); err != nil {
			return err
		}
		stored = server
		return s.audit(ctx, tx, domain.AuditMCPOAuthDisconnect, "mcp_server", string(id))
	})
	if err != nil {
		return MCPServerView{}, err
	}
	s.stopMCPServer(owner, id)
	return s.mcpView(ctx, stored)
}

func (s *Service) storeMCPOAuth(ctx context.Context, item *mcpOAuthCeremony, secret mcpoauth.Secret) (MCPServerView, error) {
	var stored domain.MCPServer
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		server, err := tx.GetMCPServer(ctx, item.server)
		if err != nil {
			return err
		}
		if server.OwnerUserID != item.owner {
			return domain.ErrNotFound
		}
		if server.ResourceVersion != item.expected {
			return domain.ErrConflict
		}
		nonce, ciphertext, err := s.secretKey.SealMCPOAuth(server, secrets.MCPOAuthSecret{
			RefreshToken: secret.RefreshToken(), AccessToken: secret.AccessToken(), Expiry: secret.Expiry(),
		})
		if err != nil {
			return err
		}
		server.OAuthStatus = domain.MCPOAuthConnected
		server.OAuthAuthorizeURL = item.authorizeURL
		server.OAuthTokenURL = item.tokenURL
		server.OAuthClientID = item.clientID
		server.OAuthScopes = item.scopes
		server.OAuthInjection = item.injection
		server.OAuthKEKID = s.secretKey.ID
		server.OAuthKEKVersion = s.secretKey.Version
		server.OAuthNonce, server.OAuthCiphertext = nonce, ciphertext
		server.OAuthExpiresAt = secret.Expiry().UTC()
		previous := server.ResourceVersion
		server.ResourceVersion++
		server.UpdatedAt = s.clock.Now().UTC()
		if err := server.Validate(); err != nil {
			return err
		}
		if err := tx.UpdateMCPServer(ctx, server, previous); err != nil {
			return err
		}
		stored = server
		return s.audit(ctx, tx, domain.AuditMCPOAuthConnect, "mcp_server", string(server.ID))
	})
	if err != nil {
		return MCPServerView{}, err
	}
	s.stopMCPServer(item.owner, item.server)
	return s.mcpView(ctx, stored)
}

func (s *Service) stopMCPServer(owner domain.UserID, id domain.MCPServerID) {
	if s.mcpGateway != nil {
		s.mcpGateway.Broker().StopServer(owner, id)
	}
}

// openMCPSecrets unseals env and file secrets and, when the server is
// connected, the current access token. A refused refresh is stored as
// needs_reconnect. A transient refresh error leaves the status alone.
func (s *Service) openMCPSecrets(ctx context.Context, server domain.MCPServer) (map[string]string, map[string][]byte, error) {
	if s.secretKey == nil {
		return nil, nil, domain.ErrUnsupported
	}
	opened, err := s.secretKey.OpenMCP(server)
	if err != nil {
		return nil, nil, err
	}
	env, files := opened.Env, opened.Files
	if server.OAuthStatus == domain.MCPOAuthReconnect {
		return nil, nil, fmt.Errorf("%w: MCP server needs to be reconnected", domain.ErrConflict)
	}
	if server.OAuthStatus != domain.MCPOAuthConnected {
		return env, files, nil
	}
	access, err := s.currentMCPAccessToken(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	mode, target, _ := strings.Cut(server.OAuthInjection, ":")
	switch mode {
	case "env":
		if env == nil {
			env = map[string]string{}
		}
		env[target] = access
	case "file":
		if files == nil {
			files = map[string][]byte{}
		}
		files[target] = []byte(access)
	default:
		return nil, nil, fmt.Errorf("%w: MCP OAuth injection is invalid", domain.ErrInvalid)
	}
	return env, files, nil
}

func (s *Service) currentMCPAccessToken(ctx context.Context, server domain.MCPServer) (string, error) {
	mu := s.mcpRefreshLock(server.ID)
	mu.Lock()
	defer mu.Unlock()
	sys := principal.WithSystem(context.WithoutCancel(ctx))
	var current domain.MCPServer
	err := s.store.View(sys, func(reader ports.Reader) error {
		var err error
		current, err = reader.GetMCPServer(sys, server.ID)
		return err
	})
	if err != nil {
		return "", err
	}
	if current.OwnerUserID != server.OwnerUserID || current.OAuthStatus != domain.MCPOAuthConnected {
		return "", fmt.Errorf("%w: MCP server needs to be reconnected", domain.ErrConflict)
	}
	opened, err := s.secretKey.OpenMCPOAuth(current)
	if err != nil {
		return "", err
	}
	secret := mcpoauth.SecretFrom(opened.AccessToken, opened.RefreshToken, opened.Expiry)
	if !secret.NeedsRefresh(s.clock.Now()) {
		return secret.AccessToken(), nil
	}
	refreshed, err := mcpoauth.Refresh(ctx, current.OAuthTokenURL, current.OAuthClientID, secret, s.clock.Now())
	if err != nil {
		if errors.Is(err, mcpoauth.ErrReconnect) {
			_ = s.markMCPOAuthReconnect(current.ID)
			return "", fmt.Errorf("%w: MCP server needs to be reconnected", domain.ErrConflict)
		}
		return "", err
	}
	if err := s.resealMCPAccess(current, refreshed); err != nil {
		return "", err
	}
	return refreshed.AccessToken(), nil
}

func (s *Service) mcpRefreshLock(id domain.MCPServerID) *sync.Mutex {
	s.mcpRefreshMu.Lock()
	defer s.mcpRefreshMu.Unlock()
	if s.mcpRefresh == nil {
		s.mcpRefresh = map[domain.MCPServerID]*sync.Mutex{}
	}
	mu := s.mcpRefresh[id]
	if mu == nil {
		mu = &sync.Mutex{}
		s.mcpRefresh[id] = mu
	}
	return mu
}

func (s *Service) resealMCPAccess(server domain.MCPServer, secret mcpoauth.Secret) error {
	ctx := principal.WithSystem(context.Background())
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetMCPServer(ctx, server.ID)
		if err != nil {
			return err
		}
		if current.OwnerUserID != server.OwnerUserID || current.OAuthStatus != domain.MCPOAuthConnected {
			return domain.ErrConflict
		}
		nonce, ciphertext, err := s.secretKey.SealMCPOAuth(current, secrets.MCPOAuthSecret{
			RefreshToken: secret.RefreshToken(), AccessToken: secret.AccessToken(), Expiry: secret.Expiry(),
		})
		if err != nil {
			return err
		}
		current.OAuthNonce, current.OAuthCiphertext = nonce, ciphertext
		current.OAuthKEKID = s.secretKey.ID
		current.OAuthKEKVersion = s.secretKey.Version
		current.OAuthExpiresAt = secret.Expiry().UTC()
		previous := current.ResourceVersion
		current.ResourceVersion++
		current.UpdatedAt = s.clock.Now().UTC()
		return tx.UpdateMCPServer(ctx, current, previous)
	})
}

func (s *Service) markMCPOAuthReconnect(id domain.MCPServerID) error {
	ctx := principal.WithSystem(context.Background())
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetMCPServer(ctx, id)
		if err != nil {
			return err
		}
		if current.OAuthStatus != domain.MCPOAuthConnected {
			return nil
		}
		current.OAuthStatus = domain.MCPOAuthReconnect
		previous := current.ResourceVersion
		current.ResourceVersion++
		current.UpdatedAt = s.clock.Now().UTC()
		return tx.UpdateMCPServer(ctx, current, previous)
	})
}

func clearMCPOAuth(server *domain.MCPServer) {
	server.OAuthStatus = ""
	server.OAuthAuthorizeURL, server.OAuthTokenURL = "", ""
	server.OAuthClientID, server.OAuthScopes, server.OAuthInjection = "", "", ""
	server.OAuthKEKID, server.OAuthKEKVersion = "", 0
	server.OAuthNonce, server.OAuthCiphertext = nil, nil
	server.OAuthExpiresAt = time.Time{}
}

func (s *Service) takeMCPOAuth(loginID, state string, owner domain.UserID, server domain.MCPServerID) *mcpOAuthCeremony {
	s.mcpOAuthMu.Lock()
	defer s.mcpOAuthMu.Unlock()
	s.sweepMCPOAuth(s.clock.Now())
	if loginID == "" && state != "" {
		loginID = s.mcpOAuthByState[state]
	}
	item := s.mcpOAuth[loginID]
	if item == nil || (owner != "" && item.owner != owner) || (server != "" && item.server != server) {
		return nil
	}
	delete(s.mcpOAuth, item.id)
	delete(s.mcpOAuthByState, item.state)
	return item
}

func (s *Service) sweepMCPOAuth(now time.Time) {
	for id, item := range s.mcpOAuth {
		if item == nil || !item.expires.After(now) {
			delete(s.mcpOAuth, id)
			if item != nil {
				delete(s.mcpOAuthByState, item.state)
			}
		}
	}
}

func (s *Service) countMCPOAuth() int { return len(s.mcpOAuth) }

// ConfigureMCPOAuthPublicURL is the external origin browsers use. The OAuth
// redirect is that origin plus /mcp-oauth/callback. Loopback requests keep
// the localhost callback. The request host is not used for a remote redirect.
func (s *Service) ConfigureMCPOAuthPublicURL(raw string) {
	s.mcpOAuthPublicURL = strings.TrimRight(strings.TrimSpace(raw), "/")
}

func (s *Service) mcpOAuthRedirect(host string) (string, bool) {
	hostname, port, err := net.SplitHostPort(host)
	if err != nil {
		hostname = host
	}
	ip := net.ParseIP(hostname)
	if hostname == "localhost" || (ip != nil && ip.IsLoopback()) {
		if port == "" {
			port = "80"
		}
		return "http://localhost:" + port + "/mcp-oauth/callback", false
	}
	public := s.mcpOAuthPublicURL
	parsed, err := url.Parse(public)
	if err != nil || public == "" || parsed.Scheme != "https" || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", true
	}
	return public + "/mcp-oauth/callback", false
}

func mcpOAuthID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "oauth_" + base64.RawURLEncoding.EncodeToString(buf), nil
}
