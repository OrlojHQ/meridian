package capsuleproto

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUntrustedMCPFlagsSkipAdaptersThatDoNotAcceptThem(t *testing.T) {
	delivery := &StationMCPDelivery{Servers: []StationMCPServer{{Name: "mail"}}}
	pi := injectUntrustedMCP([]string{"pi-rpc", "--", "pi"}, delivery)
	if strings.Join(pi, " ") != "pi-rpc -- pi" {
		t.Fatalf("pi args = %q", pi)
	}
	generic := injectUntrustedMCP([]string{"generic", "--", "adapter"}, delivery)
	if strings.Join(generic, " ") != "generic -- adapter" {
		t.Fatalf("generic args = %q", generic)
	}
	claude := injectUntrustedMCP([]string{"claude-stream", "--", "claude"}, delivery)
	if !strings.Contains(strings.Join(claude, " "), "--untrusted-mcp-server mail=/usr/local/bin/meridian-mcp,stdio,mail --") {
		t.Fatalf("claude args = %q", claude)
	}
}

func TestMergeNativeMCPWritesCodexConfigAndSkipsUnknownHarnesses(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "model = \"test\"\n\n[mcp_servers.mail]\ncommand = \"old\"\n"
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	server := &Server{config: ServerConfig{HarnessHome: home}}
	delivery := &StationMCPDelivery{Servers: []StationMCPServer{{Name: "mail"}}}
	if err := server.mergeNativeMCP("codex", delivery); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "model = \"test\"") || strings.Contains(text, "command = \"old\"") {
		t.Fatalf("codex config = %s", text)
	}
	if !strings.Contains(text, "[mcp_servers.mail]\ncommand = \"/usr/local/bin/meridian-mcp\"") {
		t.Fatalf("codex config = %s", text)
	}
	if err := server.mergeNativeMCP("opencode", delivery); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".meridian", "mcp-servers.json")); !os.IsNotExist(err) {
		t.Fatalf("unknown harness wrote a config file: %v", err)
	}
}
