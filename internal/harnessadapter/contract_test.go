package harnessadapter

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
)

func TestMockMultiTurnPermissionResumeAndCancel(t *testing.T) {
	controller, adapter := net.Pipe()
	defer controller.Close()
	done := make(chan error, 1)
	go func() {
		done <- RunMock(context.Background(), adapter, adapter, MockConfig{})
	}()
	decoder, encoder := negotiateTestAdapter(t, controller, adapterproto.KindStart, "")
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
		ID: "message-1", SessionID: "session-1", Role: adapterproto.RoleUser,
		Content: "first",
	})
	frames := readUntil(t, decoder, adapterproto.KindAssistantMessage)
	assertKinds(t, frames, adapterproto.KindAssistantDelta, adapterproto.KindToolStart,
		adapterproto.KindToolResult, adapterproto.KindAssistantMessage)
	_ = readStatus(t, decoder, adapterproto.StatusIdle)

	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
		ID: "message-2", SessionID: "session-1", Role: adapterproto.RoleUser,
		Content: "permission",
	})
	request := readKind(t, decoder, adapterproto.KindPermissionRequest)
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindPermissionResponse,
		ID: "permission-response", ResponseTo: request.ID,
		Permission: &adapterproto.Permission{Kind: request.Permission.Kind, Choice: "allow"},
	})
	_ = readKind(t, decoder, adapterproto.KindAssistantMessage)
	idle := readKind(t, decoder, adapterproto.KindStatus)
	if idle.Status != adapterproto.StatusIdle || idle.ResumeState == "" {
		t.Fatalf("idle frame = %#v", idle)
	}
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindCancel, ID: "cancel-1",
	})
	if end := readKind(t, decoder, adapterproto.KindEnd); end.Status != adapterproto.StatusCancelled {
		t.Fatalf("end = %#v", end)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	resumeController, resumeAdapter := net.Pipe()
	defer resumeController.Close()
	resumeDone := make(chan error, 1)
	go func() {
		resumeDone <- RunMock(context.Background(), resumeAdapter, resumeAdapter, MockConfig{})
	}()
	resumeDecoder, resumeEncoder := negotiateTestAdapter(
		t, resumeController, adapterproto.KindResume, idle.ResumeState,
	)
	_ = readStatus(t, resumeDecoder, adapterproto.StatusIdle)
	writeTestFrame(t, resumeEncoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
		ID: "message-3", SessionID: "session-1", Role: adapterproto.RoleUser,
		Content: "resumed",
	})
	resumed := readKind(t, resumeDecoder, adapterproto.KindAssistantMessage)
	if resumed.MessageID != "mock-message-3" {
		t.Fatalf("resumed message = %#v", resumed)
	}
	_ = readStatus(t, resumeDecoder, adapterproto.StatusIdle)
	writeTestFrame(t, resumeEncoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindCancel, ID: "cancel-2",
	})
	_ = readKind(t, resumeDecoder, adapterproto.KindEnd)
	if err := <-resumeDone; err != nil {
		t.Fatal(err)
	}
}

func TestPiRPCContract(t *testing.T) {
	t.Setenv("MERIDIAN_PI_HELPER", "1")
	controller, adapter := net.Pipe()
	defer controller.Close()
	done := make(chan error, 1)
	go func() {
		done <- RunPiRPC(context.Background(), adapter, adapter, PiConfig{
			Command: []string{os.Args[0], "-test.run=TestPiRPCContractHelper", "--"},
		})
	}()
	decoder, encoder := negotiateTestAdapter(t, controller, adapterproto.KindStart, "")
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
		ID: "message-1", SessionID: "session-1", Role: adapterproto.RoleUser,
		Content: "pi prompt",
	})
	frames := readUntil(t, decoder, adapterproto.KindPermissionRequest)
	assertKinds(t, frames, adapterproto.KindAssistantDelta, adapterproto.KindToolStart,
		adapterproto.KindToolResult, adapterproto.KindAssistantMessage,
		adapterproto.KindPermissionRequest)
	request := frames[len(frames)-1]
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindPermissionResponse,
		ID: "pi-permission-response", ResponseTo: request.ID,
		Permission: &adapterproto.Permission{Kind: "confirm", Choice: "allow"},
	})
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindCancel, ID: "cancel-1",
	})
	_ = readKind(t, decoder, adapterproto.KindEnd)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPiRPCCommands(t *testing.T) {
	t.Setenv("MERIDIAN_PI_HELPER", "1")
	controller, adapter := net.Pipe()
	defer controller.Close()
	done := make(chan error, 1)
	go func() {
		done <- RunPiRPC(context.Background(), adapter, adapter, PiConfig{
			Command: []string{os.Args[0], "-test.run=TestPiRPCContractHelper", "--"},
		})
	}()
	decoder, encoder := negotiateTestAdapter(t, controller, adapterproto.KindStart, "")
	listed := readKind(t, decoder, adapterproto.KindCommands)
	var names []string
	for _, command := range listed.Commands {
		names = append(names, command.Name+":"+string(command.Kind))
	}
	if strings.Join(names, " ") != "compact:action fix-tests:prompt skill:ship:prompt llama:prompt" {
		t.Fatalf("commands = %#v", listed.Commands)
	}
	compact := func(id, content, want string) {
		t.Helper()
		writeTestFrame(t, encoder, adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
			ID: id, SessionID: "session-1", Role: adapterproto.RoleUser, Content: content,
		})
		_ = readStatus(t, decoder, adapterproto.StatusRunning)
		if start := readKind(t, decoder, adapterproto.KindToolStart); start.ToolName != "compact" {
			t.Fatalf("compaction start = %#v", start)
		}
		if result := readKind(t, decoder, adapterproto.KindToolResult); result.Result != want {
			t.Fatalf("compaction result = %#v", result)
		}
		_ = readStatus(t, decoder, adapterproto.StatusIdle)
	}
	compact("message-1", "/compact focus on tests", "compacted 150000 tokens to about 32000")
	compact("message-2", "/compact", "failed")
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindCancel, ID: "cancel-1",
	})
	_ = readKind(t, decoder, adapterproto.KindEnd)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPiRPCReportsContextUsage(t *testing.T) {
	t.Setenv("MERIDIAN_PI_HELPER", "1")
	controller, adapter := net.Pipe()
	defer controller.Close()
	go func() {
		_ = RunPiRPC(context.Background(), adapter, adapter, PiConfig{
			Command: []string{os.Args[0], "-test.run=TestPiRPCContractHelper", "--"},
		})
	}()
	decoder, encoder := negotiateTestAdapterCaps(t, controller, adapterproto.KindStart, "", testCapabilities(false, true))
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	send := func(id, content string) {
		writeTestFrame(t, encoder, adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
			ID: id, SessionID: "session-1", Role: adapterproto.RoleUser, Content: content,
		})
	}
	// A new session has no fill yet; the startup stats say nothing. The
	// settled turn reports get_session_stats' contextUsage before idle.
	send("message-1", "usage")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 1 ||
		usage[0] != (adapterproto.ContextUsage{Tokens: 60000, Window: 200000}) {
		t.Fatalf("usage = %#v", usage)
	}
	// compaction_end and the compact response mark one compaction, whose
	// size Pi reports as null until the next response.
	send("message-2", "/compact focus on tests")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 1 ||
		usage[0] != (adapterproto.ContextUsage{Window: 200000, Compacted: true}) {
		t.Fatalf("compaction usage = %#v", usage)
	}
	// A failed compaction is not one.
	send("message-3", "/compact")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 0 {
		t.Fatalf("failed compaction usage = %#v", usage)
	}
	send("message-4", "usage")
	if usage := readContextUntilIdle(t, decoder); len(usage) != 1 ||
		usage[0] != (adapterproto.ContextUsage{Tokens: 32000, Window: 200000}) {
		t.Fatalf("usage after compaction = %#v", usage)
	}
}

func TestPiRPCReportsThoughtsWhenNegotiated(t *testing.T) {
	t.Setenv("MERIDIAN_PI_HELPER", "1")
	controller, adapter := net.Pipe()
	defer controller.Close()
	go func() {
		_ = RunPiRPC(context.Background(), adapter, adapter, PiConfig{
			Command: []string{os.Args[0], "-test.run=TestPiRPCContractHelper", "--"},
		})
	}()
	caps := testCapabilities(false, false)
	caps.Thoughts = true
	decoder, encoder := negotiateTestAdapterCaps(t, controller, adapterproto.KindStart, "", caps)
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
		ID: "message-1", SessionID: "session-1", Role: adapterproto.RoleUser, Content: "think",
	})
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
					strings.Join(deltas, "") != "checking files" ||
					len(finals) != 1 || finals[0] != "checking files" {
					t.Fatalf("pi thoughts = id:%q/%q deltas:%#v finals:%#v", deltaID, finalID, deltas, finals)
				}
				return
			}
		}
	}
}

func TestPiRPCReportsAndSwitchesModels(t *testing.T) {
	t.Setenv("MERIDIAN_PI_HELPER", "1")
	controller, adapter := net.Pipe()
	defer controller.Close()
	go func() {
		_ = RunPiRPC(context.Background(), adapter, adapter, PiConfig{
			Command: []string{os.Args[0], "-test.run=TestPiRPCContractHelper", "--"},
		})
	}()
	decoder, encoder := negotiateTestAdapterWith(t, controller, adapterproto.KindStart, "", true)
	models := readKind(t, decoder, adapterproto.KindModels).Models
	if models.Current != "anthropic/claude-sonnet-5" || len(models.Options) != 3 ||
		models.Options[0].ID != "anthropic/claude-sonnet-5" || models.Options[0].Label != "Sonnet 5" ||
		models.Options[1].ID != "openrouter/meta/llama-5" || models.Options[2].ID != "openrouter/locked" {
		t.Fatalf("models = %#v", models)
	}
	effort := readKind(t, decoder, adapterproto.KindModels).Models.Effort
	if effort == nil || effort.Current != "low" || len(effort.Options) != 3 || effort.Options[2].Label != "High" {
		t.Fatalf("effort = %#v", effort)
	}
	sendSetEffort(t, encoder, "effort-1", "medium")
	if failure := readKind(t, decoder, adapterproto.KindError); failure.Code != "effort_unavailable" {
		t.Fatalf("unlisted effort = %#v", failure)
	}
	sendSetEffort(t, encoder, "effort-2", "off")
	if failure := readKind(t, decoder, adapterproto.KindError); failure.Code != "effort_unavailable" ||
		!strings.Contains(failure.Summary, "level not supported") {
		t.Fatalf("refused effort = %#v", failure)
	}
	sendSetEffort(t, encoder, "effort-3", "high")
	if changed := readKind(t, decoder, adapterproto.KindModels).Models.Effort; changed.Current != "high" {
		t.Fatalf("changed effort = %#v", changed)
	}
	sendSetModel(t, encoder, "switch-1", "openai/gpt-6")
	if failure := readKind(t, decoder, adapterproto.KindError); failure.Code != "model_unavailable" {
		t.Fatalf("unknown model = %#v", failure)
	}
	sendSetModel(t, encoder, "switch-2", "openrouter/meta/llama-5")
	if switched := readKind(t, decoder, adapterproto.KindModels).Models; switched.Current != "openrouter/meta/llama-5" {
		t.Fatalf("switched = %#v", switched)
	}
	// The new model has its own levels; "high" is not among them, so the
	// level in effect is clamped to the one this model offers.
	if levels := readKind(t, decoder, adapterproto.KindModels).Models.Effort; levels == nil ||
		len(levels.Options) != 1 || levels.Current != "off" {
		t.Fatalf("levels after switch = %#v", levels)
	}
	sendSetModel(t, encoder, "switch-3", "openrouter/locked")
	failure := readKind(t, decoder, adapterproto.KindError)
	if failure.Code != "model_unavailable" || !strings.Contains(failure.Summary, "no API key") {
		t.Fatalf("refused switch = %#v", failure)
	}
}

func TestPiRPCFailedPromptSettlesIdle(t *testing.T) {
	t.Setenv("MERIDIAN_PI_HELPER", "1")
	controller, adapter := net.Pipe()
	defer controller.Close()
	done := make(chan error, 1)
	go func() {
		done <- RunPiRPC(context.Background(), adapter, adapter, PiConfig{
			Command: []string{os.Args[0], "-test.run=TestPiRPCContractHelper", "--"},
		})
	}()
	decoder, encoder := negotiateTestAdapter(t, controller, adapterproto.KindStart, "")
	_ = readStatus(t, decoder, adapterproto.StatusIdle)
	for _, test := range []struct {
		id       string
		metadata json.RawMessage
	}{
		{id: "message-fail"},
		{id: "steer-fail", metadata: json.RawMessage(`{"pi":{"command":"steer"}}`)},
		{id: "follow-up-fail", metadata: json.RawMessage(`{"pi":{"command":"follow_up"}}`)},
	} {
		writeTestFrame(t, encoder, adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
			ID: test.id, SessionID: "session-1", Role: adapterproto.RoleUser,
			Content: "fail", Metadata: test.metadata,
		})
		failure := readKind(t, decoder, adapterproto.KindError)
		if failure.Code != "pi_command_failed" || failure.Summary != "Prompt rejected: not logged in" {
			t.Fatalf("%s failure = %#v", test.id, failure)
		}
		idle := readStatus(t, decoder, adapterproto.StatusIdle)
		if idle.ResumeState == "" {
			t.Fatalf("idle after failed %s has no resume state: %#v", test.id, idle)
		}
	}
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindCancel, ID: "cancel-1",
	})
	_ = readKind(t, decoder, adapterproto.KindEnd)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPiRPCContractHelper(t *testing.T) {
	if os.Getenv("MERIDIAN_PI_HELPER") != "1" {
		return
	}
	foundMode := false
	for index, argument := range os.Args {
		if argument == "--mode" && index+1 < len(os.Args) && os.Args[index+1] == "rpc" {
			foundMode = true
		}
	}
	if !foundMode {
		os.Exit(2)
	}
	scanner := bufio.NewScanner(os.Stdin)
	writer := json.NewEncoder(os.Stdout)
	piModel := "claude-sonnet-5"
	var piContextTokens any
	piCompacted := false
	for scanner.Scan() {
		var command map[string]any
		if json.Unmarshal(scanner.Bytes(), &command) != nil {
			os.Exit(3)
		}
		commandType, _ := command["type"].(string)
		id, _ := command["id"].(string)
		switch commandType {
		case "get_available_thinking_levels":
			levels := []string{"off", "low", "high"}
			if piModel == "meta/llama-5" {
				levels = []string{"off"}
			}
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": commandType, "success": true,
				"data": map[string]any{"levels": levels},
			})
		case "set_thinking_level":
			if command["level"] != "high" {
				_ = writer.Encode(map[string]any{
					"type": "response", "id": id, "command": commandType, "success": false,
					"error": "level not supported",
				})
				continue
			}
			_ = writer.Encode(map[string]any{"type": "response", "id": id, "command": commandType, "success": true})
		case "get_state":
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": "get_state", "success": true,
				"data": map[string]any{
					"sessionFile": "/tmp/pi-session.jsonl", "sessionId": "pi-session",
					"sessionName":   "contract",
					"model":         map[string]any{"provider": "anthropic", "id": "claude-sonnet-5"},
					"thinkingLevel": "low",
				},
			})
		case "get_available_models":
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": "get_available_models", "success": true,
				"data": map[string]any{"models": []any{
					map[string]any{"provider": "anthropic", "id": "claude-sonnet-5", "name": "Sonnet 5"},
					map[string]any{"provider": "openrouter", "id": "meta/llama-5", "name": "Llama 5"},
					map[string]any{"provider": "", "id": "orphan", "name": "No provider"},
					map[string]any{"provider": "openrouter", "id": "locked"},
				}},
			})
		case "set_model":
			if command["provider"] == "openrouter" && command["modelId"] == "locked" {
				_ = writer.Encode(map[string]any{
					"type": "response", "id": id, "command": "set_model", "success": false,
					"error": "openrouter has no API key",
				})
				continue
			}
			if command["provider"] != "openrouter" || command["modelId"] != "meta/llama-5" {
				os.Exit(5)
			}
			piModel = "meta/llama-5"
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": "set_model", "success": true,
				"data": map[string]any{"provider": "openrouter", "id": "meta/llama-5"},
			})
		case "get_session_stats":
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": commandType, "success": true,
				"data": map[string]any{
					"sessionFile": "/tmp/pi-session.jsonl", "sessionId": "pi-session",
					"userMessages": 1, "assistantMessages": 1, "toolCalls": 0, "toolResults": 0, "totalMessages": 2,
					"tokens": map[string]any{"input": 50000, "output": 10000, "cacheRead": 40000, "cacheWrite": 5000, "total": 105000},
					"cost":   0.45,
					"contextUsage": map[string]any{"tokens": piContextTokens, "contextWindow": 200000,
						"percent": nil},
				},
			})
		case "prompt", "steer", "follow_up":
			if command["message"] == "usage" {
				_ = writer.Encode(map[string]any{"type": "response", "id": id, "command": "prompt", "success": true})
				_ = writer.Encode(map[string]any{"type": "agent_start"})
				_ = writer.Encode(map[string]any{"type": "message_end", "message": map[string]any{
					"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "counted"}}}})
				piContextTokens = 60000
				if piCompacted {
					piContextTokens = 32000
				}
				_ = writer.Encode(map[string]any{"type": "agent_end", "messages": []any{}})
				_ = writer.Encode(map[string]any{"type": "agent_settled"})
				continue
			}
			if command["message"] == "think" {
				_ = writer.Encode(map[string]any{"type": "response", "id": id, "command": "prompt", "success": true})
				_ = writer.Encode(map[string]any{"type": "agent_start"})
				_ = writer.Encode(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant", "content": []any{}}})
				_ = writer.Encode(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "checking "}})
				_ = writer.Encode(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "files"}})
				_ = writer.Encode(map[string]any{"type": "message_end", "message": map[string]any{
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "thinking", "thinking": "checking files"},
						map[string]any{"type": "text", "text": "done"},
					},
				}})
				_ = writer.Encode(map[string]any{"type": "agent_end", "messages": []any{}})
				_ = writer.Encode(map[string]any{"type": "agent_settled"})
				continue
			}
			if command["message"] == "fail" {
				_ = writer.Encode(map[string]any{
					"type": "response", "id": id, "command": commandType, "success": false,
					"error": "Prompt rejected: not logged in",
				})
				continue
			}
			if commandType != "prompt" {
				os.Exit(4)
			}
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": "prompt", "success": true,
			})
			_ = writer.Encode(map[string]any{"type": "agent_start"})
			_ = writer.Encode(map[string]any{
				"type":    "message_start",
				"message": map[string]any{"role": "assistant", "content": []any{}},
			})
			_ = writer.Encode(map[string]any{
				"type": "message_update",
				"assistantMessageEvent": map[string]any{
					"type": "text_delta", "contentIndex": 0, "delta": "hello",
				},
			})
			_ = writer.Encode(map[string]any{
				"type": "tool_execution_start", "toolCallId": "tool-1",
				"toolName": "read", "args": map[string]any{"path": "fixture"},
			})
			_ = writer.Encode(map[string]any{
				"type": "tool_execution_end", "toolCallId": "tool-1",
				"toolName": "read", "result": map[string]any{"content": "done"},
			})
			_ = writer.Encode(map[string]any{
				"type": "message_end",
				"message": map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "text", "text": "hello"}},
				},
			})
			_ = writer.Encode(map[string]any{
				"type": "extension_ui_request", "id": "ui-confirm",
				"method": "confirm", "title": "Allow?",
			})
		case "get_commands":
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": "get_commands", "success": true,
				"data": map[string]any{"commands": []any{
					map[string]any{"name": "fix-tests", "description": "Fix failing tests", "source": "prompt"},
					map[string]any{"name": "skill:ship", "description": "Ship it", "source": "skill"},
					map[string]any{"name": "compact", "description": "shadowed", "source": "prompt"},
					map[string]any{"name": "llama", "source": "extension"},
				}},
			})
		case "compact":
			_ = writer.Encode(map[string]any{"type": "compaction_start", "reason": "manual"})
			if command["customInstructions"] != "focus on tests" {
				_ = writer.Encode(map[string]any{"type": "compaction_end", "reason": "manual", "aborted": false,
					"willRetry": false, "errorMessage": "Nothing to compact (session too small)"})
				_ = writer.Encode(map[string]any{
					"type": "response", "id": id, "command": "compact", "success": false,
					"error": "Nothing to compact (session too small)",
				})
				continue
			}
			_ = writer.Encode(map[string]any{"type": "compaction_end", "reason": "manual", "aborted": false,
				"willRetry": false, "result": map[string]any{"summary": "s", "firstKeptEntryId": "e9",
					"tokensBefore": 150000, "estimatedTokensAfter": 32000}})
			// Pi 0.87.1 reports null context tokens until the next response.
			piContextTokens, piCompacted = nil, true
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": "compact", "success": true,
				"data": map[string]any{"summary": "s", "tokensBefore": 150000, "estimatedTokensAfter": 32000},
			})
		case "extension_ui_response":
			_ = writer.Encode(map[string]any{"type": "agent_settled"})
		case "abort":
			_ = writer.Encode(map[string]any{
				"type": "response", "id": id, "command": "abort", "success": true,
			})
		default:
			os.Exit(4)
		}
	}
	os.Exit(0)
}

func negotiateTestAdapter(
	t *testing.T,
	connection net.Conn,
	initialType adapterproto.Kind,
	resume string,
) (*adapterproto.Decoder, *adapterproto.Encoder) {
	t.Helper()
	return negotiateTestAdapterWith(t, connection, initialType, resume, false)
}

// negotiateTestAdapterWith is negotiateTestAdapter with the models capability
// optionally offered, so older contract tests keep their frame sequences.
func negotiateTestAdapterWith(
	t *testing.T,
	connection net.Conn,
	initialType adapterproto.Kind,
	resume string,
	models bool,
) (*adapterproto.Decoder, *adapterproto.Encoder) {
	t.Helper()
	return negotiateTestAdapterCaps(t, connection, initialType, resume, testCapabilities(models, false))
}

// testCapabilities is the controller hello the contract tests send: models
// and context usage are offered only to the tests that read those frames.
func testCapabilities(models, usage bool) adapterproto.Capabilities {
	return adapterproto.Capabilities{
		Resume: true, ToolEvents: true, Permissions: true,
		InputRequests: true, Heartbeat: true, OpaqueMetadata: true,
		Commands: true, Models: models, Effort: models, ResolvedModel: models, Images: models,
		ContextUsage: usage,
	}
}

func negotiateTestAdapterCaps(
	t *testing.T,
	connection net.Conn,
	initialType adapterproto.Kind,
	resume string,
	capabilities adapterproto.Capabilities,
) (*adapterproto.Decoder, *adapterproto.Encoder) {
	t.Helper()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	decoder := adapterproto.NewDecoder(connection)
	encoder := adapterproto.NewEncoder(connection)
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindHello, ID: "test-hello",
		Capabilities: &capabilities,
	})
	if hello, err := decoder.Decode(); err != nil || hello.Type != adapterproto.KindHello {
		t.Fatalf("hello = %#v, %v", hello, err)
	}
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: initialType, ID: "start-1",
		SessionID: "session-1", ResumeState: resume, Metadata: testInitialMetadata,
	})
	return decoder, encoder
}

// testInitialMetadata is the Start or Resume metadata the next negotiated
// test adapter receives; tests that set it restore it.
var testInitialMetadata json.RawMessage

func sendSetEffort(t *testing.T, encoder *adapterproto.Encoder, id, effort string) {
	t.Helper()
	writeTestFrame(t, encoder, adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindSetEffort, ID: id, Effort: effort,
	})
}

func writeTestFrame(t *testing.T, encoder *adapterproto.Encoder, frame adapterproto.Frame) {
	t.Helper()
	if err := encoder.Encode(frame); err != nil {
		t.Fatal(err)
	}
}

func readFrame(t *testing.T, decoder *adapterproto.Decoder) adapterproto.Frame {
	t.Helper()
	frame, err := decoder.Decode()
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func readUntil(
	t *testing.T,
	decoder *adapterproto.Decoder,
	want adapterproto.Kind,
) []adapterproto.Frame {
	t.Helper()
	var frames []adapterproto.Frame
	for {
		frame, err := decoder.Decode()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, frame)
		if frame.Type == want {
			return frames
		}
	}
}

func readKind(
	t *testing.T,
	decoder *adapterproto.Decoder,
	want adapterproto.Kind,
) adapterproto.Frame {
	t.Helper()
	for {
		frame, err := decoder.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if frame.Type == want {
			return frame
		}
	}
}

func readStatus(
	t *testing.T,
	decoder *adapterproto.Decoder,
	want adapterproto.Status,
) adapterproto.Frame {
	t.Helper()
	for {
		frame := readKind(t, decoder, adapterproto.KindStatus)
		if frame.Status == want {
			return frame
		}
	}
}

// readContextUntilIdle collects the context_usage frames sent before the
// next idle status.
func readContextUntilIdle(t *testing.T, decoder *adapterproto.Decoder) []adapterproto.ContextUsage {
	t.Helper()
	var usage []adapterproto.ContextUsage
	for {
		frame, err := decoder.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if frame.Type == adapterproto.KindContextUsage {
			usage = append(usage, *frame.ContextUsage)
		}
		if frame.Type == adapterproto.KindStatus && frame.Status == adapterproto.StatusIdle {
			return usage
		}
	}
}

func assertKinds(t *testing.T, frames []adapterproto.Frame, wants ...adapterproto.Kind) {
	t.Helper()
	have := map[adapterproto.Kind]bool{}
	for _, frame := range frames {
		have[frame.Type] = true
	}
	for _, want := range wants {
		if !have[want] {
			t.Fatalf("frames do not contain %s: %#v", want, frames)
		}
	}
}
