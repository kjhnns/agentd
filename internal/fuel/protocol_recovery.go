package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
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
	if err == nil && result.Receipt != nil && result.Receipt.Goals == nil {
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
		if entry != nil && entry.Chat == protocolChat && r.Kind == "log" &&
			r.ClientID == entry.ClientID && r.Hash == entry.ReqHash && len(r.Response) > 0 {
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
	if err := e.guarded(ctx, s.sweepProtocolSnapshots); err != nil {
		return err
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	unlock := e.lockProtocolMemory()
	events := []sqlstore.LocalEvent{}
	reverted, err := e.protocolRevertedReceipts(ctx)
	if err != nil {
		unlock()
		return err
	}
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
	s.feed.revertedTurns = map[string]bool{}
	s.idem.recs = map[string]*idemRec{}
	for _, event := range events {
		e.publishProtocolEvent(event)
	}
	for _, receipt := range reverted {
		protocolRevertJournal(s.journal, receipt)
		s.feed.revertedTurns[receipt.TurnID] = true
	}
	unlock()
	return s.cache.refreshLocalLocked(ctx, s.today(ctx))
}

// sweepProtocolSnapshots runs under startup authority after prior owners stop.
func (s *Service) sweepProtocolSnapshots() error {
	entries, err := os.ReadDir(s.o.StateDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "protocol-snapshot-") {
			if err := os.RemoveAll(filepath.Join(s.o.StateDir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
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
	snap, err := s.protocolSnapshot(ctx, r.Entry.Date, r.Turn)
	var rendered ProtocolRenderedReply
	if err == nil {
		rendered, err = RenderProtocolReply(*r, ProtocolReplySnapshot{Snapshot: snap, Items: s.itemStates(r.Entry), Reverted: s.protocolTurnReverted(r.TurnID)})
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

// PollProtocolTurn reads an accepted turn without stopping its live owner.
// It repairs missing committed projections without calling a model or writing food.
// The ID is scoped to s. Authenticate read access and retain the account lease.
// Error mappings are the same as RunProtocolTurn; an unknown ID is sql.ErrNoRows.
// Startup first calls Recover after stopping old owners to fail interrupted turns.
func PollProtocolTurn(ctx context.Context, s *Service, id string) (ProtocolTurnResponse, error) {
	e, err := protocolTurnExecutor(s)
	if err != nil {
		return ProtocolTurnResponse{}, err
	}
	var result ProtocolResult
	err = e.guarded(ctx, func() error {
		t, err := e.Store.GetTurn(ctx, id)
		if err != nil {
			return err
		}
		result, err = protocolStoredResult(t, true)
		return err
	})
	if err != nil {
		return ProtocolTurnResponse{}, err
	}
	out, err := e.protocolTurnResponse(ctx, result)
	if err != nil || out.State != sqlstore.TurnCommitted || result.Receipt != nil && result.Receipt.Goals != nil {
		return out, err
	}
	// Poll cards and snapshots track later corrections. POST replay stays frozen.
	err = e.guarded(ctx, func() error {
		s.stateMu.RLock()
		defer s.stateMu.RUnlock()
		entry, ok := s.journal.Entry(id)
		if !ok {
			return errors.New("protocol: committed entry projection missing")
		}
		snap, err := s.snapshotFor(entry.Date)
		if err != nil {
			return err
		}
		out.Entry.Snapshot, out.Entry.Items = snap, s.itemStates(entry)
		if s.protocolTurnReverted(id) {
			out.Entry.Blocks = protocolWithoutUndo(out.Entry.Blocks, id)
		}
		return nil
	})
	return out, err
}

func (e *ProtocolExecutor) protocolTurnResponse(ctx context.Context, result ProtocolResult) (ProtocolTurnResponse, error) {
	if result.Profile == turnproto.GoalsProfile || result.Receipt != nil && result.Receipt.Goals != nil {
		return e.goalsTurnResponse(ctx, result)
	}
	out := ProtocolTurnResponse{HTTPStatus: 200, TurnID: result.TurnID, State: result.State, Replay: result.Replay}
	s := e.Service
	var events []sqlstore.LocalEvent
	err := e.guarded(ctx, func() error {
		t, err := e.Store.GetTurn(ctx, result.TurnID)
		if err != nil {
			return err
		}
		// A concurrent owner may have completed since the initial read.
		result, err = protocolStoredResult(t, result.Replay)
		if err != nil {
			return err
		}
		out.State = result.State
		if t.Receipt != nil && t.Receipt.ProjectedAt != nil {
			old, ok := s.idem.Get(t.ClientID)
			if !ok || old.EntryID != t.ID || old.Hash != t.RequestHash || len(old.Response) == 0 {
				return errors.New("protocol: final projection unavailable; rebuild protocol memory")
			}
			out.LogJSON = append(json.RawMessage(nil), old.Response...)
			return json.Unmarshal(out.LogJSON, &out.Log)
		}
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if result.Receipt != nil {
			if err := s.cache.refreshLocalLocked(ctx, result.Receipt.Entry.Date); err != nil {
				return err
			}
			r := result.Receipt
			snap, err := s.protocolSnapshot(ctx, r.Entry.Date, r.Turn)
			if err != nil {
				return err
			}
			rendered, err := RenderProtocolReply(*r, ProtocolReplySnapshot{Snapshot: snap, Items: s.itemStates(r.Entry), Reverted: s.protocolTurnReverted(r.TurnID)})
			if err != nil {
				return err
			}
			out.Log = rendered.Log
		} else {
			var metadata struct {
				Turn ProtocolTurn `json:"turn"`
			}
			if err := json.Unmarshal(t.Metadata, &metadata); err != nil {
				return err
			}
			loc, err := protocolLoadLocation(metadata.Turn.TZ)
			if err != nil {
				return err
			}
			date := accountDate(metadata.Turn.EffectiveAt, loc)
			snap, err := s.protocolSnapshot(ctx, date, metadata.Turn)
			if err != nil {
				return err
			}
			status, line := StatusPending, "Still processing this entry."
			out.HTTPStatus = 202
			if result.State == sqlstore.TurnFailed {
				status, line, out.HTTPStatus = StatusFailed, "I could not process this entry. Nothing was logged. Please send a new message to try again.", 200
				if result.Failure.Code == "clinical_blocked" {
					line = clinicalLine + " " + chatClinicalNoLog
				}
				// A busy or unreachable model is not the user's fault and not a bad entry.
				// A failed turn is final, so the reply promises no automatic retry.
				if line2 := protocolBusyLine(result.Failure); line2 != "" {
					line = line2
				}
			}
			out.Log = LogResponse{Status: status, EntryID: t.ID, Intent: "question", PhotoIDs: []string{}, Items: []ItemState{}, Blocks: []Block{textBlock(line)}, Snapshot: snap}
			s.feed.mu.Lock()
			for _, f := range s.feed.items {
				if f.Key == "u:"+t.ID {
					out.Log.PhotoIDs = append([]string{}, f.PhotoIDs...)
					break
				}
			}
			s.feed.mu.Unlock()
		}
		out.LogJSON, err = json.Marshal(out.Log)
		if err != nil || result.Receipt == nil {
			return err
		}
		idem, err := json.Marshal(idemRec{ClientID: t.ClientID, Hash: t.RequestHash, Kind: "log", At: s.o.Now(), EntryID: t.ID, Status: 200, Response: out.LogJSON})
		if err != nil {
			return err
		}
		feed, err := json.Marshal(FeedItem{Role: "fuel", At: result.Receipt.Entry.CreatedAt, EntryID: &t.ID, Key: "r:" + t.ID, PhotoIDs: []string{}, Blocks: out.Log.Blocks, ShowItems: len(out.Log.Items) > 0})
		events = []sqlstore.LocalEvent{{Stream: "feed", Data: feed}, {Stream: "idem", Data: idem}}
		return err
	})
	if err != nil {
		return out, err
	}
	if len(events) > 0 {
		if err := e.Project(ctx, result.TurnID, events, s.o.Now()); err != nil {
			return out, err
		}
		// A concurrent projection may have won. Always return its saved bytes.
		return e.protocolTurnResponse(ctx, result)
	}
	if out.State == sqlstore.TurnFailed {
		if err := e.projectProtocolFailure(ctx, &out); err != nil {
			return out, err
		}
	}
	out.Entry = entryResponse{Status: out.Log.Status, EntryID: out.Log.EntryID, PhotoIDs: out.Log.PhotoIDs, Items: out.Log.Items, Blocks: out.Log.Blocks, Snapshot: out.Log.Snapshot}
	return out, nil
}

// Failed turns have no receipt. Their projections commit together under the guard.
func (e *ProtocolExecutor) projectProtocolFailure(ctx context.Context, out *ProtocolTurnResponse) error {
	return e.guarded(ctx, func() error {
		s := e.Service
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		t, err := e.Store.GetTurn(ctx, out.TurnID)
		if err != nil {
			return err
		}
		if t.State != sqlstore.TurnFailed {
			return errors.New("protocol: failure projection requires failed turn")
		}
		rec := idemRec{ClientID: t.ClientID, Hash: t.RequestHash, Kind: "log", At: t.UpdatedAt, EntryID: t.ID, Status: 200, Response: out.LogJSON}
		if old, ok := s.idem.Get(t.ClientID); ok && sameRequest(old, rec) && len(old.Response) > 0 {
			out.LogJSON = append(json.RawMessage(nil), old.Response...)
			return json.Unmarshal(out.LogJSON, &out.Log)
		}
		unlock := e.lockProtocolMemory()
		defer unlock()
		events := []sqlstore.LocalEvent{}
		add := func(stream string, value any) error {
			raw, err := json.Marshal(value)
			if err == nil {
				events = append(events, sqlstore.LocalEvent{Stream: stream, Data: raw})
			}
			return err
		}
		if _, ok := s.journal.entries[t.ID]; !ok {
			entry := Entry{ID: t.ID, ClientID: t.ClientID, ReqHash: t.RequestHash, Date: out.Log.Snapshot.Date, CreatedAt: t.AcceptedAt, Intent: "question", PhotoIDs: out.Log.PhotoIDs, ItemIDs: []string{}, Chat: protocolChat, Failed: true}
			if err := add("journal", journalRec{T: "txn", At: t.UpdatedAt, Entry: &entry}); err != nil {
				return err
			}
		}
		key := "r:" + t.ID
		if !s.feed.keys[key] {
			seq := int64(1)
			if n := len(s.feed.items); n > 0 {
				seq = s.feed.items[n-1].Seq + 1
			}
			if err := add("feed", FeedItem{Seq: seq, ID: fmt.Sprintf("f%d", seq), Role: "fuel", At: t.UpdatedAt, EntryID: &t.ID, Key: key, PhotoIDs: []string{}, Blocks: out.Log.Blocks}); err != nil {
				return err
			}
		}
		if err := add("idem", rec); err != nil {
			return err
		}
		if err := s.local.db.CommitLocal(ctx, events, nil, false); err != nil {
			return err
		}
		for _, event := range events {
			e.publishProtocolEvent(event)
		}
		return nil
	})
}

// Provider failures have fixed replies.
const protocolBusySentence = "Fuel is busy right now. Nothing was logged. Please try again in a minute."

const protocolTimeoutSentence = "That took too long, so nothing was changed. Try again with a smaller request."

func protocolBusyLine(f *ProtocolFailure) string {
	if f == nil || f.Transport == nil {
		return ""
	}
	switch f.Transport.Class {
	case "timeout":
		if f.SavedFacts {
			return protocolTimeoutSavedSentence
		}
		return protocolTimeoutSentence
	case "rate_limited", "unavailable":
		return protocolBusySentence
	}
	return ""
}

const protocolTimeoutSavedSentence = "That took too long. Your message was saved, but no change was made. Try again with a smaller request."
