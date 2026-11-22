package sqlstore

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestSpreadProjectionAtomicReplay(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fuel.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"t":"txn","at":"2026-11-22T12:00:00Z","entry":{"id":"en_spread"},"spread":{"spread_id":"sp_0123456789abcdef","created_at":"2026-11-22T12:00:00Z","entry_id":"en_spread","title":"Lunch","photo_ids":["p1"],"dishes":[]}}`)
	events := []LocalEvent{{Stream: "journal", Data: raw}}
	// Failure after projecting the envelope must roll back both tables.
	if err := s.CommitLocal(ctx, events, []LocalValue{{ID: "invalid"}}, false); err == nil {
		t.Fatal("expected invalid value")
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM spreads").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial spread: %d %v", count, err)
	}
	if err := s.CommitLocal(ctx, events, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var id, entry, title string
	if err := s.db.QueryRow("SELECT id,entry_id,json_extract(body,'$.title') FROM spreads").Scan(&id, &entry, &title); err != nil {
		t.Fatal(err)
	}
	if id != "sp_0123456789abcdef" || entry != "en_spread" || title != "Lunch" {
		t.Fatalf("wrong spread %s %s %s", id, entry, title)
	}
	replay, err := s.LocalEvents(ctx, "journal")
	if err != nil || len(replay) != 1 {
		t.Fatalf("replay %d %v", len(replay), err)
	}
}
