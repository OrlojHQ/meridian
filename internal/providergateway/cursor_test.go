package providergateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCursorGatewayRoutesAndLeaseJWT(t *testing.T) {
	upstreamToken := "cursor-upstream-access-token"
	refreshedToken := "cursor-upstream-refreshed-token"
	var upstreamHits int
	var seenAuth string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		seenAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/auth/exchange_user_api_key" {
			t.Errorf("lease exchange must be handled locally, never forwarded upstream")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/agent.v1.AgentService/GetUsableModels" && seenAuth == "Bearer "+upstreamToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", r.Header.Get("Content-Type"))
		w.Header().Set("Grpc-Status", "0")
		_, _ = io.WriteString(w, `{"models":[{"id":"claude-4.5-sonnet"}]}`)
	}))
	defer upstream.Close()

	g := New(func(context.Context, Lease) (Upstream, error) {
		return Upstream{
			Key: upstreamToken,
			Refresh: func(context.Context) (string, error) {
				return refreshedToken, nil
			},
		}, nil
	}, Options{})
	if g.upstream[Cursor] != "https://api2.cursor.sh" {
		t.Fatalf("default Cursor upstream = %q", g.upstream[Cursor])
	}
	g.upstream[Cursor] = upstream.URL
	g.client = upstream.Client()

	lease, err := g.Issue(Lease{Connection: "c1", Project: "p1", Capsule: "cap1", Harness: "grok", Provider: Cursor})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// 1. Exchange lease locally for a lease-only JWT.
	req := httptest.NewRequest(http.MethodPost, "/provider-gateway/cursor/auth/exchange_user_api_key", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+lease)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange status = %d: %s", rec.Code, rec.Body.String())
	}
	if upstreamHits != 0 {
		t.Fatalf("exchange hit upstream %d times", upstreamHits)
	}
	var exchanged struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exchanged); err != nil || exchanged.AccessToken == "" {
		t.Fatalf("invalid exchange payload: %s", rec.Body.String())
	}
	if strings.Contains(exchanged.AccessToken, upstreamToken) {
		t.Fatalf("lease JWT must never contain upstream token")
	}

	// 2. Call allowed ConnectRPC route using the lease JWT; verify 401 refresh retry.
	req = httptest.NewRequest(http.MethodPost, "/provider-gateway/cursor/agent.v1.AgentService/GetUsableModels", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+exchanged.AccessToken)
	req.Header.Set("Content-Type", "application/proto")
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetUsableModels status = %d: %s", rec.Code, rec.Body.String())
	}
	if seenAuth != "Bearer "+refreshedToken || rec.Header().Get("Grpc-Status") != "0" {
		t.Fatalf("unexpected upstream auth=%q grpc-status=%q", seenAuth, rec.Header().Get("Grpc-Status"))
	}

	// 3. Verify allowlist blocks account unification, billing, and mutation RPCs.
	cases := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.DashboardService/GetMe", http.StatusOK},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.DashboardService/GetTeams", http.StatusOK},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.DashboardService/FinalizeIndividualUnification", http.StatusNotFound},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.DashboardService/UpsertUnificationIntent", http.StatusNotFound},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.DashboardService/StartUnifyGrokOAuth", http.StatusNotFound},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.DashboardService/SetSpendLimit", http.StatusNotFound},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.McpToolService/DeleteMcpServer", http.StatusNotFound},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.McpToolService/ListMcpTools", http.StatusOK},
		{http.MethodPost, "/provider-gateway/cursor/aiserver.v1.AiService/UpdateVscodeProfile", http.StatusNotFound},
		{http.MethodGet, "/provider-gateway/cursor/aiserver.v1.DashboardService/GetMe", http.StatusNotFound},
		{http.MethodPost, "/provider-gateway/cursor/agent.v1.AgentService/Run?foo=bar", http.StatusNotFound},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+exchanged.AccessToken)
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s = %d, want %d (%s)", tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}

	// 4. Revoking the connection immediately invalidates the lease JWT.
	g.Revoke("c1", "", "")
	req = httptest.NewRequest(http.MethodPost, "/provider-gateway/cursor/aiserver.v1.DashboardService/GetMe", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+exchanged.AccessToken)
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked lease JWT status = %d, want 401", rec.Code)
	}
}
