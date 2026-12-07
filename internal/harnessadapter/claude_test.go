package harnessadapter

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
)

const claudeFixtureSession = "0be09774-1259-4747-b6b0-81cc54dda2e4"

func runClaudeFixture(
	t *testing.T,
	config ClaudeConfig,
	initial adapterproto.Kind,
	resume string,
) (*adapterproto.Decoder, *adapterproto.Encoder, string, chan error) {
	t.Helper()
	return runClaudeFixtureWith(t, config, initial, resume, false)
}

func runClaudeFixtureWith(
	t *testing.T,
	config ClaudeConfig,
	initial adapterproto.Kind,
	resume string,
	models bool,
) (*adapterproto.Decoder, *adapterproto.Encoder, string, chan error) {
	t.Helper()
	return runClaudeFixtureCaps(t, config, initial, resume, testCapabilities(models, false))
}

func runClaudeFixtureCaps(
	t *testing.T,
	config ClaudeConfig,
	initial adapterproto.Kind,
	resume string,
	capabilities adapterproto.Capabilities,
) (*adapterproto.Decoder, *adapterproto.Encoder, string, chan error) {
	t.Helper()
	arguments := filepath.Join(t.TempDir(), "arguments.json")
	t.Setenv("MERIDIAN_CLAUDE_HELPER", "1")
	t.Setenv("MERIDIAN_CLAUDE_HELPER_ARGUMENTS", arguments)
	config.Command = append([]string{os.Args[0], "-test.run=^TestClaudeStreamHelper$", "--"}, config.Command...)
	controller, adapter := net.Pipe()
	t.Cleanup(func() { _ = controller.Close() })
	done := make(chan error, 1)
	go func() {
		done <- RunClaudeStream(context.Background(), adapter, adapter, config)
	}()
	decoder, encoder := negotiateTestAdapterCaps(t, controller, initial, resume, capabilities)
	return decoder, encoder, arguments, done
}

func TestClaudeStreamReportsContextUsage(t *testing.T) {
	decoder, encoder, _, _ := runClaudeFixtureCaps(t, ClaudeConfig{Permissions: true},
		adapterproto.KindStart, "", testCapabilities(false, true))
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	// The window is known only from the first result, so the first turn
	// reports once, at its end, with the latest main-loop call's input. The
	// subagent's call and the helper model's window are not counted.
	sendTestMessage(t, encoder, "message-1", "context")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 1 ||
		usage[0] != (adapterproto.ContextUsage{Tokens: 25006, Window: 1000000}) {
		t.Fatalf("first turn usage = %#v", usage)
	}
	// Later calls report as they happen, once per change.
	sendTestMessage(t, encoder, "message-2", "context-again")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 1 ||
		usage[0] != (adapterproto.ContextUsage{Tokens: 31406, Window: 1000000}) {
		t.Fatalf("second turn usage = %#v", usage)
	}
	// compact_boundary reports the compaction with its post_tokens.
	sendTestMessage(t, encoder, "message-3", "/compact")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 1 ||
		usage[0] != (adapterproto.ContextUsage{Tokens: 4100, Window: 1000000, Compacted: true}) {
		t.Fatalf("compaction usage = %#v", usage)
	}
	// An automatic compaction without post_tokens leaves the size unknown
	// until the next call.
	sendTestMessage(t, encoder, "message-4", "auto-compact")
	usage := readContextUntilIdle(t, decoder)
	if len(usage) != 2 || usage[0] != (adapterproto.ContextUsage{Window: 1000000, Compacted: true}) ||
		usage[1] != (adapterproto.ContextUsage{Tokens: 9000, Window: 1000000}) {
		t.Fatalf("automatic compaction usage = %#v", usage)
	}
}

func TestClaudeStreamSendsNoContextUsageUnlessNegotiated(t *testing.T) {
	decoder, encoder, _, _ := runClaudeFixture(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "")
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	sendTestMessage(t, encoder, "message-1", "context")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 0 {
		t.Fatalf("un-negotiated usage = %#v", usage)
	}
}

func TestClaudeStreamReportsThoughtsWhenNegotiated(t *testing.T) {
	caps := testCapabilities(false, false)
	caps.Thoughts = true
	decoder, encoder, _, _ := runClaudeFixtureCaps(t, ClaudeConfig{Permissions: true},
		adapterproto.KindStart, "", caps)
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	sendTestMessage(t, encoder, "message-1", "think")
	var deltaID, finalID string
	var deltas, finals []string
	for {
		frame := readFrame(t, decoder)
		switch frame.Type {
		case adapterproto.KindThoughtDelta:
			deltaID = frame.MessageID
			deltas = append(deltas, frame.Content)
		case adapterproto.KindThoughtMessage:
			finalID = frame.MessageID
			finals = append(finals, frame.Content)
		case adapterproto.KindStatus:
			if frame.Status == adapterproto.StatusIdle {
				if deltaID == "" || deltaID != finalID ||
					strings.Join(deltas, "") != "weighing options" ||
					len(finals) != 1 || finals[0] != "weighing options" {
					t.Fatalf("claude thoughts = id:%q/%q deltas:%#v finals:%#v", deltaID, finalID, deltas, finals)
				}
				return
			}
		}
	}
}

func TestClaudeStreamReportsAndSwitchesModels(t *testing.T) {
	decoder, encoder, _, _ := runClaudeFixtureWith(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "", true)
	_ = readStatus(t, decoder, adapterproto.StatusStarting)
	models := readKind(t, decoder, adapterproto.KindModels).Models
	if models.Current != "default" || len(models.Options) != 3 ||
		models.Options[0].Label != "Default (recommended)" || models.Options[1].ID != "sonnet" ||
		models.Options[2].Description != "Locked for this account" {
		t.Fatalf("models = %#v", models)
	}
	// The "default" row names the model behind it before any turn.
	if models.Resolved != "Opus 5.5" || models.Effort == nil || models.Effort.Current != "" {
		t.Fatalf("initial resolved model and effort = %#v", models)
	}
	// get_settings then reports the effort Claude Code starts on.
	settled := readKind(t, decoder, adapterproto.KindModels).Models
	if settled.Resolved != "Opus 5.5" || settled.Effort.Current != "high" {
		t.Fatalf("settled = %#v / %#v", settled, settled.Effort)
	}
	sendSetModel(t, encoder, "switch-1", "gpt-6")
	if failure := readKind(t, decoder, adapterproto.KindError); failure.Code != "model_unavailable" {
		t.Fatalf("unknown model = %#v", failure)
	}
	sendSetModel(t, encoder, "switch-2", "sonnet")
	switched := readKind(t, decoder, adapterproto.KindModels).Models
	// The level already in effect stays visible while settings are read again.
	// Sonnet offers high, so the switch does not clamp it.
	if switched.Current != "sonnet" || switched.Resolved != "Sonnet 5.5" || switched.Effort.Current != "high" {
		t.Fatalf("switched = %#v / %#v", switched, switched.Effort)
	}
	if settled := readKind(t, decoder, adapterproto.KindModels).Models; settled.Effort.Current != "low" {
		t.Fatalf("switched effort = %#v", settled.Effort)
	}
	sendSetModel(t, encoder, "switch-3", "opus-locked")
	failure := readKind(t, decoder, adapterproto.KindError)
	if failure.Code != "model_unavailable" || !strings.Contains(failure.Summary, "not available") {
		t.Fatalf("refused switch = %#v", failure)
	}
	// A turn's system/init names the model and effort Claude Code actually
	// ran, including a change made inside Claude Code.
	sendTestMessage(t, encoder, "message-1", "typed-model")
	if typed := readKind(t, decoder, adapterproto.KindModels).Models; typed.Resolved != "Haiku 5.5" ||
		typed.Effort.Current != "low" {
		t.Fatalf("typed model = %#v / %#v", typed, typed.Effort)
	}
}

func TestClaudeStreamReportsAndChangesEffort(t *testing.T) {
	decoder, encoder, _, _ := runClaudeFixtureWith(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "", true)
	_ = readStatus(t, decoder, adapterproto.StatusStarting)
	effort := readKind(t, decoder, adapterproto.KindModels).Models.Effort
	if effort == nil || effort.Current != "" || len(effort.Options) != 3 || effort.Options[2].Label != "Max" {
		t.Fatalf("effort = %#v", effort)
	}
	if settled := readKind(t, decoder, adapterproto.KindModels).Models.Effort; settled.Current != "high" {
		t.Fatalf("starting effort = %#v", settled)
	}
	sendSetEffort(t, encoder, "effort-1", "medium")
	if failure := readKind(t, decoder, adapterproto.KindError); failure.Code != "effort_unavailable" {
		t.Fatalf("unlisted effort = %#v", failure)
	}
	sendSetEffort(t, encoder, "effort-2", "max")
	if failure := readKind(t, decoder, adapterproto.KindError); failure.Code != "effort_unavailable" ||
		!strings.Contains(failure.Summary, "CLAUDE_CODE_EFFORT_LEVEL") {
		t.Fatalf("refused effort = %#v", failure)
	}
	sendSetEffort(t, encoder, "effort-3", "low")
	if changed := readKind(t, decoder, adapterproto.KindModels).Models.Effort; changed.Current != "low" {
		t.Fatalf("changed = %#v", changed)
	}
	// A level Meridian applied carries over a model switch.
	sendSetModel(t, encoder, "switch-1", "sonnet")
	if switched := readKind(t, decoder, adapterproto.KindModels).Models; switched.Effort == nil ||
		switched.Effort.Current != "low" || len(switched.Effort.Options) != 2 {
		t.Fatalf("switched = %#v", switched)
	}
	sendSetModel(t, encoder, "switch-2", "opus-locked")
	_ = readKind(t, decoder, adapterproto.KindError)
}

func TestClaudeStreamKeepsEffortWhenATurnOmitsIt(t *testing.T) {
	decoder, encoder, _, _ := runClaudeFixtureWith(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "", true)
	_ = readStatus(t, decoder, adapterproto.StatusStarting)
	if settled := readKind(t, decoder, adapterproto.KindModels).Models; settled.Effort == nil || settled.Effort.Current != "" {
		t.Fatalf("initial effort = %#v", settled.Effort)
	}
	if settled := readKind(t, decoder, adapterproto.KindModels).Models.Effort; settled.Current != "high" {
		t.Fatalf("starting effort = %#v", settled)
	}
	// A turn names the model that ran and does not repeat the effort. The
	// level already in effect stays the current one.
	sendTestMessage(t, encoder, "message-1", "keep-effort")
	kept := readKind(t, decoder, adapterproto.KindModels).Models
	if kept.Resolved != "Haiku 5.5" || kept.Effort == nil || kept.Effort.Current != "high" {
		t.Fatalf("turn without effort = %#v / %#v", kept, kept.Effort)
	}
}

func TestClaudeStreamAppliesTheClampedEffortTheOperatorChose(t *testing.T) {
	t.Setenv("MERIDIAN_CLAUDE_HELPER_HAIKU", "1")
	decoder, encoder, _, _ := runClaudeFixtureWith(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "", true)
	_ = readStatus(t, decoder, adapterproto.StatusStarting)
	_ = readKind(t, decoder, adapterproto.KindModels)
	_ = readKind(t, decoder, adapterproto.KindModels)
	sendSetEffort(t, encoder, "effort-1", "high")
	if changed := readKind(t, decoder, adapterproto.KindModels).Models.Effort; changed.Current != "high" {
		t.Fatalf("chosen = %#v", changed)
	}
	sendSetModel(t, encoder, "switch-1", "haiku")
	switched := readKind(t, decoder, adapterproto.KindModels).Models
	if switched.Effort == nil || switched.Effort.Current != "medium" {
		t.Fatalf("clamped = %#v", switched.Effort)
	}
	// The harness is told to run at the clamped level, so the level it
	// reports next is medium rather than its own default.
	confirmed := readKind(t, decoder, adapterproto.KindModels).Models
	if confirmed.Effort == nil || confirmed.Effort.Current != "medium" || confirmed.Resolved != "Haiku 5.5" {
		t.Fatalf("applied = %#v / %#v", confirmed, confirmed.Effort)
	}
}

func TestClaudeStreamClampsEffortWhenTheModelDoesNotOfferIt(t *testing.T) {
	t.Setenv("MERIDIAN_CLAUDE_HELPER_HAIKU", "1")
	decoder, encoder, _, _ := runClaudeFixtureWith(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "", true)
	_ = readStatus(t, decoder, adapterproto.StatusStarting)
	_ = readKind(t, decoder, adapterproto.KindModels)
	if settled := readKind(t, decoder, adapterproto.KindModels).Models.Effort; settled.Current != "high" {
		t.Fatalf("starting effort = %#v", settled)
	}
	sendSetModel(t, encoder, "switch-1", "haiku")
	switched := readKind(t, decoder, adapterproto.KindModels).Models
	// high is not offered; the highest offered level that does not exceed it is medium.
	if switched.Current != "haiku" || switched.Resolved != "Haiku 5.5" || switched.Effort == nil ||
		switched.Effort.Current != "medium" || len(switched.Effort.Options) != 2 {
		t.Fatalf("clamped = %#v / %#v", switched, switched.Effort)
	}
	if confirmed := readKind(t, decoder, adapterproto.KindModels).Models; confirmed.Effort == nil ||
		confirmed.Effort.Current != "low" || confirmed.Resolved != "Haiku 5.5" {
		t.Fatalf("confirmed = %#v / %#v", confirmed, confirmed.Effort)
	}
}

func TestClaudeStreamReportsRequestRetries(t *testing.T) {
	decoder, encoder, _, _ := runClaudeFixture(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "")
	_ = readStatus(t, decoder, adapterproto.StatusStarting)
	sendTestMessage(t, encoder, "message-1", "retry")
	_ = readStatus(t, decoder, adapterproto.StatusRunning)
	for _, want := range []string{
		"Model request failed: the model provider could not be reached. Retrying, attempt 1 of 10.",
		"Model request failed: the provider is overloaded (HTTP 529). Retrying, attempt 2 of 10.",
	} {
		retry := readKind(t, decoder, adapterproto.KindError)
		if retry.Code != "provider_retry" || !retry.Retryable || retry.Summary != want {
			t.Fatalf("retry = %#v, want summary %q", retry, want)
		}
	}
	// A retry does not end the turn.
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
}

func TestClaudeRetrySummary(t *testing.T) {
	for _, tc := range []struct {
		category                 string
		status, attempt, retries int
		want                     string
	}{
		{"rate_limit", 429, 3, 10, "Model request failed: the provider is rate limiting requests (HTTP 429). Retrying, attempt 3 of 10."},
		{"authentication_failed", 401, 1, 0, "Model request failed: the provider rejected the credentials (HTTP 401). Retrying, attempt 1."},
		{"server_error", 503, 0, 0, "Model request failed: the provider returned an error (HTTP 503). Retrying."},
		{"<script>", 7000, 1, 10, "Model request failed: the model provider could not be reached. Retrying, attempt 1 of 10."},
	} {
		if got := claudeRetrySummary(tc.category, tc.status, tc.attempt, tc.retries); got != tc.want {
			t.Errorf("claudeRetrySummary(%q, %d, %d, %d) = %q, want %q", tc.category, tc.status, tc.attempt, tc.retries, got, tc.want)
		}
	}
}

func TestClaudeModelName(t *testing.T) {
	for id, want := range map[string]string{
		"claude-opus-5-5":              "Opus 5.5",
		"claude-fable-5-1":             "Fable 5.1",
		"claude-sonnet-5":              "Sonnet 5",
		"claude-sonnet-4-5-20250929":   "Sonnet 4.5",
		"claude-3-5-sonnet-20241022":   "Sonnet 3.5",
		"claude-opus-5-5[1m]":          "Opus 5.5 (1M)",
		"default":                      "",
		"claude-":                      "",
		"claude-opus":                  "",
		"claude-opus--5":               "",
		"claude-Opus-5":                "",
		"us.anthropic.claude-opus-5-5": "",
		"claude-opus-5-5\u202e":        "",
		"claude-opus-123456":           "",
	} {
		if got := claudeModelName(id); got != want {
			t.Errorf("claudeModelName(%q) = %q, want %q", id, got, want)
		}
	}
}

func sendTestMessage(t *testing.T, encoder *adapterproto.Encoder, id, content string) {
	t.Helper()
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
		ID: id, SessionID: "session-1", Role: adapterproto.RoleUser, Content: content,
	})
}

func TestUntrustedClaudeMCPServerDoesNotSkipThePrompt(t *testing.T) {
	servers := []MCPServer{{Name: "mail", Trusted: false}, {Name: "meridian-coord", Trusted: true}}
	if trustedClaudeTool(servers, "mcp__mail__send") {
		t.Fatal("untrusted Station MCP server skipped the harness prompt")
	}
	if !trustedClaudeTool(servers, "mcp__meridian-coord__meridian_wait") {
		t.Fatal("meridian-coord must stay trusted")
	}
}

func TestClaudeStreamContract(t *testing.T) {
	decoder, encoder, argumentsPath, done := runClaudeFixture(t, ClaudeConfig{
		Command:     []string{"--model", "sonnet"},
		Permissions: true,
		MCPServers: []MCPServer{{
			Name: "meridian-coord", Command: "/usr/local/bin/meridian-coord", Arguments: []string{"mcp"}, Trusted: true,
		}},
	}, adapterproto.KindStart, "")
	_ = readStatus(t, decoder, adapterproto.StatusStarting)
	_ = readStatus(t, decoder, adapterproto.StatusIdle)

	sendTestMessage(t, encoder, "message-1", "hello")
	frames := readUntil(t, decoder, adapterproto.KindAssistantMessage)
	assertKinds(t, frames, adapterproto.KindStatus, adapterproto.KindAssistantDelta)
	final := frames[len(frames)-1]
	if final.Content != "hello" || final.MessageID != "msg_fixture_1-1" {
		t.Fatalf("final message = %#v", final)
	}
	for _, frame := range frames {
		if frame.Type == adapterproto.KindAssistantDelta && frame.MessageID != final.MessageID {
			t.Fatalf("delta and final message ids differ: %#v", frame)
		}
	}
	idle := readStatus(t, decoder, adapterproto.StatusIdle)
	wantResume := `{"driver":"claude-stream","sessionId":"` + claudeFixtureSession + `"}`
	if idle.ResumeState != wantResume {
		t.Fatalf("resume state = %q", idle.ResumeState)
	}

	sendTestMessage(t, encoder, "message-2", "tool")
	frames = readUntil(t, decoder, adapterproto.KindPermissionRequest)
	assertKinds(t, frames, adapterproto.KindToolStart)
	request := frames[len(frames)-1]
	if request.Permission.Kind != "Bash" || !strings.Contains(request.Permission.Summary, "echo meridian") {
		t.Fatalf("permission request = %#v", request)
	}
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindPermissionResponse,
		ID: "permission-response-1", ResponseTo: request.ID,
		Permission: &adapterproto.Permission{Kind: "Bash", Choice: "allow"},
	})
	result := readKind(t, decoder, adapterproto.KindToolResult)
	if result.ToolCallID != "toolu_fixture" || result.Result != "allowed: echo meridian" {
		t.Fatalf("tool result = %#v", result)
	}
	if final := readKind(t, decoder, adapterproto.KindAssistantMessage); final.Content != "tool finished" {
		t.Fatalf("tool turn final = %#v", final)
	}
	_ = readStatus(t, decoder, adapterproto.StatusIdle)

	sendTestMessage(t, encoder, "message-coord", "coord")
	frames = readUntil(t, decoder, adapterproto.KindAssistantMessage)
	for _, frame := range frames {
		if frame.Type == adapterproto.KindPermissionRequest {
			t.Fatalf("trusted MCP tool asked the operator: %#v", frame)
		}
	}
	if final := frames[len(frames)-1]; final.Content != "coord allow" {
		t.Fatalf("coord turn final = %#v", final)
	}
	_ = readStatus(t, decoder, adapterproto.StatusIdle)

	sendTestMessage(t, encoder, "message-3", "ask")
	first := readKind(t, decoder, adapterproto.KindInputRequest)
	second := readKind(t, decoder, adapterproto.KindInputRequest)
	if !strings.Contains(first.Input.Prompt, "Which color?") || !strings.Contains(first.Input.Prompt, "- red (warm)") {
		t.Fatalf("first question = %#v", first)
	}
	for _, answer := range []struct{ request, value string }{{second.ID, "fast"}, {first.ID, "red"}} {
		writeTestFrame(t, encoder, adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindInputResponse,
			ID: "input-response-" + answer.value, ResponseTo: answer.request,
			Input: &adapterproto.Input{Value: answer.value},
		})
	}
	// Claude reported the answer only in its result record, so the adapter
	// must synthesize the turn's final assistant message.
	final = readKind(t, decoder, adapterproto.KindAssistantMessage)
	if final.Content != `answered {"Speed?":"fast","Which color?":"red"}` {
		t.Fatalf("synthesized final = %#v", final)
	}
	_ = readStatus(t, decoder, adapterproto.StatusIdle)

	sendTestMessage(t, encoder, "message-4", "subagent")
	frames = readUntil(t, decoder, adapterproto.KindAssistantMessage)
	for _, frame := range frames {
		if strings.Contains(frame.Content, "subagent internals") {
			t.Fatalf("subagent record leaked: %#v", frame)
		}
	}
	if frames[len(frames)-1].Content != "subagent done" {
		t.Fatalf("subagent final = %#v", frames[len(frames)-1])
	}
	_ = readStatus(t, decoder, adapterproto.StatusIdle)

	sendTestMessage(t, encoder, "message-5", "withdraw")
	withdrawn := readKind(t, decoder, adapterproto.KindPermissionRequest)
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindPermissionResponse,
		ID: "late-response", ResponseTo: withdrawn.ID,
		Permission: &adapterproto.Permission{Kind: "Bash", Choice: "allow"},
	})

	sendTestMessage(t, encoder, "message-6", "fail")
	failure := readKind(t, decoder, adapterproto.KindError)
	if failure.Code != "claude_turn_failed" || failure.Summary != "Not logged in · Please run /login" {
		t.Fatalf("failure = %#v", failure)
	}
	_ = readStatus(t, decoder, adapterproto.StatusIdle)

	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindCancel, ID: "cancel-1",
	})
	if end := readKind(t, decoder, adapterproto.KindEnd); end.Status != adapterproto.StatusCancelled {
		t.Fatalf("end = %#v", end)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	arguments := readHelperArguments(t, argumentsPath)
	for _, want := range []string{
		"--model sonnet", "--print", "--input-format stream-json", "--output-format stream-json",
		"--verbose", "--include-partial-messages", "--permission-prompt-tool stdio",
	} {
		if !strings.Contains(strings.Join(arguments, " "), want) {
			t.Fatalf("arguments %q do not contain %q", arguments, want)
		}
	}
	config := argumentAfter(t, arguments, "--mcp-config")
	var mcp struct {
		Servers map[string]struct {
			Type    string   `json:"type"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(config), &mcp); err != nil {
		t.Fatal(err)
	}
	server := mcp.Servers["meridian-coord"]
	if server.Type != "stdio" || server.Command != "/usr/local/bin/meridian-coord" ||
		len(server.Args) != 1 || server.Args[0] != "mcp" {
		t.Fatalf("mcp config = %s", config)
	}
}

func TestClaudeStreamResumeAndDisabledPermissions(t *testing.T) {
	resume := `{"driver":"claude-stream","sessionId":"` + claudeFixtureSession + `"}`
	decoder, encoder, argumentsPath, done := runClaudeFixture(
		t, ClaudeConfig{}, adapterproto.KindResume, resume,
	)
	if idle := readStatus(t, decoder, adapterproto.StatusIdle); idle.ResumeState != resume {
		t.Fatalf("resumed idle = %#v", idle)
	}
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindCancel, ID: "cancel-1",
	})
	_ = readKind(t, decoder, adapterproto.KindEnd)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	arguments := readHelperArguments(t, argumentsPath)
	if argumentAfter(t, arguments, "--resume") != claudeFixtureSession ||
		argumentAfter(t, arguments, "--permission-prompts") != "none" {
		t.Fatalf("arguments = %q", arguments)
	}
}

func TestClaudeStreamMissingResumeSessionFailsClosed(t *testing.T) {
	resume := `{"driver":"claude-stream","sessionId":"11111111-2222-4333-8444-555555555555"}`
	decoder, _, _, done := runClaudeFixture(t, ClaudeConfig{}, adapterproto.KindResume, resume)
	failure := readKind(t, decoder, adapterproto.KindError)
	if failure.Code != "claude_resume_failed" {
		t.Fatalf("failure = %#v", failure)
	}
	if end := readKind(t, decoder, adapterproto.KindEnd); end.Status != adapterproto.StatusFailed {
		t.Fatalf("end = %#v", end)
	}
	if err := <-done; err == nil {
		t.Fatal("missing resume session was accepted")
	}
}

func TestClaudeStreamRejectsInvalidResumeAndOwnedArguments(t *testing.T) {
	for _, state := range []string{
		`{"driver":"claude-stream","sessionId":"../../etc"}`,
		`{"driver":"pi-rpc","sessionId":"` + claudeFixtureSession + `"}`,
		`{"driver":"claude-stream","sessionId":"` + claudeFixtureSession + `","extra":true}`,
	} {
		if _, err := claudeResumeID(state); err == nil {
			t.Fatalf("resume state %s was accepted", state)
		}
	}
	for _, argument := range []string{"--resume=x", "-p", "--output-format", "--mcp-config", "--permission-prompt-tool"} {
		if err := validateClaudeConfig(ClaudeConfig{Command: []string{"claude", argument}}); err == nil {
			t.Fatalf("argument %q was accepted", argument)
		}
	}
	duplicate := []MCPServer{{Name: "a", Command: "/bin/a"}, {Name: "a", Command: "/bin/b"}}
	if err := validateClaudeConfig(ClaudeConfig{Command: []string{"claude"}, MCPServers: duplicate}); err == nil {
		t.Fatal("duplicate MCP servers were accepted")
	}
}

func TestParseMCPServer(t *testing.T) {
	server, err := ParseMCPServer("meridian-coord=/usr/local/bin/meridian-coord,mcp,--stdio")
	if err != nil || server.Name != "meridian-coord" || server.Command != "/usr/local/bin/meridian-coord" ||
		strings.Join(server.Arguments, " ") != "mcp --stdio" {
		t.Fatalf("server = %#v, %v", server, err)
	}
	for _, value := range []string{
		"", "coord", "coord=relative", "bad.name=/bin/x", "coord=/bin/x,a\"b", "coord=/bin/x,a\nb",
		strings.Repeat("a", 65) + "=/bin/x",
	} {
		if _, err := ParseMCPServer(value); err == nil {
			t.Fatalf("%q was accepted", value)
		}
	}
}

func readHelperArguments(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var arguments []string
	if err := json.Unmarshal(raw, &arguments); err != nil {
		t.Fatal(err)
	}
	return arguments
}

func argumentAfter(t *testing.T, arguments []string, name string) string {
	t.Helper()
	for index, argument := range arguments {
		if argument == name && index+1 < len(arguments) {
			return arguments[index+1]
		}
	}
	t.Fatalf("arguments %q do not contain %s", arguments, name)
	return ""
}

func helperArguments() []string {
	for index, argument := range os.Args {
		if argument == "--" {
			return os.Args[index+1:]
		}
	}
	return nil
}

// claudeFixtureCommands is a subset of the initialize response of Claude Code
// 2.1.283 for a workspace with .claude/commands/ship.md.
var claudeFixtureCommands = []any{
	map[string]any{"name": "ship", "description": "Ship the current branch (project)", "argumentHint": "target"},
	map[string]any{"name": "compact", "description": "Free up context by summarizing the conversation so far",
		"argumentHint": "<optional custom summarization instructions>", "builtin": true},
	map[string]any{"name": "usage", "description": "Show session cost, plan usage, and what's contributing to your limits",
		"argumentHint": "", "aliases": []any{"cost", "stats"}, "builtin": true},
	map[string]any{"name": "doctor", "description": "Health-check the user's Claude Code setup", "argumentHint": "", "builtin": true},
	map[string]any{"name": "claude-api", "description": "Reference for the Claude API.\nTRIGGER when: " +
		strings.Repeat("code imports anthropic; ", 40), "argumentHint": ""},
	map[string]any{"name": "__remote-workflow", "description": "server-launched sessions only", "argumentHint": "", "builtin": true},
}

func TestClaudeStreamCommands(t *testing.T) {
	decoder, _, _, _ := runClaudeFixture(t, ClaudeConfig{Permissions: true}, adapterproto.KindStart, "")
	initial := readKind(t, decoder, adapterproto.KindCommands)
	names := func(commands []adapterproto.Command) string {
		var result []string
		for _, command := range commands {
			result = append(result, command.Name)
		}
		return strings.Join(result, " ")
	}
	if got := names(initial.Commands); got != "ship compact usage doctor claude-api" {
		t.Fatalf("initialize commands = %q", got)
	}
	for _, command := range initial.Commands {
		if command.Kind != adapterproto.CommandPrompt {
			t.Fatalf("command kind = %#v", command)
		}
	}
	if usage := initial.Commands[2]; strings.Join(usage.Aliases, ",") != "cost,stats" {
		t.Fatalf("usage aliases = %#v", usage)
	}
	api := initial.Commands[4].Description
	if len(api) > adapterproto.MaxCommandDescriptionBytes || strings.ContainsAny(api, "\n\t") ||
		!strings.HasPrefix(api, "Reference for the Claude API. TRIGGER when:") || !strings.HasSuffix(api, "…") {
		t.Fatalf("folded description = %q", api)
	}
	frames := readUntil(t, decoder, adapterproto.KindCommands)
	assertKinds(t, frames, adapterproto.KindStatus, adapterproto.KindCommands)
	if got := names(frames[1].Commands); got != "ship compact usage claude-api" {
		t.Fatalf("headless commands = %q", got)
	}
}

// TestClaudeStreamHelper replays record shapes captured from Claude Code
// 2.1.283 in --input-format/--output-format stream-json mode.
func TestClaudeStreamHelper(t *testing.T) {
	if os.Getenv("MERIDIAN_CLAUDE_HELPER") != "1" {
		return
	}
	encoded, _ := json.Marshal(helperArguments())
	if os.WriteFile(os.Getenv("MERIDIAN_CLAUDE_HELPER_ARGUMENTS"), encoded, 0o600) != nil {
		os.Exit(2)
	}
	missing := strings.Contains(string(encoded), "11111111-2222-4333-8444-555555555555")
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	writer := json.NewEncoder(os.Stdout)
	emit := func(record map[string]any) {
		if _, exists := record["session_id"]; !exists {
			record["session_id"] = claudeFixtureSession
		}
		if _, exists := record["parent_tool_use_id"]; !exists && record["type"] != "control_request" &&
			record["type"] != "control_response" && record["type"] != "control_cancel_request" {
			record["parent_tool_use_id"] = nil
		}
		_ = writer.Encode(record)
	}
	result := func(text string, failed bool) {
		emit(map[string]any{
			"type": "result", "subtype": "success", "is_error": failed, "result": text,
			"duration_ms": 10, "num_turns": 1, "total_cost_usd": 0,
		})
	}
	assistant := func(id string, content ...any) {
		emit(map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"id": id, "type": "message", "role": "assistant", "model": "claude-fixture", "content": content,
			},
		})
	}
	text := func(value string) map[string]any { return map[string]any{"type": "text", "text": value} }
	var pendingTool, pendingAsk, pendingCoord string
	// The fixture's model and effort in effect, as get_settings reports them.
	appliedModel, appliedEffort := "claude-opus-5-5", ""
	modelEffort := map[string]string{"claude-opus-5-5": "high", "claude-sonnet-5-5": "low", "claude-haiku-5-5": "low"}
	var askInput map[string]any
	for scanner.Scan() {
		var record map[string]any
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			os.Exit(3)
		}
		switch record["type"] {
		case "control_request":
			request, _ := record["request"].(map[string]any)
			if missing {
				emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true})
				os.Exit(1)
			}
			body := map[string]any{}
			if request["subtype"] == "initialize" {
				models := []any{
					map[string]any{"value": "default", "resolvedModel": "claude-opus-5-5",
						"displayName": "Default (recommended)", "description": "Opus",
						"supportsEffort": true, "supportedEffortLevels": []any{"low", "high", "max"}},
					map[string]any{"value": "sonnet", "resolvedModel": "claude-sonnet-5-5", "displayName": "Sonnet",
						"supportsEffort": true, "supportedEffortLevels": []any{"low", "high"}},
					map[string]any{"value": "opus-locked", "displayName": "Opus", "description": "Locked for\nthis account"},
				}
				if os.Getenv("MERIDIAN_CLAUDE_HELPER_HAIKU") == "1" {
					models = append(models, map[string]any{
						"value": "haiku", "resolvedModel": "claude-haiku-5-5", "displayName": "Haiku",
						"supportsEffort": true, "supportedEffortLevels": []any{"low", "medium"},
					})
				}
				body = map[string]any{"commands": claudeFixtureCommands, "models": models}
			}
			if settings, _ := request["settings"].(map[string]any); request["subtype"] == "apply_flag_settings" &&
				settings["effortLevel"] == "max" {
				emit(map[string]any{"type": "control_response", "response": map[string]any{
					"subtype": "error", "request_id": record["request_id"],
					"error": "apply_flag_settings: CLAUDE_CODE_EFFORT_LEVEL overrides effort for this session",
				}})
				continue
			}
			if request["subtype"] == "set_model" && request["model"] == "opus-locked" {
				emit(map[string]any{"type": "control_response", "response": map[string]any{
					"subtype": "error", "request_id": record["request_id"], "error": "Model not available",
				}})
				continue
			}
			switch request["subtype"] {
			case "set_model":
				switch request["model"] {
				case "sonnet":
					appliedModel = "claude-sonnet-5-5"
				case "haiku":
					appliedModel = "claude-haiku-5-5"
				default:
					appliedModel = "claude-opus-5-5"
				}
			case "apply_flag_settings":
				settings, _ := request["settings"].(map[string]any)
				appliedEffort, _ = settings["effortLevel"].(string)
			case "get_settings":
				effort := appliedEffort
				if effort == "" {
					effort = modelEffort[appliedModel]
				}
				body = map[string]any{"applied": map[string]any{"model": appliedModel, "effort": effort}}
			}
			emit(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype": "success", "request_id": record["request_id"], "response": body,
				},
			})
			if request["subtype"] == "initialize" {
				emit(map[string]any{
					"type": "system", "subtype": "init", "tools": []any{"Bash"},
					"slash_commands":          []any{"ship", "compact", "usage", "doctor", "claude-api", "__remote-workflow"},
					"terminal_slash_commands": []any{"doctor", "color"},
				})
			}
			if request["subtype"] == "interrupt" {
				os.Exit(0)
			}
		case "control_response":
			response, _ := record["response"].(map[string]any)
			body, _ := response["response"].(map[string]any)
			switch response["request_id"] {
			case pendingTool:
				pendingTool = ""
				input, _ := body["updatedInput"].(map[string]any)
				output := "denied"
				if body["behavior"] == "allow" {
					output = "allowed: " + input["command"].(string)
				}
				emit(map[string]any{
					"type": "user",
					"message": map[string]any{"role": "user", "content": []any{map[string]any{
						"type": "tool_result", "tool_use_id": "toolu_fixture", "content": output,
					}}},
				})
				assistant("msg_fixture_3", text("tool finished"))
				result("tool finished", false)
			case pendingCoord:
				pendingCoord = ""
				result("coord "+body["behavior"].(string), false)
			case pendingAsk:
				pendingAsk = ""
				input, _ := body["updatedInput"].(map[string]any)
				if input["questions"] == nil || body["behavior"] != "allow" {
					os.Exit(5)
				}
				answers, _ := json.Marshal(input["answers"])
				result("answered "+string(answers), false)
			}
		case "user":
			message, _ := record["message"].(map[string]any)
			prompt, _ := message["content"].(string)
			emit(map[string]any{"type": "system", "subtype": "status", "status": "requesting"})
			switch prompt {
			case "hello":
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "message_start", "message": map[string]any{"id": "msg_fixture_1"},
				}})
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_start", "index": 0, "content_block": text(""),
				}})
				for _, part := range []string{"hel", "lo"} {
					emit(map[string]any{"type": "stream_event", "event": map[string]any{
						"type": "content_block_delta", "index": 0,
						"delta": map[string]any{"type": "text_delta", "text": part},
					}})
				}
				assistant("msg_fixture_1", text("hello"))
				emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_stop"}})
				result("hello", false)
			case "retry":
				// Claude Code's records while it retries a failed request:
				// a refused connection has no status, an overload does.
				emit(map[string]any{
					"type": "system", "subtype": "api_retry", "attempt": 1, "max_retries": 10,
					"retry_delay_ms": 520, "error_status": nil, "error": "unknown",
				})
				emit(map[string]any{
					"type": "system", "subtype": "api_retry", "attempt": 2, "max_retries": 10,
					"retry_delay_ms": 1040, "error_status": 529, "error": "overloaded",
				})
				result("recovered", false)
			case "keep-effort":
				// A turn names the model and leaves the effort unstated.
				emit(map[string]any{
					"type": "system", "subtype": "init", "model": "claude-haiku-5-5",
				})
				result("kept", false)
			case "think":
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "message_start", "message": map[string]any{"id": "msg_think"},
				}})
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking"},
				}})
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_delta", "index": 0,
					"delta": map[string]any{"type": "thinking_delta", "thinking": "weighing "},
				}})
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_delta", "index": 0,
					"delta": map[string]any{"type": "thinking_delta", "thinking": "options"},
				}})
				emit(map[string]any{"type": "assistant", "message": map[string]any{
					"id": "msg_think", "type": "message", "role": "assistant",
					"content": []any{
						map[string]any{"type": "thinking", "thinking": "weighing options"},
						text("ready"),
					},
				}})
				result("ready", false)
			case "context", "context-again":
				// Recorded shapes from Claude Code 2.1.319: every block
				// record of a message repeats its usage, and result's
				// modelUsage is keyed by model with each one's window.
				emit(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5[1m]"})
				usage := map[string]any{
					"input_tokens": 6, "cache_creation_input_tokens": 1200, "cache_read_input_tokens": 23800,
					"output_tokens": 412, "service_tier": "standard",
				}
				if prompt == "context-again" {
					usage["cache_read_input_tokens"] = 30200
				}
				for _, block := range []any{
					map[string]any{"type": "tool_use", "id": "toolu_ctx_" + prompt, "name": "Read", "input": map[string]any{}},
					text("read it"),
				} {
					emit(map[string]any{"type": "assistant", "message": map[string]any{
						"id": "msg_ctx_" + prompt, "type": "message", "role": "assistant",
						"model": "claude-opus-5-5", "content": []any{block}, "usage": usage,
					}})
				}
				emit(map[string]any{"type": "assistant", "parent_tool_use_id": "toolu_task", "message": map[string]any{
					"id": "msg_ctx_sub", "role": "assistant", "content": []any{text("sub")},
					"usage": map[string]any{"input_tokens": 90000},
				}})
				emit(map[string]any{
					"type": "result", "subtype": "success", "is_error": false, "result": "read it",
					"usage": map[string]any{"input_tokens": 12, "cache_read_input_tokens": 47600},
					"modelUsage": map[string]any{
						"claude-opus-5-5[1m]": map[string]any{"inputTokens": 12, "outputTokens": 824,
							"cacheReadInputTokens": 47600, "cacheCreationInputTokens": 2400,
							"webSearchRequests": 0, "costUSD": 0.12, "contextWindow": 1000000, "maxOutputTokens": 64000},
						"claude-haiku-5-5": map[string]any{"inputTokens": 320, "outputTokens": 20,
							"cacheReadInputTokens": 0, "cacheCreationInputTokens": 0,
							"webSearchRequests": 0, "costUSD": 0.001, "contextWindow": 200000, "maxOutputTokens": 32000},
					},
				})
			case "/compact":
				emit(map[string]any{"type": "system", "subtype": "compact_boundary", "uuid": "c1",
					"compact_metadata": map[string]any{"trigger": "manual", "pre_tokens": 31406, "post_tokens": 4100}})
				result("", false)
			case "auto-compact":
				emit(map[string]any{"type": "system", "subtype": "compact_boundary", "uuid": "c2",
					"compact_metadata": map[string]any{"trigger": "auto", "pre_tokens": 980000}})
				emit(map[string]any{"type": "assistant", "message": map[string]any{
					"id": "msg_after_compact", "role": "assistant", "content": []any{text("continuing")},
					"usage": map[string]any{"input_tokens": 9000},
				}})
				result("continuing", false)
			case "typed-model":
				// Claude Code switched models itself, as a typed /model does.
				emit(map[string]any{
					"type": "system", "subtype": "init", "model": "claude-haiku-5-5", "effort": "low",
				})
				result("switched", false)
			case "tool":
				input := map[string]any{"command": "echo meridian", "description": "print"}
				assistant("msg_fixture_2", map[string]any{
					"type": "tool_use", "id": "toolu_fixture", "name": "Bash", "input": input,
				})
				pendingTool = "tool-request"
				emit(map[string]any{
					"type": "control_request", "request_id": pendingTool,
					"request": map[string]any{
						"subtype": "can_use_tool", "tool_name": "Bash", "display_name": "Bash",
						"input": input, "description": "print", "tool_use_id": "toolu_fixture",
					},
				})
			case "coord":
				// The profile's own MCP server is answered by the adapter.
				pendingCoord = "coord-request"
				emit(map[string]any{
					"type": "control_request", "request_id": pendingCoord,
					"request": map[string]any{
						"subtype": "can_use_tool", "tool_name": "mcp__meridian-coord__meridian_wait",
						"input": map[string]any{"links": []any{"link-1"}}, "tool_use_id": "toolu_coord",
					},
				})
			case "ask":
				askInput = map[string]any{"questions": []any{
					map[string]any{
						"question": "Which color?", "header": "Color", "multiSelect": false,
						"options": []any{
							map[string]any{"label": "red", "description": "warm"},
							map[string]any{"label": "blue", "description": "cool"},
						},
					},
					map[string]any{"question": "Speed?", "header": "Speed", "options": []any{}},
				}}
				pendingAsk = "ask-request"
				emit(map[string]any{
					"type": "control_request", "request_id": pendingAsk,
					"request": map[string]any{
						"subtype": "can_use_tool", "tool_name": "AskUserQuestion",
						"input": askInput, "tool_use_id": "toolu_ask",
					},
				})
			case "subagent":
				emit(map[string]any{
					"type": "assistant", "parent_tool_use_id": "toolu_task",
					"message": map[string]any{"id": "msg_sub", "role": "assistant",
						"content": []any{text("subagent internals")}},
				})
				result("subagent done", false)
			case "withdraw":
				emit(map[string]any{
					"type": "control_request", "request_id": "withdrawn-request",
					"request": map[string]any{
						"subtype": "can_use_tool", "tool_name": "Bash",
						"input": map[string]any{"command": "sleep 100"}, "tool_use_id": "toolu_withdrawn",
					},
				})
				emit(map[string]any{"type": "control_cancel_request", "request_id": "withdrawn-request"})
				result("", false)
			case "fail":
				assistant("msg_fixture_fail", text("Not logged in · Please run /login"))
				result("Not logged in · Please run /login", true)
			default:
				os.Exit(4)
			}
		default:
			os.Exit(6)
		}
	}
	os.Exit(0)
}
