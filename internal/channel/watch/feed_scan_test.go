package watch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeHost builds a ~/.claude and a /proc with one rc session (pid 100,
// started at tick 555) and one child of it (pid 101).
func fakeHost(t *testing.T, status string, child bool) (*Scanner, string) {
	t.Helper()
	home := t.TempDir()
	proc := t.TempDir()
	sess := filepath.Join(home, ".claude", "sessions")
	proj := filepath.Join(home, ".claude", "projects", "-home-johannes-clawd")
	for _, d := range []string{sess, proj, filepath.Join(proc, "100")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(pid, ppid, start string) string {
		f := "S " + ppid
		for i := 5; i <= 21; i++ {
			f += " 0"
		}
		return pid + " (claude rc) " + f + " " + start + " 0\n"
	}
	must := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	must(filepath.Join(proc, "100", "stat"), stat("100", "1", "555"))
	if child {
		_ = os.MkdirAll(filepath.Join(proc, "101"), 0o700)
		must(filepath.Join(proc, "101", "stat"), stat("101", "100", "600"))
		must(filepath.Join(proc, "101", "cmdline"), "/bin/bash\x00-c\x00source /home/j/.claude/shell-snapshots/s.sh")
		// An MCP server child does not count as background work.
		_ = os.MkdirAll(filepath.Join(proc, "102"), 0o700)
		must(filepath.Join(proc, "102", "stat"), stat("102", "100", "601"))
		must(filepath.Join(proc, "102", "cmdline"), "node\x00mcp-server.js")
	}
	must(filepath.Join(sess, "100.json"), `{"pid":100,"sessionId":"s-1","cwd":"/home/johannes/clawd","startedAt":1795822809228,"procStart":"555","status":"`+status+`","statusUpdatedAt":1795882414303,"bridgeSessionId":"session_012AbC"}`)
	// A session without bridge id (a terminal or agentd session) and a dead one.
	must(filepath.Join(sess, "200.json"), `{"pid":100,"sessionId":"s-2","procStart":"555","status":"busy"}`)
	must(filepath.Join(sess, "300.json"), `{"pid":300,"sessionId":"s-3","procStart":"1","status":"busy","bridgeSessionId":"session_dead"}`)
	must(filepath.Join(proj, "s-1.jsonl"),
		`{"type":"user","isMeta":true,"message":{"content":"meta"}}`+"\n"+
			`{"type":"user","message":{"content":"<command>x</command>"}}`+"\n"+
			`{"type":"user","message":{"content":[{"type":"text","text":"Build the  feed"}]}}`+"\n")
	s := NewScanner(home, "box")
	s.Proc = proc
	return s, proj
}

func TestScannerFindsLiveRCSessions(t *testing.T) {
	s, proj := fakeHost(t, "idle", true)
	obs, complete := s.Scan()
	if !complete || len(obs) != 1 {
		t.Fatalf("want only the live rc session, got %+v", obs)
	}
	o := obs[0]
	if o.SessionID != "s-1" || o.BridgeID != "session_012AbC" || o.Busy || o.Background != 1 ||
		o.Title != "Build the feed" || o.TitleIsSet {
		t.Fatalf("obs wrong: %+v", o)
	}
	// A rename in the app appends a custom-title line; the scan picks it up.
	fh, _ := os.OpenFile(filepath.Join(proj, "s-1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	_, _ = fh.WriteString(`{"type":"custom-title","customTitle":"Spiderman","sessionId":"s-1"}` + "\n")
	fh.Close()
	if o, _ := s.Scan(); o[0].Title != "Spiderman" || !o[0].TitleIsSet {
		t.Fatalf("custom title: %+v", o)
	}
}

func TestScannerSkipsHugeLinesAndCatchesUpInSteps(t *testing.T) {
	s, proj := fakeHost(t, "idle", false)
	s.MaxReadPerScan = scanMaxLine + 4096 // the budget must exceed the longest kept line
	fh, _ := os.OpenFile(filepath.Join(proj, "s-1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	_, _ = fh.WriteString(`{"type":"assistant","x":"` + strings.Repeat("a", scanMaxLine+10) + `"}` + "\n")
	_, _ = fh.WriteString(`{"type":"custom-title","customTitle":"Late rename","sessionId":"s-1"}` + "\n")
	fh.Close()
	var title string
	for i := 0; i < 20 && title != "Late rename"; i++ {
		o, _ := s.Scan()
		title = o[0].Title
	}
	if title != "Late rename" {
		t.Fatalf("a rename after a huge line is still found, got %q", title)
	}
}

func TestObserveStates(t *testing.T) {
	f, now := newTestFeed(t)
	at := *now
	obs := SessionObs{SessionID: "s-1", BridgeID: "session_012AbC", Host: "box", Cwd: "/x/clawd",
		Busy: true, StatusAt: at, Title: "Build the feed"}
	f.Observe([]SessionObs{obs}, true)
	rows, _ := f.Snapshot()
	if len(rows) != 1 || rows[0].State != FeedWorking || rows[0].Title != "Build the feed" || rows[0].BridgeID != "session_012AbC" {
		t.Fatalf("busy: %+v", rows)
	}
	// The hook's stop is newer than the status: the stale busy is ignored.
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "s-1", LastMessage: "Done.", TS: at.Add(time.Second).UnixNano()})
	f.Observe([]SessionObs{obs}, true)
	if rows, _ := f.Snapshot(); rows[0].State != FeedDone {
		t.Fatalf("stale busy must not undo the stop: %+v", rows[0])
	}
	// Idle with a background child: working, never quiet.
	obs.Busy, obs.Background, obs.StatusAt = false, 1, at.Add(2*time.Second)
	f.Observe([]SessionObs{obs}, true)
	*now = now.Add(time.Hour)
	if rows, _ := f.Snapshot(); rows[0].State != FeedWorking || rows[0].Activity != "Background task running" || rows[0].Quiet {
		t.Fatalf("background: %+v", rows[0])
	}
	// The child ends with NO new status from the CLI: done again.
	obs.Background = 0
	f.Observe([]SessionObs{obs}, true)
	if rows, _ := f.Snapshot(); rows[0].State != FeedDone {
		t.Fatalf("idle: %+v", rows[0])
	}
	// A stale busy while a background shell runs: still working.
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "s-1", LastMessage: "Waiting.", TS: now.Add(2 * time.Second).UnixNano()})
	obs.Busy, obs.Background = true, 1
	f.Observe([]SessionObs{obs}, true)
	if rows, _ := f.Snapshot(); rows[0].State != FeedWorking {
		t.Fatalf("stale busy + background: %+v", rows[0])
	}
	// A new prompt while the old shell still runs; the shell exits with a
	// stale idle status: the new turn is NOT ended.
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "s-1", Prompt: "next", TS: now.Add(3 * time.Second).UnixNano()})
	obs.Busy, obs.Background = false, 1
	f.Observe([]SessionObs{obs}, true) // a scan between: the old shell still runs
	obs.Background = 0
	f.Observe([]SessionObs{obs}, true)
	if rows, _ := f.Snapshot(); rows[0].State != FeedWorking {
		t.Fatalf("an active turn must not end on a stale idle: %+v", rows[0])
	}
	// A custom title replaces the prompt title; the hook's prompt does not.
	obs.Title, obs.TitleIsSet = "Spiderman", true
	f.Observe([]SessionObs{obs}, true)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "s-1", Prompt: "Okay go execute", TS: now.Add(time.Minute).UnixNano()})
	if rows, _ := f.Snapshot(); rows[0].Title != "Spiderman" {
		t.Fatalf("title: %+v", rows[0])
	}
	obs.Title, obs.TitleIsSet = "Build the feed", false // a restarted scan, not caught up yet
	f.Observe([]SessionObs{obs}, true)
	if rows, _ := f.Snapshot(); rows[0].Title != "Spiderman" {
		t.Fatalf("a known rename must stay: %+v", rows[0])
	}
	// An incomplete scan ends nothing; a complete one without it does.
	f.Observe(nil, false)
	if rows, _ := f.Snapshot(); rows[0].State == FeedEnded {
		t.Fatal("an incomplete scan must not end a session")
	}
	f.Observe(nil, true)
	if rows, _ := f.Snapshot(); rows[0].State != FeedEnded {
		t.Fatalf("gone: %+v", rows[0])
	}
}

func TestObserveKeepsOldLiveSessions(t *testing.T) {
	f, now := newTestFeed(t)
	old := now.Add(-10 * 24 * time.Hour)
	f.Observe([]SessionObs{{SessionID: "s-old", BridgeID: "session_x", StatusAt: old, StartedAt: old, Title: "Project Vestigia"}}, true)
	if rows, _ := f.Snapshot(); len(rows) != 1 {
		t.Fatalf("a live session idle for 10 days is still listed, got %+v", rows)
	}
}

// Neon R1 HIGH (part): a session file that stays unparseable for over a
// minute is crash residue; it must not make every scan incomplete.
func TestScanIgnoresOldBrokenSessionFile(t *testing.T) {
	s, _ := fakeHost(t, "idle", false)
	p := filepath.Join(s.SessionsDir, "400.json")
	if err := os.WriteFile(p, []byte(`{"pid":4`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, complete := s.Scan(); complete {
		t.Fatal("a fresh broken file must make the scan incomplete")
	}
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if _, complete := s.Scan(); !complete {
		t.Fatal("an old broken file must not block the scan")
	}
}
