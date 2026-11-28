package providergateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func claudeUsageHeader(now time.Time) http.Header {
	h := http.Header{}
	h.Set("anthropic-ratelimit-unified-status", "allowed")
	h.Set("anthropic-ratelimit-unified-5h-utilization", "0.62")
	h.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10))
	h.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	h.Set("anthropic-ratelimit-unified-7d-utilization", "0.3068459187383675")
	h.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(now.Add(72*time.Hour).Unix(), 10))
	h.Set("anthropic-ratelimit-unified-7d-status", "allowed")
	h.Set("anthropic-ratelimit-unified-representative-claim", "five_hour")
	return h
}

func TestClaudePlanUsageParsesTheUnifiedHeaders(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	usage, ok := claudePlanUsage(claudeUsageHeader(now), now)
	if !ok {
		t.Fatal("no usage")
	}
	if usage.Status != "allowed" || usage.RepresentativeWindow != PlanWindowFiveHour || !usage.ObservedAt.Equal(now) {
		t.Fatalf("usage = %+v", usage)
	}
	if len(usage.Windows) != 2 {
		t.Fatalf("windows = %+v", usage.Windows)
	}
	five, seven := usage.Windows[0], usage.Windows[1]
	if five.Kind != PlanWindowFiveHour || five.Utilization != 0.62 || five.Status != "allowed" || five.ResetsAt == nil || !five.ResetsAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("five hour = %+v", five)
	}
	if seven.Kind != PlanWindowSevenDay || seven.Utilization < 0.306 || seven.Utilization > 0.307 || seven.ResetsAt == nil {
		t.Fatalf("seven day = %+v", seven)
	}
}

func TestClaudePlanUsageRejectsUnbelievableValues(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for name, edit := range map[string]func(http.Header){
		"negative": func(h http.Header) { h.Set("anthropic-ratelimit-unified-5h-utilization", "-0.1") },
		"nan":      func(h http.Header) { h.Set("anthropic-ratelimit-unified-5h-utilization", "NaN") },
		"huge":     func(h http.Header) { h.Set("anthropic-ratelimit-unified-5h-utilization", "1e9") },
		"text":     func(h http.Header) { h.Set("anthropic-ratelimit-unified-5h-utilization", "62%") },
		"far reset": func(h http.Header) {
			h.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(now.Add(400*24*time.Hour).Unix(), 10))
		},
		"iso reset":   func(h http.Header) { h.Set("anthropic-ratelimit-unified-5h-reset", "2027-01-01T00:00:00Z") },
		"odd status":  func(h http.Header) { h.Set("anthropic-ratelimit-unified-5h-status", "<script>") },
		"long status": func(h http.Header) { h.Set("anthropic-ratelimit-unified-5h-status", strings.Repeat("a", 64)) },
	} {
		t.Run(name, func(t *testing.T) {
			h := claudeUsageHeader(now)
			edit(h)
			usage, ok := claudePlanUsage(h, now)
			if !ok {
				t.Fatal("the other window should still be recorded")
			}
			for _, window := range usage.Windows {
				if window.Kind != PlanWindowFiveHour {
					continue
				}
				if window.Utilization < 0 || window.Utilization > maxUtilization {
					t.Fatalf("utilization %v", window.Utilization)
				}
				if window.ResetsAt != nil && window.ResetsAt.After(now.Add(maxResetAhead)) {
					t.Fatalf("reset %v", window.ResetsAt)
				}
				if window.Status != "" && window.Status != "allowed" {
					t.Fatalf("status %q", window.Status)
				}
			}
		})
	}
	if _, ok := claudePlanUsage(http.Header{"Anthropic-Ratelimit-Unified-Status": {"allowed"}}, now); ok {
		t.Fatal("a response without windows recorded usage")
	}
	h := claudeUsageHeader(now)
	h.Set("anthropic-ratelimit-unified-representative-claim", "seven_day_opus")
	if usage, _ := claudePlanUsage(h, now); usage.RepresentativeWindow != "" {
		t.Fatalf("claim for an unreported window = %q", usage.RepresentativeWindow)
	}
}

func TestGatewayRecordsClaudePlanUsageWithoutRelayingIt(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	var kind atomic.Value
	kind.Store(CredentialOAuth)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for key, values := range claudeUsageHeader(time.Now()) {
			w.Header()[key] = values
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, `{"type":"error","error":{"message":"rate limited"}}`)
	}))
	defer upstream.Close()
	g := New(func(_ context.Context, lease Lease) (Upstream, error) {
		return Upstream{Key: "login", CredentialKind: kind.Load().(string)}, nil
	}, Options{})
	defer g.Close()
	g.client = upstream.Client()
	g.upstream[Anthropic] = upstream.URL
	lease, err := g.Issue(Lease{Provider: Anthropic, Connection: "claude"})
	if err != nil {
		t.Fatal(err)
	}

	response := send(g, "/provider-gateway/anthropic/v1/messages", lease, nil)
	if response.Code != 200 {
		t.Fatalf("gateway %d %s", response.Code, response.Body.String())
	}
	for key := range response.Header() {
		if strings.HasPrefix(strings.ToLower(key), "anthropic-ratelimit") {
			t.Fatalf("usage header relayed to the Capsule: %s", key)
		}
	}
	usage, ok := g.PlanUsage("claude")
	if !ok || len(usage.Windows) != 2 || usage.Windows[0].Utilization != 0.62 {
		t.Fatalf("usage = %+v %v", usage, ok)
	}

	// A save on the connection forgets it.
	g.ForgetPlanUsage("claude")
	if _, ok := g.PlanUsage("claude"); ok {
		t.Fatal("usage survived a credential change")
	}

	// A rate-limited response still records: that is when it matters.
	status.Store(http.StatusTooManyRequests)
	if response := send(g, "/provider-gateway/anthropic/v1/messages", lease, nil); response.Code != http.StatusTooManyRequests {
		t.Fatalf("gateway %d", response.Code)
	}
	if _, ok := g.PlanUsage("claude"); !ok {
		t.Fatal("429 did not record usage")
	}

	// Revoking the connection forgets it.
	g.Revoke("claude", "", "")
	if _, ok := g.PlanUsage("claude"); ok {
		t.Fatal("usage survived revocation")
	}

	// An API key on the same connection records nothing.
	kind.Store(CredentialAPIKey)
	status.Store(http.StatusOK)
	lease, err = g.Issue(Lease{Provider: Anthropic, Connection: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if response := send(g, "/provider-gateway/anthropic/v1/messages", lease, nil); response.Code != 200 {
		t.Fatalf("gateway %d", response.Code)
	}
	if _, ok := g.PlanUsage("claude"); ok {
		t.Fatal("an API key recorded plan usage")
	}
}

func TestPlanUsageFromBeforeACredentialChangeIsDropped(t *testing.T) {
	g := New(nil, Options{})
	now := time.Now()
	usage, _ := claudePlanUsage(claudeUsageHeader(now), now)
	epoch := g.planUsageEpoch("claude")
	g.ForgetPlanUsage("claude")
	g.recordPlanUsage("claude", epoch, usage)
	if _, ok := g.PlanUsage("claude"); ok {
		t.Fatal("a request from before the change recorded usage")
	}
	g.recordPlanUsage("claude", g.planUsageEpoch("claude"), usage)
	older := usage
	older.ObservedAt = now.Add(-time.Minute)
	older.Windows = nil
	g.recordPlanUsage("claude", g.planUsageEpoch("claude"), older)
	if got, _ := g.PlanUsage("claude"); len(got.Windows) != 2 {
		t.Fatal("an older observation replaced a newer one")
	}
}
