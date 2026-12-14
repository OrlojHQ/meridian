package app

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
)

func headlineLinks(count, summaryBytes int) ([]domain.ThreadLink, func(domain.ThreadLink) coordproto.Report) {
	links := make([]domain.ThreadLink, count)
	for index := range links {
		links[index] = domain.ThreadLink{
			ID: domain.ThreadLinkID(fmt.Sprintf("link-%02d", index)), Name: fmt.Sprintf("sub-%02d", index),
			ReportSeq: 1, FilesChanged: 3, Insertions: 40, Deletions: 2,
		}
	}
	report := func(link domain.ThreadLink) coordproto.Report {
		return coordproto.Report{
			Link: string(link.ID), Name: link.Name, Seq: link.ReportSeq, Status: coordproto.ReportDone,
			Summary: "BEGIN-" + link.Name + " " + strings.Repeat("é", summaryBytes/2),
		}
	}
	return links, report
}

func TestWakeHeadlineCutsEachSummaryAt2KiB(t *testing.T) {
	links, report := headlineLinks(1, 10<<10)
	text, included, ids := wakeHeadlines(links, report)
	if len(ids) != 1 || included[links[0].ID] != 1 {
		t.Fatalf("included = %v", included)
	}
	if !strings.Contains(text, `--- subagent "sub-00" (link link-00), report 1: done ---`) ||
		!strings.Contains(text, "diffstat: 3 files changed, +40 -2") ||
		!strings.Contains(text, "[headline cut at 2 KiB; read the full report with result]") ||
		!strings.Contains(text, "untrusted output") {
		t.Fatalf("headline = %q", text)
	}
	if summary := strings.Count(text, "é") * len("é"); summary > coordinationHeadlineBytes {
		t.Fatalf("headline carries %d summary bytes", summary)
	}
	short, shortReport := headlineLinks(1, 100)
	text, _, _ = wakeHeadlines(short, shortReport)
	if strings.Contains(text, "headline cut") {
		t.Fatalf("short report marked cut: %q", text)
	}
}

func TestReportCompletenessAtHeadlineBoundary(t *testing.T) {
	links, _ := headlineLinks(1, 0)
	limit := strings.Repeat("a", coordinationHeadlineBytes)
	for _, test := range []struct {
		summary   string
		truncated bool
		complete  bool
	}{
		{limit, false, true},
		{limit[:len(limit)-1] + "é BLOCKER", false, false},
		{"already shortened", true, false},
	} {
		text, _, _ := wakeHeadlines(links, func(link domain.ThreadLink) coordproto.Report {
			return coordproto.Report{Summary: test.summary, Truncated: test.truncated, Seq: 1, Status: "done"}
		})
		if !utf8.ValidString(text) || strings.Contains(text, "BLOCKER") || !strings.Contains(text, "Use complete reports directly") ||
			strings.Contains(text, "[complete]") != test.complete || strings.Contains(text, "read the full report with result") == test.complete {
			t.Fatalf("incorrect completeness: %q", text)
		}
	}
}

func TestWakeQuietWindowAndDeadlineOnlyConsiderPendingSequences(t *testing.T) {
	now := time.Unix(100, 0)
	links, _ := headlineLinks(4, 0)
	links[0].LastReportStatus, links[0].ReportDeliveredSeq = domain.ReportBlocked, 1
	links[1].LastReportStatus, links[1].ReportHeadlinedSeq = domain.ReportFailed, 1
	links[2].LastReportAt, links[2].LastReportStatus = now, domain.ReportDone
	links[3].LastReportAt, links[3].LastReportStatus = now.Add(3*time.Second), domain.ReportTurnEnded
	if coordinationWakeDue(links[:2], now) || coordinationWakeDue(links, now.Add(6*time.Second)) ||
		!coordinationWakeDue(links, now.Add(7*time.Second)) {
		t.Fatal("wake should wait four seconds after the last pending completion")
	}
	links[3].LastReportAt = now.Add(9 * time.Second)
	if coordinationWakeDue(links, now.Add(9*time.Second)) || !coordinationWakeDue(links, now.Add(10*time.Second)) {
		t.Fatal("a newer completion must not postpone the oldest past ten seconds")
	}
	links[0].ReportSeq++
	links[0].LastReportAt = now
	if !coordinationWakeDue(links, now) {
		t.Fatal("a new blocked report must bypass the quiet window")
	}
}

func TestQuietFanOutNeverStarvesResultsOrDelaysBlockers(t *testing.T) {
	now := time.Unix(100, 0)
	pending := domain.ThreadLink{State: domain.LinkActive, ReportSeq: 1, LastReportStatus: domain.ReportDone, LastReportAt: now}
	working := domain.ThreadLink{State: domain.LinkActive}
	for _, links := range [][]domain.ThreadLink{{pending, working}, {working, pending}} {
		if coordinationWakeDue(links, now.Add(9*time.Second)) || !coordinationWakeDue(links, now.Add(10*time.Second)) {
			t.Fatal("a slow sibling must delay the batch only until the existing deadline")
		}
	}
	for _, sibling := range []domain.ThreadLink{
		{State: domain.LinkClosed}, {State: domain.LinkPendingApproval}, {State: domain.LinkActive, ArchivedAt: now},
		{State: domain.LinkActive, ReportSeq: 1, ReportHeadlinedSeq: 1},
	} {
		if !coordinationWakeDue([]domain.ThreadLink{pending, sibling}, now.Add(4*time.Second)) {
			t.Fatalf("unrelated link delayed result: %+v", sibling)
		}
	}
	for _, status := range []domain.ReportStatus{domain.ReportBlocked, domain.ReportFailed} {
		pending.LastReportStatus = status
		if !coordinationWakeDue([]domain.ThreadLink{working, pending}, now) {
			t.Fatalf("%s delayed by a sibling", status)
		}
	}
}

func TestUrgentThenOldestReportsFitFirst(t *testing.T) {
	links, report := headlineLinks(20, 4<<10)
	links[19].LastReportStatus = domain.ReportBlocked
	links[18].LastReportStatus = domain.ReportFailed
	for i := range links {
		links[i].LastReportAt = time.Unix(int64(20-i), 0)
	}
	links[19].LastReportAt = time.Unix(21, 0)
	links[18].LastReportAt = time.Unix(22, 0)
	_, _, ids := wakeHeadlines(links, report)
	if len(ids) < 3 || ids[0] != "link-19" || ids[1] != "link-18" || ids[2] != "link-17" {
		t.Fatalf("woke in order %v", ids)
	}
}

func TestWakeHeadlinesAreBoundedInCountAndBytes(t *testing.T) {
	// Short reports: the item cap binds.
	links, report := headlineLinks(20, 64)
	text, included, _ := wakeHeadlines(links, report)
	if len(included) != coordinationWakeItems {
		t.Fatalf("included %d headlines, want %d", len(included), coordinationWakeItems)
	}
	if !strings.Contains(text, "4 more new reports did not fit here") {
		t.Fatalf("overflow line missing: %q", text)
	}
	for _, link := range links[coordinationWakeItems:] {
		if _, ok := included[link.ID]; ok || strings.Contains(text, "BEGIN-"+link.Name) {
			t.Fatalf("headline past the item cap: %s", link.Name)
		}
	}

	// Long reports: the byte cap binds first.
	links, report = headlineLinks(12, 4<<10)
	text, included, _ = wakeHeadlines(links, report)
	if len(text) > coordinationWakeBytes || len(included) == 0 || len(included) >= len(links) {
		t.Fatalf("wake = %d bytes with %d of %d headlines", len(text), len(included), len(links))
	}
	if !strings.Contains(text, fmt.Sprintf("%d more new reports", len(links)-len(included))) {
		t.Fatalf("overflow line missing: %q", text[len(text)-300:])
	}
}

func TestWakeListsHeadlinedButUnreadReportsWithoutRepeatingThem(t *testing.T) {
	links, short := headlineLinks(4, 64)
	_, long := headlineLinks(4, 4<<10)
	report := func(link domain.ThreadLink) coordproto.Report {
		if link.Name == "sub-00" {
			return long(link)
		}
		return short(link)
	}
	links[0].ReportHeadlinedSeq = 1 // shown cut in an earlier wake, not read
	links[1].ReportDeliveredSeq = 1 // read with result
	links[3].ReportHeadlinedSeq = 1 // shown whole in an earlier wake
	text, included, _ := wakeHeadlines(links, report)
	if len(included) != 1 || included[links[2].ID] != 1 {
		t.Fatalf("included = %v", included)
	}
	if strings.Contains(text, "BEGIN-sub-00") || strings.Contains(text, "BEGIN-sub-01") ||
		strings.Contains(text, "BEGIN-sub-03") ||
		!strings.Contains(text, `Still unread from earlier wakes: "sub-00".`) {
		t.Fatalf("wake = %q", text)
	}
	if reportNeedsHeadline(links[0]) || reportNeedsHeadline(links[1]) || !reportNeedsHeadline(links[2]) {
		t.Fatal("reportNeedsHeadline disagrees with the headline and delivery marks")
	}
	links[0].ReportSeq = 2 // a new report on a headlined link is new again
	if !reportNeedsHeadline(links[0]) {
		t.Fatal("a later report on a headlined link needs a headline")
	}
}
