package httpapi_test

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	fake "github.com/OrlojHQ/meridian/internal/testutil/fakeprovider"
	"github.com/OrlojHQ/meridian/pkg/client"
)

type staticClock struct{ now time.Time }

func (c staticClock) Now() time.Time { return c.now }

type apiIdleTTLProvider struct {
	*fake.Provider
	ttl time.Duration

	mu         sync.Mutex
	expires    time.Time
	resourceID string
}

func (p *apiIdleTTLProvider) Create(ctx context.Context, req ports.CreateCapsuleRequest) (ports.ProviderResource, error) {
	res, err := p.Provider.Create(ctx, req)
	if err == nil {
		p.mu.Lock()
		p.resourceID = res.ID
		p.mu.Unlock()
	}
	return res, err
}

func (p *apiIdleTTLProvider) ExtendLifetime(context.Context, string) error { return nil }
func (p *apiIdleTTLProvider) IdleTTL() time.Duration                       { return p.ttl }
func (p *apiIdleTTLProvider) RuntimeExpiresAt(string) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.expires, !p.expires.IsZero()
}

func (p *apiIdleTTLProvider) expireCurrent() {
	p.mu.Lock()
	id := p.resourceID
	p.expires = time.Time{}
	p.mu.Unlock()
	p.Provider.Set(id, ports.ProviderDeleted, "")
}

func TestCapsuleAPIExposesExpiresAtAndRuntimeGoneCode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	clk := staticClock{now: now}
	idSource := &ids{}
	provider := &apiIdleTTLProvider{
		Provider: fake.New(fake.Options{}),
		ttl:      24 * time.Hour,
		expires:  now.Add(24 * time.Hour),
	}
	reconciler := app.NewReconciler(store, provider, clk, idSource)
	service := app.NewService(store, clk, idSource, reconciler)
	service.ConfigureRuntimeLifetime(provider)
	reconciler.ConfigureRuntimeGone(service.FailRemovedRuntimeRuns)
	reconciler.Start(ctx)
	defer reconciler.Close()

	caps, err := provider.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	apiTokenValue := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	apiToken, err := apiauth.ParseToken(apiTokenValue)
	if err != nil {
		t.Fatal(err)
	}
	handler := httpapi.NewWithCapabilities(service, caps, apiToken)
	handler.SetReady(true)
	server := httptest.NewServer(handler)
	defer server.Close()
	api, err := client.NewClient(server.URL, testSecuritySource{token: apiTokenValue})
	if err != nil {
		t.Fatal(err)
	}

	projRes, err := api.CreateProject(ctx, &client.CreateProjectRequest{Name: "proj"}, client.CreateProjectParams{IdempotencyKey: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	project := projRes.(*client.ProjectHeaders).Response
	capRes, err := api.CreateCapsule(ctx, &client.CreateCapsuleRequest{Name: "cap"}, client.CreateCapsuleParams{
		ProjectId: project.ID, IdempotencyKey: "c1",
	})
	if err != nil {
		t.Fatal(err)
	}
	created := capRes.(*client.CapsuleHeaders).Response

	// Wait until Ready and verify expiresAt is returned.
	ready := waitState(t, ctx, api, created.ID, client.CapsuleStateReady)
	if !ready.ExpiresAt.Set || !ready.ExpiresAt.Value.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("expiresAt = %+v, want %v", ready.ExpiresAt, now.Add(24*time.Hour))
	}

	// Pause, expire the provider resource, then wake -> expect failureCode=runtime_gone.
	if _, err := api.PauseCapsule(ctx, &client.LifecycleMutationRequest{ExpectedResourceVersion: ready.ResourceVersion},
		client.PauseCapsuleParams{CapsuleId: ready.ID, IdempotencyKey: "pause-1"}); err != nil {
		t.Fatal(err)
	}
	paused := waitState(t, ctx, api, created.ID, client.CapsuleStatePaused)
	provider.expireCurrent()

	if _, err := api.ResumeCapsule(ctx, &client.LifecycleMutationRequest{ExpectedResourceVersion: paused.ResourceVersion},
		client.ResumeCapsuleParams{CapsuleId: paused.ID, IdempotencyKey: "resume-1"}); err != nil {
		t.Fatal(err)
	}
	failed := waitState(t, ctx, api, created.ID, client.CapsuleStateFailed)
	if !failed.FailureCode.Set || failed.FailureCode.Value != client.CapsuleFailureCodeRuntimeGone {
		t.Fatalf("failureCode = %+v, want runtime_gone", failed.FailureCode)
	}
	if !failed.Failure.Set || failed.Failure.Value != "Capsule runtime expired after 24 idle hours; workspace was removed." {
		t.Fatalf("failure = %+v", failed.Failure)
	}

	// Retry (Start fresh) returns 202 and transitions to Creating.
	retryRes, err := api.RetryCapsule(ctx, &client.LifecycleMutationRequest{ExpectedResourceVersion: failed.ResourceVersion},
		client.RetryCapsuleParams{CapsuleId: failed.ID, IdempotencyKey: "retry-fresh"})
	if err != nil {
		t.Fatalf("RetryCapsule: %v", err)
	}
	accepted, ok := retryRes.(*client.CapsuleAcceptedHeaders)
	if !ok {
		t.Fatalf("RetryCapsule response = %T, want *client.CapsuleAcceptedHeaders", retryRes)
	}
	if accepted.Response.State != client.CapsuleStateCreating {
		t.Fatalf("recreated state = %s, want Creating", accepted.Response.State)
	}
}
