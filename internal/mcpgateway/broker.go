package mcpgateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
)

const (
	defaultMaxWarm  = 16
	protocolVersion = "2025-06-18"
	mcpStartTimeout = 2 * time.Minute
	missingInterval = 30 * time.Second
)

// CallRecord is the content-free trace of one forwarded MCP call.
type CallRecord struct {
	OwnerUserID domain.UserID
	CapsuleID   domain.CapsuleID
	ProjectID   domain.ProjectID
	ServerID    domain.MCPServerID
	Tool        string
	ColdStart   bool
	Duration    time.Duration
	OK          bool
}

// Status is a live runtime transition for the UI.
type Status struct {
	ServerID  domain.MCPServerID
	Name      string
	Owner     domain.UserID
	CapsuleID domain.CapsuleID
	ProjectID domain.ProjectID
	State     domain.MCPServerRuntimeStatus
	ExpiresAt time.Time
	Message   string
}

// SecretOpener returns the sealed env and files for one server. Values must
// not be logged. Nil maps mean the server has no secrets of that kind.
type SecretOpener func(context.Context, domain.MCPServer) (map[string]string, map[string][]byte, error)

// VirtualHandler serves a built-in Station MCP server (such as meridian-browser)
// directly inside meridiand without requiring a user-registered MCPServer row.
type VirtualHandler interface {
	Name() string
	Instructions() string
	Tools() []domain.MCPToolDefinition
	CallTool(ctx context.Context, lease Lease, tool string, args json.RawMessage, progress func(string)) (any, error)
}

// Broker answers catalog methods from SQLite and wakes a container for calls.
type Broker struct {
	store        ports.Store
	runtime      ports.MCPRuntime
	open         SecretOpener
	audit        func(CallRecord)
	maxWarm      int
	clock        atomic.Value // func() time.Time
	mu           sync.Mutex
	warm         map[instanceKey]*warmInstance
	starting     map[instanceKey]*startSlot
	virtual      map[string]VirtualHandler
	subs         map[chan Status]struct{}
	beforeNotify func()
	lastMissing  time.Time
}

type instanceKey struct {
	owner   domain.UserID
	project domain.ProjectID
	capsule domain.CapsuleID
	server  domain.MCPServerID
}

type warmInstance struct {
	proc       ports.MCPProcess
	client     *stdioClient
	instanceID string
	inFlight   int
	lastUsed   time.Time
	idle       time.Duration
	name       string
	server     domain.MCPServerID
	owner      domain.UserID
	project    domain.ProjectID
	capsule    domain.CapsuleID
}

type startSlot struct {
	mu      sync.Mutex
	waiters []func(string)
	message string
	done    chan struct{}
	inst    *warmInstance
	cold    bool
	err     error
}

// NewBroker builds a broker. runtime may be nil until Docker is configured;
// catalog methods still succeed and calls fail closed.
func NewBroker(store ports.Store, runtime ports.MCPRuntime, maxWarm int) *Broker {
	if maxWarm <= 0 {
		maxWarm = defaultMaxWarm
	}
	broker := &Broker{
		store: store, runtime: runtime, maxWarm: maxWarm,
		warm: map[instanceKey]*warmInstance{}, starting: map[instanceKey]*startSlot{},
		virtual: map[string]VirtualHandler{},
		subs:    map[chan Status]struct{}{},
	}
	broker.clock.Store(time.Now)
	return broker
}

// SetSecretOpener installs the function that unseals env and file secrets.
func (b *Broker) SetSecretOpener(open SecretOpener) { b.open = open }

// RegisterVirtual registers a built-in virtual MCP server handled in-process.
func (b *Broker) RegisterVirtual(h VirtualHandler) {
	if h == nil || strings.TrimSpace(h.Name()) == "" {
		return
	}
	b.mu.Lock()
	b.virtual[h.Name()] = h
	b.mu.Unlock()
}

// SetAuditor receives one record per forwarded call. It must not retain tool arguments.
func (b *Broker) SetAuditor(audit func(CallRecord)) { b.audit = audit }

// SetClock overrides the idle clock. Tests use it.
func (b *Broker) SetClock(now func() time.Time) {
	if now != nil {
		b.clock.Store(now)
	}
}

func (b *Broker) now() time.Time {
	return b.clock.Load().(func() time.Time)()
}

// Subscribe returns live status updates. Cancel removes the subscription.
func (b *Broker) Subscribe() (<-chan Status, func()) {
	ch := make(chan Status, 16)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// Probe starts one container, reads the catalog, and removes the container.
func (b *Broker) Probe(ctx context.Context, server domain.MCPServer) (domain.MCPCatalog, error) {
	if b.runtime == nil {
		return domain.MCPCatalog{}, domain.ErrUnsupported
	}
	env, files, err := b.secrets(ctx, server)
	if err != nil {
		return domain.MCPCatalog{}, err
	}
	defer wipeFiles(files)
	proc, err := b.runtime.Start(ctx, ports.MCPLaunch{
		InstanceID: newInstanceID(), Image: server.ResolvedImage,
		Command: server.Command, Args: server.Args, Env: env, Files: files,
		Owner: string(server.OwnerUserID), Server: string(server.ID),
		Idle: server.IdleTimeout,
	})
	if err != nil {
		return domain.MCPCatalog{}, err
	}
	defer proc.Close()
	client := newStdioClient(proc.Stdin(), proc.Stdout())
	catalog, err := readCatalog(ctx, client, server.Name)
	if err != nil {
		if detail := scrubDiagnostics(proc, env, files); detail != "" {
			return domain.MCPCatalog{}, fmt.Errorf("%w: %s", err, detail)
		}
		return domain.MCPCatalog{}, err
	}
	if err := domain.ValidateCatalog(catalog); err != nil {
		return domain.MCPCatalog{}, err
	}
	return catalog, nil
}

// Handle answers one JSON-RPC request for a leased Capsule.
func (b *Broker) Handle(ctx context.Context, lease Lease, serverName string, request rpcRequest, progress func(string)) (any, error) {
	if handler := b.virtualHandler(serverName); handler != nil {
		if !lease.allowsVirtual(serverName) {
			return nil, domain.ErrNotFound
		}
		return b.handleVirtual(ctx, lease, handler, request, progress)
	}
	server, overrides, err := b.lookup(ctx, lease, serverName)
	if err != nil {
		return nil, err
	}
	switch request.Method {
	case "initialize":
		return initializeResult(server), nil
	case "notifications/initialized", "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": visibleTools(server, overrides)}, nil
	case "resources/list":
		return map[string]any{"resources": nonNilResources(server.Catalog.Resources)}, nil
	case "prompts/list":
		return map[string]any{"prompts": nonNilPrompts(server.Catalog.Prompts)}, nil
	case "server/discover":
		return nil, &rpcError{Code: -32601, Message: "Method not found"}
	case "tools/call", "resources/read", "prompts/get":
		return b.forward(ctx, lease, server, overrides, request, progress)
	default:
		return nil, &rpcError{Code: -32601, Message: "Method not found"}
	}
}

// StopCapsule drops warm containers tied to one Capsule's lifetime.
func (b *Broker) StopCapsule(capsule domain.CapsuleID) {
	b.mu.Lock()
	var drop []*warmInstance
	for key, inst := range b.warm {
		if key.capsule == capsule {
			drop = append(drop, inst)
			delete(b.warm, key)
		}
	}
	b.mu.Unlock()
	for _, inst := range drop {
		_ = inst.proc.Close()
		b.publish(Status{ServerID: inst.server, Name: inst.name, Owner: inst.owner, CapsuleID: inst.capsule, ProjectID: inst.project, State: domain.MCPStatusSleeping})
	}
}

// StopServer removes warm containers for one owner's server. It returns how
// many were stopped.
func (b *Broker) StopServer(owner domain.UserID, id domain.MCPServerID) int {
	b.mu.Lock()
	var drop []instanceKey
	for key := range b.warm {
		if key.owner == owner && key.server == id {
			drop = append(drop, key)
		}
	}
	instances := make([]*warmInstance, 0, len(drop))
	for _, key := range drop {
		instances = append(instances, b.warm[key])
		delete(b.warm, key)
	}
	b.mu.Unlock()
	for _, inst := range instances {
		_ = inst.proc.Close()
		b.publish(Status{ServerID: inst.server, Name: inst.name, Owner: inst.owner, State: domain.MCPStatusSleeping, ProjectID: inst.project, CapsuleID: inst.capsule})
	}
	return len(instances)
}

// StopAll removes every warm container. Shutdown calls it.
func (b *Broker) StopAll() {
	b.mu.Lock()
	instances := b.warm
	b.warm = map[instanceKey]*warmInstance{}
	b.mu.Unlock()
	for _, inst := range instances {
		_ = inst.proc.Close()
	}
	if b.runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = b.runtime.CleanupOrphans(ctx)
		cancel()
	}
}

// RunReaper calls Reap until ctx is cancelled. The daemon runs it once a second
// so an idle container scales to zero without a manual stop.
func (b *Broker) RunReaper(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.Reap()
		}
	}
}

// Reap stops idle containers whose timeout has elapsed and that have no call
// in flight. It also drops warm entries whose workload the runtime no longer
// has, so a controller TTL cannot leave a session that will never answer.
// The daemon calls it about once a second.
func (b *Broker) Reap() {
	b.dropClosed()
	b.dropMissing()
	now := b.now()
	b.mu.Lock()
	var drop []instanceKey
	for key, inst := range b.warm {
		if inst.idle <= 0 || inst.inFlight > 0 {
			continue
		}
		if now.Sub(inst.lastUsed) >= inst.idle {
			drop = append(drop, key)
		}
	}
	instances := make([]*warmInstance, 0, len(drop))
	for _, key := range drop {
		instances = append(instances, b.warm[key])
		delete(b.warm, key)
	}
	b.mu.Unlock()
	for _, inst := range instances {
		_ = inst.proc.Close()
		b.publish(Status{ServerID: inst.server, Name: inst.name, Owner: inst.owner, State: domain.MCPStatusSleeping, ProjectID: inst.project, CapsuleID: inst.capsule})
	}
}

// Runtime returns the live status of one server for its owner.
func (b *Broker) Runtime(owner domain.UserID, id domain.MCPServerID) (domain.MCPServerRuntimeStatus, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, inst := range b.warm {
		if key.owner == owner && key.server == id {
			expires := time.Time{}
			if inst.idle > 0 {
				expires = inst.lastUsed.Add(inst.idle)
			}
			return domain.MCPStatusWarm, expires
		}
	}
	for key := range b.starting {
		if key.owner == owner && key.server == id {
			return domain.MCPStatusStarting, time.Time{}
		}
	}
	return domain.MCPStatusSleeping, time.Time{}
}

func (b *Broker) forward(ctx context.Context, lease Lease, server domain.MCPServer, overrides map[string]domain.MCPToolPolicy, request rpcRequest, progress func(string)) (any, error) {
	tool := toolOf(request)
	if request.Method == "tools/call" {
		if tool == "" {
			return nil, &rpcError{Code: -32602, Message: "Invalid params"}
		}
		if domain.EffectiveToolPolicy(server.ToolPolicies, overrides, tool) == domain.MCPToolHidden {
			return nil, &rpcError{Code: -32601, Message: "Method not found"}
		}
	}
	started := b.now()
	key := keyFor(server, lease)
	inst, cold, err := b.acquire(ctx, lease, server, progress)
	if err != nil {
		b.record(lease, server.ID, tool, cold, b.now().Sub(started), false)
		if errors.Is(err, domain.ErrResourceExhausted) {
			return nil, &rpcError{Code: -32000, Message: "Too many MCP servers are running"}
		}
		return nil, &rpcError{Code: -32000, Message: "MCP server failed to start"}
	}
	var transport bool
	defer func() { b.finishCall(key, inst, transport) }()
	raw, err := inst.client.Call(ctx, request.Method, json.RawMessage(request.Params))
	transport = transportFailure(err)
	ok := err == nil
	b.record(lease, server.ID, tool, cold, b.now().Sub(started), ok)
	if err != nil {
		var rpc *rpcError
		if errors.As(err, &rpc) {
			return nil, rpc
		}
		return nil, &rpcError{Code: -32000, Message: "MCP server call failed"}
	}
	var result any
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}, nil
	}
	if json.Unmarshal(raw, &result) != nil {
		return nil, &rpcError{Code: -32603, Message: "Invalid MCP response"}
	}
	return result, nil
}

func (b *Broker) acquire(ctx context.Context, lease Lease, server domain.MCPServer, progress func(string)) (*warmInstance, bool, error) {
	key := keyFor(server, lease)
	b.mu.Lock()
	if inst, ok := b.warm[key]; ok {
		inst.inFlight++
		b.mu.Unlock()
		return inst, false, nil
	}
	if slot, ok := b.starting[key]; ok {
		slot.mu.Lock()
		slot.waiters = append(slot.waiters, progress)
		message := slot.message
		slot.mu.Unlock()
		b.mu.Unlock()
		if message != "" && progress != nil {
			progress(message)
		}
		select {
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-slot.done:
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if slot.err != nil {
			return nil, true, slot.err
		}
		return b.hold(key, slot.inst)
	}
	if len(b.warm)+len(b.starting) >= b.maxWarm {
		b.mu.Unlock()
		return nil, false, domain.ErrResourceExhausted
	}
	slot := &startSlot{done: make(chan struct{}), waiters: []func(string){progress}}
	b.starting[key] = slot
	b.mu.Unlock()
	b.publish(Status{ServerID: server.ID, Name: server.Name, Owner: server.OwnerUserID, CapsuleID: lease.CapsuleID, ProjectID: lease.ProjectID, State: domain.MCPStatusStarting, Message: progressMessage(server.Name)})

	// A detached context so one caller's cancel does not fail everyone
	// waiting on this cold start.
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mcpStartTimeout)
	defer cancel()
	inst, err := b.start(startCtx, key, server, lease, slot)
	b.mu.Lock()
	delete(b.starting, key)
	if err == nil {
		b.warm[key] = inst
		if ctx.Err() == nil {
			inst.inFlight++
		}
	}
	b.mu.Unlock()
	slot.inst, slot.cold, slot.err = inst, true, err
	close(slot.done)
	if err != nil {
		b.publish(Status{ServerID: server.ID, Name: server.Name, Owner: server.OwnerUserID, State: domain.MCPStatusError, Message: "MCP server failed to start"})
		return nil, true, err
	}
	expires := time.Time{}
	if inst.idle > 0 {
		expires = inst.lastUsed.Add(inst.idle)
	}
	// Publish warm before honoring this caller's cancel. The container is
	// already serving anyone who coalesced onto the start.
	b.publish(Status{ServerID: server.ID, Name: server.Name, Owner: server.OwnerUserID, CapsuleID: lease.CapsuleID, ProjectID: lease.ProjectID, State: domain.MCPStatusWarm, ExpiresAt: expires})
	if ctx.Err() != nil {
		return nil, true, ctx.Err()
	}
	return inst, true, nil
}

func (b *Broker) start(ctx context.Context, key instanceKey, server domain.MCPServer, lease Lease, slot *startSlot) (*warmInstance, error) {
	if b.runtime == nil {
		return nil, domain.ErrUnsupported
	}
	if b.beforeNotify != nil {
		b.beforeNotify()
	}
	message := progressMessage(server.Name)
	slot.notify(message)
	env, files, err := b.secrets(ctx, server)
	if err != nil {
		return nil, err
	}
	defer wipeFiles(files)
	instanceID := newInstanceID()
	proc, err := b.runtime.Start(ctx, ports.MCPLaunch{
		InstanceID: instanceID, Image: server.ResolvedImage,
		Command: server.Command, Args: server.Args, Env: env, Files: files,
		Owner: string(server.OwnerUserID), Server: string(server.ID),
		Idle: server.IdleTimeout,
	})
	if err != nil {
		return nil, err
	}
	client := newStdioClient(proc.Stdin(), proc.Stdout())
	if err := initialize(ctx, client); err != nil {
		detail := scrubDiagnostics(proc, env, files)
		_ = proc.Close()
		if detail != "" {
			return nil, fmt.Errorf("%w: %s", err, detail)
		}
		return nil, err
	}
	return &warmInstance{
		proc: proc, client: client, instanceID: instanceID, lastUsed: b.now(), idle: server.IdleTimeout,
		name: server.Name, server: server.ID, owner: server.OwnerUserID,
		project: lease.ProjectID, capsule: key.capsule,
	}, nil
}

func (b *Broker) hold(key instanceKey, inst *warmInstance) (*warmInstance, bool, error) {
	if inst == nil {
		return nil, true, errors.New("MCP server failed to start")
	}
	b.mu.Lock()
	current, ok := b.warm[key]
	if !ok || current != inst {
		b.mu.Unlock()
		return nil, true, errors.New("MCP server stopped during startup")
	}
	current.inFlight++
	b.mu.Unlock()
	return current, true, nil
}

func (b *Broker) finishCall(key instanceKey, inst *warmInstance, failed bool) {
	b.mu.Lock()
	if inst.inFlight > 0 {
		inst.inFlight--
	}
	if failed {
		if current, ok := b.warm[key]; ok && current == inst {
			delete(b.warm, key)
			b.mu.Unlock()
			_ = inst.proc.Close()
			b.publish(Status{ServerID: inst.server, Name: inst.name, Owner: inst.owner, State: domain.MCPStatusSleeping, ProjectID: inst.project, CapsuleID: inst.capsule})
			return
		}
		b.mu.Unlock()
		return
	}
	inst.lastUsed = b.now()
	b.mu.Unlock()
}

func (s *startSlot) notify(message string) {
	s.mu.Lock()
	s.message = message
	waiters := append([]func(string){}, s.waiters...)
	s.mu.Unlock()
	for _, wait := range waiters {
		if wait != nil {
			wait(message)
		}
	}
}

func (b *Broker) lookup(ctx context.Context, lease Lease, name string) (domain.MCPServer, map[string]domain.MCPToolPolicy, error) {
	if !domain.ValidMCPServerName(name) {
		return domain.MCPServer{}, nil, domain.ErrNotFound
	}
	sys := principal.WithSystem(ctx)
	var server domain.MCPServer
	var overrides map[string]domain.MCPToolPolicy
	err := b.store.View(sys, func(reader ports.Reader) error {
		var err error
		server, err = reader.GetMCPServerByName(sys, lease.OwnerUserID, name)
		if err != nil {
			return err
		}
		if !lease.allows(server.ID) {
			return domain.ErrNotFound
		}
		bindings, err := reader.ListProjectMCPServers(sys, lease.ProjectID)
		if err != nil {
			return err
		}
		for _, binding := range bindings {
			if binding.MCPServerID == server.ID {
				overrides = binding.PolicyOverrides
			}
		}
		return nil
	})
	return server, overrides, err
}

func (b *Broker) secrets(ctx context.Context, server domain.MCPServer) (map[string]string, map[string][]byte, error) {
	if b.open == nil {
		if len(server.EnvCiphertext) == 0 && len(server.FilesCiphertext) == 0 {
			return nil, nil, nil
		}
		return nil, nil, domain.ErrUnsupported
	}
	return b.open(ctx, server)
}

func (b *Broker) record(lease Lease, server domain.MCPServerID, tool string, cold bool, duration time.Duration, ok bool) {
	if b.audit == nil {
		return
	}
	b.audit(CallRecord{
		OwnerUserID: lease.OwnerUserID, CapsuleID: lease.CapsuleID, ProjectID: lease.ProjectID,
		ServerID: server, Tool: tool, ColdStart: cold, Duration: duration, OK: ok,
	})
}

// dropMissing removes warm entries the runtime reports as gone. Agent Sandbox
// deletes a Sandbox at ShutdownTime even when meridiand's idle timer has not
// fired; leaving that entry in the map would wedge the next call on a dead
// stdio stream.
func (b *Broker) dropClosed() {
	b.mu.Lock()
	var drop []instanceKey
	for key, inst := range b.warm {
		if inst.client != nil && inst.client.Closed() {
			drop = append(drop, key)
		}
	}
	b.dropLocked(drop)
}

// dropMissing asks the runtime which warm sandboxes are gone. It runs at
// most every missingInterval so a one-second idle reap does not list pods
// for every warm server on every tick.
func (b *Broker) dropMissing() {
	type presence interface {
		Missing(context.Context, []string) ([]string, error)
	}
	watcher, ok := b.runtime.(presence)
	if !ok || watcher == nil {
		return
	}
	now := b.now()
	b.mu.Lock()
	if !b.lastMissing.IsZero() && now.Sub(b.lastMissing) < missingInterval {
		b.mu.Unlock()
		return
	}
	b.lastMissing = now
	b.mu.Unlock()
	b.mu.Lock()
	ids := make([]string, 0, len(b.warm))
	index := make(map[string]instanceKey, len(b.warm))
	for key, inst := range b.warm {
		if inst.instanceID == "" {
			continue
		}
		ids = append(ids, inst.instanceID)
		index[inst.instanceID] = key
	}
	b.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	gone, err := watcher.Missing(ctx, ids)
	if err != nil || len(gone) == 0 {
		return
	}
	b.mu.Lock()
	var drop []instanceKey
	for _, id := range gone {
		key, ok := index[id]
		if !ok {
			continue
		}
		inst, ok := b.warm[key]
		if !ok || inst.instanceID != id {
			continue
		}
		drop = append(drop, key)
	}
	b.dropLocked(drop)
}

func (b *Broker) dropLocked(keys []instanceKey) {
	instances := make([]*warmInstance, 0, len(keys))
	for _, key := range keys {
		inst, ok := b.warm[key]
		if !ok {
			continue
		}
		delete(b.warm, key)
		instances = append(instances, inst)
	}
	b.mu.Unlock()
	for _, inst := range instances {
		_ = inst.proc.Close()
		b.publish(Status{
			ServerID: inst.server, Name: inst.name, Owner: inst.owner,
			State: domain.MCPStatusSleeping, ProjectID: inst.project, CapsuleID: inst.capsule,
		})
	}
}

func (b *Broker) virtualHandler(name string) VirtualHandler {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.virtual[name]
}

func (b *Broker) handleVirtual(ctx context.Context, lease Lease, h VirtualHandler, request rpcRequest, progress func(string)) (any, error) {
	switch request.Method {
	case "initialize":
		result := map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": h.Name(), "version": "1"},
		}
		if inst := strings.TrimSpace(h.Instructions()); inst != "" {
			result["instructions"] = inst
		}
		return result, nil
	case "notifications/initialized", "ping":
		return map[string]any{}, nil
	case "tools/list":
		defs := h.Tools()
		tools := make([]map[string]any, 0, len(defs))
		for _, tool := range defs {
			item := map[string]any{"name": tool.Name, "description": tool.Description}
			if len(tool.InputSchema) > 0 {
				var schema any
				if json.Unmarshal(tool.InputSchema, &schema) == nil {
					item["inputSchema"] = schema
				}
			} else {
				item["inputSchema"] = map[string]any{"type": "object"}
			}
			tools = append(tools, item)
		}
		return map[string]any{"tools": tools}, nil
	case "resources/list":
		return map[string]any{"resources": []domain.MCPResourceDefinition{}}, nil
	case "prompts/list":
		return map[string]any{"prompts": []domain.MCPPromptDefinition{}}, nil
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(request.Params, &params); err != nil || params.Name == "" {
			return nil, &rpcError{Code: -32602, Message: "Invalid params"}
		}
		started := b.now()
		res, err := h.CallTool(ctx, lease, params.Name, params.Arguments, progress)
		b.record(lease, domain.MCPServerID("virtual:"+h.Name()), params.Name, false, b.now().Sub(started), err == nil)
		if err != nil {
			var rpc *rpcError
			if errors.As(err, &rpc) {
				return nil, rpc
			}
			return nil, virtualToolError(err)
		}
		return res, nil
	default:
		return nil, &rpcError{Code: -32601, Message: "Method not found"}
	}
}

func (b *Broker) publish(status Status) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- status:
		default:
		}
	}
}

func keyFor(server domain.MCPServer, lease Lease) instanceKey {
	key := instanceKey{owner: lease.OwnerUserID, server: server.ID}
	if server.IdleTimeout == 0 {
		key.capsule = lease.CapsuleID
		return key
	}
	key.project = lease.ProjectID
	return key
}

func progressMessage(name string) string {
	return "Starting " + name + " MCP server…"
}

func initializeResult(server domain.MCPServer) map[string]any {
	info := map[string]any{"name": server.Name, "version": server.Catalog.ServerVersion}
	if info["version"] == "" {
		info["version"] = "0"
	}
	capabilities := map[string]any{"tools": map[string]any{}}
	if len(server.Catalog.Resources) > 0 {
		capabilities["resources"] = map[string]any{}
	}
	if len(server.Catalog.Prompts) > 0 {
		capabilities["prompts"] = map[string]any{}
	}
	result := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    capabilities,
		"serverInfo":      info,
	}
	if server.Catalog.Instructions != "" {
		result["instructions"] = server.Catalog.Instructions
	}
	return result
}

func nonNilResources(items []domain.MCPResourceDefinition) []domain.MCPResourceDefinition {
	if items == nil {
		return []domain.MCPResourceDefinition{}
	}
	return items
}

func nonNilPrompts(items []domain.MCPPromptDefinition) []domain.MCPPromptDefinition {
	if items == nil {
		return []domain.MCPPromptDefinition{}
	}
	return items
}

func visibleTools(server domain.MCPServer, overrides map[string]domain.MCPToolPolicy) []map[string]any {
	tools := make([]map[string]any, 0, len(server.Catalog.Tools))
	for _, tool := range server.Catalog.Tools {
		if domain.EffectiveToolPolicy(server.ToolPolicies, overrides, tool.Name) == domain.MCPToolHidden {
			continue
		}
		item := map[string]any{"name": tool.Name, "description": tool.Description}
		if len(tool.InputSchema) > 0 {
			var schema any
			if json.Unmarshal(tool.InputSchema, &schema) == nil {
				item["inputSchema"] = schema
			}
		} else {
			item["inputSchema"] = map[string]any{"type": "object"}
		}
		tools = append(tools, item)
	}
	return tools
}

func toolOf(request rpcRequest) string {
	var params struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(request.Params, &params)
	return params.Name
}

func transportFailure(err error) bool {
	if err == nil {
		return false
	}
	var rpc *rpcError
	if errors.As(err, &rpc) {
		return false
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func scrubDiagnostics(proc ports.MCPProcess, env map[string]string, files map[string][]byte) string {
	type diagnostic interface{ Diagnostics() string }
	source, ok := proc.(diagnostic)
	if !ok {
		return ""
	}
	text := source.Diagnostics()
	for _, value := range env {
		if value != "" {
			text = strings.ReplaceAll(text, value, "[redacted]")
		}
	}
	for _, value := range files {
		if len(value) > 0 {
			text = strings.ReplaceAll(text, string(value), "[redacted]")
		}
	}
	return strings.TrimSpace(text)
}

func initialize(ctx context.Context, client *stdioClient) error {
	if _, err := client.Call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "meridian", "version": "1"},
	}); err != nil {
		return err
	}
	return client.Notify("notifications/initialized", map[string]any{})
}

func readCatalog(ctx context.Context, client *stdioClient, fallbackName string) (domain.MCPCatalog, error) {
	initRaw, err := client.Call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "meridian", "version": "1"},
	})
	if err != nil {
		return domain.MCPCatalog{}, err
	}
	if err := client.Notify("notifications/initialized", map[string]any{}); err != nil {
		return domain.MCPCatalog{}, err
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
	}
	_ = json.Unmarshal(initRaw, &init)
	catalog := domain.MCPCatalog{
		ProtocolVersion: init.ProtocolVersion, ServerName: init.ServerInfo.Name,
		ServerVersion: init.ServerInfo.Version, Instructions: init.Instructions,
	}
	if catalog.ServerName == "" {
		catalog.ServerName = fallbackName
	}
	toolsRaw, err := client.Call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return domain.MCPCatalog{}, err
	}
	var tools struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if json.Unmarshal(toolsRaw, &tools) != nil {
		return domain.MCPCatalog{}, domain.ErrInvalid
	}
	for _, tool := range tools.Tools {
		catalog.Tools = append(catalog.Tools, domain.MCPToolDefinition{
			Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema,
		})
	}
	if raw, err := client.Call(ctx, "resources/list", map[string]any{}); err == nil {
		var listed struct {
			Resources []domain.MCPResourceDefinition `json:"resources"`
		}
		_ = json.Unmarshal(raw, &listed)
		catalog.Resources = listed.Resources
	}
	if raw, err := client.Call(ctx, "prompts/list", map[string]any{}); err == nil {
		var listed struct {
			Prompts []domain.MCPPromptDefinition `json:"prompts"`
		}
		_ = json.Unmarshal(raw, &listed)
		catalog.Prompts = listed.Prompts
	}
	return catalog, nil
}

func wipeFiles(files map[string][]byte) {
	for path, value := range files {
		for i := range value {
			value[i] = 0
		}
		files[path] = nil
	}
}

func newInstanceID() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return "m" + hex.EncodeToString(buf)
}

const maxVirtualErrorBytes = 240

// virtualToolError maps a built-in tool's error to what the agent sees.
// Errors of a known class carry Meridian's own message, cleaned and bounded;
// anything else, such as a transport failure inside meridiand, is reported
// generically so internal detail never reaches the Capsule.
func virtualToolError(err error) *rpcError {
	switch {
	case errors.Is(err, domain.ErrResourceExhausted):
		return &rpcError{Code: -32000, Message: cleanVirtualError(err)}
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrInvalid), errors.Is(err, domain.ErrConflict):
		return &rpcError{Code: -32602, Message: cleanVirtualError(err)}
	case errors.Is(err, domain.ErrUnsupported):
		return &rpcError{Code: -32000, Message: "This tool is not available on this Station"}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return &rpcError{Code: -32000, Message: "Tool call timed out or was cancelled"}
	default:
		return &rpcError{Code: -32000, Message: "Tool call failed"}
	}
}

func cleanVirtualError(err error) string {
	message := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(err.Error(), ""))
	return domain.TruncateUTF8(strings.TrimSpace(message), maxVirtualErrorBytes)
}
