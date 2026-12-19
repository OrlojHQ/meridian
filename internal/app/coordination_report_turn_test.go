package app_test

import (
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
)

// A harness ends a turn with a closing reply after it reports. That reply is
// part of the reported turn: it must not wake the lead a second time or
// replace the explicit status. A reply to a later prompt is a new report.
func TestExplicitReportSettlesItsTurn(t *testing.T) {
	f := newCoordFixture(t)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{MaxChildren: 2})
	one := f.spawnSubagent(t, mailbox, "one")
	child, err := f.service.GetCapsule(f.ctx, one.ChildCapsuleID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.CoordinationTick(asSystem(f.ctx))
	childMail := f.runtime.mailbox(child.ProviderResourceID)
	childThread, _ := f.service.GetThread(f.ctx, one.ChildThreadID)
	f.runtime.finishTurn(lead.Intent.RunID, "lead-1", "spawned; waiting")

	if reported := tool(t, childMail, coordproto.Request{
		Type: coordproto.KindReport, Key: "story", Status: coordproto.ReportDone, Summary: "EXPLICIT-STORY",
	}); !reported.OK {
		t.Fatalf("report = %+v", reported)
	}
	f.runtime.finishTurn(childThread.CurrentRunID, "one-close", "CLOSING-REPLY: I sent the story")
	f.settleWakes()

	sent := f.leadMessages(lead.Intent.RunID)
	if len(sent) != 2 {
		t.Fatalf("lead messages = %d, want first prompt plus one wake", len(sent))
	}
	if wake := sent[1].Content; !strings.Contains(wake, "EXPLICIT-STORY") || strings.Contains(wake, "CLOSING-REPLY") {
		t.Fatalf("wake = %q", wake)
	}
	link, _ := f.service.GetThreadLink(f.ctx, one.ID)
	if link.ReportSeq != 1 || link.LastReportStatus != domain.ReportDone {
		t.Fatalf("after closing reply = seq %d, status %s", link.ReportSeq, link.LastReportStatus)
	}

	// The lead finishes summarizing; more scans still record nothing.
	f.runtime.finishTurn(lead.Intent.RunID, "lead-2", "here is the story")
	f.settleWakes()
	if sent := f.leadMessages(lead.Intent.RunID); len(sent) != 2 {
		t.Fatalf("lead messages = %d after more scans, want 2", len(sent))
	}

	// A follow-up reaches the subagent, so its next reply is a new report.
	if response := tool(t, mailbox, coordproto.Request{
		Type: coordproto.KindSend, Key: "another", Link: string(one.ID), Prompt: "another story",
	}); !response.OK {
		t.Fatalf("send = %+v", response)
	}
	f.runtime.finishTurn(childThread.CurrentRunID, "one-2", "SECOND-STORY")
	f.settleWakes()
	link, _ = f.service.GetThreadLink(f.ctx, one.ID)
	if link.ReportSeq != 2 || link.LastReportStatus != domain.ReportTurnEnded {
		t.Fatalf("after follow-up = seq %d, status %s", link.ReportSeq, link.LastReportStatus)
	}
	sent = f.leadMessages(lead.Intent.RunID)
	if len(sent) != 3 || !strings.Contains(sent[2].Content, "SECOND-STORY") {
		t.Fatalf("lead messages after follow-up = %d", len(sent))
	}
	// The first report's whole headline was shown, so it is not "unread".
	if strings.Contains(sent[2].Content, "Still unread") {
		t.Fatalf("follow-up wake = %q", sent[2].Content)
	}
}

func TestDuplicateReportInTheSameTurnIsIgnored(t *testing.T) {
	f := newCoordFixture(t)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{})
	one := f.spawnSubagent(t, mailbox, "one")
	child, err := f.service.GetCapsule(f.ctx, one.ChildCapsuleID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.CoordinationTick(asSystem(f.ctx))
	childMail := f.runtime.mailbox(child.ProviderResourceID)
	f.runtime.finishTurn(lead.Intent.RunID, "lead-1", "spawned")

	summary := "parser is fixed"
	first := tool(t, childMail, coordproto.Request{
		Type: coordproto.KindReport, Key: "r1", Status: coordproto.ReportDone, Summary: summary,
	})
	if !first.OK || first.Notice != coordproto.ReportRecordedNotice || first.Link == nil ||
		first.Link.Phase != coordproto.PhaseIdle || first.Link.ReportSeq != 1 {
		t.Fatalf("report = %+v", first)
	}
	blocks, err := f.service.ThreadBlocks(f.ctx, one.ChildThreadID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	summaries := 0
	for _, block := range blocks.Items {
		if block.Content == summary {
			summaries++
		}
	}
	if summaries != 1 {
		t.Fatalf("summary blocks = %d", summaries)
	}
	f.settleWakes()
	woken := len(f.leadMessages(lead.Intent.RunID))

	again := tool(t, childMail, coordproto.Request{
		Type: coordproto.KindReport, Key: "r2", Status: coordproto.ReportDone, Summary: summary,
	})
	if !again.OK || again.Notice != coordproto.ReportDuplicateNotice || again.Link == nil || again.Link.ReportSeq != 1 {
		t.Fatalf("duplicate = %+v", again)
	}
	link, _ := f.service.GetThreadLink(f.ctx, one.ID)
	if link.ReportSeq != 1 || link.LastReportStatus != domain.ReportDone {
		t.Fatalf("after duplicate = seq %d, status %s", link.ReportSeq, link.LastReportStatus)
	}
	blocks, err = f.service.ThreadBlocks(f.ctx, one.ChildThreadID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	summaries = 0
	for _, block := range blocks.Items {
		if block.Content == summary {
			summaries++
		}
	}
	if summaries != 1 {
		t.Fatalf("summary blocks after duplicate = %d", summaries)
	}
	f.settleWakes()
	if got := len(f.leadMessages(lead.Intent.RunID)); got != woken {
		t.Fatalf("lead messages = %d after duplicate, want %d", got, woken)
	}

	updated := tool(t, childMail, coordproto.Request{
		Type: coordproto.KindReport, Key: "r3", Status: coordproto.ReportDone, Summary: "parser is fixed, tests too",
	})
	if !updated.OK || updated.Notice != coordproto.ReportRecordedNotice || updated.Link == nil || updated.Link.ReportSeq != 2 {
		t.Fatalf("distinct update = %+v", updated)
	}

	if response := tool(t, mailbox, coordproto.Request{
		Type: coordproto.KindSend, Key: "more", Link: string(one.ID), Prompt: "check the edge",
	}); !response.OK {
		t.Fatalf("send = %+v", response)
	}
	followed := tool(t, childMail, coordproto.Request{
		Type: coordproto.KindReport, Key: "r4", Status: coordproto.ReportDone, Summary: summary,
	})
	if !followed.OK || followed.Link == nil || followed.Link.ReportSeq != 3 || followed.Notice != coordproto.ReportRecordedNotice {
		t.Fatalf("report after follow-up = %+v", followed)
	}
}

func (f *coordFixture) nudges(run domain.RunID) int {
	count := 0
	for _, frame := range f.sentTo(run) {
		if frame.Content == app.SubagentNudgeForTest {
			count++
		}
	}
	return count
}

// A subagent whose turn ends without a report is nudged once to carry on or
// report before the lead hears anything. Reporting after the nudge is the
// only report. Ending the turn again reports the turn without a second
// nudge, and a later prompt earns a fresh one.
func TestTurnWithoutReportIsNudgedOncePerPrompt(t *testing.T) {
	f := newCoordFixture(t)
	f.runtime.keepQuietOnNudge = true
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{MaxChildren: 2})
	one := f.spawnSubagent(t, mailbox, "one")
	child, err := f.service.GetCapsule(f.ctx, one.ChildCapsuleID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.CoordinationTick(asSystem(f.ctx))
	childMail := f.runtime.mailbox(child.ProviderResourceID)
	childThread, _ := f.service.GetThread(f.ctx, one.ChildThreadID)
	run := childThread.CurrentRunID
	f.runtime.finishTurn(lead.Intent.RunID, "lead-1", "spawned; waiting")

	// The turn stops mid-task: Meridian nudges and the lead hears nothing.
	f.runtime.finishTurn(run, "one-1", "PROGRESS: starting static analysis")
	f.settleWakes()
	if got := f.nudges(run); got != 1 {
		t.Fatalf("nudges = %d, want 1", got)
	}
	link, _ := f.service.GetThreadLink(f.ctx, one.ID)
	if link.ReportSeq != 0 {
		t.Fatalf("report after nudge = seq %d, status %s", link.ReportSeq, link.LastReportStatus)
	}
	if sent := f.leadMessages(lead.Intent.RunID); len(sent) != 1 {
		t.Fatalf("lead messages = %d, want only the first prompt", len(sent))
	}
	blocks, err := f.service.ThreadBlocks(f.ctx, one.ChildThreadID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	nudge := blocks.Items[len(blocks.Items)-1]
	if nudge.Role != domain.ThreadRoleSystem || nudge.Content != app.SubagentNudgeForTest || nudge.Origin != nil {
		t.Fatalf("nudge block = %#v", nudge)
	}

	// The subagent carries on and reports: that report is the only one.
	if reported := tool(t, childMail, coordproto.Request{
		Type: coordproto.KindReport, Key: "final", Status: coordproto.ReportDone, Summary: "FINAL-FINDINGS",
	}); !reported.OK {
		t.Fatalf("report = %+v", reported)
	}
	f.runtime.finishTurn(run, "one-2", "reported")
	f.settleWakes()
	link, _ = f.service.GetThreadLink(f.ctx, one.ID)
	if link.ReportSeq != 1 || link.LastReportStatus != domain.ReportDone || f.nudges(run) != 1 {
		t.Fatalf("after report = seq %d, status %s, nudges %d", link.ReportSeq, link.LastReportStatus, f.nudges(run))
	}
	sent := f.leadMessages(lead.Intent.RunID)
	if len(sent) != 2 || !strings.Contains(sent[1].Content, "FINAL-FINDINGS") ||
		strings.Contains(sent[1].Content, "PROGRESS") {
		t.Fatalf("lead messages = %#v", sent)
	}

	// A follow-up earns one new nudge; ignoring it reports the turn.
	f.runtime.finishTurn(lead.Intent.RunID, "lead-2", "summarized")
	if response := tool(t, mailbox, coordproto.Request{
		Type: coordproto.KindSend, Key: "more", Link: string(one.ID), Prompt: "check one more thing",
	}); !response.OK {
		t.Fatalf("send = %+v", response)
	}
	f.runtime.finishTurn(run, "one-3", "PROGRESS: checking")
	f.settleWakes()
	if got := f.nudges(run); got != 2 {
		t.Fatalf("nudges after follow-up = %d, want 2", got)
	}
	f.runtime.finishTurn(run, "one-4", "STOPPED-AGAIN")
	f.settleWakes()
	link, _ = f.service.GetThreadLink(f.ctx, one.ID)
	if link.ReportSeq != 2 || link.LastReportStatus != domain.ReportTurnEnded || f.nudges(run) != 2 {
		t.Fatalf("after ignored nudge = seq %d, status %s, nudges %d", link.ReportSeq, link.LastReportStatus, f.nudges(run))
	}
	if sent := f.leadMessages(lead.Intent.RunID); len(sent) != 3 || !strings.Contains(sent[2].Content, "STOPPED-AGAIN") {
		t.Fatalf("lead messages after ignored nudge = %d", len(sent))
	}
}
