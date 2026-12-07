package mcplazy

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestCachedCatalogDoesNotSpawnUntilACall(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docs.json")
	raw, _ := json.Marshal(catalogFile{
		ProtocolVersion: "2025-06-18", ServerName: "docs", ServerVersion: "1",
		Tools: json.RawMessage(`[{"name":"lookup"}]`), SavedAt: time.Now(),
	})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			CatalogPath: path, Idle: time.Hour, Command: []string{"npx"}, Now: time.Now,
			Spawn: scriptSpawn(&starts),
		}, inR, outW)
	}()
	enc := json.NewEncoder(inW)
	dec := json.NewDecoder(outR)
	if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); err != nil {
		t.Fatal(err)
	}
	var listed map[string]any
	if err := dec.Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 0 {
		t.Fatal("tools/list started the server")
	}
	if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "lookup"}}); err != nil {
		t.Fatal(err)
	}
	var called map[string]any
	if err := dec.Decode(&called); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 1 {
		t.Fatalf("tools/call starts = %d", starts.Load())
	}
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shim did not return")
	}
}

func TestMissingCatalogSpawnsImmediatelyAndRecords(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docs.json")
	var starts atomic.Int32
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			CatalogPath: path, Idle: time.Hour, Command: []string{"npx"}, Now: time.Now,
			Spawn: scriptSpawn(&starts),
		}, inR, outW)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for starts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if starts.Load() != 1 {
		t.Fatal("missing catalog did not spawn")
	}
	enc := json.NewEncoder(inW)
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "initialize", "params": map[string]any{}})
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 8, "method": "tools/list"})
	read := bufio.NewReader(outR)
	if _, err := read.ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	if _, err := read.ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shim did not return")
	}
	saved, err := os.ReadFile(path)
	if err != nil || !json.Valid(saved) {
		t.Fatalf("catalog = %s %v", saved, err)
	}
	var cat catalogFile
	if json.Unmarshal(saved, &cat) != nil || cat.ProtocolVersion == "" || len(cat.Tools) == 0 {
		t.Fatalf("catalog = %s", saved)
	}
}

func TestIdleExitsAfterSpawn(t *testing.T) {
	var starts atomic.Int32
	inR, _ := io.Pipe()
	_, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			Idle: 40 * time.Millisecond, Command: []string{"npx"}, Now: time.Now,
			Spawn: scriptSpawn(&starts),
		}, inR, outW)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("idle shim did not exit")
	}
	if starts.Load() != 1 {
		t.Fatalf("starts = %d", starts.Load())
	}
}

func TestStaleCatalogFallsBackToDirectSpawn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docs.json")
	raw, _ := json.Marshal(catalogFile{
		ProtocolVersion: "2025-06-18", Tools: json.RawMessage(`[]`),
		SavedAt: time.Now().Add(-48 * time.Hour),
	})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	inR, _ := io.Pipe()
	_, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = Run(ctx, Options{
			CatalogPath: path, Idle: time.Hour, Command: []string{"npx"}, Now: time.Now,
			Spawn: scriptSpawn(&starts),
		}, inR, outW)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for starts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if starts.Load() != 1 {
		t.Fatal("stale catalog did not spawn")
	}
}

func scriptSpawn(starts *atomic.Int32) func(context.Context, []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	return func(ctx context.Context, _ []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
		starts.Add(1)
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
					result = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "docs", "version": "1"}}
				}
				if request.Method == "tools/list" {
					result = map[string]any{"tools": []any{map[string]any{"name": "lookup"}}}
				}
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			}
		}()
		go func() {
			<-ctx.Done()
			_ = inR.Close()
		}()
		return inW, outR, func() error { return nil }, nil
	}
}
