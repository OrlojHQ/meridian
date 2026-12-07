package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/githubci"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// spawnSubagent spawns a named subagent through the lead's mailbox and makes it
// Ready.
func (f *coordFixture) spawnSubagent(t *testing.T, mailbox *capsuleproto.Mailbox, name string) domain.ThreadLink {
	t.Helper()
	spawned := tool(t, mailbox, coordproto.Request{
		Type: coordproto.KindSpawn, Key: "spawn-" + name, Name: name, Harness: "mock", Prompt: "task for " + name,
	})
	if !spawned.OK {
		t.Fatalf("spawn %s = %+v", name, spawned)
	}
	link, err := f.service.GetThreadLink(f.ctx, domain.ThreadLinkID(spawned.Link.ID))
	if err != nil {
		t.Fatal(err)
	}
	f.ready(t, link.ChildCapsuleID)
	return link
}

func (r *coordRuntime) askPermission(run domain.RunID, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := uint64(len(r.events[run]) + 1)
	r.events[run] = append(r.events[run], ports.RuntimeStructuredEvent{Sequence: next, Frame: adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindPermissionRequest, ID: id,
		Permission: &adapterproto.Permission{Kind: "mock", Summary: "allow?", Options: []string{"allow", "deny"}},
	}})
}

func (f *coordFixture) board(t *testing.T, expand app.BoardExpand) app.Board {
	t.Helper()
	board, err := f.service.Board(f.ctx, app.BoardQuery{ProjectID: "project-coord", Expand: expand})
	if err != nil {
		t.Fatal(err)
	}
	return board
}

func boardRow(board app.Board, capsule domain.CapsuleID) *app.BoardItem {
	for index := range board.Items {
		if board.Items[index].Capsule.ID == capsule {
			return &board.Items[index]
		}
	}
	return nil
}

func disableAutoApproveTools(t *testing.T, ctx context.Context, service *app.Service) {
	t.Helper()
	off := false
	profile, err := service.GetProfile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateProfile(ctx, app.ProfileUpdate{
		GitName:                 profile.GitName,
		GitEmail:                profile.GitEmail,
		DefaultConnections:      profile.DefaultConnections,
		CapsuleGitHubAccess:     &profile.CapsuleGitHubAccess,
		CapsuleAutoApproveTools: &off,
		ExpectedResourceVersion: profile.ResourceVersion,
	}, "disable-auto-approve-"+t.Name()); err != nil {
		t.Fatal(err)
	}
}

func TestBoardFoldsSubagentsAndSurfacesOnesThatNeedYou(t *testing.T) {
	f := newCoordFixture(t)
	disableAutoApproveTools(t, f.ctx, f.service)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{MaxChildren: 2})
	one := f.spawnSubagent(t, mailbox, "one")
	two := f.spawnSubagent(t, mailbox, "two")

	board := f.board(t, "")
	if len(board.Items) != 1 || board.Truncated {
		t.Fatalf("default board = %d rows, truncated %v; want the lead only", len(board.Items), board.Truncated)
	}
	row := board.Items[0]
	if row.Capsule.ID != lead.Intent.CapsuleID || row.Status != app.BoardWorking || row.Thread == nil ||
		row.Rollup == nil || *row.Rollup != (app.ChildRollup{Total: 2, Working: 2}) {
		t.Fatalf("lead row = %+v rollup %+v", row, row.Rollup)
	}

	oneThread, err := f.service.GetThread(f.ctx, one.ChildThreadID)
	if err != nil {
		t.Fatal(err)
	}
	f.runtime.askPermission(oneThread.CurrentRunID, "permission-1")
	if _, err := f.service.ThreadBlocks(f.ctx, one.ChildThreadID, 0, 100); err != nil {
		t.Fatal(err)
	}

	board = f.board(t, app.BoardExpandAttention)
	if len(board.Items) != 2 {
		t.Fatalf("attention board = %d rows, want lead plus the surfaced subagent", len(board.Items))
	}
	surfaced := board.Items[0]
	if surfaced.Capsule.ID != one.ChildCapsuleID || surfaced.Status != app.BoardNeedsYou ||
		surfaced.NeedsYou != app.BoardAttentionPermission || !surfaced.Surfaced ||
		surfaced.Link == nil || surfaced.Link.Name != "one" {
		t.Fatalf("surfaced row = %+v", surfaced)
	}
	if rollup := board.Items[1].Rollup; rollup == nil || *rollup != (app.ChildRollup{Total: 2, Working: 1, NeedsYou: 1}) {
		t.Fatalf("lead rollup = %+v", rollup)
	}

	if none := f.board(t, app.BoardExpandNone); len(none.Items) != 1 || none.Items[0].Capsule.ID != lead.Intent.CapsuleID {
		t.Fatalf("expand=none rows = %d", len(none.Items))
	}
	all := f.board(t, app.BoardExpandAll)
	if len(all.Items) != 3 {
		t.Fatalf("expand=all rows = %d", len(all.Items))
	}
	if quiet := boardRow(all, two.ChildCapsuleID); quiet == nil || quiet.Surfaced || quiet.Status != app.BoardWorking {
		t.Fatalf("quiet subagent row = %+v", quiet)
	}

	if _, err := f.service.Board(f.ctx, app.BoardQuery{Expand: "everything"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad expand = %v", err)
	}
	if _, err := f.service.Board(f.ctx, app.BoardQuery{ProjectID: "missing"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v", err)
	}
}

func TestBoardShowsSubagentsWhoseLeadIsGone(t *testing.T) {
	f := newCoordFixture(t)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{})
	subagent := f.spawnSubagent(t, mailbox, "orphan")
	if err := f.store.Transact(f.ctx, func(tx ports.Transaction) error {
		capsule, err := tx.GetCapsule(f.ctx, lead.Intent.CapsuleID)
		if err != nil {
			return err
		}
		capsule.State, capsule.DesiredState = domain.CapsuleDeleted, domain.IntentDeleted
		expected := capsule.ResourceVersion
		capsule.UpdatedAt = f.clock.Now()
		capsule.ResourceVersion++
		return tx.UpdateCapsule(f.ctx, capsule, expected)
	}); err != nil {
		t.Fatal(err)
	}
	board := f.board(t, app.BoardExpandNone)
	if len(board.Items) != 1 || board.Items[0].Capsule.ID != subagent.ChildCapsuleID || board.Items[0].Surfaced {
		t.Fatalf("rows = %+v", board.Items)
	}
}

func TestBoardStatusFollowsTheTurnAndTheRun(t *testing.T) {
	f := newCoordFixture(t)
	lead, _ := f.spawnLead(t, domain.CoordinationPolicy{})
	f.runtime.finishTurn(lead.Intent.RunID, "lead-1", "done for now")
	if _, err := f.service.ThreadBlocks(f.ctx, lead.Intent.ThreadID, 0, 100); err != nil {
		t.Fatal(err)
	}
	if row := f.board(t, "").Items[0]; row.Status != app.BoardIdle {
		t.Fatalf("idle lead status = %s", row.Status)
	}
	if err := f.store.Transact(f.ctx, func(tx ports.Transaction) error {
		run, err := tx.GetRun(f.ctx, lead.Intent.RunID)
		if err != nil {
			return err
		}
		run.State, run.FinishedAt, run.UpdatedAt = domain.RunFailed, f.clock.Now(), f.clock.Now()
		expected := run.ResourceVersion
		run.ResourceVersion++
		return tx.UpdateRun(f.ctx, run, expected)
	}); err != nil {
		t.Fatal(err)
	}
	if row := f.board(t, "").Items[0]; row.Status != app.BoardNeedsYou || row.NeedsYou != app.BoardAttentionFailed {
		t.Fatalf("failed run row = %+v", row)
	}
}

// A subagent whose session times out must read the same in the lead's rollup
// and in its Subagents panel: failed, not "needs you" in one and "ended" in the
// other.
func TestRollupAndSubagentPanelAgreeWhenASubagentRunFails(t *testing.T) {
	f := newCoordFixture(t)
	disableAutoApproveTools(t, f.ctx, f.service)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{MaxChildren: 3})
	failed := f.finishedSubagent(t, mailbox, "one")
	waiting := f.spawnSubagent(t, mailbox, "two")
	f.spawnSubagent(t, mailbox, "three")

	child, err := f.service.GetThread(f.ctx, failed.ChildThreadID)
	if err != nil {
		t.Fatal(err)
	}
	f.runtime.mu.Lock()
	f.runtime.runs[child.CurrentRunID] = ports.RuntimeRun{
		State: domain.RunFailed, Structured: true, Failure: "structured adapter timed out",
	}
	f.runtime.mu.Unlock()
	if err := f.store.Transact(f.ctx, func(tx ports.Transaction) error {
		run, err := tx.GetRun(f.ctx, child.CurrentRunID)
		if err != nil {
			return err
		}
		run.State, run.Failure = domain.RunFailed, "structured adapter timed out"
		run.FinishedAt, run.UpdatedAt = f.clock.Now(), f.clock.Now()
		expected := run.ResourceVersion
		run.ResourceVersion++
		return tx.UpdateRun(f.ctx, run, expected)
	}); err != nil {
		t.Fatal(err)
	}
	waitingThread, err := f.service.GetThread(f.ctx, waiting.ChildThreadID)
	if err != nil {
		t.Fatal(err)
	}
	f.runtime.askPermission(waitingThread.CurrentRunID, "permission-2")
	if _, err := f.service.ThreadBlocks(f.ctx, waiting.ChildThreadID, 0, 100); err != nil {
		t.Fatal(err)
	}
	f.service.CoordinationTick(asSystem(f.ctx))

	closed, err := f.service.GetThreadLink(f.ctx, failed.ID)
	if err != nil || closed.State != domain.LinkClosed || closed.CloseReason != domain.LinkEnded {
		t.Fatalf("failed subagent link = %+v, %v", closed, err)
	}
	links, err := f.service.ListThreadLinks(f.ctx, lead.Intent.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	phases := map[string]string{}
	for _, link := range links {
		phases[link.Name] = f.service.ThreadLinkPhase(f.ctx, link)
	}
	if phases["one"] != coordproto.PhaseFailed || phases["two"] != coordproto.PhaseAwaiting ||
		phases["three"] != coordproto.PhaseWorking {
		t.Fatalf("panel phases = %v", phases)
	}
	if rollup := f.leadRollup(t, lead.Intent.CapsuleID); rollup != (app.ChildRollup{Total: 3, Failed: 1, NeedsYou: 1, Working: 1}) {
		t.Fatalf("rollup = %+v", rollup)
	}
	if row := boardRow(f.board(t, ""), failed.ChildCapsuleID); row == nil || row.NeedsYou != app.BoardAttentionFailed {
		t.Fatalf("failed subagent row = %+v", row)
	}
}

func TestOperatorMessageToSubagentIsNoticedOnTheLeadsNextWake(t *testing.T) {
	f := newCoordFixture(t)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{})
	link := f.spawnSubagent(t, mailbox, "one")
	child, err := f.service.GetThread(f.ctx, link.ChildThreadID)
	if err != nil {
		t.Fatal(err)
	}
	secret := "operator steering text stays out of the lead"
	if _, err := f.service.SendThreadMessage(f.ctx, child.ID, 0, secret, "op-1", ""); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("send without a version = %v", err)
	}
	if _, err := f.service.SendThreadMessage(f.ctx, child.ID, child.ResourceVersion, secret, "op-1", ""); err != nil {
		t.Fatal(err)
	}
	counted, err := f.service.GetThreadLink(f.ctx, link.ID)
	if err != nil || counted.OperatorMessages != 1 || counted.MessagesForwarded != 0 {
		t.Fatalf("link after operator message = %+v, %v", counted, err)
	}

	f.runtime.finishTurn(lead.Intent.RunID, "lead-1", "waiting")
	f.runtime.finishTurn(child.CurrentRunID, "child-1", "child done")
	for range 3 {
		f.service.CoordinationTick(asSystem(f.ctx))
		f.advance(5 * time.Second)
	}
	f.runtime.mu.Lock()
	sent := append([]adapterproto.Frame(nil), f.runtime.sent[lead.Intent.RunID]...)
	f.runtime.mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("lead messages = %d, want first prompt plus one wake", len(sent))
	}
	wake := sent[1].Content
	if !strings.Contains(wake, `The operator messaged subagent "one" directly (1 new)`) || strings.Contains(wake, secret) {
		t.Fatalf("wake prompt = %q", wake)
	}
	noticed, err := f.service.GetThreadLink(f.ctx, link.ID)
	if err != nil || noticed.OperatorNoticed != 1 || noticed.ReportHeadlinedSeq != noticed.ReportSeq ||
		noticed.ReportDeliveredSeq != 0 {
		t.Fatalf("link after wake = %+v, %v", noticed, err)
	}
}

func TestOperatorMessagesAfterTheLinkClosesAreNotCounted(t *testing.T) {
	f := newCoordFixture(t)
	_, mailbox := f.spawnLead(t, domain.CoordinationPolicy{})
	link := f.spawnSubagent(t, mailbox, "one")
	var closed domain.ThreadLink
	if err := f.store.Transact(f.ctx, func(tx ports.Transaction) error {
		current, err := tx.GetThreadLink(f.ctx, link.ID)
		if err != nil {
			return err
		}
		expected := current.ResourceVersion
		current.State, current.CloseReason = domain.LinkClosed, domain.LinkEnded
		current.UpdatedAt = f.clock.Now()
		current.ResourceVersion++
		closed = current
		return tx.UpdateThreadLink(f.ctx, current, expected)
	}); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Minute)
	child, err := f.service.GetThread(f.ctx, link.ChildThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.SendThreadMessage(f.ctx, child.ID, child.ResourceVersion, "carry on", "op-1", ""); err != nil {
		t.Fatal(err)
	}
	after, err := f.service.GetThreadLink(f.ctx, link.ID)
	if err != nil || after.OperatorMessages != 0 || !after.UpdatedAt.Equal(closed.UpdatedAt) {
		t.Fatalf("closed link after operator message = %+v, %v", after, err)
	}
}

func TestBoardDoesNotSurfaceSubagentWhenCIPasses(t *testing.T) {
	head := strings.Repeat("a", 40)
	gh := &fakeClosedLoopGitHub{
		pr: githubci.PullRequest{
			Number:  358,
			URL:     "https://github.com/orloj/meridian/pull/358",
			State:   "open",
			HeadSHA: head,
		},
		snapshot: githubci.Snapshot{
			Checks: []githubci.Check{{Name: "build", Source: "check_run", Conclusion: "success"}},
		},
	}
	f, lead, sub := setupSubagentPRFixture(t, gh)
	if err := f.service.TickRemoteCI(asSystem(f.ctx)); err != nil {
		t.Fatal(err)
	}

	attention := f.board(t, app.BoardExpandAttention)
	if len(attention.Items) != 1 || attention.Items[0].Capsule.ID != lead.Intent.CapsuleID {
		t.Fatalf("attention board should not surface subagent on CI passed, got %+v", attention.Items)
	}
	all := f.board(t, app.BoardExpandAll)
	subRow := boardRow(all, sub.ChildCapsuleID)
	if subRow == nil || subRow.Status != app.BoardPROpen || subRow.NeedsYou != "" || subRow.Surfaced {
		t.Fatalf("subagent row on CI passed = %+v, want status=pr_open needsYou=\"\" surfaced=false", subRow)
	}

	// Once closed, the watch no longer pins the row to pr_open or needs_you.
	gh.mu.Lock()
	gh.pr.State = "closed"
	gh.mu.Unlock()
	f.advance(time.Minute)
	if err := f.service.TickRemoteCI(asSystem(f.ctx)); err != nil {
		t.Fatal(err)
	}
	closedRow := boardRow(f.board(t, app.BoardExpandAll), sub.ChildCapsuleID)
	if closedRow == nil || closedRow.Status == app.BoardNeedsYou || closedRow.Status == app.BoardPROpen {
		t.Fatalf("closed PR subagent row = %+v, should not stay in needs_you or pr_open", closedRow)
	}
}
