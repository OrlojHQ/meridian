package harnesssetup

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPortableNpxDependencies(t *testing.T) {
	for _, content := range []string{
		`{"mcpServers":{"tool":{"command":"npx","args":["-y","@example/tool@1.2.3","--stdio"]}}}`,
		`{"mcp":{"tool":{"command":["npx","--yes","@example/tool@1.2.3","--stdio"]}}}`,
	} {
		files := []File{{Path: ".claude/settings.json", Content: content}}
		deps, err := DependenciesForFiles(files)
		if err != nil || len(deps) != 1 || deps[0] != "@example/tool@1.2.3" {
			t.Fatalf("deps=%v err=%v", deps, err)
		}
		output, err := OfflineNpx(files[0].Path, content)
		if err != nil || !strings.Contains(output, "/opt/meridian-node/bin/npx") || !strings.Contains(output, "--offline") || !strings.Contains(output, "--stdio") {
			t.Fatalf("output=%s err=%v", output, err)
		}
	}
}
func TestLazyNpxWrapsOnlyUnauthenticatedServersWhenEnabled(t *testing.T) {
	content := `{"mcpServers":{"docs":{"command":"npx","args":["-y","@example/tool@1.2.3"]},"secret":{"command":"npx","args":["-y","@example/tool@1.2.3"],"env":{"TOKEN":"x"}}}}`
	off, err := LazyNpx(".claude/settings.json", content, LazyOptions{})
	if err != nil || off != content {
		t.Fatalf("disabled = %s %v", off, err)
	}
	wrapped, err := LazyNpx(".claude/settings.json", content, LazyOptions{Enabled: true, Home: "/home/capsule", Idle: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wrapped, "/usr/local/bin/meridian-mcp") || !strings.Contains(wrapped, "/home/capsule/.meridian-mcp-catalog/docs.json") || !strings.Contains(wrapped, "--idle") {
		t.Fatalf("wrapped = %s", wrapped)
	}
	if !strings.Contains(wrapped, `"TOKEN"`) || !strings.Contains(wrapped, `"command": "npx"`) {
		t.Fatalf("authenticated server was wrapped: %s", wrapped)
	}
}

func TestLazyNpxPreservesCommandArraysAndEnvironment(t *testing.T) {
	content := `{"mcp":{"docs":{"command":["npx","-y","@example/tool@1.2.3"]},"keyed":{"command":["npx","-y","@example/tool@1.2.3"],"environment":{"TOKEN":"x"}}}}`
	wrapped, err := LazyNpx(".config/opencode/opencode.json", content, LazyOptions{Enabled: true, Home: "/home/capsule", Idle: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(wrapped), &parsed); err != nil {
		t.Fatal(err)
	}
	servers := parsed["mcp"].(map[string]any)
	command, ok := servers["docs"].(map[string]any)["command"].([]any)
	if !ok || command[0] != "/usr/local/bin/meridian-mcp" || command[1] != "lazy" {
		t.Fatalf("command = %#v", servers["docs"])
	}
	keyed := servers["keyed"].(map[string]any)["command"].([]any)
	if keyed[0] != "npx" {
		t.Fatalf("environment server was wrapped: %#v", servers["keyed"])
	}
}

func TestRejectUnpinnedNpxDependencies(t *testing.T) {
	for _, value := range []string{"tool", "tool@latest", "tool@^1.2.3", "https://example.com/tool", "--package=tool@1.2.3"} {
		_, _, err := npxPackage(map[string]any{"command": "npx", "args": []any{value}})
		if err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
}
