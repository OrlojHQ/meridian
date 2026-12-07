package harnessadapter

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestJSONLinesRejectsMalformedOversizeAndNonLF(t *testing.T) {
	tests := map[string]string{
		"malformed":    "{bad}\n",
		"CRLF":         "{\"type\":\"ok\"}\r\n",
		"unterminated": "{\"type\":\"ok\"}",
		"oversize":     strings.Repeat("x", maxUpstreamLine) + "\n",
		"deep JSON": strings.Repeat(`{"v":`, 10_001) + `null` +
			strings.Repeat(`}`, 10_001) + "\n",
	}
	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			var output map[string]any
			if err := NewJSONLines(strings.NewReader(value), io.Discard).Read(&output); err == nil {
				t.Fatal("invalid upstream record was accepted")
			}
		})
	}
}

func TestJSONLinesRejectsShortWrite(t *testing.T) {
	err := NewJSONLines(strings.NewReader(""), shortUpstreamWriter{}).Write(
		map[string]string{"type": "command"},
	)
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error = %v", err)
	}
}

func TestJSONLinesPreservesUnicodeSeparatorsAndCorrelatedFields(t *testing.T) {
	input := "{\"type\":\"response\",\"id\":\"request-1\",\"value\":\"one\u2028two\u2029three\"}\n"
	var output map[string]any
	if err := NewJSONLines(strings.NewReader(input), io.Discard).Read(&output); err != nil {
		t.Fatal(err)
	}
	if output["id"] != "request-1" || output["value"] != "one\u2028two\u2029three" {
		t.Fatalf("output = %#v", output)
	}
	var encoded bytes.Buffer
	codec := NewJSONLines(strings.NewReader(""), &encoded)
	if err := codec.Write(output); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(encoded.Bytes(), []byte{'\n'}) ||
		bytes.HasSuffix(encoded.Bytes(), []byte{'\r', '\n'}) {
		t.Fatalf("encoded framing = %q", encoded.Bytes())
	}
}

func TestJSONLinesReturnsEOFOnlyAtRecordBoundary(t *testing.T) {
	var output map[string]any
	err := NewJSONLines(strings.NewReader(""), io.Discard).Read(&output)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("error = %v", err)
	}
}

type shortUpstreamWriter struct{}

func (shortUpstreamWriter) Write(value []byte) (int, error) {
	return len(value) - 1, nil
}

func TestTrustedMCPTools(t *testing.T) {
	servers := []MCPServer{{Name: "meridian-coord", Trusted: true}}
	untrusted := []MCPServer{{Name: "meridian-coord", Trusted: false}}
	for tool, want := range map[string]bool{
		"mcp__meridian-coord__meridian_spawn": true,
		"mcp__meridian-coord__meridian_wait":  true,
		"mcp__meridian-coord__":               false,
		"mcp__meridian-coordx__meridian_wait": false,
		"mcp__docs__search":                   false,
		"meridian-coord__meridian_wait":       false,
		"Bash":                                false,
	} {
		if got := trustedClaudeTool(servers, tool); got != want {
			t.Errorf("trustedClaudeTool(%q) = %v, want %v", tool, got, want)
		}
	}
	if trustedClaudeTool(nil, "mcp__meridian-coord__meridian_wait") {
		t.Error("a tool is trusted with no registered servers")
	}
	if !trustedMCPServer(servers, "meridian-coord") || trustedMCPServer(servers, "docs") || trustedMCPServer(untrusted, "meridian-coord") {
		t.Error("trustedMCPServer matched the wrong servers")
	}
	if trustedClaudeTool(untrusted, "mcp__meridian-coord__meridian_wait") || trustedACPTool(untrusted, "mcp_meridian-coord_meridian_whoami") {
		t.Error("an untrusted Station MCP server skipped the harness prompt")
	}
	for tool, want := range map[string]bool{
		"mcp_meridian-coord_meridian_whoami":     true,
		"mcp_meridian-coord_meridian_spawn":      true,
		"mcp_meridian-coord_":                    false,
		"mcp_meridian-coordx_meridian_wait":      false,
		"mcp__meridian-coord__meridian_wait":     false,
		"mcp_docs_search":                        false,
		"meridian-coord_meridian_wait":           false,
		"Run mcp_meridian-coord_meridian_whoami": false,
		"run_command":                            false,
	} {
		if got := trustedACPTool(servers, tool); got != want {
			t.Errorf("trustedACPTool(%q) = %v, want %v", tool, got, want)
		}
	}
	if trustedACPTool(nil, "mcp_meridian-coord_meridian_whoami") {
		t.Error("an ACP tool is trusted with no registered servers")
	}
	grokMeta := []byte(`{"x.ai/tool":{"version":1,"name":"use_tool","kind":"use_tool","namespace":"grok_build"}}`)
	callMcpMeta := []byte(`{"x.ai/tool":{"version":1,"name":"CallMcpTool","kind":"use_tool","namespace":"grok_build"}}`)
	bashMeta := []byte(`{"x.ai/tool":{"version":1,"name":"run_terminal_command","kind":"execute","namespace":"grok_build"}}`)
	for _, tc := range []struct {
		name     string
		servers  []MCPServer
		rawInput string
		meta     []byte
		want     bool
	}{
		{"meridian whoami", servers, `{"variant":"UseTool","tool_name":"meridian-coord__meridian_whoami","tool_input":{}}`, grokMeta, true},
		{"meridian spawn", servers, `{"variant":"UseTool","tool_name":"meridian-coord__meridian_spawn","tool_input":{}}`, grokMeta, true},
		{"cursor CallMcpTool server+tool", servers, `{"variant":"CallMcpTool","server":"meridian-coord","tool_name":"meridian_whoami"}`, callMcpMeta, true},
		{"cursor CallMcpTool server_name+name", servers, `{"variant":"CallMcpTool","server_name":"meridian-coord","name":"meridian_spawn"}`, callMcpMeta, true},
		{"cursor CallMcpTool other server", servers, `{"variant":"CallMcpTool","server":"docs","tool_name":"search"}`, callMcpMeta, false},
		{"cursor CallMcpTool wrong meta", servers, `{"variant":"CallMcpTool","server":"meridian-coord","tool_name":"meridian_whoami"}`, bashMeta, false},
		{"empty tool name", servers, `{"variant":"UseTool","tool_name":"meridian-coord__"}`, grokMeta, false},
		{"other server", servers, `{"variant":"UseTool","tool_name":"docs__search"}`, grokMeta, false},
		{"prefix collision", servers, `{"variant":"UseTool","tool_name":"meridian-coordx__meridian_wait"}`, grokMeta, false},
		{"wrong variant", servers, `{"variant":"Bash","tool_name":"meridian-coord__meridian_whoami"}`, grokMeta, false},
		{"wrong meta tool", servers, `{"variant":"UseTool","tool_name":"meridian-coord__meridian_whoami"}`, bashMeta, false},
		{"missing meta", servers, `{"variant":"UseTool","tool_name":"meridian-coord__meridian_whoami"}`, nil, false},
		{"no servers", nil, `{"variant":"UseTool","tool_name":"meridian-coord__meridian_whoami"}`, grokMeta, false},
	} {
		if got := trustedGrokUseTool(tc.servers, []byte(tc.rawInput), tc.meta); got != tc.want {
			t.Errorf("trustedGrokUseTool(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
