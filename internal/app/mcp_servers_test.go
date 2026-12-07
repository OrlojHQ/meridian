package app_test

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

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestMCPServerKeepsSecretsOutOfTheAPIAndIsolatesOwners(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key, err := secrets.OpenOrCreateKey(secrets.DefaultKeyPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	pinned := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)
	runtime := &fakeMCPRuntime{pinned: pinned}
	service := app.NewService(store, &testClock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}, &testIDs{}, nopQueue{})
	service.ConfigureSecrets(key)
	broker := mcpgateway.NewBroker(store, runtime, 4)
	gateway := mcpgateway.NewGateway(broker)
	if err := service.ConfigureMCPGateway(gateway, runtime, "https://meridian.example", nil); err != nil {
		t.Fatal(err)
	}
	owner, _ := principal.User(domain.BootstrapOwnerID)
	user := principal.With(ctx, owner)
	view, err := service.CreateMCPServer(user, app.MCPServerInput{
		Name: "mail", Image: "ghcr.io/example/mcp-mail:1", IdleTimeout: 5 * time.Minute,
		Env:   map[string]string{"TOKEN": "super-secret-value"},
		Files: map[string][]byte{"/secrets/token": []byte("file-secret")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if view.Server.ResolvedImage != pinned || len(view.EnvKeys) != 1 || view.EnvKeys[0] != "TOKEN" || view.FilePaths[0] != "/secrets/token" {
		t.Fatalf("view = %+v", view)
	}
	if view.Server.ToolPolicies["list"] != domain.MCPToolAsk {
		t.Fatalf("policies = %v", view.Server.ToolPolicies)
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), "super-secret-value") || strings.Contains(string(encoded), "file-secret") {
		t.Fatalf("API view leaked a secret: %s", encoded)
	}
	if runtime.starts != 1 {
		t.Fatalf("probe starts = %d", runtime.starts)
	}
	other, _ := principal.User("usr_other")
	if _, err := service.GetMCPServer(principal.With(ctx, other), view.Server.ID); err == nil {
		t.Fatal("another user read the server")
	}
	probed, err := service.ProbeMCPServer(user, view.Server.ID, false, view.Server.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.starts != 2 {
		t.Fatalf("refresh tools starts = %d, want 2", runtime.starts)
	}
	token, err := gateway.Issue(mcpgateway.Lease{
		OwnerUserID: domain.BootstrapOwnerID, CapsuleID: "capsule-mcp", ProjectID: "project-mcp",
		Allowed: []domain.MCPServerID{view.Server.ID},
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
		t.Fatalf("call = %d %s", recorder.Code, recorder.Body.String())
	}
	if status, _ := gateway.Broker().Runtime(domain.BootstrapOwnerID, view.Server.ID); status != domain.MCPStatusWarm {
		t.Fatalf("status after call = %s", status)
	}
	if _, err := service.UpdateMCPServer(user, view.Server.ID, app.MCPServerInput{
		ReplaceEnv: true, Env: map[string]string{"TOKEN": "rotated-secret"},
		ExpectedVersion: probed.Server.ResourceVersion, IdleTimeout: -1,
	}); err != nil {
		t.Fatal(err)
	}
	if runtime.starts != 3 {
		t.Fatalf("secret replace started %d containers, want the one warm call", runtime.starts)
	}
	if status, _ := gateway.Broker().Runtime(domain.BootstrapOwnerID, view.Server.ID); status != domain.MCPStatusSleeping {
		t.Fatalf("status after secret replace = %s", status)
	}
}

type nopQueue struct{}

func (nopQueue) Enqueue(context.Context, domain.CapsuleID) error { return nil }

type fakeMCPRuntime struct {
	pinned  string
	starts  int
	closes  atomic.Int32
	lastEnv map[string]string
}

func (f *fakeMCPRuntime) ResolveImage(context.Context, string, bool) (string, error) {
	return f.pinned, nil
}
func (f *fakeMCPRuntime) Stop(context.Context, string) error   { return nil }
func (f *fakeMCPRuntime) CleanupOrphans(context.Context) error { return nil }
func (f *fakeMCPRuntime) Start(_ context.Context, launch ports.MCPLaunch) (ports.MCPProcess, error) {
	f.starts++
	f.lastEnv = launch.Env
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
			if request.Method == "tools/list" {
				result = map[string]any{"tools": []any{map[string]any{"name": "list", "description": "list"}}}
			}
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		}
	}()
	return &fakeMCPProcess{stdin: inW, stdout: outR, onClose: func() { f.closes.Add(1) }}, nil
}

type fakeMCPProcess struct {
	stdin   io.WriteCloser
	stdout  io.Reader
	onClose func()
	once    sync.Once
}

func (p *fakeMCPProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *fakeMCPProcess) Stdout() io.Reader     { return p.stdout }
func (p *fakeMCPProcess) Close() error {
	p.once.Do(func() {
		if p.onClose != nil {
			p.onClose()
		}
		_ = p.stdin.Close()
	})
	return nil
}
