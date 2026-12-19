package coordtool

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OrlojHQ/meridian/internal/coordproto"
)

// fakeMailbox answers whoami, spawn and report with mailbox-shaped replies.
type fakeMailbox struct {
	mu       sync.Mutex
	role     string
	requests []coordproto.Request
}

func (f *fakeMailbox) serve(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "coord.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				record, err := coordproto.ReadRecord(bufio.NewReader(conn))
				if err != nil {
					return
				}
				request, err := coordproto.DecodeRequest(record)
				if err != nil {
					return
				}
				f.mu.Lock()
				f.requests = append(f.requests, request)
				f.mu.Unlock()
				response := coordproto.OK()
				switch request.Type {
				case coordproto.KindWhoAmI:
					role := f.role
					if role == "" {
						role = "lead"
					}
					response.Self = &coordproto.Self{Role: role, GrantID: "grant", Depth: 1}
				case coordproto.KindSpawn:
					response.Link = &coordproto.Link{ID: "link-" + request.Name, Name: request.Name, State: "active"}
				case coordproto.KindReport:
					response.Link = &coordproto.Link{ID: "one", ReportSeq: 3, LastReportStatus: request.Status}
					response.Reports = []coordproto.Report{{Link: "one", Seq: 3, Status: request.Status, Summary: request.Summary}}
				default:
					response = coordproto.Fail(coordproto.CodeNotFound, "no such link")
				}
				encoded, _ := coordproto.Encode(response)
				_, _ = conn.Write(encoded)
			}()
		}
	}()
	return path
}

func exchange(t *testing.T, socket string, messages ...string) []map[string]any {
	t.Helper()
	server := &MCPServer{Socket: socket, Version: "test"}
	var output strings.Builder
	var mu sync.Mutex
	writer := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return output.Write(p)
	})
	if err := server.Serve(context.Background(), strings.NewReader(strings.Join(messages, "\n")+"\n"), writer); err != nil {
		t.Fatal(err)
	}
	var responses []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}
		var response map[string]any
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			t.Fatalf("response %q: %v", line, err)
		}
		responses = append(responses, response)
	}
	return responses
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func byID(responses []map[string]any, id float64) map[string]any {
	for _, response := range responses {
		if response["id"] == id {
			return response
		}
	}
	return nil
}

func TestMCPServerExposesToolsOnlyToLeads(t *testing.T) {
	mailbox := &fakeMailbox{}
	socket := mailbox.serve(t)
	responses := exchange(t, socket,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"subagent-1","harness":"mock","prompt":"do it"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"x","harness":"mock","prompt":"p","capsule":"other"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"meridian_promote"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"resources/list"}`,
		`not json`,
	)
	if len(responses) != 7 {
		t.Fatalf("responses = %d: %v", len(responses), responses)
	}
	initialize := byID(responses, 1)["result"].(map[string]any)
	instructions := initialize["instructions"].(string)
	if !strings.Contains(instructions, "board tracks progress") || !strings.Contains(instructions, "status requests") ||
		!strings.Contains(instructions, "blockers, failures and decisions") || !strings.Contains(spawnDescription(nil), "end your turn quietly") {
		t.Fatalf("MCP guidance contradicts quiet coordination: %s", instructions)
	}
	if initialize["protocolVersion"] != "2025-06-18" ||
		initialize["serverInfo"].(map[string]any)["name"] != "meridian-coord" {
		t.Fatalf("initialize = %v", initialize)
	}
	tools := byID(responses, 2)["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 15 {
		t.Fatalf("tools = %d", len(tools))
	}
	spawn := byID(responses, 3)["result"].(map[string]any)
	if spawn["isError"] != false || !strings.Contains(spawn["content"].([]any)[0].(map[string]any)["text"].(string), "link-subagent-1") {
		t.Fatalf("spawn = %v", spawn)
	}
	if byID(responses, 4)["result"].(map[string]any)["isError"] != true {
		t.Fatal("unknown tool argument accepted")
	}
	if byID(responses, 5)["error"] == nil || byID(responses, 6)["error"] == nil {
		t.Fatal("unknown tool or method accepted")
	}
	mailbox.mu.Lock()
	defer mailbox.mu.Unlock()
	var spawns []coordproto.Request
	for _, request := range mailbox.requests {
		if request.Type == coordproto.KindSpawn {
			spawns = append(spawns, request)
		}
	}
	if len(spawns) != 1 || spawns[0].Key != "spawn-subagent-1" {
		t.Fatalf("spawn requests = %+v", spawns)
	}
}

func TestMCPServerListsReportToolsForSubagents(t *testing.T) {
	mailbox := &fakeMailbox{role: "sub"}
	socket := mailbox.serve(t)
	responses := exchange(t, socket, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := responses[0]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("subagent tools = %d", len(tools))
	}
	names := map[string]bool{}
	for _, item := range tools {
		names[item.(map[string]any)["name"].(string)] = true
	}
	if !names["meridian_report"] || !names["meridian_whoami"] || !names["meridian_propose_delivery"] ||
		!names["meridian_write_note"] || !names["meridian_sync_notes"] || !names["meridian_propose_note"] ||
		names["meridian_spawn"] {
		t.Fatalf("subagent tools = %v", names)
	}
}

func TestMarshalResponsePreservesErrorsAndExplicitReads(t *testing.T) {
	read := coordproto.OK()
	read.Reports = []coordproto.Report{{Summary: "full body", Seq: 1}}
	for _, test := range []struct {
		kind     coordproto.Kind
		response coordproto.Response
		full     bool
	}{
		{coordproto.KindReport, coordproto.Fail(coordproto.CodePending, "retry with the same key"), false},
		{coordproto.KindReport, read, true},
		{coordproto.KindResult, read, false},
		{coordproto.KindWait, read, false},
	} {
		want, _ := json.MarshalIndent(test.response, "", "  ")
		got, err := MarshalResponse(test.kind, test.response, test.full)
		if err != nil || string(got) != string(want) {
			t.Fatalf("%s full=%v changed original reply: %s, %v", test.kind, test.full, got, err)
		}
	}
}

func TestMCPReportReceiptAndFullRetry(t *testing.T) {
	mailbox := &fakeMailbox{role: "sub"}
	socket := mailbox.serve(t)
	responses := exchange(t, socket,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"meridian_report","arguments":{"status":"blocked","key":"same","summary":"private finding"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"meridian_report","arguments":{"status":"blocked","key":"same","summary":"private finding","full":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"bad","prompt":"task","full":true}}}`,
	)
	for _, id := range []float64{1, 2} {
		result := byID(responses, id)["result"].(map[string]any)
		content := result["content"].([]any)
		if len(content) != 1 {
			t.Fatalf("report content blocks = %d", len(content))
		}
		text := content[0].(map[string]any)["text"].(string)
		var reply coordproto.Response
		if err := json.Unmarshal([]byte(text), &reply); err != nil || result["isError"] != false || !reply.OK ||
			reply.Link == nil || reply.Link.ReportSeq != 3 || reply.Link.LastReportStatus != "blocked" {
			t.Fatalf("bad report receipt: %s", text)
		}
		if strings.Contains(text, "private finding") != (id == 2) {
			t.Fatalf("unexpected report echo (id %v): %s", id, text)
		}
		if id == 1 {
			if reply.Notice != coordproto.ReportRecordedNotice || len(reply.Reports) != 0 || strings.Contains(text, `"reports"`) {
				t.Fatalf("short receipt = %s", text)
			}
		}
		if id == 2 && (len(reply.Reports) != 1 || reply.Notice != "") {
			t.Fatalf("full receipt = %s", text)
		}
	}
	if byID(responses, 3)["result"].(map[string]any)["isError"] != true {
		t.Fatal("full accepted outside report")
	}
	mailbox.mu.Lock()
	defer mailbox.mu.Unlock()
	if len(mailbox.requests) != 2 || mailbox.requests[0].Digest() != mailbox.requests[1].Digest() {
		t.Fatal("output option changed the mailbox request")
	}
}

func TestMCPServerHidesToolsWithoutAMailbox(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.sock")
	responses := exchange(t, missing, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if tools := responses[0]["result"].(map[string]any)["tools"].([]any); len(tools) != 0 {
		t.Fatalf("tools without a mailbox = %d", len(tools))
	}
	responses = exchange(t, missing,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"meridian_list"}}`)
	result := responses[0]["result"].(map[string]any)
	if result["isError"] != true || !strings.Contains(result["content"].([]any)[0].(map[string]any)["text"].(string), coordproto.CodeCoordinationDisabled) {
		t.Fatalf("call without a mailbox = %v", result)
	}
}

func TestMCPServerPassesToFileForPatchAndResult(t *testing.T) {
	mailbox := &fakeMailbox{}
	socket := mailbox.serve(t)
	responses := exchange(t, socket,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"meridian_patch","arguments":{"link":"link-1","toFile":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"meridian_result","arguments":{"link":"link-1","toFile":true}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"meridian_status","arguments":{"link":"link-1","toFile":true}}}`,
	)
	tools := byID(responses, 1)["result"].(map[string]any)["tools"].([]any)
	withToFile := map[string]bool{}
	for _, raw := range tools {
		tool := raw.(map[string]any)
		properties := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if property, ok := properties["toFile"].(map[string]any); ok && property["type"] == "boolean" {
			withToFile[tool["name"].(string)] = true
		}
	}
	if len(withToFile) != 2 || !withToFile["meridian_patch"] || !withToFile["meridian_result"] {
		t.Fatalf("tools with toFile = %v", withToFile)
	}
	if byID(responses, 4)["result"].(map[string]any)["isError"] != true {
		t.Fatal("toFile accepted on status")
	}
	mailbox.mu.Lock()
	defer mailbox.mu.Unlock()
	kinds := map[coordproto.Kind]bool{}
	for _, request := range mailbox.requests {
		if request.ToFile {
			kinds[request.Type] = true
		}
	}
	if len(kinds) != 2 || !kinds[coordproto.KindPatch] || !kinds[coordproto.KindResult] {
		t.Fatalf("toFile requests = %v", kinds)
	}
}

func TestMCPServerPassesContextFilesForSpawnOnly(t *testing.T) {
	mailbox := &fakeMailbox{}
	socket := mailbox.serve(t)
	responses := exchange(t, socket,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"a","harness":"mock","prompt":"task","contextFiles":["conventions.md","decisions/api.md"]}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"b","harness":"mock","prompt":"task","contextFiles":[]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"meridian_send","arguments":{"link":"link-a","prompt":"more","contextFiles":["conventions.md"]}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"c","harness":"mock","prompt":"task","contextFiles":["../coord.sock"]}}}`,
	)
	tools := byID(responses, 1)["result"].(map[string]any)["tools"].([]any)
	withContext := map[string]map[string]any{}
	for _, raw := range tools {
		tool := raw.(map[string]any)
		properties := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if property, ok := properties["contextFiles"].(map[string]any); ok {
			withContext[tool["name"].(string)] = property
		}
	}
	spawn := withContext["meridian_spawn"]
	if len(withContext) != 1 || spawn["type"] != "array" || spawn["maxItems"] != float64(coordproto.MaxContextFiles) ||
		!strings.Contains(spawn["description"].(string), "$HOME/.meridian/notes/") {
		t.Fatalf("tools with contextFiles = %v", withContext)
	}
	for id, wantError := range map[float64]bool{2: false, 3: false, 4: true, 5: true} {
		if got := byID(responses, id)["result"].(map[string]any)["isError"] == true; got != wantError {
			t.Errorf("call %v isError = %v", id, got)
		}
	}
	mailbox.mu.Lock()
	defer mailbox.mu.Unlock()
	spawned := map[string][]string{}
	for _, request := range mailbox.requests {
		if request.Type == coordproto.KindSpawn {
			spawned[request.Name] = request.ContextFiles
		}
	}
	if len(spawned) != 2 || strings.Join(spawned["a"], ",") != "conventions.md,decisions/api.md" || spawned["b"] != nil {
		t.Fatalf("spawn requests = %v", spawned)
	}
}

// A harness may call a tool without loading its schema and guess a field
// name. The error names the fields the tool takes so it can retry.
func TestMCPServerNamesToolFieldsOnBadArguments(t *testing.T) {
	mailbox := &fakeMailbox{}
	socket := mailbox.serve(t)
	responses := exchange(t, socket,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"meridian_send","arguments":{"link":"one","message":"more"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"meridian_list","arguments":{"verbose":true}}}`,
	)
	send := byID(responses, 1)["result"].(map[string]any)
	text := send["content"].([]any)[0].(map[string]any)["text"].(string)
	if send["isError"] != true || text != `invalid arguments: json: unknown field "message". meridian_send takes: link (required), prompt (required), key.` {
		t.Fatalf("send = %v", send)
	}
	list := byID(responses, 2)["result"].(map[string]any)
	if text := list["content"].([]any)[0].(map[string]any)["text"].(string); !strings.HasSuffix(text, "meridian_list takes no arguments.") {
		t.Fatalf("list = %q", text)
	}
	for name := range toolKinds {
		if toolFields(name) == "" {
			t.Errorf("no field list for %s", name)
		}
	}
}

func TestMCPServerSpawnModelAndOptionalHarness(t *testing.T) {
	mailbox := &fakeMailbox{}
	socket := mailbox.serve(t)
	responses := exchange(t, socket,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"quick","model":"haiku","prompt":"check tests"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"meridian_spawn","arguments":{"name":"defaulted","prompt":"do task"}}}`,
	)
	tools := byID(responses, 1)["result"].(map[string]any)["tools"].([]any)
	var spawnSchema map[string]any
	for _, item := range tools {
		entry := item.(map[string]any)
		if entry["name"] == "meridian_spawn" {
			spawnSchema = entry["inputSchema"].(map[string]any)
		}
	}
	if spawnSchema == nil {
		t.Fatal("meridian_spawn missing from tools/list")
	}
	props := spawnSchema["properties"].(map[string]any)
	if _, ok := props["model"]; !ok {
		t.Fatalf("meridian_spawn missing model property: %v", props)
	}
	for _, req := range spawnSchema["required"].([]any) {
		if req == "harness" || req == "model" {
			t.Fatalf("harness and model must be optional, required = %v", spawnSchema["required"])
		}
	}
	for _, id := range []float64{2, 3} {
		if isErr := byID(responses, id)["result"].(map[string]any)["isError"]; isErr == true {
			t.Fatalf("call %v returned error: %v", id, byID(responses, id))
		}
	}
	mailbox.mu.Lock()
	defer mailbox.mu.Unlock()
	got := map[string]coordproto.Request{}
	for _, request := range mailbox.requests {
		if request.Type == coordproto.KindSpawn {
			got[request.Name] = request
		}
	}
	if got["quick"].Harness != "" || got["quick"].Model != "haiku" {
		t.Fatalf("quick spawn = %+v", got["quick"])
	}
	if got["defaulted"].Harness != "" || got["defaulted"].Model != "" {
		t.Fatalf("defaulted spawn = %+v", got["defaulted"])
	}
}
