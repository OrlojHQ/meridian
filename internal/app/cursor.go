package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/cursorauth"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/providergateway"
)

// Standalone Cursor account connections (ADR 0073). The daemon owns every
// sign-in secret: the PKCE verifier stays in memory here, and the resulting
// token set (or Cursor User API key + token set) is sealed in the connection
// envelope. Nothing in this file sends a verifier, API key, access token, or
// refresh token to a Capsule, browser, or CLI.

const (
	cursorMaxAttempts       = 8
	cursorRefreshMargin     = 5 * time.Minute
	cursorDefaultName       = "Cursor"
	cursorPollInterval      = 2 * time.Second
	cursorPollCap           = 10 * time.Second
	cursorTerminalRetain    = 15 * time.Minute
	cursorMaxTransientPolls = 5
)

// CursorSignInState is the lifecycle of one standalone Cursor PKCE sign-in.
type CursorSignInState string

const (
	CursorSignInPending   CursorSignInState = "pending"
	CursorSignInCompleted CursorSignInState = "completed"
	CursorSignInFailed    CursorSignInState = "failed"
)

// CursorSignIn is the public view of a standalone Cursor browser sign-in
// attempt. It never includes the PKCE verifier or any token.
type CursorSignIn struct {
	ID               string            `json:"id"`
	AuthorizationURL string            `json:"authorizationUrl"`
	ExpiresAt        time.Time         `json:"expiresAt"`
	State            CursorSignInState `json:"state"`
	ConnectionID     string            `json:"connectionId,omitempty"`
	Account          string            `json:"account,omitempty"`
	Failure          string            `json:"failure,omitempty"`
}

type cursorAttempt struct {
	view        CursorSignIn
	uuid        string
	verifier    string
	connection  string
	starter     principal.Principal
	cancel      context.CancelFunc
	retainUntil time.Time
}

type cursorState struct {
	client *cursorauth.Client
	// pollInterval overrides the background poll cadence in tests.
	pollInterval time.Duration

	mu       sync.Mutex
	attempts map[string]*cursorAttempt
	refresh  map[string]*sync.Mutex
}

// ConfigureCursor enables standalone Cursor connections (Sign in with Cursor
// and Cursor API keys). A nil client uses Cursor's production endpoints.
func (s *Service) ConfigureCursor(client *cursorauth.Client) {
	if client == nil {
		client = cursorauth.New()
	}
	s.cursor = &cursorState{
		client:   client,
		attempts: map[string]*cursorAttempt{},
		refresh:  map[string]*sync.Mutex{},
	}
}

// CursorAvailable reports whether Sign in with Cursor can be offered.
func (s *Service) CursorAvailable() bool {
	return s.cursor != nil && s.gateway != nil && s.secretKey != nil
}

// CloseCursor cancels every in-flight Cursor sign-in poller and wipes verifiers.
func (s *Service) CloseCursor() {
	if s.cursor == nil {
		return
	}
	s.cursor.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.cursor.attempts))
	for id, item := range s.cursor.attempts {
		if item.cancel != nil {
			cancels = append(cancels, item.cancel)
			item.cancel = nil
		}
		item.verifier = ""
		delete(s.cursor.attempts, id)
	}
	s.cursor.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// StartCursorSignIn starts a standalone Cursor PKCE browser sign-in, or
// reauthorization when connectionID names an existing live Cursor connection.
func (s *Service) StartCursorSignIn(ctx context.Context, connectionID string) (CursorSignIn, error) {
	starter, err := principal.Require(ctx)
	if err != nil {
		return CursorSignIn{}, err
	}
	if !s.CursorAvailable() {
		return CursorSignIn{}, domain.ErrUnsupported
	}
	if connectionID != "" {
		err := s.store.View(ctx, func(r ports.Reader) error {
			connection, err := r.GetProviderConnection(ctx, connectionID)
			if err != nil {
				return err
			}
			if connection.Provider != providergateway.Cursor || connection.Revoked {
				return domain.ErrConflict
			}
			return nil
		})
		if err != nil {
			return CursorSignIn{}, err
		}
	}

	state := s.cursor
	now := s.clock.Now().UTC()
	state.mu.Lock()
	state.pruneLocked(now)
	pending := 0
	for _, item := range state.attempts {
		if item.view.State == CursorSignInPending {
			pending++
		}
	}
	state.mu.Unlock()
	if pending >= cursorMaxAttempts {
		return CursorSignIn{}, fmt.Errorf("%w: too many Cursor sign-ins in progress", domain.ErrConflict)
	}

	challenge, err := state.client.NewSignIn()
	if err != nil {
		return CursorSignIn{}, fmt.Errorf("%w: %v", domain.ErrInvalid, err)
	}

	now = s.clock.Now().UTC()
	expiresAt := now.Add(challenge.ExpiresIn)
	pollCtx, cancel := context.WithCancel(context.Background())
	id := s.ids.NewID()
	item := &cursorAttempt{
		uuid:       challenge.UUID,
		verifier:   challenge.Verifier,
		connection: connectionID,
		starter:    starter,
		cancel:     cancel,
		view: CursorSignIn{
			ID:               id,
			AuthorizationURL: challenge.LoginURL,
			ExpiresAt:        expiresAt,
			State:            CursorSignInPending,
		},
	}

	state.mu.Lock()
	state.pruneLocked(now)
	pending = 0
	for _, existing := range state.attempts {
		if existing.view.State == CursorSignInPending {
			pending++
		}
	}
	if pending >= cursorMaxAttempts {
		state.mu.Unlock()
		cancel()
		return CursorSignIn{}, fmt.Errorf("%w: too many Cursor sign-ins in progress", domain.ErrConflict)
	}
	state.attempts[id] = item
	view := item.view
	state.mu.Unlock()

	go s.pollCursorSignIn(pollCtx, id)
	return view, nil
}

// CursorSignInStatus returns a Cursor sign-in attempt's current public view.
func (s *Service) CursorSignInStatus(ctx context.Context, id string) (CursorSignIn, error) {
	if err := requirePrincipal(ctx); err != nil {
		return CursorSignIn{}, err
	}
	if s.cursor == nil {
		return CursorSignIn{}, domain.ErrUnsupported
	}
	s.cursor.mu.Lock()
	defer s.cursor.mu.Unlock()
	s.cursor.pruneLocked(s.clock.Now().UTC())
	item := s.cursor.attempts[id]
	if item == nil || !startedBy(ctx, item.starter) {
		return CursorSignIn{}, domain.ErrNotFound
	}
	return item.view, nil
}

// CancelCursorSignIn stops a pending Cursor sign-in attempt and clears its verifier.
func (s *Service) CancelCursorSignIn(ctx context.Context, id string) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	if s.cursor == nil {
		return domain.ErrUnsupported
	}
	s.cursor.mu.Lock()
	s.cursor.pruneLocked(s.clock.Now().UTC())
	item := s.cursor.attempts[id]
	if item == nil || !startedBy(ctx, item.starter) {
		s.cursor.mu.Unlock()
		return domain.ErrNotFound
	}
	cancel := item.cancel
	item.cancel = nil
	item.verifier = ""
	delete(s.cursor.attempts, id)
	s.cursor.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *Service) pollCursorSignIn(pollCtx context.Context, id string) {
	state := s.cursor
	interval := cursorPollInterval
	if state.pollInterval > 0 {
		interval = state.pollInterval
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
		if item == nil || item.view.State != CursorSignInPending {
			state.mu.Unlock()
			return
		}
		if s.clock.Now().UTC().After(item.view.ExpiresAt) {
			s.finishCursorAttemptLocked(item, CursorSignInFailed, "", "", "Cursor sign-in expired; start again")
			state.mu.Unlock()
			return
		}
		uuid, verifier, connectionID, starter := item.uuid, item.verifier, item.connection, item.starter
		state.mu.Unlock()

		reqCtx, reqCancel := context.WithTimeout(pollCtx, 30*time.Second)
		set, err := state.client.PollLogin(reqCtx, uuid, verifier)
		reqCancel()

		if pollCtx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, cursorauth.ErrPending):
			transient = 0
			if state.pollInterval <= 0 && interval < cursorPollCap {
				interval = min(interval+time.Second, cursorPollCap)
			}
			continue
		case err != nil:
			if errors.Is(err, cursorauth.ErrDenied) || errors.Is(err, cursorauth.ErrExpired) || errors.Is(err, cursorauth.ErrInvalidGrant) {
				s.failCursorAttempt(id, cursorFailure(err))
				return
			}
			transient++
			if transient >= cursorMaxTransientPolls {
				s.failCursorAttempt(id, cursorFailure(err))
				return
			}
			continue
		}

		saveCtx, saveCancel := context.WithTimeout(principal.With(pollCtx, starter), 30*time.Second)
		connection, err := s.saveCursor(saveCtx, connectionID, cursorDefaultName, set, providergateway.CredentialOAuth, true)
		saveCancel()
		if err != nil {
			s.failCursorAttempt(id, cursorFailure(err))
			return
		}
		state.mu.Lock()
		if current := state.attempts[id]; current != nil && current.view.State == CursorSignInPending {
			s.finishCursorAttemptLocked(current, CursorSignInCompleted, connection.ID, connection.Account, "")
		}
		state.mu.Unlock()
		return
	}
}

func (s *Service) failCursorAttempt(id, failure string) {
	state := s.cursor
	state.mu.Lock()
	defer state.mu.Unlock()
	if item := state.attempts[id]; item != nil && item.view.State == CursorSignInPending {
		s.finishCursorAttemptLocked(item, CursorSignInFailed, "", "", failure)
	}
}

func (s *Service) finishCursorAttemptLocked(item *cursorAttempt, next CursorSignInState, connectionID, account, failure string) {
	item.view.State = next
	item.view.ConnectionID = connectionID
	item.view.Account = account
	item.view.Failure = failure
	item.verifier = ""
	if item.cancel != nil {
		item.cancel()
		item.cancel = nil
	}
	item.retainUntil = s.clock.Now().UTC().Add(cursorTerminalRetain)
}

func (state *cursorState) pruneLocked(now time.Time) {
	for id, item := range state.attempts {
		switch item.view.State {
		case CursorSignInPending:
			if now.After(item.view.ExpiresAt) {
				if item.cancel != nil {
					item.cancel()
					item.cancel = nil
				}
				item.verifier = ""
				delete(state.attempts, id)
			}
		default:
			if !item.retainUntil.IsZero() && now.After(item.retainUntil) {
				delete(state.attempts, id)
			}
		}
	}
}

func cursorFailure(err error) string {
	switch {
	case errors.Is(err, cursorauth.ErrDenied):
		return "Cursor sign-in was declined"
	case errors.Is(err, cursorauth.ErrExpired):
		return "Cursor sign-in expired; start again"
	case errors.Is(err, cursorauth.ErrInvalidGrant):
		return "Cursor rejected the credential; check it or sign in again"
	case errors.Is(err, domain.ErrConflict):
		return "The connection changed during sign-in; start again"
	}
	message := err.Error()
	if len(message) > 200 {
		message = message[:200]
	}
	return message
}

func cursorAccountLabel(set cursorauth.TokenSet) string {
	if set.Email != "" {
		return set.Email
	}
	return set.Subject
}

func (s *Service) saveCursor(ctx context.Context, connectionID, defaultName string, set cursorauth.TokenSet, credentialKind string, isSignIn bool) (domain.ProviderConnection, error) {
	plain, err := json.Marshal(set)
	if err != nil {
		return domain.ProviderConnection{}, err
	}
	defer wipe(plain)
	action := domain.AuditConnectionPut
	if isSignIn {
		action = domain.AuditConnectionSignIn
	}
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
			name := defaultName
			if name == "" {
				name = cursorDefaultName
			}
			result = domain.ProviderConnection{
				OwnerUserID: owner,
				ID:          s.ids.NewID(),
				Provider:    providergateway.Cursor,
				Name:        name,
				CreatedAt:   s.clock.Now().UTC(),
			}
		} else {
			var err error
			result, err = tx.GetProviderConnection(ctx, connectionID)
			if err != nil {
				return err
			}
			if result.Provider != providergateway.Cursor || result.Revoked {
				return domain.ErrConflict
			}
			if defaultName != "" && !isSignIn {
				result.Name = defaultName
			}
		}
		result.ResourceVersion++
		result.CredentialGeneration++
		result.CredentialKind = credentialKind
		result.Account, result.NeedsSignIn = cursorAccountLabel(set), false
		result.KeyID = s.secretKey.ID
		var err error
		result.Nonce, result.Ciphertext, err = s.secretKey.SealSetup(connectionEnvelopeID(result), plain)
		if err != nil {
			return err
		}
		if err := tx.PutProviderConnection(ctx, result); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, action, "provider_connection", result.ID); err != nil {
			return err
		}
		return s.appendEvent(ctx, tx, "provider_connection", result.ID, "provider_connection.updated", result.ResourceVersion, nil)
	})
	s.auditFailure(ctx, action, "provider_connection", connectionID, err)
	if err == nil && s.gateway != nil {
		s.gateway.ForgetPlanUsage(result.ID)
	}
	return result, err
}

func (s *Service) cursorTokens(ctx context.Context, id string) (domain.ProviderConnection, cursorauth.TokenSet, error) {
	var connection domain.ProviderConnection
	var set cursorauth.TokenSet
	err := s.store.View(ctx, func(r ports.Reader) error {
		var err error
		connection, err = r.GetProviderConnection(ctx, id)
		if err != nil {
			return err
		}
		if connection.Provider != providergateway.Cursor || connection.Revoked {
			return domain.ErrConflict
		}
		set, err = s.openCursor(connection)
		return err
	})
	return connection, set, err
}

func (s *Service) openCursor(connection domain.ProviderConnection) (cursorauth.TokenSet, error) {
	var set cursorauth.TokenSet
	raw, err := s.secretKey.OpenSetup(connectionEnvelopeID(connection), connection.KeyID, connection.Nonce, connection.Ciphertext)
	if err != nil {
		return set, err
	}
	defer wipe(raw)
	if err := json.Unmarshal(raw, &set); err != nil || (set.AccessToken == "" && set.RefreshToken == "" && set.APIKey == "") {
		return cursorauth.TokenSet{}, errors.New("Cursor connection credentials are unreadable")
	}
	return set, nil
}

func (state *cursorState) refreshLock(id string) *sync.Mutex {
	state.mu.Lock()
	defer state.mu.Unlock()
	lock := state.refresh[id]
	if lock == nil {
		lock = &sync.Mutex{}
		state.refresh[id] = lock
	}
	return lock
}

func (s *Service) cursorUpstream(ctx context.Context, id string) (providergateway.Upstream, error) {
	key, err := s.cursorAccess(ctx, id, false)
	if err != nil {
		return providergateway.Upstream{}, err
	}
	return providergateway.Upstream{Key: key, Refresh: func(ctx context.Context) (string, error) {
		return s.cursorAccess(ctx, id, true)
	}}, nil
}

func (s *Service) cursorAccess(ctx context.Context, id string, force bool) (string, error) {
	if s.cursor == nil {
		return "", domain.ErrUnsupported
	}
	lock := s.cursor.refreshLock(id)
	lock.Lock()
	defer lock.Unlock()
	connection, set, err := s.cursorTokens(ctx, id)
	if err != nil {
		return "", err
	}
	if connection.NeedsSignIn {
		return "", providergateway.ErrSignInRequired
	}
	now := s.clock.Now()
	if !force && set.AccessToken != "" && set.ExpiresAt.After(now.Add(cursorRefreshMargin)) {
		return set.AccessToken, nil
	}
	next, err := s.cursor.client.Refresh(ctx, set)
	if errors.Is(err, cursorauth.ErrInvalidGrant) {
		if markErr := s.markCursorSignIn(ctx, connection); markErr != nil {
			return "", markErr
		}
		return "", providergateway.ErrSignInRequired
	}
	if err != nil {
		if !force && set.AccessToken != "" && set.ExpiresAt.After(now) {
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
		return tx.PutProviderConnection(ctx, current)
	})
	if err != nil {
		return "", err
	}
	return next.AccessToken, nil
}

func (s *Service) markCursorSignIn(ctx context.Context, seen domain.ProviderConnection) error {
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

// putCursorConnection handles creating/updating a Cursor API-key connection,
// renaming an existing Cursor connection, or revoking/signing out.
func (s *Service) putCursorConnection(ctx context.Context, id, name string, input ConnectionInput) (domain.ProviderConnection, error) {
	if s.cursor == nil {
		return domain.ProviderConnection{}, domain.ErrUnsupported
	}
	if input.BaseURL != "" || input.DefaultModel != "" || input.AllowPrivateHTTP || len(input.ReasoningEfforts) != 0 || (input.CredentialKind != "" && input.CredentialKind != providergateway.CredentialAPIKey) {
		return domain.ProviderConnection{}, fmt.Errorf("%w: a Cursor connection uses Cursor's official endpoint and accepts a Cursor sign-in or API key", domain.ErrInvalid)
	}
	key := strings.TrimSpace(input.APIKey)
	if len(key) > 4096 || strings.ContainsAny(key, "\r\n\x00") {
		return domain.ProviderConnection{}, fmt.Errorf("%w: invalid Cursor API key", domain.ErrInvalid)
	}

	// Creating a new Cursor connection via PUT requires a Cursor API key;
	// browser sign-in goes through StartCursorSignIn.
	if id == "" {
		if input.Revoked {
			return domain.ProviderConnection{}, fmt.Errorf("%w: cannot create a revoked connection", domain.ErrInvalid)
		}
		if len(key) < 8 {
			return domain.ProviderConnection{}, fmt.Errorf("%w: provide a Cursor API key or use Sign in with Cursor", domain.ErrInvalid)
		}
		set, err := s.cursor.client.ExchangeAPIKey(ctx, key)
		if err != nil {
			if errors.Is(err, cursorauth.ErrInvalidGrant) {
				return domain.ProviderConnection{}, fmt.Errorf("%w: Cursor rejected that API key", domain.ErrInvalid)
			}
			return domain.ProviderConnection{}, fmt.Errorf("%w: %v", domain.ErrInvalid, err)
		}
		return s.saveCursor(ctx, "", name, set, "", false)
	}

	// Replacing credentials on an existing live Cursor connection with a new API key.
	if !input.Revoked && key != "" {
		if len(key) < 8 {
			return domain.ProviderConnection{}, fmt.Errorf("%w: invalid Cursor API key", domain.ErrInvalid)
		}
		var existing domain.ProviderConnection
		err := s.store.View(ctx, func(r ports.Reader) error {
			var err error
			existing, err = r.GetProviderConnection(ctx, id)
			return err
		})
		if err != nil {
			return domain.ProviderConnection{}, err
		}
		if existing.ResourceVersion != input.ExpectedResourceVersion || existing.Provider != providergateway.Cursor || existing.Revoked {
			return domain.ProviderConnection{}, domain.ErrConflict
		}
		set, err := s.cursor.client.ExchangeAPIKey(ctx, key)
		if err != nil {
			if errors.Is(err, cursorauth.ErrInvalidGrant) {
				return domain.ProviderConnection{}, fmt.Errorf("%w: Cursor rejected that API key", domain.ErrInvalid)
			}
			return domain.ProviderConnection{}, fmt.Errorf("%w: %v", domain.ErrInvalid, err)
		}
		return s.saveCursor(ctx, id, name, set, "", false)
	}

	// Rename or revoke an existing Cursor connection.
	var result domain.ProviderConnection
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
			return fmt.Errorf("%w: this Cursor connection is revoked; sign in or save a new API key", domain.ErrConflict)
		}
		result.Name = name
		result.ResourceVersion++
		if input.Revoked {
			result.Revoked, result.NeedsSignIn = true, false
			result.CredentialGeneration++
			result.KeyID = s.secretKey.ID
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
	return result, nil
}
