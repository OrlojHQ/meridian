package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/spf13/cobra"
)

func harnessTestRoot(config *cliConfig) *cobra.Command {
	root := &cobra.Command{Use: "meridian", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newHarnessCommand(config))
	return root
}

func TestHarnessRefusesVisibleKeyEntry(t *testing.T) {
	master, terminal, err := pty.Open()
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	defer master.Close()
	defer terminal.Close()
	config := &cliConfig{server: "https://models.invalid", stdin: terminal, stdout: io.Discard}
	cmd := harnessTestRoot(config)
	cmd.SetArgs([]string{"harness", "connect", "openai", "--stdin"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "private file") {
		t.Fatalf("expected safe redirection advice: %v", err)
	}
}

func TestHarnessConnectionDiscoveryAndRevocation(t *testing.T) {
	const item = `{"id":"c1","provider":"openai","name":"Work","createdAt":"2026-11-07T00:00:00Z","resourceVersion":2,"revoked":false}`
	var writes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.Method + " " + req.URL.Path {
		case "GET /provider-connections":
			_, _ = io.WriteString(w, `{"enabled":true,"items":[`+item+`]}`)
		case "PUT /provider-connections/c1":
			writes++
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["revoked"] != true ||
				body["expectedResourceVersion"] != float64(2) || body["name"] != "Work" || body["apiKey"] != "" {
				t.Errorf("wrong revoke payload: %v", err)
			}
			_, _ = io.WriteString(w, strings.Replace(item, "false", "true", 1))
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
	}))
	defer server.Close()
	var out bytes.Buffer
	cfg := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &out}
	for _, tc := range []struct {
		args, want string
		fail       bool
	}{
		{"connections", "version=2\trevoked=false", false},
		{"connect openai --stdin --id c1", "--expected-version", true},
		{"connect openai --stdin --expected-version 2", "--id", true},
		{"revoke c1 --expected-version 2", "--yes", true},
		{"revoke c1 --expected-version 1 --yes", "changed", true},
		{"revoke c1 --expected-version 2 --yes", `"revoked":true`, false},
	} {
		out.Reset()
		cmd := harnessTestRoot(cfg)
		cmd.SetArgs(strings.Fields("harness " + tc.args))
		err := cmd.Execute()
		if (err != nil) != tc.fail || !strings.Contains(out.String()+fmt.Sprint(err), tc.want) {
			t.Errorf("%s: %v %q", tc.args, err, out.String())
		}
	}
	if writes != 1 {
		t.Errorf("writes = %d", writes)
	}
}

func TestHarnessConnectCustomEndpointReadsKeyFromStdin(t *testing.T) {
	const key = "vllm-key-canary"
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		_ = json.Unmarshal(raw, &body)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"id":"c1","provider":"openai-compatible","name":"DGX","baseUrl":"http://192.168.1.20:8000","defaultModel":"qwen3-coder","allowPrivateHttp":true,"createdAt":"2026-11-07T00:00:00Z","resourceVersion":1,"revoked":false}`)
	}))
	defer server.Close()
	var output bytes.Buffer
	config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &output, stdin: strings.NewReader(key + "\n")}
	command := harnessTestRoot(config)
	command.SetArgs([]string{"harness", "connect", "openai-compatible", "--name", "DGX", "--base-url", "http://192.168.1.20:8000/v1", "--allow-private-http", "--model", "qwen3-coder", "--stdin"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if body["apiKey"] != key || body["baseUrl"] != "http://192.168.1.20:8000/v1" || body["allowPrivateHttp"] != true || body["defaultModel"] != "qwen3-coder" || body["provider"] != "openai-compatible" {
		t.Fatalf("unexpected request %v", body)
	}
	if strings.Contains(output.String(), key) {
		t.Fatal("API key printed")
	}
}

func TestHarnessConnectClaudeSetupTokenStaysOutOfOutput(t *testing.T) {
	const token = "sk-ant-oat-claude-login-canary"
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		_ = json.Unmarshal(raw, &body)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"id":"c1","provider":"anthropic","name":"Claude","credentialKind":"oauth","createdAt":"2026-11-10T00:00:00Z","resourceVersion":1,"revoked":false}`)
	}))
	defer server.Close()
	var output bytes.Buffer
	config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &output, stdin: strings.NewReader(token + "\n")}
	command := harnessTestRoot(config)
	command.SetArgs([]string{"harness", "connect", "anthropic", "--oauth", "--stdin"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if body["apiKey"] != token || body["credentialKind"] != "oauth" || body["provider"] != "anthropic" {
		t.Fatalf("unexpected request %v", body)
	}
	if strings.Contains(output.String(), token) {
		t.Fatal("setup token printed")
	}
}

func TestHarnessConnectFlagRules(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		raw, _ := io.ReadAll(request.Body)
		if !strings.Contains(string(raw), `"apiKey":""`) {
			t.Errorf("no-key request carried a key: %s", raw)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"id":"c1","provider":"anthropic-compatible","name":"x","createdAt":"2026-11-07T00:00:00Z","resourceVersion":1,"revoked":false}`)
	}))
	defer server.Close()
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"openai-compatible", "--stdin"}, false},
		{[]string{"openai", "--base-url", "https://x.example", "--stdin"}, false},
		{[]string{"openai", "--no-api-key"}, false},
		{[]string{"openai-compatible", "--base-url", "https://x.example"}, false},
		{[]string{"openai-compatible", "--base-url", "https://x.example", "--stdin", "--no-api-key"}, false},
		{[]string{"ollama", "--stdin"}, false},
		{[]string{"anthropic-compatible", "--base-url", "https://litellm.example", "--no-api-key"}, true},
		{[]string{"openai", "--oauth", "--stdin"}, false},
		{[]string{"xai", "--oauth", "--stdin"}, false},
		{[]string{"xai", "--base-url", "https://x.example", "--stdin"}, false},
		{[]string{"grok", "--stdin"}, false},
		{[]string{"grok", "--name", "Work"}, false},
		{[]string{"anthropic", "--oauth"}, false},
	} {
		config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: io.Discard, stdin: strings.NewReader("ignored")}
		command := harnessTestRoot(config)
		command.SetArgs(append([]string{"harness", "connect"}, tc.args...))
		if err := command.Execute(); (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc.args, err)
		}
	}
	if requests != 1 {
		t.Fatalf("sent %d requests", requests)
	}
}

func TestHarnessDisconnectRemovesRevokedConnection(t *testing.T) {
	var method, path string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		method, path = request.Method, request.URL.Path
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	var output bytes.Buffer
	config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &output}
	command := harnessTestRoot(config)
	command.SetArgs([]string{"harness", "disconnect", "conn_123"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodDelete || path != "/provider-connections/conn_123" {
		t.Fatalf("%s %s", method, path)
	}
	if !strings.Contains(output.String(), "Removed the connection.") {
		t.Fatal(output.String())
	}
}

func TestHarnessConnectGrokDeviceFlow(t *testing.T) {
	prevInterval := grokPollInterval
	grokPollInterval = time.Millisecond
	t.Cleanup(func() { grokPollInterval = prevInterval })

	var startBody map[string]any
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.Method == http.MethodPost && request.URL.Path == "/provider-connections/grok/sign-ins":
			raw, _ := io.ReadAll(request.Body)
			_ = json.Unmarshal(raw, &startBody)
			_, _ = io.WriteString(writer, `{"id":"g1","verificationUri":"https://auth.x.ai/device","verificationUriComplete":"https://auth.x.ai/device?user_code=GRK-9001","userCode":"GRK-9001","expiresAt":"2026-11-30T13:00:00Z","state":"pending"}`)
		case request.Method == http.MethodGet && request.URL.Path == "/provider-connections/grok/sign-ins/g1":
			polls++
			if polls == 1 {
				_, _ = io.WriteString(writer, `{"id":"g1","verificationUri":"https://auth.x.ai/device","verificationUriComplete":"https://auth.x.ai/device?user_code=GRK-9001","userCode":"GRK-9001","expiresAt":"2026-11-30T13:00:00Z","state":"pending"}`)
				return
			}
			_, _ = io.WriteString(writer, `{"id":"g1","verificationUri":"https://auth.x.ai/device","verificationUriComplete":"https://auth.x.ai/device?user_code=GRK-9001","userCode":"GRK-9001","expiresAt":"2026-11-30T13:00:00Z","state":"completed","connectionId":"conn_grok","account":"dev@example.com"}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	var output bytes.Buffer
	config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &output}
	command := harnessTestRoot(config)
	command.SetArgs([]string{"harness", "connect", "grok"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if startBody["surface"] != "cli" {
		t.Fatalf("startBody = %v", startBody)
	}
	text := output.String()
	for _, want := range []string{"https://auth.x.ai/device?user_code=GRK-9001", "GRK-9001", "conn_grok", "dev@example.com"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
}

func TestHarnessConnectCursorFlow(t *testing.T) {
	prevInterval := cursorPollInterval
	cursorPollInterval = time.Millisecond
	t.Cleanup(func() { cursorPollInterval = prevInterval })

	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.Method == http.MethodPost && request.URL.Path == "/provider-connections/cursor/sign-ins":
			_, _ = io.WriteString(writer, `{"id":"c1","authorizationUrl":"https://cursor.com/loginDeepControl?uuid=u1&mode=login","expiresAt":"2026-12-01T13:00:00Z","state":"pending"}`)
		case request.Method == http.MethodGet && request.URL.Path == "/provider-connections/cursor/sign-ins/c1":
			polls++
			if polls == 1 {
				_, _ = io.WriteString(writer, `{"id":"c1","authorizationUrl":"https://cursor.com/loginDeepControl?uuid=u1&mode=login","expiresAt":"2026-12-01T13:00:00Z","state":"pending"}`)
				return
			}
			_, _ = io.WriteString(writer, `{"id":"c1","authorizationUrl":"https://cursor.com/loginDeepControl?uuid=u1&mode=login","expiresAt":"2026-12-01T13:00:00Z","state":"completed","connectionId":"conn_cursor","account":"ultra@example.com"}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	var output bytes.Buffer
	config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &output}
	command := harnessTestRoot(config)
	command.SetArgs([]string{"harness", "connect", "cursor"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, want := range []string{"https://cursor.com/loginDeepControl?uuid=u1&mode=login", "conn_cursor", "ultra@example.com"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
}
