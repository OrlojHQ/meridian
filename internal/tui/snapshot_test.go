package tui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/OrlojHQ/meridian/pkg/client"
)

type fleetServer struct {
	requests, events, bytes atomic.Int64
	responses               map[string][]byte
}

func (f *fleetServer) reset() {
	f.requests.Store(0)
	f.events.Store(0)
	f.bytes.Store(0)
}

func (f *fleetServer) put(tb testing.TB, path string, value json.Marshaler) {
	tb.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		tb.Fatal(err)
	}
	f.responses[path] = body
}

// Pre-encode the responses so that benchmarks measure the round trips and
// client work, not fixture construction or server-side JSON encoding.
func newFleet(tb testing.TB) (API, *fleetServer) {
	tb.Helper()
	f := &fleetServer{responses: make(map[string][]byte)}
	put := func(path string, value json.Marshaler) {
		f.put(tb, path, value)
	}
	now := fixedNow()
	project := client.Project{ID: "p", Name: "project", CreatedAt: now, UpdatedAt: now, ResourceVersion: 1}
	put("/projects", &client.ProjectPage{Items: []client.Project{project}})
	put("/capabilities", &client.Capabilities{ProviderVersion: "mock", Isolation: "container", Run: true})
	var capsules client.CapsulePage
	var board client.BoardPage
	for i := range 20 {
		id := fmt.Sprint(i)
		c := client.Capsule{
			ID: "c" + id, Name: "capsule" + id, ProjectId: project.ID, TimelineId: "tl" + id,
			State: client.CapsuleStateReady, DesiredState: client.CapsuleIntentReady,
			Harness: client.NewOptString("native"), RestoreComplete: true, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
		r := client.Run{ID: "r" + id, CapsuleId: c.ID, State: client.RunStateRunning,
			Harness: "mock", CreatedAt: now, UpdatedAt: now, ResourceVersion: 1}
		th := client.Thread{ID: "t" + id, CapsuleId: c.ID, State: client.ThreadStateActive, Harness: "mock",
			CurrentRunId: client.NewOptString(r.ID), CurrentRunState: client.NewOptRunState(r.State),
			EncryptedAtRest: true, MessageCount: 1, EncryptedBytes: 64, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1}
		tl := client.Timeline{ID: c.TimelineId, ProjectId: project.ID, CapsuleId: c.ID, Reason: client.TimelineReasonRoot, CreatedAt: now}
		capsules.Items = append(capsules.Items, c)
		board.Items = append(board.Items, client.BoardItem{Capsule: c, Thread: client.NewOptThread(th),
			CurrentRun: client.NewOptRun(r), Since: now, Status: client.BoardItemStatusWorking})
		base := "/capsules/" + c.ID
		put(base+"/runs", &client.RunPage{Items: []client.Run{r}})
		put(base+"/threads", &client.ThreadPage{Items: []client.Thread{th}})
		put(base+"/moments", &client.MomentPage{Items: []client.Moment{}})
		put(base+"/harness-profiles", &client.HarnessProfilePage{Items: []client.HarnessProfile{
			{Name: "mock", Structured: true}, {Name: "native", Pty: true},
		}})
		put("/timelines/"+tl.ID, &client.TimelineView{Timeline: tl, Ancestry: []client.Timeline{tl}})
		put("/threads/"+th.ID+"/blocks", &client.ThreadBlockPage{NextCursor: 1, Items: []client.ThreadBlock{
			threadBlock("b"+id, "m"+id, 1, "hello", client.ThreadAdapterEventTypeAssistantMessage),
		}})
	}
	put("/projects/p/capsules", &capsules)
	put("/board", &board)
	events := make([]client.RunEvent, 1000)
	for i := range events {
		events[i] = client.RunEvent{Sequence: int64(i + 1), Type: "activity", Timestamp: now}
	}
	put("full", &client.RunEventPage{Items: events, NextCursor: 1000})
	put("tail", &client.RunEventPage{Items: events[992:], NextCursor: 1000, More: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.requests.Add(1)
		path := req.URL.Path
		if path == "/board" {
			if req.URL.Query().Get("expand") != "all" {
				tb.Error("overview must include subagent Capsules")
			}
			path += req.URL.Query().Get("cursor")
		}
		if strings.HasSuffix(path, "/events") {
			q := req.URL.Query()
			if q.Get("tail") == "true" && q.Get("limit") == "8" && !q.Has("after") {
				path = "tail"
				f.events.Add(8)
			} else {
				path = "full"
				f.events.Add(1000)
			}
		}
		body, ok := f.responses[path]
		if !ok {
			tb.Errorf("unexpected request: %s", req.URL)
			http.NotFound(w, req)
			return
		}
		f.bytes.Add(int64(len(body)))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	tb.Cleanup(srv.Close)
	api, err := NewAPI(srv.URL, testSecuritySource{})
	if err != nil {
		tb.Fatal(err)
	}
	return api, f
}

func TestSnapshotDemand(t *testing.T) {
	api, fleet := newFleet(t)
	var board client.BoardPage
	if err := json.Unmarshal(fleet.responses["/board"], &board); err != nil {
		t.Fatal(err)
	}
	active, _ := board.Items[0].Thread.Get()
	archived := active
	archived.ID, archived.State = "old", client.ThreadStateArchived
	archived.CurrentRunId, archived.CurrentRunState = client.OptString{}, client.OptRunState{}
	threads := &client.ThreadPage{Items: []client.Thread{active, archived}}
	fleet.put(t, "/capsules/c0/threads", threads)
	fleet.responses["/threads/old/blocks"] = fleet.responses["/threads/t0/blocks"]
	var request Selection
	load := func(wantRequests, wantEvents int64) CapsuleDetail {
		t.Helper()
		fleet.reset()
		snapshot, err := api.Snapshot(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Capsules) != 20 || fleet.requests.Load() != wantRequests || fleet.events.Load() != wantEvents {
			t.Fatalf("capsules=%d requests=%d events=%d, want 20/%d/%d",
				len(snapshot.Capsules), fleet.requests.Load(), fleet.events.Load(), wantRequests, wantEvents)
		}
		for _, c := range snapshot.Capsules {
			if c.RunningRun() == nil || len(c.Threads) == 0 {
				t.Fatal("lost running Run or primary Thread")
			}
			if c.Capsule.ID != request.CapsuleID && (!c.summaryOnly || c.Timeline != nil ||
				len(c.Profiles)+len(c.Events)+len(c.Threads[0].Blocks) != 0) {
				t.Fatalf("unexpected details on %q", c.Capsule.ID)
			}
			for _, th := range c.Threads {
				if th.Thread.ID != request.ThreadID && len(th.Blocks) != 0 {
					t.Fatalf("unexpected transcript on %q", th.Thread.ID)
				}
			}
		}
		request.Previous = &snapshot.Capsules[0]
		return *request.Previous
	}
	load(3, 0)
	request.CapsuleID = "c0"
	c := load(9, 8)
	if len(c.Threads) != 2 || len(c.Events) != 8 || c.Events[0].Sequence != 993 || c.Events[7].Sequence != 1000 ||
		c.Timeline == nil || len(c.Profiles) != 2 {
		t.Fatal("missing selected history list, event tail, Timeline or profiles")
	}
	load(3, 0)
	request.ThreadID = "t0"
	load(4, 0)
	if got := load(3, 0); len(got.Threads[0].Blocks) != 1 {
		t.Fatal("unchanged poll dropped transcript")
	}
	threads.Items[0].MessageCount++
	board.Items[0].Thread = client.NewOptThread(threads.Items[0])
	fleet.put(t, "/board", &board)
	fleet.put(t, "/capsules/c0/threads", threads)
	load(5, 0) // Thread metadata and blocks, no new Run or runtime reads.
	run, _ := board.Items[0].CurrentRun.Get()
	run.ResourceVersion++
	board.Items[0].CurrentRun = client.NewOptRun(run)
	fleet.put(t, "/board", &board)
	fleet.put(t, "/capsules/c0/runs", &client.RunPage{Items: []client.Run{run}})
	load(6, 8)
	request.ThreadID = "old"
	if got := load(5, 0); len(got.Threads[1].Blocks) != 1 {
		t.Fatal("non-primary history was not fetched")
	}
	threads.Items[1].State = client.ThreadStateDeleted
	fleet.put(t, "/capsules/c0/threads", threads)
	if got := load(4, 0); len(got.Threads[1].Blocks) != 0 {
		t.Fatal("deleted history remained cached")
	}
	request.ThreadID = ""
	board.Items[0].Capsule.ResourceVersion++
	fleet.put(t, "/board", &board)
	load(8, 0) // Capsule version changed; refresh profiles, Moments and Timeline too.
}

func TestSnapshotBoardPagesAndLegacyTruncation(t *testing.T) {
	api, fleet := newFleet(t)
	var board client.BoardPage
	if err := json.Unmarshal(fleet.responses["/board"], &board); err != nil {
		t.Fatal(err)
	}
	board.Items[0].Capsule.Role = client.NewOptCapsuleRole(client.CapsuleRoleSub)
	board.Items[0].NeedsYou = client.NewOptBoardItemNeedsYou("permission")
	board.Items[10].ChildRollup = client.NewOptChildRollup(client.ChildRollup{Total: 3, NeedsYou: 1})
	first := &client.BoardPage{Items: board.Items[10:], Truncated: true, NextCursor: client.NewOptString("next")}
	fleet.put(t, "/board", first)
	fleet.put(t, "/boardnext", &client.BoardPage{Items: board.Items[:10]})
	snapshot, err := api.Snapshot(t.Context(), Selection{})
	if err != nil || len(snapshot.Capsules) != 20 || snapshot.Capsules[0].Capsule.ID != "c0" ||
		snapshot.Capsules[0].RunningRun() == nil || fleet.requests.Load() != 4 {
		t.Fatalf("paged board: capsules=%d, requests=%d, err=%v", len(snapshot.Capsules), fleet.requests.Load(), err)
	}
	if !snapshot.Capsules[0].waitingThread() || fleetCue(snapshot.Capsules[0]) != "sub · ! permission" ||
		fleetCue(snapshot.Capsules[2]) != "lead 3 sub · 1 need you" {
		t.Fatal("paged board lost lead or operator status")
	}
	first.NextCursor = client.OptString{}
	fleet.put(t, "/board", first)
	fleet.reset()
	snapshot, err = api.Snapshot(t.Context(), Selection{})
	if err != nil || len(snapshot.Capsules) != 20 || fleet.requests.Load() != 4 {
		t.Fatalf("truncated board: capsules=%d, requests=%d, err=%v", len(snapshot.Capsules), fleet.requests.Load(), err)
	}
}

func TestModelLoadsCurrentSelectionAfterNavigation(t *testing.T) {
	api, fleet := newFleet(t)
	model := NewModel(Options{API: api})
	update := func(msg tea.Msg) tea.Cmd {
		next, cmd := model.Update(msg)
		model = next.(Model)
		return cmd
	}
	update(model.Init()())
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	open := update(enter)
	batch := runCmd(t, open).(tea.BatchMsg) // window title and first Capsule load
	update(tea.KeyMsg{Type: tea.KeyDown})
	update(enter) // launch before the old selection finishes
	for _, cmd := range batch {
		if msg, ok := cmd().(loadMsg); ok {
			update(runCmd(t, update(msg)))
		}
	}
	if model.selectedID != "c1" || model.needsDetail() || !strings.Contains(model.status, "not a native PTY") {
		t.Fatalf("selection=%q, needsDetail=%v, status=%q", model.selectedID, model.needsDetail(), model.status)
	}
	update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{':'}})
	model.paletteQuery = "open history"
	load := update(enter)
	if !strings.Contains(model.View(), "Loading transcript") {
		t.Fatal("unloaded history shown as an empty transcript")
	}
	update(runCmd(t, load))
	if model.selectedThreadID != "t1" || !strings.Contains(model.View(), "hello") {
		t.Fatal("history did not load")
	}
	fleet.reset()
	poll := update(tickMsg{})().(tea.BatchMsg)
	update(poll[0]())
	if fleet.requests.Load() != 3 || !strings.Contains(model.View(), "hello") {
		t.Fatal("unchanged history poll failed to reuse selected details")
	}
}

func BenchmarkSnapshot(b *testing.B) {
	b.Run("overview", func(b *testing.B) { benchmarkSnapshot(b, Selection{}, false) })
	history := Selection{CapsuleID: "c0", ThreadID: "t0"}
	b.Run("history-cold", func(b *testing.B) { benchmarkSnapshot(b, history, false) })
	b.Run("history-unchanged", func(b *testing.B) { benchmarkSnapshot(b, history, true) })
}

func benchmarkSnapshot(b *testing.B, selection Selection, reuse bool) {
	api, fleet := newFleet(b)
	var snapshot Snapshot
	load := func() {
		var err error
		snapshot, err = api.Snapshot(b.Context(), selection)
		if err != nil || len(snapshot.Capsules) != 20 {
			b.Fatalf("capsules = %d, err = %v", len(snapshot.Capsules), err)
		}
		if reuse {
			selection.Previous = &snapshot.Capsules[0]
		}
	}
	load()
	fleet.reset()
	b.ReportAllocs()
	for b.Loop() {
		load()
	}
	kept := 0
	for _, c := range snapshot.Capsules {
		kept += len(c.Events)
	}
	b.ReportMetric(float64(kept), "events-kept")
	b.ReportMetric(float64(fleet.requests.Load())/float64(b.N), "requests/op")
	b.ReportMetric(float64(fleet.bytes.Load())/float64(b.N), "response-B/op")
	b.ReportMetric(float64(fleet.events.Load())/float64(b.N), "events-sent/op")
}
