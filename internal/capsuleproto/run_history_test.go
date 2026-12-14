package capsuleproto

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
)

func historySession(id string, state RunState, ended time.Time) *structuredSession {
	return &structuredSession{
		run:        &supervisedRun{id: id, state: state, endedAt: ended},
		eventLimit: 16, outputLimit: defaultOutputLimit,
		notify: make(chan struct{}), done: make(chan struct{}),
	}
}

func TestStructuredHistoryMixedStarts(t *testing.T) {
	t.Setenv("MERIDIAN_TEST_ADAPTER", "echo")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path, _ := json.Marshal(executable)
	workspace := runWorkspace(t, fmt.Sprintf(`
version: v1
harnesses:
  - name: structured
    interactionMode: structured
    adapter:
      protocol: meridian.adapter.v1
      executable: %s
      arguments: ["-test.run=^TestStructuredAdapterHelper$"]
    workingDirectory: .
    pty: false
    timeout: 10s
  - name: native
    executable: /bin/true
    workingDirectory: .
    promptMode: argument
    pty: false
    outputMode: text
    timeout: 10s
`, path))
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: workspace, EventLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Fill both indexes, with two live runs and a long-running session that
	// started first but just ended. Only the two earliest completions can go.
	for i := range maxRunHistory - 2 {
		id := fmt.Sprintf("old-%d", i)
		session := historySession(id, RunSucceeded, time.Unix(int64(i+1), 0))
		session.run.startedAt = time.Unix(int64(-i), 0)
		close(session.done)
		server.runs[id], server.structured[id] = session.run, session
	}
	server.runs["old-0"].state = RunFailed
	server.runs["old-1"].state = RunCancelled
	active := historySession("active", RunStarting, time.Time{})
	server.runs["active"], server.structured["active"] = active.run, active
	server.runs["live-native"] = &supervisedRun{id: "live-native", state: RunRunning}

	httpServer := newAuthenticatedTestServer(t, server)
	client, err := NewClient(httpServer.URL, testToken, httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := client.StartRun(ctx, RunStartRequest{RunID: "bad", Harness: "missing"}); err == nil {
		t.Fatal("unexpected start for missing harness")
	}
	start := StructuredStartRequest{RunID: "old-0", Harness: "structured", Frame: adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindStart, ID: "start", SessionID: "session-1",
	}}
	if status, err := client.StartStructured(ctx, start); err != nil || status.State != RunFailed {
		t.Fatalf("retry of oldest retained run = %#v, %v", status, err)
	}

	startStructuredTestRun(t, client, "echo")
	if server.lookupRun("old-0") != nil || server.lookupStructured("old-0") != nil {
		t.Fatal("structured start did not evict the oldest completion from both indexes")
	}
	finish := adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage, ID: "finish",
		SessionID: "session-1", Role: adapterproto.RoleUser, Content: "finish",
	}
	first := finish
	first.ID, first.Content = "first", "first"
	if err := client.SendStructured(ctx, "echo", first); err != nil {
		t.Fatal(err)
	}
	if err := client.SendStructured(ctx, "echo", finish); err != nil {
		t.Fatal(err)
	}
	final := waitStructuredTerminal(t, client, "echo")
	if final.State != RunSucceeded || final.Cursor != 4 {
		t.Fatalf("final status = %#v", final)
	}
	session := server.lookupStructured("echo")
	select {
	case <-session.done:
	case <-time.After(time.Second):
		t.Fatal("terminal session did not release its resources")
	}
	if session.writes != nil || session.initial.ID != "" || len(session.controllerIDs) != 1 {
		t.Fatal("session retained its write queue, start frame or excess controller IDs")
	}
	if _, err := client.StartRun(ctx, RunStartRequest{RunID: "native", Harness: "native"}); err != nil {
		t.Fatal(err)
	}
	waitRun(t, client, "native")
	if server.lookupRun("old-1") != nil || server.lookupStructured("old-1") != nil {
		t.Fatal("native start left an orphaned session")
	}
	_, err = client.StructuredEvents(ctx, "old-1", 0, 0)
	var protocolErr *Error
	if !errors.As(err, &protocolErr) || protocolErr.Status != http.StatusNotFound ||
		protocolErr.Code != "structured_session_not_found" {
		t.Fatalf("evicted replay = %v", err)
	}
	start.RunID = "echo"
	if status, err := client.StartStructured(ctx, start); err != nil || status.State != RunSucceeded ||
		!status.StartedAt.Equal(final.StartedAt) {
		t.Fatalf("retry after completion = %#v, %v", status, err)
	}
	if err := client.SendStructured(ctx, "echo", finish); err != nil {
		t.Fatalf("duplicate delivery after completion: %v", err)
	}
	replay, err := client.StructuredEvents(ctx, "echo", final.Cursor-1, time.Second)
	if err != nil || replay.Gap || len(replay.Events) != 1 || replay.Events[0].Frame.Type != adapterproto.KindEnd {
		t.Fatalf("late terminal sync = %#v, %v", replay, err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.runs) != maxRunHistory || len(server.structured) != maxRunHistory-2 ||
		server.runs["live-native"] == nil || server.structured["active"] != active ||
		server.structured[fmt.Sprintf("old-%d", maxRunHistory-3)] == nil {
		t.Fatalf("unexpected history: %d runs, %d structured", len(server.runs), len(server.structured))
	}
}

func TestStructuredHistoryByteLimitAndReplayGap(t *testing.T) {
	server := &Server{runs: make(map[string]*supervisedRun), structured: make(map[string]*structuredSession)}
	frame := adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindAssistantMessage,
		Role: adapterproto.RoleAssistant, MessageID: "message", Content: strings.Repeat("x", adapterproto.MaxContentBytes),
	}
	active := historySession("active", RunRunning, time.Time{})
	active.addEvent(frame)
	server.runs["active"], server.structured["active"] = active.run, active
	// More than the whole byte budget, well below the session count limit.
	for i := range defaultRunLimit + 3 {
		id := fmt.Sprintf("history-%d", i)
		session := historySession(id, RunSucceeded, time.Unix(int64(i+1), 0))
		for range 7 {
			session.addEvent(frame)
		}
		close(session.done)
		server.runs[id], server.structured[id] = session.run, session
	}
	server.mu.Lock()
	server.pruneRunHistoryLocked()
	server.mu.Unlock()
	var total int64
	for _, session := range server.structured {
		if session != active {
			total += session.eventBytes
		}
	}
	if total > maxStructuredHistoryBytes || total == 0 {
		t.Fatalf("retained %d terminal bytes, limit %d", total, maxStructuredHistoryBytes)
	}
	old := server.lookupStructured("history-0")
	if old == nil || old.status().State != RunSucceeded {
		t.Fatal("byte pressure discarded terminal status")
	}
	old.addEvent(frame) // a late reader cannot refill the released replay
	if replay := old.eventsAfter(0); !replay.Gap || replay.AvailableFrom != 8 ||
		replay.NextCursor != 7 || len(replay.Events) != 0 || validateStructuredEvents(replay, 0) != nil {
		t.Fatalf("evicted replay = %#v", replay)
	}
	if replay := old.eventsAfter(7); replay.Gap || len(replay.Events) != 0 {
		t.Fatal("up-to-date reader saw a spurious gap")
	}
	newest := server.lookupStructured(fmt.Sprintf("history-%d", defaultRunLimit+2))
	if len(newest.eventsAfter(0).Events) != 7 || len(active.eventsAfter(0).Events) != 1 {
		t.Fatal("byte pressure trimmed the newest or an active session")
	}
}

func TestStructuredHistoryPrioritizesLateTerminalSync(t *testing.T) {
	server := &Server{runs: make(map[string]*supervisedRun), structured: make(map[string]*structuredSession)}
	now := time.Now()
	for i := range defaultRunLimit + 1 {
		id := fmt.Sprint(i)
		session := historySession(id, RunSucceeded, now.Add(time.Duration(i-defaultRunLimit)*time.Second))
		session.events = []replayEvent{{StructuredEvent: StructuredEvent{Sequence: 1}, bytes: defaultOutputLimit}}
		session.eventBytes, session.next = defaultOutputLimit, 1
		close(session.done)
		server.runs[id], server.structured[id] = session.run, session
		if i == 0 {
			session.eventsAfter(0) // sent but not yet acknowledged
		} else {
			session.eventsAfter(1)
		}
	}
	server.mu.Lock()
	server.pruneRunHistoryLocked()
	server.mu.Unlock()
	if page := server.structured["0"].eventsAfter(0); page.Gap || len(page.Events) != 1 {
		t.Fatal("trimmed unread terminal output ahead of acknowledged history")
	}
	if page := server.structured["1"].eventsAfter(0); !page.Gap || page.NextCursor != 1 {
		t.Fatal("expected pressure to trim the oldest acknowledged output")
	}
}

func TestStructuredPollSnapshotCannotMissAppend(t *testing.T) {
	session := historySession("poll", RunRunning, time.Time{})
	response, notify := session.eventsAndNotifyAfter(0)
	if response.Gap || len(response.Events) != 0 {
		t.Fatal("expected empty poll")
	}
	// Append in the window between the empty read and entering select.
	session.addEvent(adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindStatus, Status: adapterproto.StatusRunning,
	})
	select {
	case <-notify:
	default:
		t.Fatal("poll would wait until timeout despite the append")
	}
	next, nextNotify := session.eventsAndNotifyAfter(0)
	if next.NextCursor != 1 || len(next.Events) != 1 || nextNotify == notify {
		t.Fatalf("bad replay after notification: %#v", next)
	}
}
