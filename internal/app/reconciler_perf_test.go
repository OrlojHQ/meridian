package app

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type reconcilerTestClock struct{ now time.Time }

func (c *reconcilerTestClock) Now() time.Time { return c.now }

type reconcilerTestIDs struct{ n atomic.Int64 }

func (i *reconcilerTestIDs) NewID() string { return fmt.Sprintf("rec-%d", i.n.Add(1)) }

type concurrentTestProvider struct {
	mu          sync.Mutex
	inFlight    map[domain.CapsuleID]int
	maxPerCap   int
	activeTotal atomic.Int32
	maxTotal    atomic.Int32
	twoActive   chan struct{}
	twoOnce     sync.Once
	release     chan struct{}
	resources   map[string]ports.ProviderResource
}

func newConcurrentTestProvider() *concurrentTestProvider {
	return &concurrentTestProvider{
		inFlight:  make(map[domain.CapsuleID]int),
		twoActive: make(chan struct{}),
		release:   make(chan struct{}),
		resources: make(map[string]ports.ProviderResource),
	}
}

func (p *concurrentTestProvider) Capabilities(context.Context) (ports.ProviderCapabilities, error) {
	return ports.ProviderCapabilities{Version: "test/v1", Pause: true, Isolation: domain.IsolationContainer}, nil
}

func (p *concurrentTestProvider) ResourceID(id domain.CapsuleID) string {
	return "res-" + string(id)
}

func (p *concurrentTestProvider) Create(ctx context.Context, req ports.CreateCapsuleRequest) (ports.ProviderResource, error) {
	p.mu.Lock()
	p.inFlight[req.CapsuleID]++
	if p.inFlight[req.CapsuleID] > p.maxPerCap {
		p.maxPerCap = p.inFlight[req.CapsuleID]
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inFlight[req.CapsuleID]--
		p.mu.Unlock()
	}()

	cur := p.activeTotal.Add(1)
	defer p.activeTotal.Add(-1)
	for {
		prev := p.maxTotal.Load()
		if cur <= prev || p.maxTotal.CompareAndSwap(prev, cur) {
			break
		}
	}
	if cur >= 2 {
		p.twoOnce.Do(func() { close(p.twoActive) })
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return ports.ProviderResource{}, ctx.Err()
	}
	res := ports.ProviderResource{ID: p.ResourceID(req.CapsuleID), State: ports.ProviderReady}
	p.mu.Lock()
	p.resources[res.ID] = res
	p.mu.Unlock()
	return res, nil
}

func (p *concurrentTestProvider) Get(_ context.Context, id string) (ports.ProviderResource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	res, ok := p.resources[id]
	if !ok {
		return ports.ProviderResource{ID: id, State: ports.ProviderDeleted}, nil
	}
	return res, nil
}

func (p *concurrentTestProvider) Pause(_ context.Context, id string) (ports.ProviderResource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := ports.ProviderResource{ID: id, State: ports.ProviderPaused}
	p.resources[id] = res
	return res, nil
}

func (p *concurrentTestProvider) Resume(_ context.Context, id string) (ports.ProviderResource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := ports.ProviderResource{ID: id, State: ports.ProviderReady}
	p.resources[id] = res
	return res, nil
}

func (p *concurrentTestProvider) Delete(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.resources, id)
	return nil
}

func TestReconcilerConcurrentCapsulesAndPerCapsuleSerialization(t *testing.T) {
	ctx, cancel := context.WithCancel(principal.With(context.Background(), principal.Owner()))
	defer cancel()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clk := &reconcilerTestClock{now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	ids := &reconcilerTestIDs{}
	provider := newConcurrentTestProvider()
	reconciler := NewReconciler(store, provider, clk, ids)
	reconciler.Start(ctx)
	defer reconciler.Close()

	svc := NewService(store, clk, ids, reconciler)
	project, err := svc.CreateProject(ctx, "conc-proj", "conc-proj")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := svc.CreateCapsule(ctx, project.ID, "cap-1", "cap-1")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := svc.CreateCapsule(ctx, project.ID, "cap-2", "cap-2")
	if err != nil {
		t.Fatal(err)
	}

	// Prove both distinct capsules enter provider.Create concurrently.
	select {
	case <-provider.twoActive:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected 2 capsules to reconcile concurrently, max concurrent = %d", provider.maxTotal.Load())
	}

	// Enqueue c1 again while it is in-flight to verify per-capsule serialization
	// and requeue without duplicate concurrent execution.
	if err := reconciler.Enqueue(ctx, c1.ID); err != nil {
		t.Fatal(err)
	}
	close(provider.release)

	deadline := time.Now().Add(3 * time.Second)
	for {
		g1, err1 := svc.GetCapsule(ctx, c1.ID)
		g2, err2 := svc.GetCapsule(ctx, c2.ID)
		if err1 == nil && err2 == nil && g1.State == domain.CapsuleReady && g2.State == domain.CapsuleReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("capsules did not become Ready: c1=%v c2=%v", g1.State, g2.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
	provider.mu.Lock()
	maxPerCap := provider.maxPerCap
	provider.mu.Unlock()
	if maxPerCap != 1 {
		t.Fatalf("max concurrent reconciles for same capsule = %d, want 1", maxPerCap)
	}
	if provider.maxTotal.Load() < 2 {
		t.Fatalf("max concurrent capsules = %d, want >= 2", provider.maxTotal.Load())
	}
}
