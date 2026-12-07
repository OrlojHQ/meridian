package mcpshim

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStdioDiscoversLocallyAndForwardsCalls(t *testing.T) {
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, string(body))
		if r.Header.Get("Authorization") != "Bearer lease-token" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"message\":\"Starting mail MCP server…\"}}\n\n")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"ok\":true}}\n\n")
	}))
	defer upstream.Close()
	var out strings.Builder
	err := Stdio(context.Background(), Config{
		Server: "mail", GatewayURL: upstream.URL, Lease: "lease-token", HTTP: upstream.Client(),
	}, strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list"}}`,
		"",
	}, "\n")), &out)
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "-32601") || !strings.Contains(text, `"ok":true`) {
		t.Fatalf("stdout = %s", text)
	}
	if len(seen) != 1 || strings.Contains(seen[0], "server/discover") {
		t.Fatalf("upstream saw %v", seen)
	}
	if !strings.Contains(text, "Starting mail MCP server") {
		t.Fatalf("progress was not forwarded: %s", text)
	}
}

func TestStdioDoesNotTreatJSONAsSSEAndRejectsGatewayErrors(t *testing.T) {
	jsonUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"text":"event: not a frame"}}`)
	}))
	defer jsonUpstream.Close()
	var out strings.Builder
	err := Stdio(context.Background(), Config{
		Server: "mail", GatewayURL: jsonUpstream.URL, Lease: "lease-token", HTTP: jsonUpstream.Client(),
	}, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`+"\n"), &out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "event: not a frame") {
		t.Fatalf("stdout = %s", out.String())
	}

	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	defer denied.Close()
	out.Reset()
	err = Stdio(context.Background(), Config{
		Server: "mail", GatewayURL: denied.URL, Lease: "lease-token", HTTP: denied.Client(),
	}, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`+"\n"), &out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "nope") || !strings.Contains(out.String(), "MCP gateway request failed") {
		t.Fatalf("stdout = %s", out.String())
	}
}
