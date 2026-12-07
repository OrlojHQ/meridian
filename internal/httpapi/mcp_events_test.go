package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestStreamMCPServersOmitsOtherOwners(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	server := domain.MCPServer{
		ID: "mcp_mail", OwnerUserID: domain.BootstrapOwnerID, Name: "mail",
		Image:         "ghcr.io/example/mcp-mail:1",
		ResolvedImage: "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32),
		IdleTimeout:   time.Minute, ResourceVersion: 1, CreatedAt: now, UpdatedAt: now,
		Catalog:      domain.MCPCatalog{ProtocolVersion: "2025-06-18", Tools: []domain.MCPToolDefinition{{Name: "list"}}},
		ToolPolicies: map[string]domain.MCPToolPolicy{"list": domain.MCPToolAllow},
	}
	if err := store.Transact(principal.WithSystem(ctx), func(tx ports.Transaction) error {
		return tx.InsertMCPServer(principal.WithSystem(ctx), server)
	}); err != nil {
		t.Fatal(err)
	}
	runtime := &eventRuntime{}
	service := app.NewService(store, fixedClock{now: now}, idSource{}, nil)
	broker := mcpgateway.NewBroker(store, runtime, 2)
	gateway := mcpgateway.NewGateway(broker)
	if err := service.ConfigureMCPGateway(gateway, runtime, "https://meridian.example", nil); err != nil {
		t.Fatal(err)
	}
	handler := &Server{service: service}
	other, _ := principal.User("usr_other")
	owner := principal.Owner()
	otherBody, cancelOther := streamMCP(t, handler, other)
	ownerBody, cancelOwner := streamMCP(t, handler, owner)
	defer cancelOther()
	defer cancelOwner()
	token, err := gateway.Issue(mcpgateway.Lease{
		OwnerUserID: domain.BootstrapOwnerID, CapsuleID: "capsule-mail", ProjectID: "project-mcp",
		Allowed: []domain.MCPServerID{server.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mcp-gateway/mail", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`,
	))
	request.Header.Set("Authorization", "Bearer "+token)
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("wake = %d %s", recorder.Code, recorder.Body.String())
	}
	cancelOther()
	cancelOwner()
	select {
	case body := <-otherBody:
		if strings.Contains(body, "mail") || strings.Contains(body, "mcp_mail") {
			t.Fatalf("other user saw %s", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("other user's stream did not finish")
	}
	select {
	case body := <-ownerBody:
		if !strings.Contains(body, "mail") || !strings.Contains(body, "capsule-mail") {
			t.Fatalf("owner stream = %s", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("owner stream did not finish")
	}
}

func streamMCP(t *testing.T, handler *Server, caller principal.Principal) (<-chan string, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(principal.With(context.Background(), caller))
	request := httptest.NewRequest(http.MethodGet, "/mcp-servers/events", nil).WithContext(ctx)
	recorder := &eventRecorder{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{})}
	done := make(chan string, 1)
	go func() {
		handler.streamMCPServers(recorder, request)
		done <- recorder.Body.String()
	}()
	select {
	case <-recorder.started:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not start")
	}
	return done, cancel
}

type eventRecorder struct {
	*httptest.ResponseRecorder
	once    sync.Once
	started chan struct{}
}

func (r *eventRecorder) WriteHeader(code int) {
	r.ResponseRecorder.WriteHeader(code)
	r.once.Do(func() { close(r.started) })
}

func (r *eventRecorder) Flush() { r.ResponseRecorder.Flush() }

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

type idSource struct{}

func (idSource) NewID() string { return "id-mcp" }

type eventRuntime struct{}

func (eventRuntime) ResolveImage(context.Context, string, bool) (string, error) { return "", nil }
func (eventRuntime) Stop(context.Context, string) error                         { return nil }
func (eventRuntime) CleanupOrphans(context.Context) error                       { return nil }
func (eventRuntime) Start(context.Context, ports.MCPLaunch) (ports.MCPProcess, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		defer outW.Close()
		dec := json.NewDecoder(inR)
		enc := json.NewEncoder(outW)
		for {
			var request struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if dec.Decode(&request) != nil {
				return
			}
			if request.ID == nil {
				continue
			}
			result := map[string]any{"ok": true}
			if request.Method == "initialize" {
				result = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "mail", "version": "1"}}
			}
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		}
	}()
	return eventProcess{stdin: inW, stdout: outR}, nil
}

type eventProcess struct {
	stdin  io.WriteCloser
	stdout io.Reader
}

func (p eventProcess) Stdin() io.WriteCloser { return p.stdin }
func (p eventProcess) Stdout() io.Reader     { return p.stdout }
func (p eventProcess) Close() error          { return p.stdin.Close() }
