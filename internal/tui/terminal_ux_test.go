package tui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/OrlojHQ/meridian/pkg/client"
)

func uxUpdate(m *Model, msg tea.Msg) tea.Cmd {
	next, cmd := m.Update(msg)
	*m = next.(Model)
	return cmd
}

func uxType(m *Model, text string) tea.Cmd {
	return uxUpdate(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text)})
}

func uxKey(m *Model, key tea.KeyType) tea.Cmd {
	return uxUpdate(m, tea.KeyMsg{Type: key})
}

func assertScreen(t *testing.T, m Model, labels ...string) {
	t.Helper()
	screen := m.View()
	if lipgloss.Width(screen) > m.width || lipgloss.Height(screen) > m.height {
		t.Fatalf("screen exceeds %d×%d:\n%s", m.width, m.height, screen)
	}
	for _, label := range labels {
		if !strings.Contains(screen, label) {
			t.Fatalf("missing %q:\n%s", label, screen)
		}
	}
}

func TestFirstRunShowsValidationAndKeepsDraft(t *testing.T) {
	api := &fakeAPI{actionErr: errors.New("duplicate name")}
	m := NewModel(Options{API: api, PreferredHarness: "claude"})
	uxUpdate(&m, tea.WindowSizeMsg{Width: 50, Height: 14})
	uxUpdate(&m, loadMsg{snapshot: Snapshot{HarnessImages: []client.HarnessImage{{Name: "claude", ImageReference: "claude:dev"}}}})
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "> Repository:", "Repository is required")
	uxType(&m, "https://%")
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "> Repository: https://%", "Repository is invalid")
	m.overlayField("Repository").value = ""
	uxType(&m, "audit/sample")
	assertScreen(t, m, "sample (default)")
	cmd := uxKey(&m, tea.KeyEnter)
	uxUpdate(&m, runCmd(t, cmd))
	assertScreen(t, m, "> Repository: audit/sample", "duplicate name")
	if len(api.requests) != 1 || api.requests[0].Name != "sample" || api.requests[0].RepositoryURL != "https://github.com/audit/sample" {
		t.Fatalf("requests: %+v", api.requests)
	}
	uxKey(&m, tea.KeyTab)
	uxType(&m, "different")
	if req, err := m.formRequest(); err != nil || req.Name != "different" {
		t.Fatalf("name override: %+v %v", req, err)
	}
	if _, ok := runCmd(t, uxKey(&m, tea.KeyCtrlC)).(tea.QuitMsg); !ok {
		t.Fatal("Ctrl-C did not quit inside form")
	}
}

func TestThreadOnlyAndRejectedNativeLaunchKeepFocus(t *testing.T) {
	s := threadTestSnapshot()
	dsh := client.HarnessImage{Name: "dsh", ImageReference: "dsh:dev"}
	s.HarnessImages = []client.HarnessImage{dsh}
	s.HarnessImages[0].InteractionModes = []client.HarnessImageInteractionModesItem{"structured"}
	s.Projects[0].HarnessImages = append([]client.HarnessImage{dsh}, s.Projects[0].HarnessImages...)
	api := &fakeAPI{actionErr: errors.New(strings.Repeat("detail ", 100) + "rejected")}
	m := NewModel(Options{API: api})
	uxUpdate(&m, tea.WindowSizeMsg{Width: 50, Height: 14})
	uxUpdate(&m, loadMsg{snapshot: s})
	m = enterSelectedProject(t, m)
	m.beginNewCapsule()
	if m.newHarness != "native" {
		t.Fatalf("mixed default: %s", m.newHarness)
	}
	uxType(&m, "draft")
	cmd := uxKey(&m, tea.KeyEnter)
	if uxKey(&m, tea.KeyEnter) != nil {
		t.Fatal("duplicate launch")
	}
	uxUpdate(&m, runCmd(t, cmd))
	uxKey(&m, tea.KeyEnd)
	assertScreen(t, m, "rejected")
	uxKey(&m, tea.KeyEsc)
	uxType(&m, "2")
	if m.newName != "draft2" || !m.newNameFocus {
		t.Fatalf("lost name focus: %q", m.newName)
	}
	uxKey(&m, tea.KeyTab)
	uxKey(&m, tea.KeyRight)
	assertScreen(t, m, "dsh", "Thread only", "Enter shows Thread command")
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "meridian thread spawn")
	uxKey(&m, tea.KeyEsc)
	s.Projects[0].HarnessImages = []client.HarnessImage{dsh}
	m.beginNewCapsule()
	uxType(&m, "only")
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "meridian thread spawn")
	if api.requestCount() != 1 || m.newName != "only" {
		t.Fatal("Thread-only launch submitted or lost draft")
	}
}

func TestFailedPendingLaunchAndVersionedRetry(t *testing.T) {
	s := testSnapshot()
	api := &fakeAPI{}
	m := NewModel(Options{API: api})
	uxUpdate(&m, tea.WindowSizeMsg{Width: 80, Height: 24})
	uxUpdate(&m, loadMsg{snapshot: s})
	m = enterSelectedProject(t, m)
	m.pendingAttachID = "capsule-1"
	m.status = "Waiting for the native harness…"
	s.Capsules[0].Capsule.State = client.CapsuleStateFailed
	s.Capsules[0].Capsule.Failure = client.NewOptString("image missing")
	s.Capsules[0].Runs = nil
	uxUpdate(&m, loadMsg{snapshot: s})
	if m.pendingAttachID != "" || !strings.Contains(m.status, "image missing") {
		t.Fatalf("pending=%q status=%q", m.pendingAttachID, m.status)
	}
	uxUpdate(&m, loadMsg{snapshot: s})
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "image missing", "meridian capsule retry capsule-1 --expected-version 7")
	uxKey(&m, tea.KeyEsc)
	uxType(&m, ":")
	uxType(&m, "retry capsule")
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "RETRY CAPSULE", "alpha", "y confirm")
	runCmd(t, uxType(&m, "y"))
	if len(api.requests) != 1 || api.requests[0].Action != ActionRetry || api.requests[0].CapsuleID != "capsule-1" || api.requests[0].ResourceVersion != 7 {
		t.Fatalf("retry: %+v", api.requests)
	}
	m.pendingAttachID = "capsule-1"
	uxKey(&m, tea.KeyDown)
	uxUpdate(&m, actionMsg{action: ActionRunStart, result: ActionResult{CapsuleID: "capsule-1"}})
	uxUpdate(&m, loadMsg{snapshot: testSnapshot()})
	if m.selectedID != "capsule-2" || m.pendingAttachID != "" {
		t.Fatal("refresh followed the old launch after moving away")
	}
}

func TestSmallTerminalFocusAndActions(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	s := testSnapshot()
	for i := 2; i < 22; i++ {
		row := s.Capsules[0]
		row.Capsule.ID = fmt.Sprintf("id%d", i)
		row.Capsule.Name = fmt.Sprintf("worker%d", i)
		s.Capsules = append(s.Capsules, row)
		s.Projects = append(s.Projects, client.Project{ID: fmt.Sprint(i), Name: fmt.Sprintf("other%d", i)})
		s.HarnessImages = append(s.HarnessImages, client.HarnessImage{Name: fmt.Sprintf("pack%d", i), ImageReference: "image"})
	}
	m := NewModel(Options{API: &fakeAPI{}})
	uxUpdate(&m, loadMsg{snapshot: s})
	uxUpdate(&m, tea.WindowSizeMsg{Width: 80, Height: 24})
	uxKey(&m, tea.KeyUp)
	assertScreen(t, m, "other21")
	updated := s
	updated.Projects = append([]client.Project{{ID: "extra", Name: "new"}}, s.Projects...)
	uxUpdate(&m, loadMsg{snapshot: updated})
	assertScreen(t, m, "● other21")
	uxUpdate(&m, loadMsg{snapshot: s})
	uxKey(&m, tea.KeyDown)
	m = enterSelectedProject(t, m)
	assertScreen(t, m, "1/22", "▌ alpha")
	uxKey(&m, tea.KeyUp)
	uxUpdate(&m, tea.WindowSizeMsg{Width: 50, Height: 14})
	uxUpdate(&m, loadMsg{snapshot: s})
	assertScreen(t, m, "22/22", "▌ worker21")
	uxType(&m, ":")
	uxKey(&m, tea.KeyUp)
	assertScreen(t, m, "Type to filter", "> Show deleted")
	for _, r := range "project" {
		uxType(&m, string(r))
	}
	assertScreen(t, m, "Filter: project")
	uxKey(&m, tea.KeyEsc)
	uxType(&m, ":")
	for _, r := range "checks" {
		uxType(&m, string(r))
	}
	assertScreen(t, m, "Filter: checks")
	uxKey(&m, tea.KeyEsc)
	uxType(&m, ":")
	uxType(&m, "delete capsule")
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "Project: project", "Capsule: worker21 (id21)")
	if uxKey(&m, tea.KeyEnter) != nil || m.overlay.kind != overlayConfirm {
		t.Fatal("Enter confirmed deletion")
	}
	uxKey(&m, tea.KeyEsc)
	uxType(&m, "/")
	uxKey(&m, tea.KeyUp)
	assertScreen(t, m, "> /switch")
	uxKey(&m, tea.KeyEsc)
	m.openApplyHarness()
	assertScreen(t, m, "→ [ ]  pack2")
	uxKey(&m, tea.KeyUp)
	assertScreen(t, m, "→ [ ]  pack21")
	uxKey(&m, tea.KeyEsc)
	uxType(&m, "?")
	assertScreen(t, m, "Launcher")
	uxKey(&m, tea.KeyEnd)
	assertScreen(t, m, "Ctrl-Q", "Ctrl-]")
	m.overlay = overlay{kind: overlayContent, title: "Git diff", content: "first\n" + strings.Repeat("x", 1000) + "\nlast"}
	uxKey(&m, tea.KeyPgDown)
	if m.overlay.offset == 0 {
		t.Fatal("page down ignored")
	}
	uxKey(&m, tea.KeyPgUp)
	assertScreen(t, m, "first")
	uxKey(&m, tea.KeyEnd)
	assertScreen(t, m, "last")
	uxKey(&m, tea.KeyEsc)
	uxType(&m, ":")
	uxType(&m, "delete capsule")
	s.Capsules = s.Capsules[:21]
	uxUpdate(&m, loadMsg{snapshot: s})
	if m.overlay.kind != overlayNone {
		t.Fatal("palette stayed open against a different Capsule")
	}
}

func TestBoardCuesAndWaitingThread(t *testing.T) {
	s := threadTestSnapshot()
	d := &s.Capsules[0]
	d.Capsule.Role = client.NewOptCapsuleRole(client.CapsuleRoleSub)
	item := client.BoardItem{Thread: client.NewOptThread(d.Threads[0].Thread)}
	for _, status := range []string{"blocked", "done", "archived"} {
		link := client.ThreadLink{LastReportStatus: client.NewOptThreadLinkLastReportStatus(client.ThreadLinkLastReportStatus(status))}
		if status == "archived" {
			link.ArchivedAt = client.NewOptDateTime(fixedNow())
			link.LastReportStatus = client.NewOptThreadLinkLastReportStatus("done")
		}
		item.Link = client.NewOptThreadLink(link)
		if cue := fleetCue(summaryRow(d.Project, d.Capsule, &item)); cue != "sub · "+status {
			t.Fatalf("cue: %s", cue)
		}
	}
	item.NeedsYou = client.NewOptBoardItemNeedsYou("permission")
	row := summaryRow(d.Project, d.Capsule, &item)
	d.PrimaryThreadID, d.Attention = row.PrimaryThreadID, row.Attention
	m := NewModel(Options{API: &fakeAPI{}})
	uxUpdate(&m, loadMsg{snapshot: s})
	m = enterSelectedProject(t, m)
	uxKey(&m, tea.KeyEnter)
	if m.mode != modeHistory || m.selectedThreadID != "thread-1" {
		t.Fatal("Enter did not route to the waiting Thread")
	}
}

func TestCreateIgnoresPreLaunchPoll(t *testing.T) {
	api := &fakeAPI{snapshot: threadTestSnapshot()}
	var attached string
	m := NewModel(Options{API: api, Attach: func(req AttachRequest) tea.Cmd {
		attached = req.RunID
		return nil
	}})
	uxUpdate(&m, m.Init()())
	m = enterSelectedProject(t, m)
	m.beginNewCapsule()
	uxType(&m, "new")
	stale := runCmd(t, m.loadCmd())
	created := runCmd(t, uxKey(&m, tea.KeyEnter)).(actionMsg)
	created.result.CapsuleID = "new"
	fresh := uxUpdate(&m, created)
	uxUpdate(&m, stale)
	if m.pendingAttachID != "new" || m.selectedID != "new" || !m.loading {
		t.Fatalf("old poll aborted launch: %q %q %q", m.pendingAttachID, m.selectedID, m.status)
	}
	row := api.snapshot.Capsules[0]
	row.Capsule.ID = "new"
	row.Runs = []client.Run{{ID: "fresh-run", CapsuleId: "new", Harness: "native", State: client.RunStateRunning}}
	api.snapshot.Capsules = append(api.snapshot.Capsules, row)
	uxUpdate(&m, runCmd(t, fresh))
	uxUpdate(&m, stale)
	if attached != "fresh-run" || m.selectedID != "new" || m.pendingAttachID != "" {
		t.Fatalf("late poll replaced current selection: %q %q", attached, m.selectedID)
	}
}

func TestStaleStartErrorDoesNotAbortNextLaunch(t *testing.T) {
	s := threadTestSnapshot()
	s.Capsules[0].Runs = nil
	s.Capsules[1] = s.Capsules[0]
	s.Capsules[1].Capsule.ID = "two"
	m := NewModel(Options{API: &fakeAPI{snapshot: s, actionErr: errors.New("start failed")}})
	uxUpdate(&m, m.Init()())
	m = enterSelectedProject(t, m)
	first := uxKey(&m, tea.KeyEnter)
	uxKey(&m, tea.KeyDown)
	second := uxKey(&m, tea.KeyEnter)
	uxUpdate(&m, runCmd(t, first))
	if m.pendingAttachID != "two" || !m.loading || strings.Contains(m.status, "failed") {
		t.Fatalf("stale start cleared the next launch: %q %q", m.pendingAttachID, m.status)
	}
	uxUpdate(&m, runCmd(t, second))
	if m.pendingAttachID != "" || !strings.Contains(m.status, "start failed") {
		t.Fatal("error was not applied to the matching request")
	}
}

func TestWaitingThreadEnterDuringCapsuleLoad(t *testing.T) {
	api, fleet := newFleet(t)
	var board client.BoardPage
	if err := json.Unmarshal(fleet.responses["/board"], &board); err != nil {
		t.Fatal(err)
	}
	board.Items[0].NeedsYou = client.NewOptBoardItemNeedsYou("permission")
	fleet.put(t, "/board", &board)
	fleet.put(t, "/threads/t0/blocks", &client.ThreadBlockPage{
		NextCursor: 3, Items: threadTestSnapshot().Capsules[0].Threads[0].Blocks,
	})
	m := NewModel(Options{API: api})
	uxUpdate(&m, m.Init()())
	uxUpdate(&m, tea.WindowSizeMsg{Width: 50, Height: 14})
	open := runCmd(t, uxKey(&m, tea.KeyEnter)).(tea.BatchMsg)
	uxKey(&m, tea.KeyEnter)
	var transcript tea.Cmd
	for _, cmd := range open {
		if msg, ok := cmd().(loadMsg); ok {
			transcript = uxUpdate(&m, msg)
		}
	}
	if m.selectedThreadID != "t0" || transcript == nil {
		t.Fatal("replayed Enter must fetch the selected transcript without another tick")
	}
	uxType(&m, ":")
	uxUpdate(&m, runCmd(t, transcript))
	assertScreen(t, m, "Answer permission or input")
	uxKey(&m, tea.KeyEsc)
	assertScreen(t, m, "STRUCTURED HISTORY", "Esc Capsules", "Allow write?")
}

func TestShortHistoryAndNarrowControls(t *testing.T) {
	s := threadTestSnapshot()
	m := NewModel(Options{API: &fakeAPI{snapshot: s}})
	uxUpdate(&m, m.Init()())
	uxUpdate(&m, tea.WindowSizeMsg{Width: 50, Height: 14})
	m = enterSelectedProject(t, m)
	m.openHistoryThread("thread-1")
	assertScreen(t, m, "STRUCTURED HISTORY", "Esc Capsules", "Allow write?", "Enter send")
	m.selectedThread().TranscriptError = strings.Repeat("a long diagnostic ", 8)
	assertScreen(t, m, "STRUCTURED HISTORY", "Esc Capsules")
	uxKey(&m, tea.KeyEsc)
	uxUpdate(&m, tea.WindowSizeMsg{Width: 40, Height: 14})
	uxType(&m, ":")
	assertScreen(t, m, "Type to filter", "Enter run", "Esc")
	uxKey(&m, tea.KeyEsc)
	m.snapshot.HarnessImages = []client.HarnessImage{{Name: "native", ImageReference: "test"}}
	m.openApplyHarness()
	assertScreen(t, m, "Space", "Enter", "Esc")
	uxKey(&m, tea.KeyEsc)
	m.snapshot.Projects[0].HarnessImages = []client.HarnessImage{{Name: "dsh", InteractionModes: []client.HarnessImageInteractionModesItem{"structured"}}}
	m.beginNewCapsule()
	assertScreen(t, m, "Enter shows Thread command", "Esc")
}

func TestIncompleteProjectFormRendersValidation(t *testing.T) {
	m := NewModel(Options{})
	m.width, m.height = 50, 14
	m.overlay = overlay{
		kind: overlayForm, action: ActionRequest{Action: ActionProjectCreate},
		fields: []field{{label: "Name", value: "test"}},
	}
	uxKey(&m, tea.KeyEnter)
	assertScreen(t, m, "Project form is unavailable")
}

func TestColoredLauncherAndHarnessSelection(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	renderer := lipgloss.NewRenderer(&bytes.Buffer{})
	renderer.SetColorProfile(0) // TrueColor
	original := lipgloss.DefaultRenderer()
	lipgloss.SetDefaultRenderer(renderer)
	t.Cleanup(func() { lipgloss.SetDefaultRenderer(original) })
	theme := currentTheme()
	m := NewModel(Options{})
	d := testSnapshot().Capsules[0]
	d.Runs = nil
	d.Capsule.Role = client.NewOptCapsuleRole("sub")
	d.Capsule.State = client.CapsuleStateFailed
	d.Attention = "failed"
	row := m.launcherRow(d, 48, true)
	if !strings.Contains(row, theme.failed.Render("FAILED")) || !strings.Contains(row, theme.selected.Render("alpha")) {
		t.Errorf("lost failure color or selection: %q", row)
	}
	m.width, m.height = 50, 14
	m.overlay = overlay{kind: overlayHarness, choices: []harnessChoice{{Name: strings.Repeat("a", 70)}}}
	if view := m.View(); !strings.Contains(view, theme.selected.Render("→ [ ]  "+strings.Repeat("a", 36)+"…")) {
		t.Fatalf("truncated harness did not reset its style: %q", view)
	}
}

func TestHarnessFocusAndSelectionStatus(t *testing.T) {
	m := NewModel(Options{API: &fakeAPI{snapshot: threadTestSnapshot()}})
	uxUpdate(&m, m.Init()())
	m.status = "Selection changed · press : to review actions"
	uxKey(&m, tea.KeyDown)
	if m.status != "" {
		t.Error("Project move retained stale selection status")
	}
	m.status = "Selection changed · press : to review actions"
	uxType(&m, ":")
	uxKey(&m, tea.KeyEsc)
	if m.status != "" {
		t.Error("palette retained stale selection status")
	}
	m.beginNewCapsule()
	uxKey(&m, tea.KeyTab)
	uxKey(&m, tea.KeyCtrlJ)
	if m.composer != "" {
		t.Error("harness added a hidden newline")
	}
	uxType(&m, "/harness")
	if m.pendingNew || m.mode != modeCommand || m.composer != "/harness" {
		t.Fatal("harness focus swallowed slash command")
	}
}

func TestMaintenanceAllowsFailureDetailsOnly(t *testing.T) {
	s := testSnapshot()
	s.Capsules[0].Runs = nil
	s.Capsules[0].Capsule.State = client.CapsuleStateFailed
	s.Capsules[0].Capsule.Maintenance = client.NewOptString("rewind")
	m := NewModel(Options{API: &fakeAPI{snapshot: s}})
	uxUpdate(&m, m.Init()())
	m = enterSelectedProject(t, m)
	uxType(&m, ":")
	if !strings.Contains(m.View(), "Show failure") || strings.Contains(m.View(), "Retry Capsule") {
		t.Fatalf("maintenance actions: %s", m.View())
	}
	uxKey(&m, tea.KeyEnter)
	if m.overlay.kind != overlayContent || strings.Contains(m.overlay.content, "capsule retry") {
		t.Fatalf("maintenance guidance: %s", m.overlay.content)
	}
}
