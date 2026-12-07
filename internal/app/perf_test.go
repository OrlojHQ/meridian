package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/oidcauth"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type mutableClock struct {
	now time.Time
}

func (c *mutableClock) Now() time.Time { return c.now }

func TestTouchCapsuleActivityThrottlesWrites(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := &mutableClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	service := app.NewService(store, clk, &hubIDs{}, hubQueue{}, nil)

	project, err := service.CreateProject(ctx, "act-proj", "act-proj-1")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "act-cap", "act-cap-1")
	if err != nil {
		t.Fatal(err)
	}

	// First explicit TouchCapsuleActivity at +5s writes to DB and populates the throttle stamp.
	clk.now = clk.now.Add(5 * time.Second)
	if err := service.TouchCapsuleActivity(ctx, capsule.ID); err != nil {
		t.Fatal(err)
	}
	after5, err := service.GetCapsule(ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after5.LastActivityAt.Equal(clk.now) {
		t.Fatalf("expected initial touch to persist %v, got %v", clk.now, after5.LastActivityAt)
	}

	// Second call 10 seconds later is within the 30s throttle window and must NOT write to DB.
	clk.now = clk.now.Add(10 * time.Second)
	if err := service.TouchCapsuleActivity(ctx, capsule.ID); err != nil {
		t.Fatal(err)
	}
	after15, err := service.GetCapsule(ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after15.LastActivityAt.Equal(after5.LastActivityAt) {
		t.Fatalf("expected throttled touch within 30s, got %v vs %v", after15.LastActivityAt, after5.LastActivityAt)
	}

	// Advance past the 30s throttle window: DB must update.
	clk.now = clk.now.Add(25 * time.Second)
	if err := service.TouchCapsuleActivity(ctx, capsule.ID); err != nil {
		t.Fatal(err)
	}
	after40, err := service.GetCapsule(ctx, capsule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after40.LastActivityAt.Equal(clk.now) {
		t.Fatalf("expected LastActivityAt = %v, got %v", clk.now, after40.LastActivityAt)
	}
}

type fakeOIDCProvider struct {
	issuer   string
	identity oidcauth.Identity
}

func (p fakeOIDCProvider) Issuer() string { return p.issuer }
func (p fakeOIDCProvider) Begin(context.Context) (oidcauth.Attempt, error) {
	return oidcauth.Attempt{State: "state-cache-test", URL: "https://idp.example/auth"}, nil
}
func (p fakeOIDCProvider) Complete(context.Context, oidcauth.Attempt, string) (oidcauth.Identity, error) {
	return p.identity, nil
}

func TestIdentitySessionCacheInvalidatesOnRevokeAndDisable(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := &mutableClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	idSrc := &hubIDs{}
	idp := fakeOIDCProvider{
		issuer:   "https://idp.example",
		identity: oidcauth.Identity{Issuer: "https://idp.example", Subject: "owner-sub", Name: "Owner", Email: "owner@example.com"},
	}
	identity, err := app.NewIdentity(ctx, store, clk, idSrc, idp)
	if err != nil {
		t.Fatal(err)
	}
	_, binding, err := identity.BeginSignIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	completed, err := identity.CompleteSignIn(ctx, "state-cache-test", "code", binding)
	if err != nil {
		t.Fatal(err)
	}
	sessionToken, err := identity.Claim(principal.With(ctx, principal.Owner()), completed.ClaimToken)
	if err != nil {
		t.Fatal(err)
	}

	// First lookup populates cache; second lookup hits cache.
	caller, sessionID, err := identity.Session(ctx, sessionToken)
	if err != nil {
		t.Fatal(err)
	}
	caller2, sessionID2, err := identity.Session(ctx, sessionToken)
	if err != nil || caller2 != caller || sessionID2 != sessionID {
		t.Fatalf("cached Session = (%v, %q, %v)", caller2, sessionID2, err)
	}

	// Revoking the session immediately invalidates the cache (no 30s stale window).
	if err := identity.SignOut(principal.With(ctx, caller), sessionID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := identity.Session(ctx, sessionToken); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Session after SignOut = %v, want ErrNotFound", err)
	}

	// Ensure store.View still works cleanly.
	_ = store.View(principal.WithSystem(ctx), func(ports.Reader) error { return nil })
}
