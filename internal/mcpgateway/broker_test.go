package mcpgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestBrokerAnswersCatalogWithoutWakingAndRejectsHiddenTools(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	runtime := &scriptRuntime{}
	broker := NewBroker(store, runtime, 4)
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	body := postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, false)
	if strings.Contains(body, "send") || !strings.Contains(body, "list") {
		t.Fatalf("tools/list = %s", body)
	}
	if runtime.starts.Load() != 0 {
		t.Fatalf("catalog woke %d containers", runtime.starts.Load())
	}
	hidden := postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send"}}`, false)
	if !strings.Contains(hidden, "-32601") || runtime.starts.Load() != 0 {
		t.Fatalf("hidden call = %s, starts %d", hidden, runtime.starts.Load())
	}
	other := postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, false)
	_ = other
	denied := postMCPStatus(t, gateway, "nope", "mail", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if denied != http.StatusUnauthorized {
		t.Fatalf("bad lease status = %d", denied)
	}
	huge := postMCPStatus(t, gateway, token, "mail", strings.Repeat("x", maxBody+2))
	if huge != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status = %d", huge)
	}
}

func TestColdStartCoalescesAndIdleEvictsWhenIdle(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	release := make(chan struct{})
	runtime := &scriptRuntime{hold: release}
	broker := NewBroker(store, runtime, 4)
	clock := &testClock{t: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	broker.SetClock(clock.Now)
	var recordsMu sync.Mutex
	var records []CallRecord
	broker.SetAuditor(func(record CallRecord) {
		if strings.Contains(record.Tool, "secret") || record.Tool == "" && false {
			t.Errorf("audit recorded an unexpected tool %q", record.Tool)
		}
		recordsMu.Lock()
		records = append(records, record)
		recordsMu.Unlock()
	})
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	bodies := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/mcp-gateway/mail", strings.NewReader(
				`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"list","arguments":{"token":"super-secret"}}}`,
			))
			request.Header.Set("Authorization", "Bearer "+token)
			request.Header.Set("Accept", "text/event-stream")
			gateway.ServeHTTP(recorder, request)
			statuses[i] = recorder.Code
			bodies[i] = recorder.Body.String()
		}(i)
	}
	deadline := time.After(2 * time.Second)
	for runtime.starts.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("container did not start")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	close(release)
	wg.Wait()
	if runtime.starts.Load() != 1 {
		t.Fatalf("starts = %d, want 1", runtime.starts.Load())
	}
	sawProgress := false
	for i := range bodies {
		if statuses[i] != http.StatusOK || strings.Contains(bodies[i], "super-secret") {
			t.Fatalf("response %d = %d %s", i, statuses[i], bodies[i])
		}
		if strings.Contains(bodies[i], "Starting mail MCP server") {
			sawProgress = true
		}
	}
	if !sawProgress {
		t.Fatalf("cold start did not report progress: %q", bodies)
	}
	recordsMu.Lock()
	got := append([]CallRecord(nil), records...)
	recordsMu.Unlock()
	if len(got) != 2 || !got[0].ColdStart || got[0].Tool != "list" {
		t.Fatalf("audit = %+v", got)
	}
	broker.Reap()
	if runtime.closed.Load() != 0 {
		t.Fatal("reaped a container with time still inside the idle window")
	}
	clock.Advance(6 * time.Minute)
	broker.Reap()
	if runtime.closed.Load() != 1 {
		t.Fatalf("closed = %d, want 1", runtime.closed.Load())
	}
}

func TestInFlightCallBlocksIdleEviction(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	release := make(chan struct{})
	runtime := &scriptRuntime{hold: release}
	broker := NewBroker(store, runtime, 2)
	clock := &testClock{t: time.Now()}
	broker.SetClock(clock.Now)
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	done := make(chan struct{})
	go func() {
		postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`, false)
		close(done)
	}()
	deadline := time.After(2 * time.Second)
	for runtime.starts.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("did not start")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	clock.Advance(time.Hour)
	broker.Reap()
	if runtime.closed.Load() != 0 {
		t.Fatal("evicted a container with a call in flight")
	}
	close(release)
	<-done
	clock.Advance(time.Hour)
	broker.Reap()
	if runtime.closed.Load() != 1 {
		t.Fatalf("closed after the call = %d", runtime.closed.Load())
	}
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func openMCPStore(t *testing.T) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func insertMailServer(t *testing.T, store *sqlite.Store) domain.MCPServer {
	t.Helper()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	server := domain.MCPServer{
		ID: "mcp_mail", OwnerUserID: domain.BootstrapOwnerID, Name: "mail",
		Image:         "ghcr.io/example/mcp-mail:1",
		ResolvedImage: "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32),
		IdleTimeout:   5 * time.Minute,
		ToolPolicies:  map[string]domain.MCPToolPolicy{"send": domain.MCPToolHidden, "list": domain.MCPToolAllow},
		Catalog: domain.MCPCatalog{
			ProtocolVersion: protocolVersion,
			Tools: []domain.MCPToolDefinition{
				{Name: "list", Description: "list mail"},
				{Name: "send", Description: "send mail"},
			},
		},
		CatalogProbedAt: now, ResourceVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	ctx := principal.WithSystem(context.Background())
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProject(ctx, domain.Project{
			OwnerUserID: domain.BootstrapOwnerID, ID: "project-mcp", Name: "mcp",
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		return tx.InsertMCPServer(ctx, server)
	}); err != nil {
		t.Fatal(err)
	}
	return server
}

func issueLease(t *testing.T, gateway *Gateway, id domain.MCPServerID) string {
	t.Helper()
	token, err := gateway.Issue(Lease{
		OwnerUserID: domain.BootstrapOwnerID, CapsuleID: "capsule-mcp", ProjectID: "project-mcp",
		Allowed: []domain.MCPServerID{id},
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func postMCP(t *testing.T, gateway *Gateway, token, name, body string, _ bool) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mcp-gateway/"+name, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d body %s", recorder.Code, recorder.Body.String())
	}
	return recorder.Body.String()
}

func postMCPStatus(t *testing.T, gateway *Gateway, token, name, body string) int {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mcp-gateway/"+name, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	gateway.ServeHTTP(recorder, request)
	return recorder.Code
}

// scriptRuntime is an MCP container that answers initialize and tools/call
// without Docker. hold, when set, blocks the first tools/call.
type scriptRuntime struct {
	starts atomic.Int32
	closed atomic.Int32
	mu     sync.Mutex
	hold   chan struct{}
	held   bool
}

func (r *scriptRuntime) ResolveImage(context.Context, string) (string, error) { return "", nil }
func (r *scriptRuntime) Stop(context.Context, string) error                   { return nil }
func (r *scriptRuntime) CleanupOrphans(context.Context) error                 { return nil }

func (r *scriptRuntime) Start(context.Context, ports.MCPLaunch) (ports.MCPProcess, error) {
	r.starts.Add(1)
	r.mu.Lock()
	hold := r.hold
	first := !r.held
	r.held = true
	r.mu.Unlock()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go serveScript(inR, outW, hold, first)
	return &scriptProcess{stdin: inW, stdout: outR, onClose: func() {
		r.closed.Add(1)
		_ = inW.Close()
		_ = outW.Close()
	}}, nil
}

type scriptProcess struct {
	stdin   io.WriteCloser
	stdout  io.Reader
	onClose func()
	once    sync.Once
}

func (p *scriptProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *scriptProcess) Stdout() io.Reader     { return p.stdout }
func (p *scriptProcess) Close() error {
	p.once.Do(p.onClose)
	return nil
}

func serveScript(in io.Reader, out io.Writer, hold chan struct{}, holdFirst bool) {
	decoder := json.NewDecoder(in)
	encoder := json.NewEncoder(out)
	held := false
	for {
		var request struct {
			ID     any             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if decoder.Decode(&request) != nil {
			return
		}
		if request.ID == nil {
			continue
		}
		if request.Method == "tools/call" && hold != nil && holdFirst && !held {
			held = true
			<-hold
		}
		result := map[string]any{"ok": true}
		if request.Method == "initialize" {
			result = map[string]any{
				"protocolVersion": protocolVersion,
				"serverInfo":      map[string]any{"name": "mail", "version": "1"},
			}
		}
		if request.Method == "tools/list" {
			result = map[string]any{"tools": []any{}}
		}
		_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}
}
