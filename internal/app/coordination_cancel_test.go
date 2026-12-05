package app_test

import (
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
)

// A lead's own cancel closes the link without a new report, so the lead is
// not woken to hear about its own request.
func TestLeadCancelWritesNoReport(t *testing.T) {
	f := newCoordFixture(t)
	_, mailbox := f.spawnLead(t, domain.CoordinationPolicy{})
	link := f.finishedSubagent(t, mailbox, "probe")

	cancelled := tool(t, mailbox, coordproto.Request{Type: coordproto.KindCancel, Key: "cancel", Link: string(link.ID)})
	if !cancelled.OK || cancelled.Link.State != string(domain.LinkClosed) ||
		cancelled.Link.CloseReason != string(domain.LinkCancelled) {
		t.Fatalf("cancel = %+v", cancelled)
	}
	f.settleWakes()
	after, err := f.service.GetThreadLink(f.ctx, link.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.ReportSeq != link.ReportSeq || after.LastReportStatus != domain.ReportTurnEnded ||
		after.LastReportReason != "" {
		t.Fatalf("cancel wrote a report: before seq %d, after %#v", link.ReportSeq, after)
	}
	// A wait on the closed link returns at once rather than at its timeout.
	waited := tool(t, mailbox, coordproto.Request{
		Type: coordproto.KindWait, Links: []string{string(link.ID)}, TimeoutSeconds: 1,
	})
	if !waited.OK || waited.TimedOut {
		t.Fatalf("wait on cancelled link = %+v", waited)
	}
}

// A subagent the archive sweep stopped and deleted shows as such to the lead,
// and a later cancel from the lead still writes no report.
func TestArchivedSubagentShowsArchivedAndCancelsQuietly(t *testing.T) {
	f := newCoordFixture(t)
	_, mailbox := f.spawnLead(t, domain.CoordinationPolicy{})
	link := f.finishedSubagent(t, mailbox, "static")

	status := tool(t, mailbox, coordproto.Request{Type: coordproto.KindStatus, Link: string(link.ID)})
	if !status.OK || status.Link.Archived || status.Link.CapsuleRemoved {
		t.Fatalf("status before archive = %+v", status.Link)
	}
	// Status refreshes the diffstat; clear it so cleanup may delete.
	f.setLinkFilesChanged(t, link.ID, 0)

	// The first sweep archives and ends the session; the next deletes the
	// Capsule once nothing runs there.
	f.advance(61 * time.Minute)
	f.service.SweepArchivableSubagents(asSystem(f.ctx))
	f.advance(time.Minute)
	f.service.SweepArchivableSubagents(asSystem(f.ctx))
	if capsule, _ := f.service.GetCapsule(f.ctx, link.ChildCapsuleID); capsule.DesiredState != domain.IntentDeleted {
		t.Fatalf("archived subagent Capsule = %s/%s", capsule.State, capsule.DesiredState)
	}
	status = tool(t, mailbox, coordproto.Request{Type: coordproto.KindStatus, Link: string(link.ID)})
	if !status.OK || !status.Link.Archived || !status.Link.CapsuleRemoved ||
		status.Link.State != string(domain.LinkActive) {
		t.Fatalf("status after archive = %+v", status.Link)
	}
	archived, _ := f.service.GetThreadLink(f.ctx, link.ID)

	cancelled := tool(t, mailbox, coordproto.Request{Type: coordproto.KindCancel, Key: "cancel", Link: string(link.ID)})
	if !cancelled.OK || cancelled.Link.CloseReason != string(domain.LinkCancelled) {
		t.Fatalf("cancel = %+v", cancelled)
	}
	f.settleWakes()
	after, _ := f.service.GetThreadLink(f.ctx, link.ID)
	if after.ReportSeq != archived.ReportSeq || after.LastReportStatus != domain.ReportTurnEnded {
		t.Fatalf("cancel of archived subagent wrote a report: %#v", after)
	}
}
