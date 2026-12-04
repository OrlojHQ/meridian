package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/oidcauth"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
)

const (
	// Sessions end after 12 hours idle or 7 days, whichever comes first.
	sessionIdleTimeout = 12 * time.Hour
	sessionLifetime    = 7 * 24 * time.Hour
	// sessionTouchInterval bounds last-used writes to one a minute.
	sessionTouchInterval = time.Minute
	sessionCacheTTL      = 30 * time.Second
	signInAttemptTTL     = 10 * time.Minute
	maxSignInAttempts    = 64
	claimTTL             = 10 * time.Minute
	maxPendingClaims     = 8
)

// ErrSignInDenied reports an identity the issuer authenticated that may not
// sign in: it lacks the required group, belongs to a disabled member, or
// arrives before the installation is claimed.
var ErrSignInDenied = errors.New("sign-in is not allowed")

// IdentityProvider is the OIDC relying party Identity signs users in with.
type IdentityProvider interface {
	Issuer() string
	Begin(context.Context) (oidcauth.Attempt, error)
	Complete(context.Context, oidcauth.Attempt, string) (oidcauth.Identity, error)
}

// Identity is the installation's sign-in: its mode, OIDC ceremonies, the
// one-time claim, and user sessions (ADR 0046). It runs before any
// principal exists, so it is not a Service method set: each credential is
// verified first, and only then does it read or write as the system.
type Identity struct {
	store    ports.Store
	clock    ports.Clock
	ids      ports.IDSource
	provider IdentityProvider

	team atomic.Bool

	mu           sync.Mutex
	attempts     map[string]signInAttempt
	claims       map[[32]byte]pendingClaim
	devices      map[[32]byte]*deviceLogin
	rebinds      map[[32]byte]pendingRebind
	handoffs     map[[32]byte]desktopHandoff
	sessionCache map[[32]byte]cachedUserSession
	rebinding    []IdentityRebinding
	disabled     []MemberDisabled
}

type cachedUserSession struct {
	caller         principal.Principal
	sessionID      string
	userID         domain.UserID
	sessionExpires time.Time
	lastUsedAt     time.Time
	validUntil     time.Time
}

type signInAttempt struct {
	rebindDigest [32]byte
	desktop      *DesktopSignIn
	attempt      oidcauth.Attempt
	// binding is the digest of the value the starting browser holds. The
	// callback must present it, so a callback URL from someone else's
	// sign-in cannot sign this browser in as them (login CSRF).
	binding [32]byte
	expires time.Time
}

type pendingClaim struct {
	identity oidcauth.Identity
	expires  time.Time
}

// SignInResult is a completed sign-in: a session token in team mode, a
// claim token before the claim, verification of a break-glass recovery, or
// a desktop handoff for the shell that began the sign-in (ADR 0047).
// Exactly one field is set.
type SignInResult struct {
	SessionToken string
	ClaimToken   string
	RebindReady  bool
	Desktop      *DesktopHandoff
}

// NewIdentity reads the installation's mode. provider is nil when no
// issuer is configured. A claimed installation keeps the issuer it was
// claimed with: configuring another is refused, since members are
// identified by (issuer, subject).
func NewIdentity(ctx context.Context, store ports.Store, clock ports.Clock, ids ports.IDSource, provider IdentityProvider) (*Identity, error) {
	identity := &Identity{
		store: newScopedStore(store, clock), clock: clock, ids: ids, provider: provider,
		attempts: map[string]signInAttempt{}, claims: map[[32]byte]pendingClaim{},
		devices: map[[32]byte]*deviceLogin{}, rebinds: map[[32]byte]pendingRebind{},
		handoffs: map[[32]byte]desktopHandoff{},
	}
	var installation domain.Installation
	if err := identity.store.View(principal.WithSystem(ctx), func(reader ports.Reader) error {
		var err error
		installation, err = reader.GetInstallation(ctx)
		return err
	}); err != nil {
		return nil, fmt.Errorf("read installation mode: %w", err)
	}
	if installation.Mode == domain.TeamMode {
		if provider != nil && provider.Issuer() != installation.OIDCIssuer {
			return nil, fmt.Errorf("the installation was claimed with OIDC issuer %q; configure that issuer", installation.OIDCIssuer)
		}
		identity.team.Store(true)
	}
	return identity, nil
}

// Mode is the installation's mode.
func (i *Identity) Mode() domain.InstallationMode {
	if i != nil && i.team.Load() {
		return domain.TeamMode
	}
	return domain.SingleUserMode
}

// SignInAvailable reports whether an issuer is configured.
func (i *Identity) SignInAvailable() bool { return i != nil && i.provider != nil }

// Claimable reports whether the installation can still be claimed.
func (i *Identity) Claimable() bool { return i.SignInAvailable() && !i.team.Load() }

// BeginSignIn starts an OIDC sign-in. It returns the issuer URL to send the
// browser to and a binding that only the starting browser may hold; the
// callback must present it. Before the claim, the only sign-in is the
// claim's.
func (i *Identity) BeginSignIn(ctx context.Context) (string, string, error) {
	return i.beginSignIn(ctx, nil)
}

func (i *Identity) beginSignIn(ctx context.Context, desktop *DesktopSignIn) (string, string, error) {
	if !i.SignInAvailable() {
		return "", "", domain.ErrUnsupported
	}
	now := i.clock.Now()
	i.mu.Lock()
	i.pruneLocked(now)
	full := len(i.attempts) >= maxSignInAttempts
	i.mu.Unlock()
	if full {
		return "", "", fmt.Errorf("%w: too many sign-ins are waiting", domain.ErrResourceExhausted)
	}
	binding, digest, err := newToken()
	if err != nil {
		return "", "", err
	}
	attempt, err := i.provider.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.attempts[attempt.State] = signInAttempt{desktop: desktop, attempt: attempt, binding: digest, expires: now.Add(signInAttemptTTL)}
	return attempt.URL, binding, nil
}

// CompleteSignIn finishes the sign-in that state names, for the browser
// that holds its binding. The state is single-use: a second callback with
// it, or one with the wrong binding, finds nothing.
func (i *Identity) CompleteSignIn(ctx context.Context, state, code, binding string) (SignInResult, error) {
	if !i.SignInAvailable() {
		return SignInResult{}, domain.ErrUnsupported
	}
	now := i.clock.Now()
	i.mu.Lock()
	i.pruneLocked(now)
	pending, ok := i.attempts[state]
	delete(i.attempts, state)
	i.mu.Unlock()
	if !ok || state == "" {
		return SignInResult{}, domain.ErrNotFound
	}
	// A recovery attempt starts from the break-glass CLI, not this
	// browser, and its callback grants the browser nothing: the caller
	// holding the recovery token completes it. Every other attempt must
	// come back to the browser that started it.
	if pending.rebindDigest == ([32]byte{}) {
		presented := sha256.Sum256([]byte(binding))
		if binding == "" || subtle.ConstantTimeCompare(presented[:], pending.binding[:]) != 1 {
			return SignInResult{}, domain.ErrNotFound
		}
	}
	verified, err := i.provider.Complete(ctx, pending.attempt, code)
	if errors.Is(err, oidcauth.ErrDenied) {
		return SignInResult{}, ErrSignInDenied
	}
	if err != nil {
		return SignInResult{}, fmt.Errorf("%w: sign-in failed", domain.ErrInvalid)
	}
	if pending.rebindDigest != ([32]byte{}) {
		return i.verifyRebind(pending.rebindDigest, verified, i.clock.Now())
	}
	if pending.desktop != nil {
		return i.handOff(*pending.desktop, verified, i.clock.Now())
	}
	return i.finishSignIn(ctx, verified, now)
}

// finishSignIn turns a verified identity into a claim token before the
// claim, or a member session after it.
func (i *Identity) finishSignIn(ctx context.Context, verified oidcauth.Identity, now time.Time) (SignInResult, error) {
	if !i.team.Load() {
		token, digest, err := newToken()
		if err != nil {
			return SignInResult{}, err
		}
		i.mu.Lock()
		defer i.mu.Unlock()
		for key, claim := range i.claims {
			if !now.Before(claim.expires) {
				delete(i.claims, key)
			}
		}
		if len(i.claims) >= maxPendingClaims {
			return SignInResult{}, fmt.Errorf("%w: too many claims are waiting", domain.ErrResourceExhausted)
		}
		i.claims[digest] = pendingClaim{identity: verified, expires: now.Add(claimTTL)}
		return SignInResult{ClaimToken: token}, nil
	}
	token, err := i.signIn(ctx, verified, now)
	if err != nil {
		return SignInResult{}, err
	}
	return SignInResult{SessionToken: token}, nil
}

// signIn finds or creates the member identity names and opens a session.
// Without a required group, every identity the issuer authenticates
// becomes a member on first sign-in (ADR 0046).
func (i *Identity) signIn(ctx context.Context, verified oidcauth.Identity, now time.Time) (string, error) {
	system := principal.WithSystem(ctx)
	var token string
	err := i.store.Transact(system, func(tx ports.Transaction) error {
		user, err := i.memberTx(system, tx, verified, now)
		if err != nil {
			return err
		}
		token, err = i.openSessionTx(system, tx, user.ID, now, domain.AuditSignIn)
		return err
	})
	return token, err
}

// memberTx finds or creates the member a verified identity names, in team
// mode, refreshing display fields; a disabled member is refused.
func (i *Identity) memberTx(system context.Context, tx ports.Transaction, verified oidcauth.Identity, now time.Time) (domain.User, error) {
	installation, err := tx.GetInstallation(system)
	if err != nil {
		return domain.User{}, err
	}
	if installation.Mode != domain.TeamMode || verified.Issuer != installation.OIDCIssuer {
		return domain.User{}, ErrSignInDenied
	}
	user, err := tx.GetUserByIdentity(system, verified.Issuer, verified.Subject)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		user = domain.User{
			ID: domain.UserID("usr_" + i.ids.NewID()), Issuer: verified.Issuer, Subject: verified.Subject,
			DisplayName: verified.Name, Email: verified.Email, Role: domain.UserMember, CreatedAt: now,
		}
		return user, tx.InsertUser(system, user)
	case err != nil:
		return domain.User{}, err
	case !user.DisabledAt.IsZero():
		return domain.User{}, ErrSignInDenied
	}
	return user, tx.UpdateUserProfile(system, user.ID, verified.Name, verified.Email)
}

// openSessionTx stores a new session for user and audits action as that
// user. The token is returned once and only its digest is stored.
func (i *Identity) openSessionTx(ctx context.Context, tx ports.Transaction, user domain.UserID, now time.Time, action domain.AuditAction) (string, error) {
	token, digest, err := newToken()
	if err != nil {
		return "", err
	}
	session := domain.UserSession{
		ID: "ses_" + i.ids.NewID(), TokenDigest: digest, UserID: user,
		CreatedAt: now, LastUsedAt: now, ExpiresAt: now.Add(sessionLifetime),
	}
	if err := tx.InsertUserSession(ctx, session); err != nil {
		return "", err
	}
	if err := i.auditAs(ctx, tx, user, action, "session", session.ID, now); err != nil {
		return "", err
	}
	return token, nil
}

func (i *Identity) auditAs(ctx context.Context, tx ports.Transaction, user domain.UserID, action domain.AuditAction, objectType, objectID string, now time.Time) error {
	actor, ok := principal.User(user)
	if !ok {
		return principal.ErrMissing
	}
	record, _ := auditRecordFor(principal.With(ctx, actor), now, action, objectType, objectID, domain.AuditAllowed)
	return tx.AppendAuditRecord(ctx, record)
}

// Claim binds a claim token's identity to the bootstrap owner and turns on
// team mode (ADR 0046). ctx must be the bootstrap owner, authenticated by
// the installation bearer: the claim needs both the token and the identity.
// It happens once. It returns a session for the owner's browser.
func (i *Identity) Claim(ctx context.Context, claimToken string) (string, error) {
	caller, err := principal.Require(ctx)
	if err != nil {
		return "", err
	}
	if caller.Kind() != principal.KindUser || caller.UserID() != principal.BootstrapOwner || !i.Claimable() {
		return "", domain.ErrNotFound
	}
	now := i.clock.Now()
	digest := sha256.Sum256([]byte(claimToken))
	i.mu.Lock()
	pending, ok := i.claims[digest]
	delete(i.claims, digest)
	i.mu.Unlock()
	if !ok || !now.Before(pending.expires) {
		return "", domain.ErrNotFound
	}
	system := principal.WithSystem(ctx)
	var token string
	err = i.store.Transact(system, func(tx ports.Transaction) error {
		owner := domain.User{
			ID: principal.BootstrapOwner, Issuer: pending.identity.Issuer, Subject: pending.identity.Subject,
			DisplayName: pending.identity.Name, Email: pending.identity.Email,
		}
		if err := tx.ClaimInstallation(system, pending.identity.Issuer, owner, now); err != nil {
			return err
		}
		if err := i.auditAs(system, tx, owner.ID, domain.AuditInstallationClaim, "installation", "installation", now); err != nil {
			return err
		}
		token, err = i.openSessionTx(system, tx, owner.ID, now, domain.AuditSignIn)
		return err
	})
	if err != nil {
		return "", err
	}
	i.team.Store(true)
	return token, nil
}

// Session resolves a session cookie to its user. An unknown, revoked,
// expired, or idle session, or one whose member is disabled, reads as not
// found.
func (i *Identity) Session(ctx context.Context, token string) (principal.Principal, string, error) {
	if !i.team.Load() || token == "" || len(token) > 128 {
		return principal.Principal{}, "", domain.ErrNotFound
	}
	digest := sha256.Sum256([]byte(token))
	now := i.clock.Now()

	i.mu.Lock()
	if i.sessionCache != nil {
		if cached, ok := i.sessionCache[digest]; ok {
			if now.Before(cached.validUntil) && now.Before(cached.sessionExpires) &&
				now.Sub(cached.lastUsedAt) < sessionTouchInterval && now.Sub(cached.lastUsedAt) <= sessionIdleTimeout {
				i.mu.Unlock()
				return cached.caller, cached.sessionID, nil
			}
			delete(i.sessionCache, digest)
		}
	}
	i.mu.Unlock()

	system := principal.WithSystem(ctx)
	var session domain.UserSession
	var user domain.User
	if err := i.store.View(system, func(reader ports.Reader) error {
		var err error
		if session, err = reader.GetUserSessionByDigest(system, digest); err != nil {
			return err
		}
		user, err = reader.GetUser(system, session.UserID)
		return err
	}); err != nil {
		return principal.Principal{}, "", domain.ErrNotFound
	}
	if !session.RevokedAt.IsZero() || !now.Before(session.ExpiresAt) ||
		now.Sub(session.LastUsedAt) > sessionIdleTimeout || !user.DisabledAt.IsZero() {
		return principal.Principal{}, "", domain.ErrNotFound
	}
	lastUsed := session.LastUsedAt
	if now.Sub(session.LastUsedAt) >= sessionTouchInterval {
		if err := i.store.Transact(system, func(tx ports.Transaction) error {
			return tx.TouchUserSession(system, session.ID, now)
		}); err == nil {
			lastUsed = now
		}
	}
	caller, ok := principal.User(user.ID)
	if !ok {
		return principal.Principal{}, "", domain.ErrNotFound
	}
	i.mu.Lock()
	if i.sessionCache == nil {
		i.sessionCache = map[[32]byte]cachedUserSession{}
	}
	if len(i.sessionCache) >= 1024 {
		for k, v := range i.sessionCache {
			if !now.Before(v.validUntil) {
				delete(i.sessionCache, k)
			}
		}
	}
	i.sessionCache[digest] = cachedUserSession{
		caller:         caller,
		sessionID:      session.ID,
		userID:         user.ID,
		sessionExpires: session.ExpiresAt,
		lastUsedAt:     lastUsed,
		validUntil:     now.Add(sessionCacheTTL),
	}
	i.mu.Unlock()
	return caller, session.ID, nil
}

func (i *Identity) invalidateSessionByID(sessionID string) {
	if sessionID == "" {
		return
	}
	i.mu.Lock()
	for k, v := range i.sessionCache {
		if v.sessionID == sessionID {
			delete(i.sessionCache, k)
		}
	}
	i.mu.Unlock()
}

func (i *Identity) invalidateUserSessions(userID domain.UserID) {
	if userID == "" {
		return
	}
	i.mu.Lock()
	for k, v := range i.sessionCache {
		if v.userID == userID {
			delete(i.sessionCache, k)
		}
	}
	i.mu.Unlock()
}

// SignOut revokes the caller's current session.
func (i *Identity) SignOut(ctx context.Context, sessionID string) error {
	return i.revoke(ctx, sessionID, domain.AuditSignOut)
}

// RevokeSession revokes one of the caller's own sessions.
func (i *Identity) RevokeSession(ctx context.Context, sessionID string) error {
	return i.revoke(ctx, sessionID, domain.AuditSessionRevoke)
}

func (i *Identity) revoke(ctx context.Context, sessionID string, action domain.AuditAction) error {
	caller, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	if caller.Kind() != principal.KindUser {
		return domain.ErrNotFound
	}
	now := i.clock.Now()
	err = i.store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.RevokeUserSession(ctx, sessionID, now); err != nil {
			return err
		}
		record, ok := auditRecordFor(ctx, now, action, "session", sessionID, domain.AuditAllowed)
		if !ok {
			return principal.ErrMissing
		}
		return tx.AppendAuditRecord(ctx, record)
	})
	if err == nil {
		i.invalidateSessionByID(sessionID)
	}
	return err
}

// Sessions lists the caller's sessions, newest first.
func (i *Identity) Sessions(ctx context.Context) ([]domain.UserSession, error) {
	caller, err := principal.Require(ctx)
	if err != nil {
		return nil, err
	}
	if caller.Kind() != principal.KindUser {
		return nil, domain.ErrNotFound
	}
	var sessions []domain.UserSession
	err = i.store.View(ctx, func(reader ports.Reader) error {
		var err error
		sessions, err = reader.ListUserSessions(ctx, caller.UserID())
		return err
	})
	return sessions, err
}

// Member returns the caller's own membership row.
func (i *Identity) Member(ctx context.Context) (domain.User, error) {
	caller, err := principal.Require(ctx)
	if err != nil {
		return domain.User{}, err
	}
	if caller.Kind() != principal.KindUser {
		return domain.User{}, domain.ErrNotFound
	}
	var user domain.User
	err = i.store.View(ctx, func(reader ports.Reader) error {
		var err error
		user, err = reader.GetUser(ctx, caller.UserID())
		return err
	})
	return user, err
}

// RecordBreakGlass audits one use of the installation bearer in team mode.
// Recording is best effort and never blocks the request.
func (i *Identity) RecordBreakGlass(ctx context.Context, route string) {
	if len(route) > 256 {
		route = route[:256]
	}
	record, ok := auditRecordFor(principal.With(ctx, principal.BreakGlass()), i.clock.Now(),
		domain.AuditBreakGlassUse, "route", route, domain.AuditAllowed)
	if !ok {
		return
	}
	system := principal.WithSystem(context.WithoutCancel(ctx))
	_ = i.store.Transact(system, func(tx ports.Transaction) error {
		return tx.AppendAuditRecord(system, record)
	})
}

func (i *Identity) pruneLocked(now time.Time) {
	for digest, handoff := range i.handoffs {
		if !now.Before(handoff.expires) {
			delete(i.handoffs, digest)
		}
	}
	for digest, pending := range i.rebinds {
		if !now.Before(pending.expires) {
			delete(i.rebinds, digest)
		}
	}

	for state, attempt := range i.attempts {
		if !now.Before(attempt.expires) {
			delete(i.attempts, state)
		}
	}
}

func newToken() (string, [32]byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", [32]byte{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	return token, sha256.Sum256([]byte(token)), nil
}
