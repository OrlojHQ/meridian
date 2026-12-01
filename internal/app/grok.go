package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/grokauth"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/providergateway"
)

// Grok account connections (ADR 0072). The daemon owns every sign-in secret:
// the RFC 8628 device_code stays in memory here, and the resulting rotating
// token set is sealed in the connection envelope. Nothing in this file sends
// a device_code, access_token, or refresh_token to a Capsule, the browser, or
// the CLI.

const (
	grokMaxAttempts       = 8
	grokRefreshMargin     = 5 * time.Minute
	grokDefaultName       = "Grok"
	grokRevokeAttempts    = 3
	grokSlowDownStep      = 5 * time.Second
	grokPollCap           = 30 * time.Second
	grokTerminalRetain    = 15 * time.Minute
	grokMaxTransientPolls = 5
)

// GrokSignInState is the lifecycle of one Grok device-code sign-in attempt.
type GrokSignInState string

const (
	GrokSignInPending   GrokSignInState = "pending"
	GrokSignInCompleted GrokSignInState = "completed"
	GrokSignInFailed    GrokSignInState = "failed"
)

// GrokSignIn is the public view of a device-code sign-in attempt. It never
// includes device_code or any OAuth token.
type GrokSignIn struct {
	ID                      string          `json:"id"`
	VerificationURI         string          `json:"verificationUri"`
	VerificationURIComplete string          `json:"verificationUriComplete,omitempty"`
	UserCode                string          `json:"userCode"`
	ExpiresAt               time.Time       `json:"expiresAt"`
	State                   GrokSignInState `json:"state"`
	ConnectionID            string          `json:"connectionId,omitempty"`
	Account                 string          `json:"account,omitempty"`
	Failure                 string          `json:"failure,omitempty"`
}

type grokAttempt struct {
	view        GrokSignIn
	deviceCode  string
	connection  string
	surface     string
	starter     principal.Principal
	cancel      context.CancelFunc
	retainUntil time.Time
}

type grokState struct {
	client *grokauth.Client
	// pollInterval overrides the server poll interval in tests.
	pollInterval time.Duration

	mu       sync.Mutex
	attempts map[string]*grokAttempt
	refresh  map[string]*sync.Mutex
}

// ConfigureGrok enables Sign in with Grok. A nil client uses SpaceXAI's
// production authorization server.
func (s *Service) ConfigureGrok(client *grokauth.Client) {
	if client == nil {
		client = grokauth.New()
	}
	s.grok = &grokState{
		client:   client,
		attempts: map[string]*grokAttempt{},
		refresh:  map[string]*sync.Mutex{},
	}
}

// GrokAvailable reports whether Sign in with Grok can be offered.
func (s *Service) GrokAvailable() bool {
	return s.grok != nil && s.gateway != nil && s.secretKey != nil
}

// CloseGrok cancels every in-flight Grok device-code poller.
func (s *Service) CloseGrok() {
	if s.grok == nil {
		return
	}
	s.grok.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.grok.attempts))
	for id, item := range s.grok.attempts {
		if item.cancel != nil {
			cancels = append(cancels, item.cancel)
			item.cancel = nil
		}
		item.deviceCode = ""
		delete(s.grok.attempts, id)
	}
	s.grok.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// StartGrokSignIn starts an RFC 8628 device-code sign-in, or reauthorization
// when connectionID names an existing live Grok connection.
func (s *Service) StartGrokSignIn(ctx context.Context, connectionID, surface string) (GrokSignIn, error) {
	starter, err := principal.Require(ctx)
	if err != nil {
		return GrokSignIn{}, err
	}
	if !s.GrokAvailable() {
		return GrokSignIn{}, domain.ErrUnsupported
	}
	if surface != "cli" {
		surface = "ui"
	}
	if connectionID != "" {
		err := s.store.View(ctx, func(r ports.Reader) error {
			connection, err := r.GetProviderConnection(ctx, connectionID)
			if err != nil {
				return err
			}
			if connection.Provider != providergateway.Grok || connection.Revoked {
				return domain.ErrConflict
			}
			return nil
		})
		if err != nil {
			return GrokSignIn{}, err
		}
	}

	state := s.grok
	now := s.clock.Now().UTC()
	state.mu.Lock()
	state.pruneLocked(now)
	pending := 0
	for _, item := range state.attempts {
		if item.view.State == GrokSignInPending {
			pending++
		}
	}
	state.mu.Unlock()
	if pending >= grokMaxAttempts {
		return GrokSignIn{}, fmt.Errorf("%w: too many Grok sign-ins in progress", domain.ErrConflict)
	}

	code, err := state.client.RequestDeviceCode(ctx, surface)
	if err != nil {
		return GrokSignIn{}, fmt.Errorf("%w: %v", domain.ErrInvalid, err)
	}

	now = s.clock.Now().UTC()
	expiresAt := now.Add(code.ExpiresIn)
	pollCtx, cancel := context.WithCancel(context.Background())
	id := s.ids.NewID()
	item := &grokAttempt{
		deviceCode: code.DeviceCode,
		connection: connectionID,
		surface:    surface,
		starter:    starter,
		cancel:     cancel,
		view: GrokSignIn{
			ID:                      id,
			VerificationURI:         code.VerificationURI,
			VerificationURIComplete: code.VerificationURIComplete,
			UserCode:                code.UserCode,
			ExpiresAt:               expiresAt,
			State:                   GrokSignInPending,
		},
	}

	state.mu.Lock()
	state.pruneLocked(now)
	pending = 0
	for _, existing := range state.attempts {
		if existing.view.State == GrokSignInPending {
			pending++
		}
	}
	if pending >= grokMaxAttempts {
		state.mu.Unlock()
		cancel()
		return GrokSignIn{}, fmt.Errorf("%w: too many Grok sign-ins in progress", domain.ErrConflict)
	}
	state.attempts[id] = item
	view := item.view
	state.mu.Unlock()

	go s.pollGrokSignIn(pollCtx, id, code.Interval)
	return view, nil
}

// GrokSignInStatus returns a Grok sign-in attempt's current public view.
func (s *Service) GrokSignInStatus(ctx context.Context, id string) (GrokSignIn, error) {
	if err := requirePrincipal(ctx); err != nil {
		return GrokSignIn{}, err
	}
	if s.grok == nil {
		return GrokSignIn{}, domain.ErrUnsupported
	}
	s.grok.mu.Lock()
	defer s.grok.mu.Unlock()
	s.grok.pruneLocked(s.clock.Now().UTC())
	item := s.grok.attempts[id]
	if item == nil || !startedBy(ctx, item.starter) {
		return GrokSignIn{}, domain.ErrNotFound
	}
	return item.view, nil
}

// CancelGrokSignIn stops a pending Grok sign-in attempt and clears its device code.
func (s *Service) CancelGrokSignIn(ctx context.Context, id string) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	if s.grok == nil {
		return domain.ErrUnsupported
	}
	s.grok.mu.Lock()
	s.grok.pruneLocked(s.clock.Now().UTC())
	item := s.grok.attempts[id]
	if item == nil || !startedBy(ctx, item.starter) {
		s.grok.mu.Unlock()
		return domain.ErrNotFound
	}
	cancel := item.cancel
	item.cancel = nil
	item.deviceCode = ""
	delete(s.grok.attempts, id)
	s.grok.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *Service) pollGrokSignIn(pollCtx context.Context, id string, serverInterval time.Duration) {
	state := s.grok
	interval := serverInterval
	step := grokSlowDownStep
	if state.pollInterval > 0 {
		interval = state.pollInterval
		step = state.pollInterval
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}

	transient := 0
	for {
		timer := time.NewTimer(interval)
		select {
		case <-pollCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		state.mu.Lock()
		item := state.attempts[id]
		if item == nil || item.view.State != GrokSignInPending {
			state.mu.Unlock()
			return
		}
		if s.clock.Now().UTC().After(item.view.ExpiresAt) {
			s.finishGrokAttemptLocked(item, GrokSignInFailed, "", "", "Grok sign-in code expired; start again")
			state.mu.Unlock()
			return
		}
		deviceCode, surface, connectionID, starter := item.deviceCode, item.surface, item.connection, item.starter
		state.mu.Unlock()

		reqCtx, reqCancel := context.WithTimeout(pollCtx, 30*time.Second)
		set, err := state.client.PollDeviceToken(reqCtx, deviceCode, surface)
		reqCancel()

		if pollCtx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, grokauth.ErrPending):
			transient = 0
			continue
		case errors.Is(err, grokauth.ErrSlowDown):
			transient = 0
			interval = min(interval+step, grokPollCap)
			continue
		case err != nil:
			if errors.Is(err, grokauth.ErrDenied) || errors.Is(err, grokauth.ErrExpired) || errors.Is(err, grokauth.ErrInvalidGrant) {
				s.failGrokAttempt(id, grokFailure(err))
				return
			}
			transient++
			if transient >= grokMaxTransientPolls {
				s.failGrokAttempt(id, grokFailure(err))
				return
			}
			continue
		}

		saveCtx, saveCancel := context.WithTimeout(principal.With(pollCtx, starter), 30*time.Second)
		connection, err := s.saveGrok(saveCtx, connectionID, set)
		saveCancel()
		if err != nil {
			s.failGrokAttempt(id, grokFailure(err))
			return
		}
		state.mu.Lock()
		if current := state.attempts[id]; current != nil && current.view.State == GrokSignInPending {
			s.finishGrokAttemptLocked(current, GrokSignInCompleted, connection.ID, connection.Account, "")
		}
		state.mu.Unlock()
		return
	}
}

func (s *Service) failGrokAttempt(id, failure string) {
	state := s.grok
	state.mu.Lock()
	defer state.mu.Unlock()
	if item := state.attempts[id]; item != nil && item.view.State == GrokSignInPending {
		s.finishGrokAttemptLocked(item, GrokSignInFailed, "", "", failure)
	}
}

func (s *Service) finishGrokAttemptLocked(item *grokAttempt, next GrokSignInState, connectionID, account, failure string) {
	item.view.State = next
	item.view.ConnectionID = connectionID
	item.view.Account = account
	item.view.Failure = failure
	item.deviceCode = ""
	if item.cancel != nil {
		item.cancel()
		item.cancel = nil
	}
	item.retainUntil = s.clock.Now().UTC().Add(grokTerminalRetain)
}

func (state *grokState) pruneLocked(now time.Time) {
	for id, item := range state.attempts {
		switch item.view.State {
		case GrokSignInPending:
			if now.After(item.view.ExpiresAt) {
				if item.cancel != nil {
					item.cancel()
					item.cancel = nil
				}
				item.deviceCode = ""
				delete(state.attempts, id)
			}
		default:
			if !item.retainUntil.IsZero() && now.After(item.retainUntil) {
				delete(state.attempts, id)
			}
		}
	}
}

func grokFailure(err error) string {
	switch {
	case errors.Is(err, grokauth.ErrDenied):
		return "Grok sign-in was declined"
	case errors.Is(err, grokauth.ErrExpired):
		return "Grok sign-in code expired; start again"
	case errors.Is(err, grokauth.ErrInvalidGrant):
		return "Grok rejected the sign-in; start again"
	case errors.Is(err, domain.ErrConflict):
		return "The connection changed during sign-in; start again"
	}
	message := err.Error()
	if len(message) > 200 {
		message = message[:200]
	}
	return message
}

func grokAccountLabel(set grokauth.TokenSet) string {
	if set.Email != "" {
		return set.Email
	}
	return set.Subject
}

// saveGrok stores a completed sign-in as a new connection, or as a
// reauthorization of connectionID.
func (s *Service) saveGrok(ctx context.Context, connectionID string, set grokauth.TokenSet) (domain.ProviderConnection, error) {
	plain, err := json.Marshal(set)
	if err != nil {
		return domain.ProviderConnection{}, err
	}
	defer wipe(plain)
	var result domain.ProviderConnection
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		if connectionID == "" {
			items, err := tx.ListProviderConnections(ctx)
			if err != nil {
				return err
			}
			if len(items) >= 128 {
				return domain.ErrConflict
			}
			owner, err := ownerOf(ctx)
			if err != nil {
				return err
			}
			result = domain.ProviderConnection{
				OwnerUserID: owner,
				ID:          s.ids.NewID(),
				Provider:    providergateway.Grok,
				Name:        grokDefaultName,
				CreatedAt:   s.clock.Now().UTC(),
			}
		} else {
			var err error
			result, err = tx.GetProviderConnection(ctx, connectionID)
			if err != nil {
				return err
			}
			if result.Provider != providergateway.Grok || result.Revoked {
				return domain.ErrConflict
			}
		}
		result.ResourceVersion++
		result.CredentialGeneration++
		result.Account, result.NeedsSignIn = grokAccountLabel(set), false
		result.KeyID = s.secretKey.ID
		var err error
		result.Nonce, result.Ciphertext, err = s.secretKey.SealSetup(connectionEnvelopeID(result), plain)
		if err != nil {
			return err
		}
		if err := tx.PutProviderConnection(ctx, result); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, domain.AuditConnectionSignIn, "provider_connection", result.ID); err != nil {
			return err
		}
		return s.appendEvent(ctx, tx, "provider_connection", result.ID, "provider_connection.updated", result.ResourceVersion, nil)
	})
	s.auditFailure(ctx, domain.AuditConnectionSignIn, "provider_connection", connectionID, err)
	if err == nil && s.gateway != nil {
		s.gateway.ForgetPlanUsage(result.ID)
	}
	return result, err
}

// grokTokens opens a live Grok connection's token set.
func (s *Service) grokTokens(ctx context.Context, id string) (domain.ProviderConnection, grokauth.TokenSet, error) {
	var connection domain.ProviderConnection
	var set grokauth.TokenSet
	err := s.store.View(ctx, func(r ports.Reader) error {
		var err error
		connection, err = r.GetProviderConnection(ctx, id)
		if err != nil {
			return err
		}
		if connection.Provider != providergateway.Grok || connection.Revoked {
			return domain.ErrConflict
		}
		set, err = s.openGrok(connection)
		return err
	})
	return connection, set, err
}

func (s *Service) openGrok(connection domain.ProviderConnection) (grokauth.TokenSet, error) {
	var set grokauth.TokenSet
	raw, err := s.secretKey.OpenSetup(connectionEnvelopeID(connection), connection.KeyID, connection.Nonce, connection.Ciphertext)
	if err != nil {
		return set, err
	}
	defer wipe(raw)
	if err := json.Unmarshal(raw, &set); err != nil || set.RefreshToken == "" {
		return grokauth.TokenSet{}, errors.New("Grok connection credentials are unreadable")
	}
	return set, nil
}

func (state *grokState) refreshLock(id string) *sync.Mutex {
	state.mu.Lock()
	defer state.mu.Unlock()
	lock := state.refresh[id]
	if lock == nil {
		lock = &sync.Mutex{}
		state.refresh[id] = lock
	}
	return lock
}

// grokUpstream resolves a gateway upstream for a granted Grok account
// connection. The returned Refresh forces rotation after an upstream 401.
func (s *Service) grokUpstream(ctx context.Context, id string) (providergateway.Upstream, error) {
	key, err := s.grokAccess(ctx, id, false)
	if err != nil {
		return providergateway.Upstream{}, err
	}
	return providergateway.Upstream{Key: key, Refresh: func(ctx context.Context) (string, error) {
		return s.grokAccess(ctx, id, true)
	}}, nil
}

// grokAccess returns a current access token, refreshing it near expiry or
// when forced. Refreshes for one connection are serialized so single-use
// rotating refresh tokens are persisted atomically before the next caller
// reads them.
func (s *Service) grokAccess(ctx context.Context, id string, force bool) (string, error) {
	if s.grok == nil {
		return "", domain.ErrUnsupported
	}
	lock := s.grok.refreshLock(id)
	lock.Lock()
	defer lock.Unlock()
	connection, set, err := s.grokTokens(ctx, id)
	if err != nil {
		return "", err
	}
	if connection.NeedsSignIn {
		return "", providergateway.ErrSignInRequired
	}
	now := s.clock.Now()
	if !force && set.ExpiresAt.After(now.Add(grokRefreshMargin)) {
		return set.AccessToken, nil
	}
	next, err := s.grok.client.Refresh(ctx, set)
	if errors.Is(err, grokauth.ErrInvalidGrant) {
		if markErr := s.markGrokSignIn(ctx, connection); markErr != nil {
			return "", markErr
		}
		return "", providergateway.ErrSignInRequired
	}
	if err != nil {
		if !force && set.ExpiresAt.After(now) {
			return set.AccessToken, nil
		}
		return "", err
	}
	plain, err := json.Marshal(next)
	if err != nil {
		return "", err
	}
	defer wipe(plain)
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetProviderConnection(ctx, id)
		if err != nil {
			return err
		}
		if current.Revoked || current.CredentialGeneration != connection.CredentialGeneration {
			return domain.ErrConflict
		}
		current.CredentialGeneration++
		current.KeyID = s.secretKey.ID
		current.Nonce, current.Ciphertext, err = s.secretKey.SealSetup(connectionEnvelopeID(current), plain)
		if err != nil {
			return err
		}
		// Rotation keeps the resource version, so it never conflicts with an
		// operator's rename or revocation.
		return tx.PutProviderConnection(ctx, current)
	})
	if err != nil {
		return "", err
	}
	return next.AccessToken, nil
}

func (s *Service) markGrokSignIn(ctx context.Context, seen domain.ProviderConnection) error {
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetProviderConnection(ctx, seen.ID)
		if err != nil {
			return err
		}
		if current.Revoked || current.CredentialGeneration != seen.CredentialGeneration || current.NeedsSignIn {
			return nil
		}
		current.NeedsSignIn = true
		current.ResourceVersion++
		if err := tx.PutProviderConnection(ctx, current); err != nil {
			return err
		}
		return s.appendEvent(ctx, tx, "provider_connection", current.ID, "provider_connection.updated", current.ResourceVersion, nil)
	})
}

// revokeGrokUpstream revokes a refresh token at auth.x.ai, retrying transient
// errors. It reports whether revocation was confirmed.
func (s *Service) revokeGrokUpstream(ctx context.Context, set grokauth.TokenSet) bool {
	if s.grok == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	delay := 500 * time.Millisecond
	for attempt := range grokRevokeAttempts {
		if s.grok.client.Revoke(ctx, set) == nil {
			return true
		}
		if attempt+1 == grokRevokeAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
		delay *= 2
	}
	return false
}

// putGrokConnection handles the only edits a Grok account connection accepts
// through the connection API: rename and revoke. Its token set comes only
// from a completed sign-in, so it is never replaced here.
func (s *Service) putGrokConnection(ctx context.Context, id, name string, input ConnectionInput) (domain.ProviderConnection, error) {
	if id == "" {
		return domain.ProviderConnection{}, fmt.Errorf("%w: sign in with Grok to create this connection", domain.ErrInvalid)
	}
	if input.APIKey != "" || input.BaseURL != "" || input.DefaultModel != "" || input.AllowPrivateHTTP || len(input.ReasoningEfforts) != 0 || input.CredentialKind != "" {
		return domain.ProviderConnection{}, fmt.Errorf("%w: a Grok account connection takes no key, endpoint, or Claude login type; sign in again to change its account", domain.ErrInvalid)
	}
	var result domain.ProviderConnection
	var tokens *grokauth.TokenSet
	unchanged := false
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		result, err = tx.GetProviderConnection(ctx, id)
		if err != nil {
			return err
		}
		if result.ResourceVersion != input.ExpectedResourceVersion || result.Provider != input.Provider {
			return domain.ErrConflict
		}
		if result.Revoked {
			if input.Revoked && name == result.Name {
				unchanged = true
				return nil
			}
			return fmt.Errorf("%w: this Grok connection is revoked; sign in again to create a new one", domain.ErrConflict)
		}
		result.Name = name
		result.ResourceVersion++
		if input.Revoked {
			if set, openErr := s.openGrok(result); openErr == nil {
				tokens = &set
			}
			result.Revoked, result.NeedsSignIn = true, false
			result.CredentialGeneration++
			result.KeyID = s.secretKey.ID
			// Keep a valid encrypted empty envelope, never old token material.
			result.Nonce, result.Ciphertext, err = s.secretKey.SealSetup(connectionEnvelopeID(result), nil)
			if err != nil {
				return err
			}
		}
		if err := tx.PutProviderConnection(ctx, result); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, input.auditAction(), "provider_connection", result.ID); err != nil {
			return err
		}
		return s.appendEvent(ctx, tx, "provider_connection", result.ID, "provider_connection.updated", result.ResourceVersion, nil)
	})
	s.auditFailure(ctx, input.auditAction(), "provider_connection", id, err)
	if err != nil || !input.Revoked || unchanged {
		return result, err
	}
	s.gateway.Revoke(result.ID, "", "")
	s.gateway.ForgetPlanUsage(result.ID)
	if tokens != nil && s.revokeGrokUpstream(ctx, *tokens) {
		return result, nil
	}
	// Local tokens are gone either way; record that auth.x.ai did not confirm.
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetProviderConnection(ctx, id)
		if err != nil {
			return err
		}
		if current.RevocationUnconfirmed {
			result = current
			return nil
		}
		current.RevocationUnconfirmed = true
		current.ResourceVersion++
		if err := tx.PutProviderConnection(ctx, current); err != nil {
			return err
		}
		result = current
		return s.appendEvent(ctx, tx, "provider_connection", current.ID, "provider_connection.updated", current.ResourceVersion, nil)
	})
	return result, err
}
