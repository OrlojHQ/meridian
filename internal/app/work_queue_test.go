package app_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

func setupWorkQueueFixture(t *testing.T) (*coordFixture, string) {
	t.Helper()
	f := newCoordFixture(t)
	secretKey, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "secret.key"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(secretKey.Zero)
	f.service.ConfigureSecrets(secretKey)
	return f, f.store.Path()
}

func TestWorkQueueEncryptedPromptAndOperatorCRUD(t *testing.T) {
	f, dbPath := setupWorkQueueFixture(t)
	lead, _ := f.spawnLead(t, domain.CoordinationPolicy{UnattendedLimit: time.Hour})
	threadID := lead.Intent.ThreadID

	// Default empty queue view before any row exists.
	initial, err := f.service.GetWorkQueue(f.ctx, threadID)
	if err != nil {
		t.Fatalf("GetWorkQueue = %v", err)
	}
	if initial.MaxConcurrent != 1 || initial.FailurePauseThreshold != 2 || len(initial.Items) != 0 {
		t.Fatalf("initial queue = %+v", initial)
	}

	secretPrompt := "UNIQUE-ENCRYPTED-QUEUE-PROMPT-987654321"
	item1, err := f.service.AddWorkQueueItem(f.ctx, threadID, app.WorkQueueItemInput{
		Title:    "First PR: schema",
		Prompt:   secretPrompt,
		IssueRef: "#316",
	}, "add-1")
	if err != nil {
		t.Fatalf("AddWorkQueueItem 1 = %v", err)
	}
	if item1.State != string(domain.WorkQueueItemQueued) || item1.CreatedBy != string(domain.WorkQueueCreatorOperator) {
		t.Fatalf("item1 = %+v", item1)
	}

	// Verify the prompt is not stored in plaintext in SQLite.
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(secretPrompt)) {
		t.Fatal("work queue prompt plaintext leaked into sqlite database file")
	}

	item2, err := f.service.AddWorkQueueItem(f.ctx, threadID, app.WorkQueueItemInput{
		Title:       "Second PR: API",
		Prompt:      "Wire API endpoints",
		AfterItemID: domain.WorkQueueItemID(item1.ID),
	}, "add-2")
	if err != nil {
		t.Fatalf("AddWorkQueueItem 2 = %v", err)
	}

	// Cycle rejection: item1 cannot depend on item2.
	afterItem2 := domain.WorkQueueItemID(item2.ID)
	if _, err := f.service.UpdateWorkQueueItem(f.ctx, threadID, domain.WorkQueueItemID(item1.ID), app.WorkQueueItemUpdateInput{
		AfterItemID:             &afterItem2,
		ExpectedResourceVersion: item1.ResourceVersion,
	}, "cycle-1"); err == nil {
		t.Fatal("expected cycle error when making item1 depend on item2")
	}

	// Reorder swaps positions.
	queue, err := f.service.GetWorkQueue(f.ctx, threadID)
	if err != nil {
		t.Fatal(err)
	}
	reordered, err := f.service.ReorderWorkQueue(f.ctx, threadID, app.WorkQueueReorderInput{
		ItemIDs:                 []domain.WorkQueueItemID{domain.WorkQueueItemID(item2.ID), domain.WorkQueueItemID(item1.ID)},
		ExpectedResourceVersion: queue.ResourceVersion,
	}, "reorder-1")
	if err != nil {
		t.Fatalf("ReorderWorkQueue = %v", err)
	}
	if reordered.Items[0].ID != item2.ID || reordered.Items[1].ID != item1.ID {
		t.Fatalf("reordered items = %+v", reordered.Items)
	}

	// Skip and retry item2.
	skipped := domain.WorkQueueItemSkipped
	updated2, err := f.service.UpdateWorkQueueItem(f.ctx, threadID, domain.WorkQueueItemID(item2.ID), app.WorkQueueItemUpdateInput{
		State:                   &skipped,
		ExpectedResourceVersion: reordered.Items[0].ResourceVersion,
	}, "skip-2")
	if err != nil || updated2.State != string(domain.WorkQueueItemSkipped) {
		t.Fatalf("skip = %+v, %v", updated2, err)
	}
	queued := domain.WorkQueueItemQueued
	retried2, err := f.service.UpdateWorkQueueItem(f.ctx, threadID, domain.WorkQueueItemID(item2.ID), app.WorkQueueItemUpdateInput{
		State:                   &queued,
		ExpectedResourceVersion: updated2.ResourceVersion,
	}, "retry-2")
	if err != nil || retried2.State != string(domain.WorkQueueItemQueued) {
		t.Fatalf("retry = %+v, %v", retried2, err)
	}
}

func TestWorkQueueLeadChatAddAndMergeDrivenAdvancement(t *testing.T) {
	f, _ := setupWorkQueueFixture(t)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{UnattendedLimit: time.Hour})
	threadID := lead.Intent.ThreadID
	createdGrant := f.leadGrant(t, lead)

	// Lead adds two chained tasks via meridian_queue_add without refreshing lastOperatorAt.
	f.advance(2 * time.Minute)
	add1 := tool(t, mailbox, coordproto.Request{
		Type:   coordproto.KindQueueAdd,
		Key:    "q-add-1",
		Title:  "PR 1: core store",
		Prompt: "Implement store layer and tests",
	})
	if !add1.OK || add1.QueueItem == nil {
		t.Fatalf("queue-add 1 = %+v", add1)
	}
	add2 := tool(t, mailbox, coordproto.Request{
		Type:        coordproto.KindQueueAdd,
		Key:         "q-add-2",
		Title:       "PR 2: HTTP handlers",
		Prompt:      "Implement HTTP handlers on top of store",
		AfterItemID: add1.QueueItem.ID,
	})
	if !add2.OK || add2.QueueItem == nil {
		t.Fatalf("queue-add 2 = %+v", add2)
	}

	// Lead can inspect queue via meridian_queue_list.
	listed := tool(t, mailbox, coordproto.Request{Type: coordproto.KindQueueList})
	if !listed.OK || listed.Queue == nil || len(listed.Queue.Items) != 2 {
		t.Fatalf("queue-list = %+v", listed)
	}
	if grant := f.leadGrant(t, lead); !grant.LastOperatorAt.Equal(createdGrant.LastOperatorAt) {
		t.Fatalf("lead queue-add refreshed lastOperatorAt: %s -> %s", createdGrant.LastOperatorAt, grant.LastOperatorAt)
	}

	// Lead finishes its initial turn so CoordinationTick dispatches Item 1.
	f.runtime.finishTurn(lead.Intent.RunID, "lead-init", "ready")
	f.service.CoordinationTick(asSystem(f.ctx))
	queue, err := f.service.GetWorkQueue(f.ctx, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if queue.Items[0].State != string(domain.WorkQueueItemInProgress) {
		t.Fatalf("item 1 state after dispatch = %s, want in_progress", queue.Items[0].State)
	}
	if queue.Items[1].State != string(domain.WorkQueueItemQueued) {
		t.Fatalf("item 2 should remain queued, got %s", queue.Items[1].State)
	}
	if grant := f.leadGrant(t, lead); !grant.LastOperatorAt.Equal(createdGrant.LastOperatorAt) {
		t.Fatalf("queue dispatch refreshed lastOperatorAt")
	}

	// Lead finishes its wake turn and spawns a subagent bound to Item 1.
	blocks, err := f.service.ThreadBlocks(f.ctx, threadID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	foundWake := false
	for _, block := range blocks.Items {
		if block.Origin != nil && block.Origin.Kind == app.OriginFromQueue && strings.Contains(block.Content, add1.QueueItem.ID) {
			foundWake = true
		}
	}
	if !foundWake {
		t.Fatal("expected from_queue wake block naming item 1 ID")
	}
	spawnResp := tool(t, mailbox, coordproto.Request{
		Type:      coordproto.KindSpawn,
		Key:       "spawn-q1",
		Name:      "pr-one",
		Harness:   "mock",
		Prompt:    "Implement store layer",
		QueueItem: add1.QueueItem.ID,
	})
	if !spawnResp.OK || spawnResp.Link == nil {
		t.Fatalf("spawn bound to queue item = %+v", spawnResp)
	}
	subLink, err := f.service.GetThreadLink(f.ctx, domain.ThreadLinkID(spawnResp.Link.ID))
	if err != nil {
		t.Fatal(err)
	}

	// Recording an open PR moves Item 1 to pr_open; Item 2 stays blocked.
	if err := f.service.RecordRemoteCI(asSystem(f.ctx), app.RemoteCIOrigin{
		CapsuleID:  subLink.ChildCapsuleID,
		Owner:      "orloj",
		Repository: "meridian",
		Number:     42,
		URL:        "https://github.com/orloj/meridian/pull/42",
		PullState:  domain.PullRequestOpen,
		Head:       "1111111111111111111111111111111111111111",
	}); err != nil {
		t.Fatalf("RecordRemoteCI open = %v", err)
	}
	queue, err = f.service.GetWorkQueue(f.ctx, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if queue.Items[0].State != string(domain.WorkQueueItemPROpen) || queue.Items[0].PullNumber != 42 {
		t.Fatalf("item 1 after open PR = %+v", queue.Items[0])
	}
	if queue.Items[1].State != string(domain.WorkQueueItemQueued) {
		t.Fatalf("item 2 should stay queued while item 1 PR is open, got %s", queue.Items[1].State)
	}

	// Ensure lead is idle before PR #42 merges.
	f.runtime.finishTurn(lead.Intent.RunID, "lead-after-spawn", "spawned")

	// Recording merged PR #42 marks Item 1 done and immediately dispatches Item 2!
	if err := f.service.RecordRemoteCI(asSystem(f.ctx), app.RemoteCIOrigin{
		CapsuleID:  subLink.ChildCapsuleID,
		Owner:      "orloj",
		Repository: "meridian",
		Number:     42,
		URL:        "https://github.com/orloj/meridian/pull/42",
		PullState:  domain.PullRequestMerged,
		Head:       "2222222222222222222222222222222222222222",
	}); err != nil {
		t.Fatalf("RecordRemoteCI merged = %v", err)
	}
	queue, err = f.service.GetWorkQueue(f.ctx, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if queue.Items[0].State != string(domain.WorkQueueItemDone) {
		t.Fatalf("item 1 after merge = %s, want done", queue.Items[0].State)
	}
	if queue.Items[1].State != string(domain.WorkQueueItemInProgress) {
		t.Fatalf("item 2 after merge = %s, want in_progress", queue.Items[1].State)
	}
}

func TestWorkQueueFailurePauseThresholdAndUnattendedLimit(t *testing.T) {
	f, _ := setupWorkQueueFixture(t)
	lead, mailbox := f.spawnLead(t, domain.CoordinationPolicy{UnattendedLimit: 10 * time.Minute})
	threadID := lead.Intent.ThreadID

	// Configure failurePauseThreshold = 1 so a single closed PR pauses the queue.
	threshold := 1
	q, err := f.service.UpdateWorkQueue(f.ctx, threadID, app.WorkQueueUpdateInput{
		FailurePauseThreshold: &threshold,
	}, "set-threshold")
	if err != nil {
		t.Fatalf("UpdateWorkQueue = %v", err)
	}
	item1, err := f.service.AddWorkQueueItem(f.ctx, threadID, app.WorkQueueItemInput{
		Title:  "Failing task",
		Prompt: "Will close without merge",
	}, "fail-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.AddWorkQueueItem(f.ctx, threadID, app.WorkQueueItemInput{
		Title:  "Blocked by pause",
		Prompt: "Should not dispatch while paused",
	}, "fail-2"); err != nil {
		t.Fatal(err)
	}

	f.runtime.finishTurn(lead.Intent.RunID, "lead-init", "ready")
	f.service.CoordinationTick(asSystem(f.ctx))
	spawnResp := tool(t, mailbox, coordproto.Request{
		Type:    coordproto.KindSpawn,
		Key:     "spawn-fail",
		Name:    "failing-pr",
		Harness: "mock",
		Prompt:  "Try task",
	})
	if !spawnResp.OK || spawnResp.Link == nil {
		t.Fatalf("auto-bound spawn = %+v", spawnResp)
	}
	subLink, err := f.service.GetThreadLink(f.ctx, domain.ThreadLinkID(spawnResp.Link.ID))
	if err != nil {
		t.Fatal(err)
	}
	// Closing PR without merge marks item failed and auto-pauses the queue.
	if err := f.service.RecordRemoteCI(asSystem(f.ctx), app.RemoteCIOrigin{
		CapsuleID:  subLink.ChildCapsuleID,
		Owner:      "orloj",
		Repository: "meridian",
		Number:     77,
		URL:        "https://github.com/orloj/meridian/pull/77",
		PullState:  domain.PullRequestClosed,
		Head:       "3333333333333333333333333333333333333333",
	}); err != nil {
		t.Fatal(err)
	}
	q, err = f.service.GetWorkQueue(f.ctx, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Paused || q.PauseReason != string(domain.WorkQueuePauseFailureThreshold) || q.ConsecutiveFailures != 1 {
		t.Fatalf("queue after failure threshold = %+v", q)
	}
	if q.Items[0].ID != item1.ID || q.Items[0].State != string(domain.WorkQueueItemFailed) {
		t.Fatalf("item 0 = %+v", q.Items[0])
	}

	// Board surfaces the paused lead in Needs you.
	board, err := f.service.Board(f.ctx, app.BoardQuery{ProjectID: lead.Intent.ProjectID})
	if err != nil {
		t.Fatal(err)
	}
	foundNeedsYou := false
	for _, row := range board.Items {
		if row.Capsule.ID == lead.Intent.CapsuleID && row.Status == app.BoardNeedsYou && row.NeedsYou == app.BoardAttentionQueuePaused {
			foundNeedsYou = true
		}
	}
	if !foundNeedsYou {
		t.Fatalf("expected lead in BoardNeedsYou with queue_paused, got %+v", board.Items)
	}

	// Resume queue, then lapse grant past unattendedLimit: item 2 must NOT dispatch.
	f.runtime.finishTurn(lead.Intent.RunID, "lead-after-fail", "noted")
	pausedFalse := false
	q, err = f.service.UpdateWorkQueue(f.ctx, threadID, app.WorkQueueUpdateInput{
		Paused:                  &pausedFalse,
		ExpectedResourceVersion: q.ResourceVersion,
	}, "resume-1")
	if err != nil || q.Paused || q.ConsecutiveFailures != 0 {
		t.Fatalf("resume = %+v, %v", q, err)
	}
	f.advance(15 * time.Minute)
	f.service.CoordinationTick(asSystem(f.ctx))
	q, err = f.service.GetWorkQueue(f.ctx, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if q.Items[1].State != string(domain.WorkQueueItemQueued) {
		t.Fatalf("item 2 dispatched after unattendedLimit lapsed: %s", q.Items[1].State)
	}
}
