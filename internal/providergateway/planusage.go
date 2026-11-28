package providergateway

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

// Plan usage (ADR 0067). A Claude subscription response carries the
// rolling-window state Claude Code itself shows in /usage. The gateway reads
// a fixed set of those headers on official Anthropic oauth connections and
// keeps the latest snapshot per connection in memory. Nothing is relayed to
// the Capsule, and the request is unchanged.

const (
	// PlanWindowFiveHour is the rolling session window.
	PlanWindowFiveHour = "five_hour"
	// PlanWindowSevenDay is the rolling weekly window.
	PlanWindowSevenDay = "seven_day"

	unifiedPrefix = "Anthropic-Ratelimit-Unified-"
	// maxUtilization bounds a reported fraction. Usage past the limit can
	// exceed 1; anything far above that is not a believable report.
	maxUtilization = 10
	// maxResetAhead bounds a reported reset time. The longest window is a
	// week, so anything further out is not believable.
	maxResetAhead = 60 * 24 * time.Hour
	maxTokenBytes = 32
)

var claudeWindows = []struct{ header, kind string }{
	{"5h", PlanWindowFiveHour},
	{"7d", PlanWindowSevenDay},
}

// claudePlanUsage parses the unified rate-limit headers of a Claude
// subscription response. It reports false when no window is valid.
func claudePlanUsage(header http.Header, now time.Time) (domain.PlanUsage, bool) {
	usage := domain.PlanUsage{ObservedAt: now.UTC()}
	for _, window := range claudeWindows {
		utilization, ok := parseUtilization(header.Get(unifiedPrefix + window.header + "-Utilization"))
		if !ok {
			continue
		}
		item := domain.PlanUsageWindow{Kind: window.kind, Utilization: utilization}
		if reset, ok := parseReset(header.Get(unifiedPrefix+window.header+"-Reset"), now); ok {
			item.ResetsAt = &reset
		}
		item.Status, _ = parseToken(header.Get(unifiedPrefix + window.header + "-Status"))
		usage.Windows = append(usage.Windows, item)
	}
	if len(usage.Windows) == 0 {
		return domain.PlanUsage{}, false
	}
	usage.Status, _ = parseToken(header.Get(unifiedPrefix + "Status"))
	if claim, ok := parseToken(header.Get(unifiedPrefix + "Representative-Claim")); ok {
		for _, window := range usage.Windows {
			if window.Kind == claim {
				usage.RepresentativeWindow = claim
			}
		}
	}
	return usage, true
}

func parseUtilization(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 64 {
		return 0, false
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > maxUtilization {
		return 0, false
	}
	return value, true
}

func parseReset(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 20 {
		return time.Time{}, false
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}, false
	}
	reset := time.Unix(seconds, 0).UTC()
	if reset.Before(now.Add(-maxResetAhead)) || reset.After(now.Add(maxResetAhead)) {
		return time.Time{}, false
	}
	return reset, true
}

// parseToken accepts a short lowercase identifier such as "allowed" or
// "five_hour", so nothing else from a response reaches the API.
func parseToken(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxTokenBytes {
		return "", false
	}
	for _, r := range raw {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return "", false
		}
	}
	return raw, true
}

// PlanUsage returns the latest plan usage the gateway observed for a
// connection.
func (g *Gateway) PlanUsage(connection string) (domain.PlanUsage, bool) {
	if g == nil || connection == "" {
		return domain.PlanUsage{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	usage, ok := g.planUsage[connection]
	if !ok {
		return domain.PlanUsage{}, false
	}
	usage.Windows = append([]domain.PlanUsageWindow(nil), usage.Windows...)
	return usage, true
}

// ForgetPlanUsage drops a connection's snapshot. Call it whenever the
// connection's credential changes or it is revoked, so the numbers never
// describe another account. A request already in flight cannot record one
// afterwards.
func (g *Gateway) ForgetPlanUsage(connection string) {
	if g == nil || connection == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.forgetPlanUsageLocked(connection)
}

func (g *Gateway) forgetPlanUsageLocked(connection string) {
	delete(g.planUsage, connection)
	if g.planEpoch == nil {
		g.planEpoch = map[string]uint64{}
	}
	g.planEpoch[connection]++
}

// planUsageEpoch is read when a request starts and checked when it records.
func (g *Gateway) planUsageEpoch(connection string) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.planEpoch[connection]
}

func (g *Gateway) recordPlanUsage(connection string, epoch uint64, usage domain.PlanUsage) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.planEpoch[connection] != epoch {
		return
	}
	if current, ok := g.planUsage[connection]; ok && current.ObservedAt.After(usage.ObservedAt) {
		return
	}
	if g.planUsage == nil {
		g.planUsage = map[string]domain.PlanUsage{}
	}
	g.planUsage[connection] = usage
}
