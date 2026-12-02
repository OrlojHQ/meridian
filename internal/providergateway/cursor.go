package providergateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const cursorExchangeRoute = "/auth/exchange_user_api_key"

// cursorRequestTimeout bounds one Cursor call, including a bidirectional
// ConnectRPC stream such as AgentService/Run.
const cursorRequestTimeout = 10 * time.Minute

// cursorAllowedHeaders are the ConnectRPC, gRPC, and Cursor client metadata
// headers forwarded to api2.cursor.sh. Authorization is always replaced by the
// daemon-held upstream access token.
var cursorAllowedHeaders = []string{
	"Accept",
	"Accept-Encoding",
	"Connect-Accept-Encoding",
	"Connect-Content-Encoding",
	"Connect-Protocol-Version",
	"Connect-Timeout-Ms",
	"Content-Encoding",
	"Content-Type",
	"Grpc-Timeout",
	"Te",
	"X-Amzn-Trace-Id",
	"X-Cursor-Checksum",
	"X-Cursor-Client-Type",
	"X-Cursor-Client-Version",
	"X-Ghost-Mode",
	"X-Original-Request-Id",
	"X-Request-Id",
	"X-Session-Id",
}

var cursorResponseHeaders = []string{
	"Connect-Content-Encoding",
	"Content-Encoding",
	"Content-Type",
	"Grpc-Message",
	"Grpc-Status",
}

// cursorRouteAllowed enforces a fail-closed ConnectRPC allowlist on
// https://api2.cursor.sh (ADR 0073). It permits agent/chat/inference/repository
// operations and read-only DashboardService identity calls, and rejects every
// account-unification, billing, spend, API-key, or admin mutation RPC.
func cursorRouteAllowed(route string) bool {
	if route == cursorExchangeRoute {
		return true
	}
	trimmed, ok := strings.CutPrefix(route, "/")
	if !ok {
		return false
	}
	service, method, ok := strings.Cut(trimmed, "/")
	if !ok || service == "" || method == "" || strings.Contains(method, "/") {
		return false
	}
	if !validCursorSegment(service) || !validCursorSegment(method) {
		return false
	}
	switch service {
	case "agent.v1.AgentService",
		"aiserver.v1.InferenceService",
		"aiserver.v1.ChatService",
		"aiserver.v1.HealthService",
		"aiserver.v1.RepositoryService",
		"aiserver.v1.FileSyncService":
		return true
	case "aiserver.v1.BidiService":
		return method == "BidiAppend"
	case "aiserver.v1.AiService":
		return method != "UpdateVscodeProfile"
	case "aiserver.v1.McpToolService":
		switch method {
		case "ListMcpTools", "CallMcpTool", "RespondToMcpElicitation":
			return true
		}
		return false
	case "aiserver.v1.DashboardService":
		return method == "GetMe" || method == "GetTeams"
	default:
		return false
	}
}

func validCursorSegment(s string) bool {
	if len(s) == 0 || len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// cursorLeaseJWT builds a short-lived lease-only JWT returned by the gateway's
// local /auth/exchange_user_api_key handler. Cursor's CLI checks JWT exp
// locally; the jti claim carries only the revocable 64-hex gateway lease.
func cursorLeaseJWT(rawLease string, expires time.Time) string {
	b64 := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	header := b64(map[string]string{"alg": "HS256", "typ": "JWT"})
	payload := b64(map[string]any{
		"sub":  "meridian-lease",
		"jti":  rawLease,
		"exp":  expires.UTC().Unix(),
		"type": "session",
	})
	return header + "." + payload + ".meridian-cursor-lease"
}

// cursorLeaseFromJWT extracts the 64-hex revocable lease from a lease-only JWT.
func cursorLeaseFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 4096 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(raw) > 2048 {
		return ""
	}
	var claims struct {
		JTI string `json:"jti"`
	}
	if json.Unmarshal(raw, &claims) != nil || len(claims.JTI) != 64 {
		return ""
	}
	return claims.JTI
}

func cursorStreamingContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	return strings.HasPrefix(ct, "application/connect+") || strings.HasPrefix(ct, "application/grpc")
}

func (g *Gateway) serveCursor(w http.ResponseWriter, r *http.Request, item entry, rawLease, route string, resolved Upstream) {
	if route == cursorExchangeRoute {
		// Handle API-key exchange locally inside the gateway so the revocable
		// lease is never sent to api2.cursor.sh and no upstream token enters
		// the Capsule (ADR 0073).
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10))
		jwt := cursorLeaseJWT(rawLease, item.lease.Expires)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  jwt,
			"refreshToken": jwt,
		})
		return
	}

	target := g.upstream[Cursor]
	ct := r.Header.Get("Content-Type")
	streaming := cursorStreamingContentType(ct) || r.ContentLength < 0

	var buffered []byte
	if streaming {
		// A streaming call keeps its request body open while responses
		// flow back. The listener's short read deadline would cut it, so
		// this authorized call gets the same bound as its context. Full
		// duplex stops HTTP/1 from draining the open request body before
		// the first response write, which would stall the stream.
		// HTTP/2 is already full duplex and reports ErrNotSupported.
		controller := http.NewResponseController(w)
		deadline := time.Now().Add(cursorRequestTimeout)
		_ = controller.SetReadDeadline(deadline)
		_ = controller.SetWriteDeadline(deadline)
		_ = controller.EnableFullDuplex()
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
		var err error
		buffered, err = io.ReadAll(r.Body)
		if err != nil {
			gatewayError(w, "provider request too large", http.StatusRequestEntityTooLarge)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), cursorRequestTimeout)
	defer cancel()
	stop := context.AfterFunc(item.ctx, cancel)
	defer stop()

	buildRequest := func(key string) (*http.Request, error) {
		var body io.Reader = r.Body
		if !streaming {
			body = bytes.NewReader(buffered)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target+route, body)
		if err != nil {
			return nil, err
		}
		for _, name := range cursorAllowedHeaders {
			if value := r.Header.Get(name); value != "" && len(value) <= 2048 {
				req.Header.Set(name, value)
			}
		}
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+key)
		return req, nil
	}

	upstream, err := buildRequest(resolved.Key)
	if err != nil {
		gatewayError(w, "invalid provider request", http.StatusBadRequest)
		return
	}
	response, err := g.client.Do(upstream)
	if err == nil && response.StatusCode == http.StatusUnauthorized && resolved.Refresh != nil && !streaming {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		_ = response.Body.Close()
		key, refreshErr := resolved.Refresh(ctx)
		if errors.Is(refreshErr, ErrSignInRequired) {
			gatewayError(w, "Cursor sign-in expired; sign in to Cursor again in Meridian's Harness settings", http.StatusUnauthorized)
			return
		}
		if refreshErr != nil {
			gatewayError(w, "provider connection unavailable", http.StatusForbidden)
			return
		}
		resolved.Key = key
		retry, buildErr := buildRequest(key)
		if buildErr != nil {
			gatewayError(w, "invalid provider request", http.StatusBadRequest)
			return
		}
		response, err = g.client.Do(retry)
	}
	if err != nil {
		gatewayError(w, "provider request failed", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		gatewayError(w, "upstream provider redirected the request", http.StatusBadGateway)
		return
	}

	resolved.Key = ""
	for _, name := range cursorResponseHeaders {
		if value := response.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)

	reader := io.LimitReader(response.Body, 64<<20)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
	for k, vals := range response.Trailer {
		for _, v := range vals {
			w.Header().Add(http.TrailerPrefix+k, v)
		}
	}
}
