package watch

// A /loop session between two iterations (Joe 2026-12-07: the watch "doesn't
// really show when I'm looping correctly"). Before, every iteration's stop
// made the row "done" with a notice, the ring counted it as finished, and a
// loop whose last line asked something showed as "needs you".

import (
	"strings"
	"testing"
	"time"
)

func waitNotes(t *testing.T, n func() int32, want int32) {
	t.Helper()
	for i := 0; i < 100 && n() < want; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // a late extra notice would show here
	if got := n(); got != want {
		t.Fatalf("want %d notices, got %d", want, got)
	}
}

func TestLoopStaysWorkingBetweenWakes(t *testing.T) {
	f, now, notes := countFeed(t)
	f.Observe([]SessionObs{rcObs("loop", true, *now)}, true)
	var ts int64 = 1
	next := func() int64 { ts++; return ts }

	for i := 0; i < 3; i++ {
		mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "/loop fix fuel", TS: next()})
		mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 1200, TS: next()})
		mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", TS: next(),
			LastMessage: "Iteration done, two fixes in.\n\nShould I look at the cache next?"})
		// The CLI writes idle after the hook: the scanner must not end it.
		*now = now.Add(30 * time.Second)
		f.Observe([]SessionObs{rcObs("loop", false, *now)}, true)
		rows, _ := f.Snapshot()
		r := rows[0]
		if r.State != FeedWorking || !r.Looping || r.Need != "" || r.Unread {
			t.Fatalf("iteration %d: a sleeping loop is working, got %+v", i, r)
		}
		if !strings.HasPrefix(r.Activity, "Looping, next run ") || r.Detail != "Iteration done, two fixes in." {
			t.Fatalf("iteration %d: status line wrong: %q / %q", i, r.Activity, r.Detail)
		}
		// 20 min of sleep is not "no activity".
		*now = now.Add(19 * time.Minute)
		f.Observe([]SessionObs{rcObs("loop", false, now.Add(-19*time.Minute))}, true)
		if rows, _ := f.Snapshot(); rows[0].Quiet || rows[0].State != FeedWorking {
			t.Fatalf("iteration %d: a sleeping loop is not quiet: %+v", i, rows[0])
		}
		// The wake: the CLI goes busy, the next iteration runs.
		*now = now.Add(time.Minute)
		f.Observe([]SessionObs{rcObs("loop", true, *now)}, true)
	}
	waitNotes(t, func() int32 { return notes.Load() }, 0)

	// The last iteration stops the loop: a normal done, with its notice.
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "/loop fix fuel", TS: next()})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", LoopStop: true, TS: next()})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Loop finished.", TS: next()})
	rows, _ := f.Snapshot()
	if rows[0].State != FeedDone || rows[0].Looping || !rows[0].Unread {
		t.Fatalf("a stopped loop is done: %+v", rows[0])
	}
	waitNotes(t, func() int32 { return notes.Load() }, 1)
}

// A turn that ends WITHOUT scheduling a wake is done, even when an earlier
// turn of the same session did schedule one (the loop ended by not going on).
func TestLoopWithoutNewWakeIsDone(t *testing.T) {
	f, now, notes := countFeed(t)
	f.Observe([]SessionObs{rcObs("loop", true, *now)}, true)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "go", TS: 1})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 3600, TS: 2})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Sleeping.", TS: 3})
	// The wake comes early via a user message (no new ScheduleWakeup).
	*now = now.Add(5 * time.Minute)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "stop now", TS: 4})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Stopped.", TS: 5})
	rows, _ := f.Snapshot()
	if rows[0].State != FeedDone || rows[0].Looping {
		t.Fatalf("no new wake in this turn: done, got %+v", rows[0])
	}
	waitNotes(t, func() int32 { return notes.Load() }, 1)
}

// A wake that never comes (the session lost its timer): after the planned
// time plus grace the scanner calls the loop done and says so once.
func TestLoopMissedWakeEndsDone(t *testing.T) {
	f, now, notes := countFeed(t)
	f.Observe([]SessionObs{rcObs("loop", true, *now)}, true)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "go", TS: 1})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: 2})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Sleeping.", TS: 3})
	*now = now.Add(19 * time.Minute) // wake at +10, grace 10: still inside
	f.Observe([]SessionObs{rcObs("loop", false, now.Add(-19*time.Minute))}, true)
	if rows, _ := f.Snapshot(); rows[0].State != FeedWorking {
		t.Fatalf("inside the grace: working, got %+v", rows[0])
	}
	*now = now.Add(2 * time.Minute)
	f.Observe([]SessionObs{rcObs("loop", false, now.Add(-21*time.Minute))}, true)
	rows, _ := f.Snapshot()
	if rows[0].State != FeedDone || rows[0].Looping || !rows[0].Unread {
		t.Fatalf("missed wake: done and unread, got %+v", rows[0])
	}
	waitNotes(t, func() int32 { return notes.Load() }, 1)
	// A later scan does not notify again.
	*now = now.Add(time.Minute)
	f.Observe([]SessionObs{rcObs("loop", false, now.Add(-22*time.Minute))}, true)
	waitNotes(t, func() int32 { return notes.Load() }, 1)
}

// A permission prompt inside a loop iteration still needs Joe, and the
// session end clears the loop.
func TestLoopPermissionAndEnd(t *testing.T) {
	f, now, _ := countFeed(t)
	f.Observe([]SessionObs{rcObs("loop", true, *now)}, true)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "go", TS: 1})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: 2})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Sleeping.", TS: 3})
	mustApply(t, f, FeedEvent{Event: "permission", SessionID: "loop", Message: "approve Bash", TS: 4})
	if rows, _ := f.Snapshot(); rows[0].State != FeedNeeds {
		t.Fatalf("a permission prompt needs Joe: %+v", rows[0])
	}
	*now = now.Add(time.Minute)
	f.Observe([]SessionObs{rcObs("loop", false, *now)}, true)
	if rows, _ := f.Snapshot(); rows[0].State != FeedNeeds {
		t.Fatalf("the scanner keeps the permission: %+v", rows[0])
	}
	mustApply(t, f, FeedEvent{Event: "end", SessionID: "loop", TS: 5})
	if r := f.rows["loop"]; r.Looping || !r.LoopWake.IsZero() {
		t.Fatalf("end clears the loop: %+v", r)
	}
}

// The loop fields survive a restart, so a sleeping loop is still working
// after agentd comes back.
func TestLoopSurvivesReload(t *testing.T) {
	f, _ := newTestFeed(t)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "go", TS: 1})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: 2})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Sleeping.", TS: 3})
	g, err := OpenFeed(f.path)
	if err != nil {
		t.Fatal(err)
	}
	r := g.rows["loop"]
	if r == nil || !r.Looping || r.State != FeedWorking || r.LoopWake.IsZero() {
		t.Fatalf("reload lost the loop: %+v", r)
	}
}

// Codex R1 HIGH: the hook children may deliver the stop before the loop
// event of the same turn. The late loop event still makes it a sleeping
// loop; a newer activity event does not drop it either.
func TestLoopEventOutOfOrder(t *testing.T) {
	f, now, _ := countFeed(t)
	f.Observe([]SessionObs{rcObs("loop", true, *now)}, true)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "go", TS: 1})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Sleeping.", TS: 3})
	if rows, _ := f.Snapshot(); rows[0].State != FeedDone {
		t.Fatalf("before the loop event: done, got %+v", rows[0])
	}
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: 2})
	rows, _ := f.Snapshot()
	if rows[0].State != FeedWorking || !rows[0].Looping || rows[0].Unread {
		t.Fatalf("late loop event: sleeping loop, got %+v", rows[0])
	}
	// The next iteration: an activity event (TS 6) overtakes the loop event (TS 5).
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "wake", TS: 4})
	mustApply(t, f, FeedEvent{Event: "activity", SessionID: "loop", Activity: "Bash: x", TS: 6})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: 5})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Sleeping again.", TS: 7})
	if rows, _ := f.Snapshot(); rows[0].State != FeedWorking || !rows[0].Looping {
		t.Fatalf("loop event behind an activity: sleeping loop, got %+v", rows[0])
	}
	// A late loop event of an OLD turn does not revive a finished one.
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "stop", TS: 8})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Stopped.", TS: 9})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: 5})
	if rows, _ := f.Snapshot(); rows[0].State != FeedDone {
		t.Fatalf("a replayed old loop event: done, got %+v", rows[0])
	}
}

// Codex R1 MEDIUM: a missed wake ends the loop also when the CLI status is a
// stale busy, and a background shell keeps the row working without the loop.
func TestLoopMissedWakeStaleBusyAndBackground(t *testing.T) {
	f, now, notes := countFeed(t)
	f.Observe([]SessionObs{rcObs("a", true, now.Add(-time.Minute)), rcObs("b", true, now.Add(-time.Minute))}, true)
	t0 := now.UnixNano() // real hook clocks: the scanner compares them with status times
	for _, id := range []string{"a", "b"} {
		mustApply(t, f, FeedEvent{Event: "prompt", SessionID: id, Prompt: "go", TS: t0 + 1})
		mustApply(t, f, FeedEvent{Event: "loop", SessionID: id, WakeIn: 600, TS: t0 + 2})
		mustApply(t, f, FeedEvent{Event: "stop", SessionID: id, LastMessage: "Sleeping.", TS: t0 + 3})
	}
	*now = now.Add(21 * time.Minute)
	stale := rcObs("a", true, now.Add(-time.Hour)) // busy, older than the stop
	bg := rcObs("b", false, now.Add(-time.Hour))
	bg.Background = 1
	f.Observe([]SessionObs{stale, bg}, true)
	if r := f.rows["a"]; r.State != FeedDone || r.Looping {
		t.Fatalf("stale busy: done, got %+v", r)
	}
	if r := f.rows["b"]; r.State != FeedDone || r.Looping {
		t.Fatalf("background shell at expiry: done with its notice, got %+v", r)
	}
	waitNotes(t, func() int32 { return notes.Load() }, 2)
	// The shell still runs: working again on the next scan, no new notice.
	*now = now.Add(10 * time.Second)
	f.Observe([]SessionObs{stale, bg}, true)
	if r := f.rows["b"]; r.State != FeedWorking || r.Activity != backgroundActivity {
		t.Fatalf("background shell: working, got %+v", r)
	}
	waitNotes(t, func() int32 { return notes.Load() }, 2)
}

// Codex R1 MEDIUM: after the deadline, a new prompt that arrives before the
// CLI writes busy is a new turn, not a missed wake.
func TestLoopLateWakeIsANewTurn(t *testing.T) {
	f, now, notes := countFeed(t)
	f.Observe([]SessionObs{rcObs("loop", true, now.Add(-time.Minute))}, true)
	t0 := now.UnixNano()
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "go", TS: t0 + 1})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: t0 + 2})
	mustApply(t, f, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Sleeping.", TS: t0 + 3})
	*now = now.Add(25 * time.Minute)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "wake", TS: now.UnixNano()})
	f.Observe([]SessionObs{rcObs("loop", false, now.Add(-24*time.Minute))}, true) // the old idle
	if r := f.rows["loop"]; r.State != FeedWorking || r.Looping {
		t.Fatalf("a new turn after the deadline: working, got %+v", r)
	}
	waitNotes(t, func() int32 { return notes.Load() }, 0)
}

// Codex R2 MEDIUM: a loop stop that overtakes the wake it cancels is
// persisted, so the replayed older wake stays out after a restart.
func TestLoopStopWatermarkSurvivesReload(t *testing.T) {
	f, _ := newTestFeed(t)
	mustApply(t, f, FeedEvent{Event: "prompt", SessionID: "loop", Prompt: "go", TS: 4})
	mustApply(t, f, FeedEvent{Event: "loop", SessionID: "loop", LoopStop: true, TS: 6})
	g, err := OpenFeed(f.path)
	if err != nil {
		t.Fatal(err)
	}
	g.now = f.now
	mustApply(t, g, FeedEvent{Event: "loop", SessionID: "loop", WakeIn: 600, TS: 5})
	mustApply(t, g, FeedEvent{Event: "stop", SessionID: "loop", LastMessage: "Stopped.", TS: 7})
	if r := g.rows["loop"]; r.State != FeedDone || r.Looping {
		t.Fatalf("a cancelled loop stays cancelled after reload, got %+v", r)
	}
}
