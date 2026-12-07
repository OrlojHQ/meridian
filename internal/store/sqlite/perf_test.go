package sqlite

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

func TestBatchedThreadMessagesTailGetAndStatusDesc(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	projectID := domain.ProjectID("proj-perf")
	capsuleID := domain.CapsuleID("cap-perf")
	threadID := domain.ThreadID("thr-perf")

	key, err := transcripts.NewInstallationKey("perf-key", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	dek, err := key.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := key.WrapDEK(threadID, dek)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProject(ctx, domain.Project{
			ID: projectID, Name: "perf", OwnerUserID: domain.BootstrapOwnerID,
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		if err := tx.InsertCapsule(ctx, domain.Capsule{
			ID: capsuleID, ProjectID: projectID, Name: "c1",
			State: domain.CapsuleReady, DesiredState: domain.IntentReady,
			LastActivityAt: now, CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		if err := tx.InsertThread(ctx, domain.Thread{
			ID: threadID, CapsuleID: capsuleID, State: domain.ThreadActive,
			AdapterID: "mock", KEKID: key.ID, KEKVersion: key.Version,
			EnvelopeVersion: transcripts.EnvelopeVersion, WrappedDEK: wrapped,
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		for seq := int64(1); seq <= 25; seq++ {
			role := domain.ThreadRoleAssistant
			kind := domain.ThreadMessageResponse
			if seq%5 == 0 {
				role = domain.ThreadRoleSystem
				kind = domain.ThreadMessageStatus
			}
			msg, err := transcripts.EncryptMessage(dek, transcripts.MessageInput{
				ID: domain.ThreadMessageID(fmt.Sprintf("msg-%d", seq)), ThreadID: threadID,
				Sequence: seq, Role: role, Kind: kind, CreatedAt: now.Add(time.Duration(seq) * time.Second),
				Blocks: []transcripts.PlaintextBlock{{
					ID:      domain.ThreadBlockID(fmt.Sprintf("blk-%d", seq)),
					Kind:    domain.ThreadBlockText,
					Content: []byte(fmt.Sprintf(`{"content":"message-%d"}`, seq)),
				}},
			})
			if err != nil {
				return err
			}
			if err := tx.AppendThreadMessage(ctx, msg); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.View(ctx, func(reader ports.Reader) error {
		// 1. Batched ListThreadMessages preserves order and blocks.
		page, more, err := reader.ListThreadMessages(ctx, threadID, 5, 10)
		if err != nil {
			return err
		}
		if !more || len(page) != 10 || page[0].Sequence != 6 || page[9].Sequence != 15 {
			t.Fatalf("ListThreadMessages(5, 10) = len %d, more=%v", len(page), more)
		}
		for _, m := range page {
			if len(m.Blocks) != 1 || m.Blocks[0].MessageID != m.ID {
				t.Fatalf("message %s missing batched blocks: %#v", m.ID, m.Blocks)
			}
		}

		// 2. ListThreadMessagesTail returns last N in ascending order.
		tail, tailMore, err := reader.ListThreadMessagesTail(ctx, threadID, 5)
		if err != nil {
			return err
		}
		if !tailMore || len(tail) != 5 || tail[0].Sequence != 21 || tail[4].Sequence != 25 {
			t.Fatalf("ListThreadMessagesTail(5) = len %d, more=%v, first=%d, last=%d",
				len(tail), tailMore, tail[0].Sequence, tail[len(tail)-1].Sequence)
		}

		// 3. GetThreadMessage O(1) lookup.
		got, err := reader.GetThreadMessage(ctx, threadID, "msg-17")
		if err != nil {
			return err
		}
		if got.Sequence != 17 || len(got.Blocks) != 1 {
			t.Fatalf("GetThreadMessage(msg-17) = %#v", got)
		}

		// 4. ListThreadStatusMessagesDesc scans system/status messages backwards.
		statuses, statusMore, err := reader.ListThreadStatusMessagesDesc(ctx, threadID, 0, 2)
		if err != nil {
			return err
		}
		if !statusMore || len(statuses) != 2 || statuses[0].Sequence != 25 || statuses[1].Sequence != 20 {
			t.Fatalf("ListThreadStatusMessagesDesc = len %d, more=%v, seqs=%v",
				len(statuses), statusMore, []int64{statuses[0].Sequence, statuses[1].Sequence})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
