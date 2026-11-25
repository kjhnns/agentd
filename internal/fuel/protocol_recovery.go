package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	return result, err
}

// Project publishes renderer-owned legacy events once under the lifecycle guard.
// A failed publication remains in PendingTurnProjections. Retrying is safe.
func (e *ProtocolExecutor) Project(ctx context.Context, id string, events []sqlstore.LocalEvent, at time.Time) error {
	return e.guarded(ctx, func() error {
		if err := e.Store.CompleteTurnProjection(ctx, id, events, at); err != nil {
			return err
		}
		return e.RebuildProtocolMemory(ctx)
	})
}

// RebuildProtocolMemory restores legacy journal and feed projections after commit.
// Startup recovery must run this before exposing the Service to requests.
func (e *ProtocolExecutor) RebuildProtocolMemory(ctx context.Context) error {
	s := e.Service
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	journal, err := s.local.db.LocalEvents(ctx, "journal")
	if err != nil {
		return err
	}
	feed, err := s.local.db.LocalEvents(ctx, "feed")
	if err != nil {
		return err
	}
	js := newJournalState()
	for _, raw := range journal {
		var r journalRec
		if err = json.Unmarshal(raw, &r); err != nil {
			return err
		}
		js.apply(r)
	}
	lines := []FeedItem{}
	keys := map[string]bool{}
	for _, raw := range feed {
		var f FeedItem
		if err = json.Unmarshal(raw, &f); err != nil {
			return err
		}
		if f.Key != "" && keys[f.Key] {
			continue
		}
		lines = append(lines, f)
		if f.Key != "" {
			keys[f.Key] = true
		}
	}
	s.journal.mu.Lock()
	s.journal.entries = js.entries
	s.journal.items = js.items
	s.journal.ops = js.ops
	s.journal.itemOps = js.itemOps
	s.journal.fractions = js.fractions
	s.journal.spreads = js.spreads
	s.journal.doneByDay = js.doneByDay
	s.journal.idents = js.idents
	s.journal.pairUndo = js.pairUndo
	s.journal.mu.Unlock()
	s.feed.mu.Lock()
	s.feed.items = lines
	s.feed.keys = map[string]bool{}
	for _, f := range lines {
		s.feed.index(f)
	}
	s.feed.mu.Unlock()
	return s.cache.refreshLocalLocked(ctx, s.today())
}
