package app

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

// sessionStateKinds are the adapter reports whose latest copy describes the
// live session rather than a point in the conversation: the composer's model
// and effort picker and its slash commands are derived from them. A harness
// reports each once when its session starts and again only when it changes,
// so in a long session the report falls out of a bounded tail replay while it
// still holds. sessionStateKinds lists them in the order they are pinned.
var sessionStateKinds = []adapterproto.Kind{adapterproto.KindModels, adapterproto.KindCommands}

// sessionStateScanLimit bounds how many messages before a tail window a read
// decrypts to find a session-state report the daemon has not seen since it
// started. A report older than that is treated as absent.
const sessionStateScanLimit = 4096

// sessionStateScanPage is how many messages each step of that scan reads.
const sessionStateScanPage = 256

// sessionStateIndex records where each Thread's latest session-state
// reports are in its transcript. Like the models summary it lives only in
// memory and is guarded by modelsMu.
type sessionStateIndex map[domain.ThreadID]map[adapterproto.Kind]sessionStateMessage

// sessionStateMessage records where the latest report of one kind is. A
// sequence of zero with known set means the Thread has none.
type sessionStateMessage struct {
	sequence int64
	known    bool
}

// noteSessionStateMessages records the message sequence of each
// session-state report a sync persisted. Messages are append-only, so the
// latest one wins.
func (s *Service) noteSessionStateMessages(id domain.ThreadID, deltas []attentionDelta) {
	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	for _, delta := range deltas {
		event := delta.payload.Event
		if event == nil || !slices.Contains(sessionStateKinds, event.Type) {
			continue
		}
		s.rememberSessionStateLocked(id, event.Type, delta.message.Sequence)
	}
}

func (s *Service) rememberSessionStateLocked(id domain.ThreadID, kind adapterproto.Kind, sequence int64) {
	if s.sessionState == nil {
		s.sessionState = make(sessionStateIndex)
	}
	byKind := s.sessionState[id]
	if byKind == nil {
		byKind = make(map[adapterproto.Kind]sessionStateMessage)
		s.sessionState[id] = byKind
	}
	if current := byKind[kind]; current.known && current.sequence > sequence {
		return
	}
	byKind[kind] = sessionStateMessage{sequence: sequence, known: true}
}

func (s *Service) sessionStateMessage(id domain.ThreadID, kind adapterproto.Kind) sessionStateMessage {
	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	return s.sessionState[id][kind]
}

// pinSessionState puts the latest session-state reports in front of a tail
// page that starts after them, so a client that renders only that page still
// has the model, effort, and commands the session is running. The pinned
// blocks keep their own sequences; NextCursor and More are unchanged.
func (s *Service) pinSessionState(
	ctx context.Context, thread domain.Thread, page ThreadBlockPage,
) (ThreadBlockPage, error) {
	if !page.More || len(page.Items) == 0 {
		return page, nil
	}
	first := page.Items[0].MessageSequence
	var missing []adapterproto.Kind
	for _, kind := range sessionStateKinds {
		if !slices.ContainsFunc(page.Items, func(block ThreadBlockView) bool {
			return block.Event != nil && block.Event.Type == kind
		}) {
			missing = append(missing, kind)
		}
	}
	if len(missing) == 0 {
		return page, nil
	}
	dek, err := s.unwrapThread(thread)
	if err != nil {
		return ThreadBlockPage{}, err
	}
	defer wipe(dek)
	var pinned []ThreadBlockView
	for _, kind := range missing {
		block, ok, err := s.latestSessionStateBlock(ctx, thread, dek, kind, first)
		if err != nil {
			return ThreadBlockPage{}, err
		}
		if ok {
			pinned = append(pinned, block)
		}
	}
	if len(pinned) == 0 {
		return page, nil
	}
	slices.SortFunc(pinned, func(left, right ThreadBlockView) int {
		return cmp.Or(
			cmp.Compare(left.MessageSequence, right.MessageSequence),
			cmp.Compare(left.Sequence, right.Sequence),
		)
	})
	page.Items = append(pinned, page.Items...)
	return page, nil
}

// latestSessionStateBlock finds the latest report of kind in a message before
// sequence before. It reads the one message the daemon recorded, or, after a
// daemon restart, scans back at most sessionStateScanLimit messages and
// records what it found.
func (s *Service) latestSessionStateBlock(
	ctx context.Context, thread domain.Thread, dek []byte, kind adapterproto.Kind, before int64,
) (ThreadBlockView, bool, error) {
	if known := s.sessionStateMessage(thread.ID, kind); known.known {
		if known.sequence == 0 || known.sequence >= before {
			return ThreadBlockView{}, false, nil
		}
		messages, err := s.threadMessagesBetween(ctx, thread.ID, known.sequence-1, 1)
		if err != nil {
			return ThreadBlockView{}, false, err
		}
		block, ok, err := lastSessionStateBlock(dek, messages, kind)
		if err != nil || ok {
			return block, ok, err
		}
	}
	floor := max(before-1-sessionStateScanLimit, 0)
	for end := before - 1; end > floor; {
		start := max(end-sessionStateScanPage, floor)
		messages, err := s.threadMessagesBetween(ctx, thread.ID, start, int(end-start))
		if err != nil {
			return ThreadBlockView{}, false, err
		}
		block, ok, err := lastSessionStateBlock(dek, messages, kind)
		if err != nil {
			return ThreadBlockView{}, false, err
		}
		if ok {
			s.modelsMu.Lock()
			s.rememberSessionStateLocked(thread.ID, kind, block.MessageSequence)
			s.modelsMu.Unlock()
			return block, true, nil
		}
		end = start
	}
	s.modelsMu.Lock()
	if current := s.sessionState[thread.ID][kind]; !current.known {
		s.rememberSessionStateLocked(thread.ID, kind, 0)
	}
	s.modelsMu.Unlock()
	return ThreadBlockView{}, false, nil
}

// threadMessagesBetween lists up to limit messages with sequences after after.
func (s *Service) threadMessagesBetween(
	ctx context.Context, id domain.ThreadID, after int64, limit int,
) ([]domain.ThreadMessage, error) {
	var messages []domain.ThreadMessage
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		messages, _, err = reader.ListThreadMessages(ctx, id, after, limit)
		return err
	})
	return messages, err
}

// lastSessionStateBlock decrypts messages and returns the last block that
// reports kind.
func lastSessionStateBlock(
	dek []byte, messages []domain.ThreadMessage, kind adapterproto.Kind,
) (ThreadBlockView, bool, error) {
	var found ThreadBlockView
	ok := false
	for _, message := range messages {
		plaintext, err := transcripts.DecryptMessage(dek, message)
		if err != nil {
			return ThreadBlockView{}, false, err
		}
		for index, raw := range plaintext {
			var payload persistedThreadBlock
			if err := json.Unmarshal(raw, &payload); err != nil {
				transcripts.ZeroPlaintextBlocks(plaintext)
				return ThreadBlockView{}, false, domain.ErrTranscriptCorrupt
			}
			if payload.Event == nil || payload.Event.Type != kind {
				continue
			}
			found, ok = threadBlockView(message, index, payload), true
		}
		transcripts.ZeroPlaintextBlocks(plaintext)
	}
	return found, ok, nil
}
