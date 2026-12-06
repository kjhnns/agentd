package watch

// The counting rule of the feed (hardening item 46, Joe 2026-12-06: "with
// loops the counter of sessions is completely off"). With the scanner on:
//   - a session counts only when the scanner saw its process with a
//     claude.ai id (BridgeID); subagents never post (the hook drops agent_id);
//   - a hook row the scanner never confirms (a headless `claude -p` child that
//     inherited CLAUDE_CODE_ENVIRONMENT_KIND=bridge) is never shown, never
//     notified, and goes at its own end event or 10 min after it was made;
//   - the row cap never drops a live session.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func countFeed(t *testing.T) (*Feed, *time.Time, *atomic.Int32) {
	t.Helper()
	f, err := OpenFeed("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	notes := &atomic.Int32{}
	f.OnTransition(func(FeedSession) { notes.Add(1) })
	f.ConfirmByScanner()
	return f, &now, notes
}

func rcObs(id string, busy bool, statusAt time.Time) SessionObs {
	return SessionObs{SessionID: id, BridgeID: "session_" + id, Host: "box", Cwd: "/home/j/clawd",
		Busy: busy, StatusAt: statusAt, Title: "rc " + id}
}

// A loop session: one rc session, many turns and Agent calls, and the
// headless children it starts (a test suite running `claude -p`). It counts
// once, and the children never reach the list or Telegram.
func TestLoopSessionWithChildrenCountsOnce(t *testing.T) {
	f, now, notes := countFeed(t)
	f.Observe([]SessionObs{rcObs("lead", true, *now)}, true)
	var ts int64 = 1
	for turn := 0; turn < 5; turn++ {
		mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "lead", Prompt: "wake up", TS: ts})
		ts++
		for a := 0; a < 8; a++ {
			mustApply(t, f, FeedEvent{Event: "activity", SessionID: "lead", Activity: "Agent: sub", TS: ts})
			ts++
		}
		for c := 0; c < 30; c++ {
			id := fmt.Sprintf("child-%d-%d", turn, c)
			for _, ev := range []string{"start", "prompt", "stop", "end"} {
				mustApply(t, f, FeedEvent{Event: ev, SessionID: id, Prompt: "semantic check", LastMessage: "ok", TS: ts})
				ts++
			}
		}
		mustApply(t, f, FeedEvent{Event: "stop", SessionID: "lead", LastMessage: "Turn done.", TS: ts})
		ts++
		*now = now.Add(time.Minute)
		f.Observe([]SessionObs{rcObs("lead", false, *now)}, true)
	}
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].ID != "lead" {
		t.Fatalf("want only the lead row, got %d rows", len(rows))
	}
	for i := 0; i < 100 && notes.Load() < 5; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // a late extra notice would show here
	if n := notes.Load(); n != 5 {
		t.Fatalf("want 5 notices (one per lead turn), got %d", n)
	}
	if len(f.rows) != 1 {
		t.Fatalf("ended children must leave the store, %d rows left", len(f.rows))
	}
}

// A child that never posts its end (killed, or the hook child timed out)
// stays invisible and goes 10 min after its row was made.
func TestUnconfirmedRowExpires(t *testing.T) {
	f, now, notes := countFeed(t)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "orphan", Prompt: "x", TS: 1})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "orphan", LastMessage: "done", TS: 2})
	if rows, _ := f.Snapshot(); len(rows) != 0 {
		t.Fatalf("unconfirmed row shown: %d rows", len(rows))
	}
	time.Sleep(50 * time.Millisecond)
	if n := notes.Load(); n != 0 {
		t.Fatalf("unconfirmed row notified %d times", n)
	}
	*now = now.Add(9 * time.Minute)
	f.Observe(nil, true)
	if f.rows["orphan"] == nil {
		t.Fatal("row went before its 10 min")
	}
	_, before := f.Snapshot()
	*now = now.Add(2 * time.Minute)
	f.Observe(nil, true)
	if f.rows["orphan"] != nil {
		t.Fatal("unconfirmed row still there after 11 min")
	}
	if _, after := f.Snapshot(); after != before || before != 0 {
		t.Fatalf("an unconfirmed row must never move the cursor: %d -> %d", before, after)
	}
}

// An rc session whose hook row came first is confirmed by the next scan.
func TestHookRowConfirmedByScan(t *testing.T) {
	f, now, _ := countFeed(t)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "fresh", Prompt: "hello", TS: 1})
	if rows, _ := f.Snapshot(); len(rows) != 0 {
		t.Fatal("shown before the scanner confirmed it")
	}
	f.Observe([]SessionObs{rcObs("fresh", true, *now)}, true)
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].State != FeedWorking {
		t.Fatalf("want one working row, got %+v", rows)
	}
	*now = now.Add(time.Hour)
	f.Observe([]SessionObs{rcObs("fresh", true, *now)}, true)
	if f.rows["fresh"] == nil {
		t.Fatal("a confirmed live row must never expire")
	}
}

// An explicit end, or the process gone, takes an rc session out of the live
// and working counts.
func TestEndDropsOutOfLiveCount(t *testing.T) {
	f, now, _ := countFeed(t)
	f.Observe([]SessionObs{rcObs("a", true, *now), rcObs("b", true, *now)}, true)
	mustApply(t, f, FeedEvent{Event: "end", SessionID: "a", TS: time.Now().UnixNano()})
	*now = now.Add(10 * time.Second)
	f.Observe(nil, true) // both processes are gone
	rows, _ := f.Snapshot()
	for _, r := range rows {
		if r.Live || r.State != FeedEnded {
			t.Fatalf("row %s: live=%v state=%s, want ended", r.ID, r.Live, r.State)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("ended rc rows stay for the day, want 2, got %d", len(rows))
	}
}

// The cap never drops a live session, even one whose status is weeks old.
func TestCapKeepsLiveRows(t *testing.T) {
	f, now, _ := countFeed(t)
	old := now.Add(-20 * 24 * time.Hour)
	for i := 0; i < feedMaxRows+20; i++ {
		id := fmt.Sprintf("old-%d", i)
		f.rows[id] = &FeedSession{ID: id, BridgeID: "session_" + id, Title: "t", State: FeedWorking,
			StartedAt: *now, UpdatedAt: now.Add(-time.Hour)}
	}
	f.Observe([]SessionObs{rcObs("idle1", false, old), rcObs("idle2", false, old)}, true)
	f.Observe([]SessionObs{rcObs("idle1", false, old), rcObs("idle2", false, old)}, true)
	if f.rows["idle1"] == nil || f.rows["idle2"] == nil {
		t.Fatal("the cap dropped a live session")
	}
	if len(f.rows) != feedMaxRows {
		t.Fatalf("cap not held: %d rows", len(f.rows))
	}
}

// Without the scanner (no ConfirmByScanner), hook rows count as before.
func TestNoScannerKeepsHookRows(t *testing.T) {
	f, err := OpenFeed("")
	if err != nil {
		t.Fatal(err)
	}
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "x", Prompt: "p", TS: 1})
	if rows, _ := f.Snapshot(); len(rows) != 1 {
		t.Fatalf("want 1 row without the scanner, got %d", len(rows))
	}
}

// Neon R1 HIGH: /clear (or a resume) gives the same rc session a new session
// id. One claude.ai session is one row.
func TestNewSessionIDSameBridgeCountsOnce(t *testing.T) {
	f, now, _ := countFeed(t)
	f.Observe([]SessionObs{rcObs("old", false, *now)}, true)
	o := rcObs("new", true, *now)
	o.BridgeID = "session_old"
	f.Observe([]SessionObs{o}, true)
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].ID != "new" {
		t.Fatalf("want only the new id, got %d rows", len(rows))
	}
}

// Neon R1 MEDIUM: a first turn that ends (or asks) before the first scan
// still gets its notice, once, when the scanner confirms the session.
func TestNoticeHeldUntilConfirmed(t *testing.T) {
	f, now, notes := countFeed(t)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "quick", Prompt: "p", TS: 1})
	mustApply(t, f, FeedEvent{Event: "permission", SessionID: "quick", Message: "Bash", TS: 2})
	time.Sleep(30 * time.Millisecond)
	if notes.Load() != 0 {
		t.Fatal("notice sent before confirmation")
	}
	f.Observe([]SessionObs{rcObs("quick", true, now.Add(-time.Second))}, true)
	f.Observe([]SessionObs{rcObs("quick", true, now.Add(-time.Second))}, true)
	for i := 0; i < 100 && notes.Load() < 1; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if n := notes.Load(); n != 1 {
		t.Fatalf("want 1 held notice, got %d", n)
	}
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].State != FeedNeeds || !rows[0].Unread {
		t.Fatalf("want one unread needs_input row, got %+v", rows)
	}
}

// Neon R1 MEDIUM: a session that ended while agentd was down does not count
// as done today after a restart; unconfirmed rows are never written to disk.
func TestRestartKeepsOldEndTimeAndDropsUnconfirmed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feed.json")
	f, err := OpenFeed(path)
	if err != nil {
		t.Fatal(err)
	}
	yesterday := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return yesterday }
	f.ConfirmByScanner()
	f.Observe([]SessionObs{rcObs("gone", false, yesterday)}, true)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "child", Prompt: "p", TS: 1})
	// A save while the child row exists (a mark on a confirmed row).
	if err := f.Mark("", true, false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	err = f.saveLocked()
	f.mu.Unlock()
	if err != nil || f.rows["child"] == nil {
		t.Fatalf("save: %v (child row in memory: %v)", err, f.rows["child"] != nil)
	}
	b, _ := os.ReadFile(path)
	if len(b) == 0 || strings.Contains(string(b), `"id":"child"`) {
		t.Fatal("unconfirmed row written to disk (or no file)")
	}
	g, err := OpenFeed(path)
	if err != nil {
		t.Fatal(err)
	}
	today := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	g.now = func() time.Time { return today }
	g.ConfirmByScanner()
	g.Observe(nil, true)
	r := g.rows["gone"]
	if r == nil || r.State != FeedEnded || !r.UpdatedAt.Equal(yesterday) {
		t.Fatalf("want ended with yesterday's time, got %+v", r)
	}
}

// Codex R1 MEDIUM: two live processes with one claude.ai id are one row
// (the newer process).
func TestTwoLiveIDsOneBridgeCountOnce(t *testing.T) {
	f, now, _ := countFeed(t)
	a := rcObs("aaa", false, *now)
	a.StartedAt = now.Add(-time.Hour)
	b := rcObs("bbb", true, *now)
	b.BridgeID, b.StartedAt = a.BridgeID, *now
	f.Observe([]SessionObs{a, b}, true)
	f.Observe([]SessionObs{b, a}, true)
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].ID != "bbb" {
		t.Fatalf("want only the newer process bbb, got %d rows", len(rows))
	}
}

// Codex R1 MEDIUM: a deletion's cursor survives a restart, and the old
// array file still loads.
func TestCursorSurvivesPruneAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feed.json")
	f, err := OpenFeed(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	f.ConfirmByScanner()
	f.Observe([]SessionObs{rcObs("x", false, now)}, true)
	f.Observe(nil, true) // x ends
	now = now.Add(25 * time.Hour)
	f.Observe(nil, true) // x is pruned: the list changes, the cursor moves
	rows, cur := f.Snapshot()
	if len(rows) != 0 || cur == 0 {
		t.Fatalf("want empty list with a cursor, got %d rows, cursor %d", len(rows), cur)
	}
	g, err := OpenFeed(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, c := g.Snapshot(); c != cur {
		t.Fatalf("cursor after restart %d, want %d", c, cur)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	g.Wait(ctx, cur-1, time.Second)
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("a client behind the cursor must not wait")
	}
	legacy := filepath.Join(t.TempDir(), "old.json")
	if err := os.WriteFile(legacy, []byte(`[{"id":"o","title":"t","state":"done","seq":7,"bridge_id":"session_o"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := OpenFeed(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if rows, c := h.Snapshot(); len(rows) != 1 || c != 7 {
		t.Fatalf("legacy file: %d rows, cursor %d", len(rows), c)
	}
}
