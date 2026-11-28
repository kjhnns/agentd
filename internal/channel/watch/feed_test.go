package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestFeed(t *testing.T) (*Feed, *time.Time) {
	t.Helper()
	f, err := OpenFeed(filepath.Join(t.TempDir(), "agent-feed.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	return f, &now
}

func mustApply(t *testing.T, f *Feed, ev FeedEvent) {
	t.Helper()
	if err := f.Apply(ev); err != nil {
		t.Fatalf("apply %+v: %v", ev, err)
	}
}

func TestFeedLifecycle(t *testing.T) {
	f, now := newTestFeed(t)
	var mu sync.Mutex
	var notes []FeedSession
	done := make(chan struct{}, 8)
	f.OnTransition(func(s FeedSession) { mu.Lock(); notes = append(notes, s); mu.Unlock(); done <- struct{}{} })

	id := "b7b18e5f-0399-5ed5-9f07-e8c613d4cdea"
	mustApply(t, f, FeedEvent{Event: "start", SessionID: id, Host: "box", Cwd: "/home/johannes/clawd"})
	if rows, _ := f.Snapshot(); len(rows) != 0 {
		t.Fatalf("a session without a prompt is hidden, got %d rows", len(rows))
	}
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: id, Prompt: "Build the\nsession feed"})
	mustApply(t, f, FeedEvent{Event: "activity", SessionID: id, Activity: "Bash: Run the tests"})
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].State != FeedWorking || rows[0].Title != "Build the session feed" ||
		rows[0].Project != "clawd" || rows[0].Activity != "Bash: Run the tests" || rows[0].Unread {
		t.Fatalf("working row wrong: %+v", rows)
	}

	*now = now.Add(21 * time.Minute)
	if rows, _ := f.Snapshot(); !rows[0].Quiet {
		t.Fatal("a working row with no event for 20 min is quiet")
	}

	mustApply(t, f, FeedEvent{Event: "permission", SessionID: id, Message: "Claude needs your permission to use Bash"})
	<-done
	rows, _ = f.Snapshot()
	if rows[0].State != FeedNeeds || rows[0].Need != NeedApprove || !rows[0].Unread {
		t.Fatalf("permission row wrong: %+v", rows[0])
	}

	mustApply(t, f, FeedEvent{Event: "stop", SessionID: id, LastMessage: "I built it.\n\nShould I deploy it now?"})
	<-done
	rows, _ = f.Snapshot()
	if rows[0].State != FeedNeeds || rows[0].Need != NeedQuestion || rows[0].Detail != "Should I deploy it now?" {
		t.Fatalf("question row wrong: %+v", rows[0])
	}

	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: id, Prompt: "yes"})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: id, LastMessage: "**Deployed.** agentd runs the feed.\n\nDetails below."})
	<-done
	rows, _ = f.Snapshot()
	if rows[0].State != FeedDone || rows[0].Detail != "Deployed. agentd runs the feed." || rows[0].Title != "Build the session feed" || rows[0].LastPrompt != "yes" {
		t.Fatalf("done row wrong: %+v", rows[0])
	}
	mu.Lock()
	if len(notes) != 3 {
		t.Fatalf("want 3 transitions (approve, question, done), got %d", len(notes))
	}
	mu.Unlock()

	if err := f.Mark(id, false, false); err != nil {
		t.Fatal(err)
	}
	if rows, _ := f.Snapshot(); rows[0].Unread {
		t.Fatal("seen clears unread")
	}

	// Reload from disk keeps the row and the cursor.
	g, err := OpenFeed(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, seq := g.Snapshot(); seq != f.seq || len(g.rows) != 1 {
		t.Fatalf("reload: seq %d rows %d", seq, len(g.rows))
	}

	mustApply(t, f, FeedEvent{Event: "end", SessionID: id})
	if err := f.Mark(id, false, true); err != nil {
		t.Fatal(err)
	}
	if rows, _ := f.Snapshot(); len(rows) != 0 {
		t.Fatal("hidden rows are not listed")
	}
	*now = now.Add(25 * time.Hour)
	mustApply(t, f, FeedEvent{Event: "start", SessionID: "other", Host: "box"})
	if f.rows[id] != nil {
		t.Fatal("an ended, hidden row is pruned after 24 h")
	}
}

func TestFeedOrderNeedsFirst(t *testing.T) {
	f, now := newTestFeed(t)
	for _, id := range []string{"a", "b", "c"} {
		mustApply(t, f, FeedEvent{Event: "prompt", SessionID: id, Prompt: id})
		*now = now.Add(time.Minute)
	}
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "a", LastMessage: "ok"})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "b", LastMessage: "Go?"})
	rows, _ := f.Snapshot()
	got := rows[0].ID + rows[1].ID + rows[2].ID
	if got != "bca" {
		t.Fatalf("order needs, working, done: got %s", got)
	}
}

func TestTrailingQuestion(t *testing.T) {
	cases := map[string]string{
		"Done. Tests pass.":         "",
		"Done.\n\nWant me to push?": "Want me to push?",
		"Text\n\n**Your decisions**\n1. Box only?\n2. Notify on both?": "Your decisions 1. Box only? 2. Notify on both?",
		"Ask?\n\n```\nwhat?\n```":                                      "Ask?",
		"Is it ok? Then:\n\nI pushed it.":                              "",
	}
	for in, want := range cases {
		if got := trailingQuestion(in); got != want {
			t.Errorf("trailingQuestion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFeedHTTP(t *testing.T) {
	f, _ := newTestFeed(t)
	a := New("watchtok", nil).WithFeed(f, "hooktok")
	h := a.Handler()

	post := func(path, tok, body, remote, xff string) int {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.RemoteAddr = remote
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	ev := `{"event":"prompt","session_id":"s1","host":"box","cwd":"/x/clawd","prompt":"hi"}`
	if c := post("/watch/feed/events", "hooktok", ev, "100.1.2.3:5", ""); c != http.StatusNotFound {
		t.Fatalf("event from a non-loopback peer: %d", c)
	}
	if c := post("/watch/feed/events", "hooktok", ev, "127.0.0.1:5", "1.2.3.4"); c != http.StatusNotFound {
		t.Fatalf("event through the proxy: %d", c)
	}
	if c := post("/watch/feed/events", "watchtok", ev, "127.0.0.1:5", ""); c != http.StatusUnauthorized {
		t.Fatalf("the watch token cannot post events: %d", c)
	}
	if c := post("/watch/feed/events", "hooktok", ev, "127.0.0.1:5", ""); c != http.StatusNoContent {
		t.Fatalf("hook event: %d", c)
	}

	get := func(tok string) (int, map[string]json.RawMessage) {
		r := httptest.NewRequest(http.MethodGet, "/watch/feed", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var m map[string]json.RawMessage
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return w.Code, m
	}
	if c, _ := get("hooktok"); c != http.StatusUnauthorized {
		t.Fatalf("the hook token cannot read: %d", c)
	}
	c, m := get("watchtok")
	if c != http.StatusOK || !bytes.Contains(m["sessions"], []byte(`"title":"hi"`)) {
		t.Fatalf("read: %d %s", c, m["sessions"])
	}
	if c := post("/watch/feed/seen", "watchtok", `{"id":"s1"}`, "100.1.2.3:5", ""); c != http.StatusOK {
		t.Fatalf("seen: %d", c)
	}
	if c := post("/watch/feed/hide", "watchtok", `{"id":"nope"}`, "100.1.2.3:5", ""); c != http.StatusNotFound {
		t.Fatalf("hide unknown: %d", c)
	}
}

func TestFeedWaitWakes(t *testing.T) {
	f, _ := newTestFeed(t)
	_, seq := f.Snapshot()
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = f.Apply(FeedEvent{Event: "prompt", SessionID: "s", Prompt: "x"})
	}()
	start := time.Now()
	f.Wait(context.Background(), seq, 5*time.Second)
	if time.Since(start) > 2*time.Second {
		t.Fatal("wait did not wake on a change")
	}
}

func TestFeedDropsLateEvents(t *testing.T) {
	f, _ := newTestFeed(t)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "s", Prompt: "x", TS: 10})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "s", LastMessage: "Ok?", TS: 30})
	mustApply(t, f, FeedEvent{Event: "activity", SessionID: "s", Activity: "Bash", TS: 20})
	if rows, _ := f.Snapshot(); rows[0].State != FeedNeeds {
		t.Fatalf("a late activity must not revive the turn: %+v", rows[0])
	}
}

func TestFeedUnknownEventChangesNothing(t *testing.T) {
	f, _ := newTestFeed(t)
	if err := f.Apply(FeedEvent{Event: "bogus", SessionID: "s", Host: "x"}); err == nil {
		t.Fatal("want an error")
	}
	if len(f.rows) != 0 || f.seq != 0 {
		t.Fatal("an unknown event must not touch the store")
	}
}

func TestFeedEmptyLongPollWaits(t *testing.T) {
	f, _ := newTestFeed(t)
	a := New("watchtok", nil).WithFeed(f, "hooktok")
	a.maxWait = 200 * time.Millisecond
	r := httptest.NewRequest(http.MethodGet, "/watch/feed?after=0&wait=25", nil)
	r.Header.Set("Authorization", "Bearer watchtok")
	start := time.Now()
	a.Handler().ServeHTTP(httptest.NewRecorder(), r)
	if time.Since(start) < 150*time.Millisecond {
		t.Fatal("after=0 on an empty feed must long-poll")
	}
}

func TestFeedLateFirstPromptKeepsTheTitle(t *testing.T) {
	f, _ := newTestFeed(t)
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "s", LastMessage: "Done.", TS: 30})
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "s", Prompt: "Build it", TS: 10})
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].Title != "Build it" || rows[0].State != FeedDone {
		t.Fatalf("late first prompt: %+v", rows)
	}
}
