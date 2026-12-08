package mcpgateway

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

const (
	// Prefix is the route the Station MCP gateway serves.
	Prefix = "/mcp-gateway/"
	// LeaseLifetime matches the provider gateway lease (ADR 0037, ADR 0075).
	LeaseLifetime = 24 * time.Hour
	maxBody       = 1 << 20
	maxLeases     = 4096
)

// Lease is a memory-only Capsule credential for the MCP gateway.
type Lease struct {
	OwnerUserID  domain.UserID
	CapsuleID    domain.CapsuleID
	ProjectID    domain.ProjectID
	Allowed      []domain.MCPServerID
	AllowVirtual []string
	Expires      time.Time
}

func (l Lease) allows(id domain.MCPServerID) bool {
	for _, item := range l.Allowed {
		if item == id {
			return true
		}
	}
	return false
}

func (l Lease) allowsVirtual(name string) bool {
	for _, item := range l.AllowVirtual {
		if item == name {
			return true
		}
	}
	return false
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type leaseEntry struct {
	token []byte
	lease Lease
}

// Gateway serves /mcp-gateway/{serverName} over MCP Streamable HTTP.
type Gateway struct {
	broker *Broker
	now    func() time.Time
	mu     sync.Mutex
	leases map[[32]byte]leaseEntry
}

// NewGateway serves broker on Prefix.
func NewGateway(broker *Broker) *Gateway {
	return &Gateway{broker: broker, now: time.Now, leases: map[[32]byte]leaseEntry{}}
}

// Broker returns the catalog and wake broker.
func (g *Gateway) Broker() *Broker { return g.broker }

// Issue mints a bearer lease. The token is kept only in memory.
func (g *Gateway) Issue(lease Lease) (string, error) {
	if lease.OwnerUserID == "" || lease.CapsuleID == "" || lease.ProjectID == "" {
		return "", domain.ErrInvalid
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	if lease.Expires.IsZero() {
		lease.Expires = g.now().Add(LeaseLifetime)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweepLocked()
	if len(g.leases) >= maxLeases {
		return "", domain.ErrResourceExhausted
	}
	g.leases[sha256.Sum256([]byte(token))] = leaseEntry{token: []byte(token), lease: lease}
	return token, nil
}

// RevokeCapsule drops every lease for a Capsule and stops containers tied to it.
func (g *Gateway) RevokeCapsule(id domain.CapsuleID) {
	g.mu.Lock()
	for key, item := range g.leases {
		if item.lease.CapsuleID == id {
			delete(g.leases, key)
		}
	}
	g.mu.Unlock()
	if g.broker != nil {
		g.broker.StopCapsule(id)
	}
}

// Close revokes every lease and stops warm containers.
func (g *Gateway) Close() {
	g.mu.Lock()
	g.leases = map[[32]byte]leaseEntry{}
	g.mu.Unlock()
	if g.broker != nil {
		g.broker.StopAll()
	}
}

func (g *Gateway) sweepLocked() {
	now := g.now()
	for key, item := range g.leases {
		if !item.lease.Expires.After(now) {
			delete(g.leases, key)
		}
	}
}

// ServeHTTP authenticates the Capsule lease and speaks JSON-RPC.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodDelete {
		if _, ok := g.authenticate(w, r); !ok {
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	lease, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, Prefix), "/")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeRPC(w, nil, nil, &rpcError{Code: -32700, Message: "Parse error"})
		return
	}
	if len(body) > maxBody {
		http.Error(w, "request is too large", http.StatusRequestEntityTooLarge)
		return
	}
	var request rpcRequest
	if json.Unmarshal(body, &request) != nil || request.JSONRPC != "2.0" || request.Method == "" {
		writeRPC(w, request.ID, nil, &rpcError{Code: -32600, Message: "Invalid Request"})
		return
	}
	if len(request.ID) == 0 || string(request.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	stream := &liveSSE{w: w}
	// A coalesced waiter can cancel and return before the starter sends
	// progress. Close first so that late call does not write on a
	// ResponseWriter net/http has already recycled.
	defer stream.close()
	result, callErr := g.broker.Handle(r.Context(), lease, name, request, func(message string) {
		if wantsStream(r) {
			stream.progress(message)
		}
	})
	var rpcErr *rpcError
	if callErr != nil {
		var as *rpcError
		if errors.As(callErr, &as) {
			rpcErr = as
		} else if errors.Is(callErr, domain.ErrNotFound) {
			if !stream.active() {
				http.NotFound(w, r)
			}
			return
		} else {
			rpcErr = &rpcError{Code: -32603, Message: "Internal error"}
		}
		result = nil
	}
	if stream.active() {
		stream.finish(request.ID, result, rpcErr)
		return
	}
	writeRPC(w, request.ID, result, rpcErr)
}

func (g *Gateway) authenticate(w http.ResponseWriter, r *http.Request) (Lease, bool) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" || token == r.Header.Get("Authorization") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return Lease{}, false
	}
	sum := sha256.Sum256([]byte(token))
	g.mu.Lock()
	item, ok := g.leases[sum]
	g.mu.Unlock()
	if !ok || subtle.ConstantTimeCompare(item.token, []byte(token)) != 1 || !item.lease.Expires.After(g.now()) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return Lease{}, false
	}
	return item.lease, true
}

func wantsStream(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any, rpcErr *rpcError) {
	w.Header().Set("Content-Type", "application/json")
	body := map[string]any{"jsonrpc": "2.0"}
	if len(id) > 0 {
		body["id"] = json.RawMessage(id)
	}
	if rpcErr != nil {
		body["error"] = rpcErr
	} else {
		body["result"] = result
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "encode", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

// liveSSE writes progress frames as the broker emits them, then the final
// JSON-RPC result. Headers stay unset until the first progress note so a
// catalog call that never wakes a container stays a plain JSON response.
type liveSSE struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	started bool
	closed  bool
}

func (s *liveSSE) active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func (s *liveSSE) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (s *liveSSE) progress(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.begin()
	s.writeData(map[string]any{
		"jsonrpc": "2.0", "method": "notifications/progress",
		"params": map[string]any{"message": message},
	})
}

func (s *liveSSE) finish(id json.RawMessage, result any, rpcErr *rpcError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begin()
	body := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id)}
	if rpcErr != nil {
		body["error"] = rpcErr
	} else {
		body["result"] = result
	}
	s.writeData(body)
}

func (s *liveSSE) begin() {
	if s.started {
		return
	}
	s.flusher, _ = s.w.(http.Flusher)
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-store")
	s.w.Header().Set("X-Accel-Buffering", "no")
	s.w.WriteHeader(http.StatusOK)
	s.started = true
}

func (s *liveSSE) writeData(body any) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return
	}
	_, _ = s.w.Write([]byte("event: message\ndata: "))
	_, _ = s.w.Write(encoded)
	_, _ = s.w.Write([]byte("\n\n"))
	if s.flusher != nil {
		s.flusher.Flush()
	}
}
