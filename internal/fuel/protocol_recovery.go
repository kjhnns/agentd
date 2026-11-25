package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

// Recover reads a durable outcome without dispatching or repeating domain writes.
// Call only after the prior owner and its in-flight commits have stopped. A live
// accepted retry uses Execute, which returns pending without failing the owner.
// An absent turn can be admitted by Execute. Committed receipts need projection;
// export obligations remain owned by the existing local exporter.
func (e *ProtocolExecutor) Recover(ctx context.Context, id string) (ProtocolResult, error) {
	var result ProtocolResult
	err := e.guarded(ctx, func() error {
		t, err := e.Store.GetTurn(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return sql.ErrNoRows
		}
		if err != nil {
			return err
		}
		if t.State == sqlstore.TurnAccepted {
			raw, _ := json.Marshal(ProtocolFailure{Code: "interrupted"})
			t, err = e.Store.FailTurn(ctx, id, e.Service.o.Now(), raw)
			if err != nil {
				return err
			}
		}
		result, err = protocolStoredResult(t, true)
		return err
	})
	if err == nil && result.Receipt != nil {
		err = e.repairLegacyProtocolReply(ctx, result)
	}
	return result, err
}

// Project publishes only this transaction's events under the legacy writer locks.
// A failed publication remains in PendingTurnProjections. Retrying is safe.
func (e *ProtocolExecutor) Project(ctx context.Context, id string, events []sqlstore.LocalEvent, at time.Time) error {
	return e.guarded(ctx, func() error {
		s := e.Service
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		unlock := e.lockProtocolMemory()
		defer unlock()
		turn, err := e.Store.GetTurn(ctx, id)
		if err != nil {
			return err
		}
		if turn.Receipt == nil {
			return errors.New("protocol: projection requires a receipt")
		}
		if turn.Receipt.ProjectedAt != nil {
			return nil
		}
		// Allocate feed identities while admission cannot allocate the same sequence.
		prepared := append([]sqlstore.LocalEvent(nil), events...)
		seq := int64(0)
		if n := len(s.feed.items); n > 0 {
			seq = s.feed.items[n-1].Seq
		}
		for i := range prepared {
			if prepared[i].Stream != "feed" {
				continue
			}
			var f FeedItem
			if err := json.Unmarshal(prepared[i].Data, &f); err != nil {
				return err
			}
			existing := false
			for _, old := range s.feed.items {
				if f.Key != "" && old.Key == f.Key {
					f.Seq, f.ID, f.At = old.Seq, old.ID, old.At
					existing = true
					break
				}
			}
			if !existing {
				seq++
				f.Seq, f.ID = seq, fmt.Sprintf("f%d", seq)
			}
			prepared[i].Data, err = json.Marshal(f)
			if err != nil {
				return err
			}
		}
		// Decode before committing so malformed envelopes cannot strand publication.
		for _, event := range prepared {
			if err := protocolCheckMemoryEvent(event); err != nil {
				return err
			}
		}
		if err := e.Store.CompleteTurnProjection(ctx, id, prepared, at); err != nil {
			// Reconcile a lost commit acknowledgement while writers remain excluded.
			stored, readErr := e.Store.GetTurn(context.WithoutCancel(ctx), id)
			if readErr != nil || stored.Receipt == nil || stored.Receipt.ProjectedAt == nil {
				return errors.Join(err, readErr)
			}
		}
		for _, event := range prepared {
			e.publishProtocolEvent(event)
		}
		return nil
	})
}

// The order matches domain writers, which take stateMu before projection locks.
func (e *ProtocolExecutor) lockProtocolMemory() func() {
	s := e.Service
	s.journal.mu.Lock()
	s.feed.mu.Lock()
	s.idem.mu.Lock()
	return func() {
		s.idem.mu.Unlock()
		s.feed.mu.Unlock()
		s.journal.mu.Unlock()
	}
}

func protocolCheckMemoryEvent(event sqlstore.LocalEvent) error {
	switch event.Stream {
	case "journal":
		var r journalRec
		return json.Unmarshal(event.Data, &r)
	case "feed":
		var r FeedItem
		return json.Unmarshal(event.Data, &r)
	case "idem":
		var r idemRec
		return json.Unmarshal(event.Data, &r)
	default:
		return errors.New("protocol: unsupported projection stream")
	}
}

// Call with all projection locks held and only for decoded, committed events.
func (e *ProtocolExecutor) publishProtocolEvent(event sqlstore.LocalEvent) {
	s := e.Service
	switch event.Stream {
	case "journal":
		var r journalRec
		_ = json.Unmarshal(event.Data, &r)
		s.journal.apply(r)
	case "idem":
		var r idemRec
		_ = json.Unmarshal(event.Data, &r)
		s.idem.recs[r.ClientID] = &r
		entry := s.journal.entries[r.EntryID]
		if entry != nil && entry.Chat == protocolChat && len(r.Response) > 0 {
			var reply LogResponse
			if json.Unmarshal(r.Response, &reply) == nil && reply.EntryID == entry.ID {
				for i := range s.feed.items {
					if s.feed.items[i].Key == "r:"+entry.ID {
						s.feed.items[i].Blocks = reply.Blocks
						s.feed.items[i].Text = nil
						s.feed.items[i].ShowItems = len(reply.Items) > 0
					}
				}
			}
		}
	case "feed":
		var f FeedItem
		_ = json.Unmarshal(event.Data, &f)
		for i, old := range s.feed.items {
			if f.Key != "" && old.Key == f.Key {
				// Only protocol receipts may repair a legacy-finalized reply.
				if f.EntryID != nil && f.Key == "r:"+*f.EntryID {
					if entry := s.journal.entries[*f.EntryID]; entry != nil && entry.Chat == protocolChat {
						s.feed.items[i] = f
					}
				}
				return
			}
		}
		s.feed.items = append(s.feed.items, f)
		s.feed.index(f)
	}
}

// RebuildProtocolMemory restores all three projections before serving requests.
// Locks cover both the snapshot read and publication, including live admission.
func (e *ProtocolExecutor) RebuildProtocolMemory(ctx context.Context) error {
	s := e.Service
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	unlock := e.lockProtocolMemory()
	events := []sqlstore.LocalEvent{}
	for _, stream := range []string{"journal", "feed", "idem"} {
		raws, err := s.local.db.LocalEvents(ctx, stream)
		if err != nil {
			unlock()
			return err
		}
		for _, raw := range raws {
			event := sqlstore.LocalEvent{Stream: stream, Data: raw}
			if err := protocolCheckMemoryEvent(event); err != nil {
				unlock()
				return err
			}
			events = append(events, event)
		}
	}
	js := newJournalState()
	s.journal.entries, s.journal.items, s.journal.ops = js.entries, js.items, js.ops
	s.journal.itemOps, s.journal.fractions, s.journal.spreads = js.itemOps, js.fractions, js.spreads
	s.journal.doneByDay, s.journal.idents, s.journal.pairUndo = js.doneByDay, js.idents, js.pairUndo
	s.feed.items, s.feed.keys = []FeedItem{}, map[string]bool{}
	s.idem.recs = map[string]*idemRec{}
	for _, event := range events {
		e.publishProtocolEvent(event)
	}
	unlock()
	return s.cache.refreshLocalLocked(ctx, s.today())
}

// Repair a legacy finalization from the receipt before completing projection.
// The final idem response repairs the feed view without rewriting old events.
func (e *ProtocolExecutor) repairLegacyProtocolReply(ctx context.Context, result ProtocolResult) error {
	s := e.Service
	r := result.Receipt
	old, ok := s.idem.Get(r.Entry.ClientID)
	identity := idemRec{Kind: "log", Hash: r.Entry.ReqHash, EntryID: r.Entry.ID}
	if !ok || len(old.Response) == 0 || !sameRequest(old, identity) {
		return nil
	}
	t, err := e.Store.GetTurn(ctx, result.TurnID)
	if err != nil || t.Receipt.ProjectedAt != nil {
		return err
	}
	s.stateMu.RLock()
	snap, err := s.snapshotFor(r.Entry.Date)
	var rendered ProtocolRenderedReply
	if err == nil {
		rendered, err = RenderProtocolReply(*r, ProtocolReplySnapshot{Snapshot: snap, Items: s.itemStates(r.Entry)})
	}
	s.stateMu.RUnlock()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(rendered.Log)
	if err != nil {
		return err
	}
	old.Response, old.Status = raw, 200
	idem, _ := json.Marshal(old)
	f := FeedItem{Role: "fuel", At: r.Entry.CreatedAt, EntryID: &r.Entry.ID, Key: "r:" + r.Entry.ID, PhotoIDs: []string{}, Blocks: rendered.Log.Blocks, ShowItems: len(r.Entry.ItemIDs) > 0}
	feed, _ := json.Marshal(f)
	entry := r.Entry
	entry.Chat = protocolChat
	if entry.Intent == "correct" {
		entry.FixLines = []FixLine{{Text: protocolConfirmation(*r)}}
	}
	journal, _ := json.Marshal(journalRec{T: "txn", At: s.o.Now(), Entry: &entry})
	events := []sqlstore.LocalEvent{{Stream: "journal", Data: journal}}
	if !s.feed.HasKey(f.Key) {
		events = append(events, sqlstore.LocalEvent{Stream: "feed", Data: feed})
	}
	events = append(events, sqlstore.LocalEvent{Stream: "idem", Data: idem})
	return e.Project(ctx, result.TurnID, events, s.o.Now())
}
