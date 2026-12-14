package capsuleproto

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestPTYEnvironmentDefaults(t *testing.T) {
	environment := withPTYEnvironment([]string{
		"PATH=/usr/bin",
		"TERM=",
		"LANG=en_US.UTF-8",
	})
	values := make(map[string]string, len(environment))
	for _, item := range environment {
		name, value, _ := strings.Cut(item, "=")
		values[name] = value
	}
	if values["TERM"] != "xterm-256color" {
		t.Fatalf("TERM = %q", values["TERM"])
	}
	if values["COLORTERM"] != "truecolor" {
		t.Fatalf("COLORTERM = %q", values["COLORTERM"])
	}
	if values["LANG"] != "en_US.UTF-8" {
		t.Fatalf("LANG override = %q", values["LANG"])
	}
}

func TestRunStartIsIdempotentAndOutputIsOrdered(t *testing.T) {
	workspace := runWorkspace(t, `
version: v1
harnesses:
  - name: echo
    executable: /bin/echo
    arguments: ["prefix"]
    workingDirectory: .
    promptMode: argument
    pty: false
    outputMode: text
    timeout: 10s
`)
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: workspace, EventLimit: 32})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	input := RunStartRequest{RunID: "run-1", Harness: "echo", Prompt: "task"}
	if _, err := client.StartRun(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if _, err := client.StartRun(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	status := waitRun(t, client, "run-1")
	if status.State != RunSucceeded || status.ExitCode == nil || *status.ExitCode != 0 {
		t.Fatalf("status = %#v", status)
	}
	events, err := client.RunEvents(context.Background(), "run-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	var output string
	for index, event := range events.Events {
		if index > 0 && event.Sequence <= events.Events[index-1].Sequence {
			t.Fatal("events are not ordered")
		}
		if event.Type == "output" {
			value, err := base64.StdEncoding.DecodeString(event.Data)
			if err != nil {
				t.Fatal(err)
			}
			output += string(value)
		}
	}
	if !strings.Contains(output, "prefix task") {
		t.Fatalf("output = %q", output)
	}
	if len(events.Events) == 0 || events.Events[len(events.Events)-1].Type != "run.succeeded" {
		t.Fatalf("terminal event was not last: %#v", events.Events)
	}
}

func TestRunCancellationAndGitBounds(t *testing.T) {
	workspace := runWorkspace(t, `
version: v1
harnesses:
  - name: long
    executable: /bin/sleep
    arguments: ["30"]
    workingDirectory: .
    promptMode: stdin
    pty: false
    outputMode: text
    timeout: 1m
`)
	runGitFixture(t, workspace)
	server, err := NewServer(ServerConfig{
		Token: testToken, Workspace: workspace, DiffLimit: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	if _, err := client.StartRun(context.Background(), RunStartRequest{
		RunID: "run-cancel", Harness: "long", Prompt: "not logged",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CancelRun(context.Background(), "run-cancel"); err != nil {
		t.Fatal(err)
	}
	status := waitRun(t, client, "run-cancel")
	if status.State != RunCancelled {
		t.Fatalf("state = %s", status.State)
	}
	if err := os.WriteFile(filepath.Join(workspace, "tracked.txt"), []byte("changed and longer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diff, err := client.GitDiff(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !diff.Truncated || len(diff.Content) > 8 {
		t.Fatalf("diff = %#v", diff)
	}
}

func TestGitPatchReturnsBoundedSeriesAndIgnoresHooks(t *testing.T) {
	workspace := runWorkspace(t, `
version: v1
harnesses:
  - name: echo
    executable: /bin/true
    workingDirectory: .
    promptMode: none
    pty: false
    outputMode: text
    timeout: 1s
`)
	runGitFixture(t, workspace)
	hooks := filepath.Join(workspace, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "tracked.txt"), []byte("working tree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	result, err := client.GitPatch(context.Background(), GitPatchRequest{
		MaxBytes: 4096, IncludePatch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.FilesChanged < 1 || result.Head == "" || result.BaseCommit == "" ||
		!strings.Contains(result.Patch, "working tree") {
		t.Fatalf("patch = %#v", result)
	}
	tiny, err := client.GitPatch(context.Background(), GitPatchRequest{
		BaseCommit: result.BaseCommit, MaxBytes: 8, IncludePatch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !tiny.Truncated || len(tiny.Patch) > 8 {
		t.Fatalf("truncated patch = %#v", tiny)
	}
}

func TestPTYResizeDetachAndReplay(t *testing.T) {
	workspace := runWorkspace(t, `
version: v1
harnesses:
  - name: terminal
    executable: /bin/cat
    workingDirectory: .
    promptMode: interactive
    pty: true
    outputMode: text
    timeout: 1m
`)
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	if _, err := client.StartRun(context.Background(), RunStartRequest{
		RunID: "pty-run", Harness: "terminal", Prompt: "", Columns: 80, Rows: 24,
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, err := client.RunStatus(context.Background(), "pty-run")
		if err != nil {
			t.Fatal(err)
		}
		if status.State == RunRunning {
			break
		}
		if status.State == RunFailed || time.Now().After(deadline) {
			t.Fatalf("PTY Run did not start: %#v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	connection, err := client.Attach(context.Background(), "pty-run", 0)
	if err != nil {
		t.Fatal(err)
	}
	resize, _ := json.Marshal(map[string]any{"type": "resize", "columns": 100, "rows": 40})
	if err := connection.Write(context.Background(), websocket.MessageText, resize); err != nil {
		t.Fatal(err)
	}
	if err := connection.Write(context.Background(), websocket.MessageBinary, []byte("first\n")); err != nil {
		t.Fatal(err)
	}
	cursor := readPTYOutput(t, connection, "first")
	_ = connection.Close(websocket.StatusNormalClosure, "")

	reconnected, err := client.Attach(context.Background(), "pty-run", cursor)
	if err != nil {
		t.Fatal(err)
	}
	if err := reconnected.Write(context.Background(), websocket.MessageBinary, []byte("second\n")); err != nil {
		t.Fatal(err)
	}
	if next := readPTYOutput(t, reconnected, "second"); next <= cursor {
		t.Fatalf("cursor = %d after %d", next, cursor)
	}
	_ = reconnected.Close(websocket.StatusNormalClosure, "")
	if _, err := client.CancelRun(context.Background(), "pty-run"); err != nil {
		t.Fatal(err)
	}
}

func TestRunRejectsSymlinkedWorkingDirectory(t *testing.T) {
	workspace := runWorkspace(t, `
version: v1
harnesses:
  - name: unsafe
    executable: /bin/echo
    workingDirectory: link
    promptMode: argument
    pty: false
    outputMode: text
    timeout: 1m
`)
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	if _, err := client.StartRun(context.Background(), RunStartRequest{
		RunID: "unsafe", Harness: "unsafe", Prompt: "task",
	}); err == nil {
		t.Fatal("expected symlinked working directory rejection")
	}
}

func TestRunEventSummariesPreserveFullReplayAndLegacyReplies(t *testing.T) {
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	run := &supervisedRun{pty: true, eventLimit: defaultEventLimit, outputLimit: defaultOutputLimit}
	server.runs["native"] = run
	chunk := strings.Repeat("a", 16<<10)
	for range 3 {
		run.addEvent("output", []byte(chunk), nil)
	}
	run.addEvent("record", nil, map[string]any{"value": "private"})
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Decode the wire reply as full events, so a client ignoring bodies
	// cannot hide a server still sending them.
	var wire RunEventsResponse
	if err := client.call(ctx, http.MethodGet, "/v1/runs/native/events?summary=1", nil, &wire, true); err != nil {
		t.Fatal(err)
	}
	if len(wire.Events) != 4 || wire.NextCursor != 4 || wire.Gap {
		t.Fatalf("summary = %#v", wire)
	}
	for _, event := range wire.Events {
		if event.Data != "" || event.Metadata != nil {
			t.Fatal("summary included event payload")
		}
	}
	full, err := client.RunEvents(ctx, "native", 0)
	if err != nil || len(full.Events) != 4 || full.Events[3].Metadata["value"] != "private" {
		t.Fatalf("full events: count=%d err=%v", len(full.Events), err)
	}
	conn, err := client.Attach(ctx, "native", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	for i := range 3 {
		if full.Events[i].Data != base64.StdEncoding.EncodeToString([]byte(chunk)) ||
			readPTYOutput(t, conn, chunk) != uint64(i+1) {
			t.Fatalf("lost output %d during replay", i+1)
		}
	}

	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/runs/oversize/events" {
			writeJSON(w, http.StatusOK, RunEventsResponse{NextCursor: 1, Events: []RunEvent{{
				Sequence: 1, Type: "output", Data: strings.Repeat("A", int(fullRunEventsLimit)),
			}}})
			return
		}
		writeJSON(w, http.StatusOK, full)
	}))
	defer legacy.Close()
	oldClient, _ := NewClient(legacy.URL, testToken, legacy.Client())
	result, err := oldClient.RunEventSummaries(ctx, "native", 0)
	if err != nil || len(result.Events) != 4 || result.NextCursor != 4 || result.Events[3].Type != "record" {
		t.Fatalf("legacy summary = %#v, %v", result, err)
	}
	if _, err := oldClient.RunEventSummaries(ctx, "oversize", 0); err == nil {
		t.Fatal("accepted oversized legacy replay")
	}
}

func TestRunEventSummariesAcrossOutputLimit(t *testing.T) {
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	run := &supervisedRun{eventLimit: defaultEventLimit, outputLimit: defaultOutputLimit}
	server.runs["native"] = run
	httpServer := newAuthenticatedTestServer(t, server)
	client, err := NewClient(httpServer.URL, testToken, httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 16<<10)
	capacity := int(defaultOutputLimit) / base64.StdEncoding.EncodedLen(len(chunk))
	for n := 1; n <= 64; n++ {
		run.addEvent("output", chunk, nil)
		if n != 2 && n != 3 && n != 64 {
			continue
		}
		page, err := client.RunEventSummaries(t.Context(), "native", 0)
		if err != nil || len(page.Events) != min(n, capacity) || page.Gap != (n > capacity) ||
			page.More || page.NextCursor != uint64(n) {
			t.Fatalf("%d chunks: %d events, gap=%v cursor=%d err=%v", n, len(page.Events), page.Gap, page.NextCursor, err)
		}
		for i, event := range page.Events {
			if event.Sequence != uint64(n-len(page.Events)+i+1) || event.Type != "output" {
				t.Fatalf("%d chunks: summary %d = %+v", n, i, event)
			}
		}
	}
}

func TestRunEventSummariesDrainFullRingAndReportOnlyEvictionGaps(t *testing.T) {
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	run := &supervisedRun{eventLimit: server.config.EventLimit, outputLimit: defaultOutputLimit}
	server.runs["native"] = run
	evicted := &supervisedRun{eventLimit: server.config.EventLimit, outputLimit: 1}
	evicted.addEvent("output", []byte("too large"), nil)
	server.runs["evicted"] = evicted
	for range defaultEventLimit + 1 {
		run.addEvent("record", nil, map[string]any{"value": "private"})
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	var first RunEventSummariesResponse
	if err := client.call(t.Context(), http.MethodGet, "/v1/runs/native/events?summary=1", nil, &first, true); err != nil {
		t.Fatal(err)
	}
	if !first.Gap || !first.More || len(first.Events) == 0 || first.NextCursor != first.Events[len(first.Events)-1].Sequence {
		t.Fatalf("first page: count=%d gap=%t more=%t next=%d", len(first.Events), first.Gap, first.More, first.NextCursor)
	}
	for _, after := range []uint64{0, 1} {
		result, err := client.RunEventSummaries(t.Context(), "native", after)
		if err != nil || len(result.Events) != 2048 || result.NextCursor != 2049 || result.Gap != (after == 0) || result.More {
			t.Fatalf("after %d: count=%d gap=%t more=%t next=%d err=%v",
				after, len(result.Events), result.Gap, result.More, result.NextCursor, err)
		}
		for i, event := range result.Events {
			if event.Sequence != uint64(i+2) || event.Type != "record" {
				t.Fatalf("event %d = %#v", i, event)
			}
		}
		empty, err := client.RunEventSummaries(t.Context(), "evicted", after)
		if err != nil || len(empty.Events) != 0 || empty.NextCursor != 1 || empty.Gap != (after == 0) || empty.More {
			t.Fatalf("evicted after %d: %#v, %v", after, empty, err)
		}
	}
}

func TestRunEventSummariesDoNotSkipAcrossPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("after") {
		case "0":
			_, _ = w.Write([]byte(`{"events":[{"sequence":1,"type":"output"}],"nextCursor":1,"more":true}`))
		case "1":
			_, _ = w.Write([]byte(`{"events":[{"sequence":3,"type":"output"}],"nextCursor":3,"gap":true}`))
		default:
			_, _ = w.Write([]byte(`{"events":[{"sequence":4,"type":"output"}],"nextCursor":9,"more":true}`))
		}
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, testToken, server.Client())
	first, err := client.RunEventSummaries(t.Context(), "native", 0)
	if err != nil || first.Gap || first.NextCursor != 1 || !first.More {
		t.Fatalf("first = %#v, %v", first, err)
	}
	next, err := client.RunEventSummaries(t.Context(), "native", first.NextCursor)
	if err != nil || !next.Gap || next.NextCursor != 3 {
		t.Fatalf("after rollover = %#v, %v", next, err)
	}
	if _, err := client.RunEventSummaries(t.Context(), "native", next.NextCursor); err == nil {
		t.Fatal("accepted a cursor beyond the last delivered event")
	}
}

func TestRunEventGapAndMalformedJSONL(t *testing.T) {
	workspace := runWorkspace(t, `
version: v1
harnesses:
  - name: malformed
    executable: /bin/echo
    arguments: ["not-json"]
    workingDirectory: .
    promptMode: stdin
    pty: false
    outputMode: jsonl
    timeout: 1m
`)
	server, err := NewServer(ServerConfig{
		Token: testToken, Workspace: workspace, EventLimit: 2, OutputLimit: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	if _, err := client.StartRun(context.Background(), RunStartRequest{
		RunID: "malformed", Harness: "malformed", Prompt: "task",
	}); err != nil {
		t.Fatal(err)
	}
	waitRun(t, client, "malformed")
	events, err := client.RunEvents(context.Background(), "malformed", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !events.Gap {
		t.Fatal("expected explicit replay gap")
	}
	found := false
	for _, event := range events.Events {
		found = found || event.Type == "parse_error"
	}
	if !found {
		t.Fatalf("events = %#v", events.Events)
	}
}

func TestConcurrentRunStartsAtomicallyEnforceLimit(t *testing.T) {
	workspace := runWorkspace(t, `
version: v1
harnesses:
  - name: long
    executable: /bin/sleep
    arguments: ["30"]
    workingDirectory: .
    promptMode: stdin
    pty: false
    outputMode: text
    timeout: 1m
`)
	server, err := NewServer(ServerConfig{
		Token: testToken, Workspace: workspace, RunLimit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	start := make(chan struct{})
	acceptedIDs := make(chan string, 2)
	var accepted atomic.Int32
	var limited atomic.Int32
	var wait sync.WaitGroup
	for _, id := range []string{"run-one", "run-two"} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, err := client.StartRun(context.Background(), RunStartRequest{
				RunID: id, Harness: "long", Prompt: "task",
			})
			if err == nil {
				accepted.Add(1)
				acceptedIDs <- id
				return
			}
			var protocolError *Error
			if errors.As(err, &protocolError) && protocolError.Status == http.StatusTooManyRequests {
				limited.Add(1)
				return
			}
			t.Errorf("start %s: %v", id, err)
		}()
	}
	close(start)
	wait.Wait()
	close(acceptedIDs)
	for id := range acceptedIDs {
		_, _ = client.CancelRun(context.Background(), id)
	}
	if accepted.Load() != 1 || limited.Load() != 1 {
		t.Fatalf("accepted = %d, limited = %d", accepted.Load(), limited.Load())
	}
}

func readPTYOutput(t *testing.T, connection *websocket.Conn, want string) uint64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		messageType, value, err := connection.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if messageType != websocket.MessageText {
			continue
		}
		var event RunEvent
		if json.Unmarshal(value, &event) != nil || event.Data == "" {
			continue
		}
		output, err := base64.StdEncoding.DecodeString(event.Data)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(output), want) {
			return event.Sequence
		}
	}
}

func runWorkspace(t *testing.T, config string) string {
	t.Helper()
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(filepath.Join(workspace, ".meridian"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(workspace, ".meridian", "project.yaml"), []byte(config), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func newAuthenticatedTestServer(t *testing.T, server *Server) *httptest.Server {
	t.Helper()
	result := httptest.NewServer(server.Handler())
	t.Cleanup(result.Close)
	return result
}

func runGitFixture(t *testing.T, workspace string) {
	t.Helper()
	run := func(arguments ...string) {
		command := exec.Command("git", arguments...)
		command.Dir = workspace
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", arguments, err, output)
		}
	}
	run("init", "--template=", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(workspace, "tracked.txt"), []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "tracked.txt")
	run("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture")
}

func waitRun(t *testing.T, client *Client, id string) RunStatusResponse {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, err := client.RunStatus(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if status.State == RunSucceeded || status.State == RunFailed || status.State == RunCancelled {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run did not finish: %#v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
