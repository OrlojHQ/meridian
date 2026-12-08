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
		if strings.Contains(record.Tool, "secret") || record.Tool == "" {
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
	starts     atomic.Int32
	closed     atomic.Int32
	mu         sync.Mutex
	hold       chan struct{}
	blockStart chan struct{}
	held       bool
	dropCall   bool
	failInit   bool
	diagnostic string
}

func (r *scriptRuntime) ResolveImage(context.Context, string, bool) (string, error) { return "", nil }
func (r *scriptRuntime) Stop(context.Context, string) error                         { return nil }
func (r *scriptRuntime) CleanupOrphans(context.Context) error                       { return nil }

func (r *scriptRuntime) Start(ctx context.Context, _ ports.MCPLaunch) (ports.MCPProcess, error) {
	r.starts.Add(1)
	if r.blockStart != nil {
		select {
		case <-r.blockStart:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r.mu.Lock()
	hold := r.hold
	first := !r.held
	drop := r.dropCall && first
	fail := r.failInit && first
	r.held = true
	r.mu.Unlock()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		serveScript(inR, outW, hold, first, fail, drop)
		if drop {
			_ = outW.Close()
		}
	}()
	return &scriptProcess{stdin: inW, stdout: outR, diagnostic: r.diagnostic, onClose: func() {
		r.closed.Add(1)
		_ = inW.Close()
		_ = outW.Close()
	}}, nil
}

type scriptProcess struct {
	stdin      io.WriteCloser
	stdout     io.Reader
	diagnostic string
	onClose    func()
	once       sync.Once
}

func (p *scriptProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *scriptProcess) Stdout() io.Reader     { return p.stdout }
func (p *scriptProcess) Diagnostics() string   { return p.diagnostic }
func (p *scriptProcess) Close() error {
	p.once.Do(p.onClose)
	return nil
}

func serveScript(in io.Reader, out io.Writer, hold chan struct{}, holdFirst, failInit, dropAfterInit bool) {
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
		if request.Method == "initialize" && failInit {
			_ = encoder.Encode(map[string]any{
				"jsonrpc": "2.0", "id": request.ID,
				"error": map[string]any{"code": -32000, "message": "init failed"},
			})
			return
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
			_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			if dropAfterInit {
				if closer, ok := out.(io.Closer); ok {
					_ = closer.Close()
				}
			}
			continue
		}
		if request.Method == "tools/list" {
			result = map[string]any{"tools": []any{}}
		}
		_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}
}

func TestCatalogUsesEmptyArraysAndAdvertisesCapabilities(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	server.Catalog.Instructions = "be brief"
	server.Catalog.Resources = []domain.MCPResourceDefinition{{URI: "file://inbox", Name: "inbox"}}
	server.Catalog.Prompts = []domain.MCPPromptDefinition{{Name: "triage"}}
	server.ResourceVersion = 2
	ctx := principal.WithSystem(context.Background())
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.UpdateMCPServer(ctx, server, 1)
	}); err != nil {
		t.Fatal(err)
	}
	broker := NewBroker(store, &scriptRuntime{}, 2)
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	init := postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, false)
	if !strings.Contains(init, `"instructions":"be brief"`) || !strings.Contains(init, `"resources"`) || !strings.Contains(init, `"prompts"`) {
		t.Fatalf("initialize = %s", init)
	}
	resources := postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":2,"method":"resources/list"}`, false)
	if strings.Contains(resources, "null") || !strings.Contains(resources, "file://inbox") {
		t.Fatalf("resources = %s", resources)
	}
	tools := postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, false)
	if strings.Contains(tools, `"tools":null`) {
		t.Fatalf("tools = %s", tools)
	}
}

func TestFailedInitializeDoesNotCacheAnEmptyCatalog(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	runtime := &scriptRuntime{failInit: true, diagnostic: "token super-secret broke"}
	broker := NewBroker(store, runtime, 2)
	broker.SetSecretOpener(func(context.Context, domain.MCPServer) (map[string]string, map[string][]byte, error) {
		return map[string]string{"TOKEN": "super-secret"}, nil, nil
	})
	_, err := broker.Probe(context.Background(), server)
	if err == nil || !strings.Contains(err.Error(), "[redacted]") || strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("probe error = %v", err)
	}
}

func TestCrashedContainerIsEvicted(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	runtime := &scriptRuntime{dropCall: true}
	broker := NewBroker(store, runtime, 2)
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`
	first := postMCP(t, gateway, token, "mail", body, false)
	if strings.Contains(first, `"ok":true`) {
		t.Fatalf("crashed call succeeded: %s", first)
	}
	second := postMCP(t, gateway, token, "mail", body, false)
	if !strings.Contains(second, `"ok":true`) || runtime.starts.Load() != 2 {
		t.Fatalf("second = %s starts %d", second, runtime.starts.Load())
	}
}

func TestCancelledCallerDoesNotFailTheCoalescedStart(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	block := make(chan struct{})
	runtime := &scriptRuntime{blockStart: block}
	broker := NewBroker(store, runtime, 2)
	gateway := NewGateway(broker)
	events, unsubscribe := broker.Subscribe()
	defer unsubscribe()
	token := issueLease(t, gateway, server.ID)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstDone := make(chan struct{}, 1)
	go func() {
		postMCPContext(gateway, ctx, token, "mail", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`)
		firstDone <- struct{}{}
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
	secondDone := make(chan string, 1)
	go func() {
		_, body := postMCPContext(gateway, context.Background(), token, "mail", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list"}}`)
		secondDone <- body
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	close(block)
	if body := <-secondDone; !strings.Contains(body, `"ok":true`) {
		t.Fatalf("coalesced caller body = %s", body)
	}
	if runtime.starts.Load() != 1 {
		t.Fatalf("starts = %d, want 1", runtime.starts.Load())
	}
	<-firstDone
	deadline = time.After(2 * time.Second)
	for {
		select {
		case event := <-events:
			if event.State == domain.MCPStatusWarm && event.Name == "mail" {
				return
			}
		case <-deadline:
			t.Fatal("cancelled cold start left the UI on Starting")
		}
	}
}

func TestCancelledWaiterDoesNotWriteARecycledResponse(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	releaseNotify := make(chan struct{})
	entered := make(chan struct{})
	runtime := &scriptRuntime{}
	broker := NewBroker(store, runtime, 2)
	broker.beforeNotify = func() {
		close(entered)
		<-releaseNotify
	}
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	starterDone := make(chan struct{})
	go func() {
		postMCPContext(gateway, context.Background(), token, "mail", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`)
		close(starterDone)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("starter did not reach notify")
	}
	writer := &recyclingWriter{header: http.Header{}}
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterDone := make(chan struct{})
	go func() {
		request := httptest.NewRequestWithContext(waiterCtx, http.MethodPost, "/mcp-gateway/mail", strings.NewReader(
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list"}}`,
		))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Accept", "text/event-stream")
		gateway.ServeHTTP(writer, request)
		close(waiterDone)
	}()
	deadline := time.After(2 * time.Second)
	for {
		broker.mu.Lock()
		waiters := 0
		for _, slot := range broker.starting {
			slot.mu.Lock()
			waiters = len(slot.waiters)
			slot.mu.Unlock()
		}
		broker.mu.Unlock()
		if waiters >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("waiter did not join the cold start")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	cancelWaiter()
	select {
	case <-waiterDone:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	written := writer.writes.Load()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		writer.recycle()
	}()
	close(releaseNotify)
	wg.Wait()
	if got := writer.writes.Load(); got != written {
		t.Fatalf("progress wrote after the handler returned: %d -> %d", written, got)
	}
	<-starterDone
}

func TestProgressStreamsBeforeTheCallReturns(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	release := make(chan struct{})
	runtime := &scriptRuntime{hold: release}
	broker := NewBroker(store, runtime, 2)
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	writer := &captureWriter{header: http.Header{}, note: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/mcp-gateway/mail", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`,
		))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Accept", "text/event-stream")
		gateway.ServeHTTP(writer, request)
		close(done)
	}()
	select {
	case <-writer.note:
	case <-time.After(2 * time.Second):
		t.Fatal("progress was not written before the call finished")
	}
	close(release)
	<-done
}

func TestDeleteRequiresALease(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	gateway := NewGateway(NewBroker(store, &scriptRuntime{}, 2))
	if status := postMCPStatus(t, gateway, "", "mail", ""); status == http.StatusNoContent {
		t.Fatal("delete without a method check")
	}
	request := httptest.NewRequest(http.MethodDelete, "/mcp-gateway/mail", nil)
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated delete = %d", recorder.Code)
	}
	token := issueLease(t, gateway, server.ID)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("authenticated delete = %d", recorder.Code)
	}
}

func TestReapDropsSandboxesTheRuntimeNoLongerHas(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	runtime := &missingRuntime{}
	broker := NewBroker(store, runtime, 2)
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`, false)
	if runtime.starts.Load() != 1 {
		t.Fatalf("starts = %d", runtime.starts.Load())
	}
	runtime.missing.Store(true)
	broker.Reap()
	if runtime.closed.Load() != 1 {
		t.Fatal("expired sandbox stayed warm")
	}
	postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list"}}`, false)
	if runtime.starts.Load() != 2 {
		t.Fatalf("next call did not cold-start, starts = %d", runtime.starts.Load())
	}
}

type missingRuntime struct {
	scriptRuntime
	missing atomic.Bool
	checks  atomic.Int32
}

func (r *missingRuntime) Missing(_ context.Context, ids []string) ([]string, error) {
	r.checks.Add(1)
	if !r.missing.Load() {
		return nil, nil
	}
	return append([]string(nil), ids...), nil
}

func TestReapThrottlesRuntimePollsAndEvictsClosedStdio(t *testing.T) {
	store := openMCPStore(t)
	runtime := &missingRuntime{}
	broker := NewBroker(store, runtime, 2)
	clock := &testClock{t: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	broker.SetClock(clock.Now)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	_ = inR
	client := newStdioClient(inW, outR)
	proc := &scriptProcess{stdin: inW, stdout: outR, onClose: func() {}}
	key := instanceKey{owner: "usr", server: "mcp_mail"}
	broker.mu.Lock()
	broker.warm[key] = &warmInstance{
		proc: proc, client: client, instanceID: "m0123456789ab", idle: time.Hour,
		lastUsed: clock.t, name: "mail", owner: "usr", server: "mcp_mail",
	}
	broker.mu.Unlock()
	broker.Reap()
	broker.Reap()
	if runtime.checks.Load() != 1 {
		t.Fatalf("runtime polls = %d", runtime.checks.Load())
	}
	clock.Advance(31 * time.Second)
	broker.Reap()
	if runtime.checks.Load() != 2 {
		t.Fatalf("runtime polls after the interval = %d", runtime.checks.Load())
	}
	_ = outW.Close()
	deadline := time.Now().Add(time.Second)
	for !client.Closed() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !client.Closed() {
		t.Fatal("stdio client did not notice EOF")
	}
	before := runtime.checks.Load()
	broker.Reap()
	broker.mu.Lock()
	left := len(broker.warm)
	broker.mu.Unlock()
	if left != 0 {
		t.Fatal("closed stdio stayed warm")
	}
	if runtime.checks.Load() != before {
		t.Fatal("EOF eviction polled the runtime")
	}
}

func TestRunReaperEvictsIdleContainers(t *testing.T) {
	store := openMCPStore(t)
	server := insertMailServer(t, store)
	runtime := &scriptRuntime{}
	broker := NewBroker(store, runtime, 2)
	clock := &testClock{t: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	broker.SetClock(clock.Now)
	gateway := NewGateway(broker)
	token := issueLease(t, gateway, server.ID)
	postMCP(t, gateway, token, "mail", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`, false)
	clock.Advance(6 * time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go broker.RunReaper(ctx, 15*time.Millisecond)
	deadline := time.After(2 * time.Second)
	for runtime.closed.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("reaper did not stop the idle container")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func postMCPContext(gateway *Gateway, ctx context.Context, token, name, body string) (int, string) {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp-gateway/"+name, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	gateway.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

type captureWriter struct {
	mu     sync.Mutex
	header http.Header
	body   strings.Builder
	code   int
	note   chan struct{}
}

func (w *captureWriter) Header() http.Header  { return w.header }
func (w *captureWriter) WriteHeader(code int) { w.code = code }
func (w *captureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	_, _ = w.body.Write(p)
	ready := strings.Contains(w.body.String(), "Starting")
	w.mu.Unlock()
	if ready {
		select {
		case w.note <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}
func (w *captureWriter) Flush() {}

// recyclingWriter is the stand-in for a ResponseWriter net/http reuses after
// the handler returns. Writes and recycle touch the same fields on purpose,
// so the race detector fails if progress runs after close.
type recyclingWriter struct {
	header http.Header
	buf    []byte
	code   int
	writes atomic.Int32
}

func (w *recyclingWriter) Header() http.Header  { return w.header }
func (w *recyclingWriter) WriteHeader(code int) { w.code = code }
func (w *recyclingWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	w.buf = append(w.buf, p...)
	return len(p), nil
}
func (w *recyclingWriter) Flush() {}
func (w *recyclingWriter) recycle() {
	for i := 0; i < 1000; i++ {
		w.header = http.Header{"X-Recycled": []string{"1"}}
		w.code = i
		w.buf = append(w.buf[:0], 'x')
		w.buf = nil
	}
}
