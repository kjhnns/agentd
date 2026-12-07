package watch

// The agent session feed: one row per Claude Code Remote Control session on
// this host, fed by Claude Code hooks (scripts/hooks/session-feed in clawd),
// read by the Agent app on the phone and the wrist. It is the "agents"
// overview of the Claude terminal: what works, what needs Joe, what is done.
//
//	POST /watch/feed/events   hook event, FEED token, loopback only
//	GET  /watch/feed?after=N&wait=S   rows (+ long-poll), watch token
//	POST /watch/feed/seen     {"id"} or {"all":true}, watch token
//	POST /watch/feed/hide     {"id"}, watch token
//
// The feed is small (tens of rows), so every change rewrites one JSON file and
// every read returns the whole list.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Feed states.
const (
	FeedWorking = "working"
	FeedNeeds   = "needs_input"
	FeedDone    = "done"
	FeedEnded   = "ended"
)

// What a needs_input row waits for.
const (
	NeedApprove  = "approve"
	NeedQuestion = "question"
)

const (
	feedQuietAfter = 20 * time.Minute
	// feedUnconfirmedKeep: how long a hook row may wait for the scanner to
	// confirm it is a Remote Control session. A child process of an rc
	// session (a headless `claude -p`, a test run) inherits
	// CLAUDE_CODE_ENVIRONMENT_KIND=bridge, so its hooks post too; the
	// scanner never confirms such a session (no bridgeSessionId), and its
	// row goes after this time without ever being shown or counted.
	feedUnconfirmedKeep = 10 * time.Minute
	feedEndedKeep       = 24 * time.Hour
	feedDoneKeep        = 7 * 24 * time.Hour
	feedMaxRows         = 200
	feedTextCap         = 280
	feedTitleCap        = 100
	feedMaxEventLen     = 64 << 10
	// feedLoopGrace: how long after its planned wake a looping session may
	// stay quiet before the feed calls the loop over (a wake that never came,
	// or an iteration that runs long without a hook event).
	feedLoopGrace   = 10 * time.Minute
	feedLoopMinWake = 60 * time.Second
	feedLoopMaxWake = time.Hour
)

// FeedSession is one row of the feed.
type FeedSession struct {
	ID            string    `json:"id"`
	Host          string    `json:"host"`
	Project       string    `json:"project"`
	Title         string    `json:"title"`
	LastPrompt    string    `json:"last_prompt,omitempty"`
	State         string    `json:"state"`
	Need          string    `json:"need,omitempty"`
	Detail        string    `json:"detail,omitempty"`
	Activity      string    `json:"activity,omitempty"`
	Unread        bool      `json:"unread"`
	Hidden        bool      `json:"hidden,omitempty"`
	Quiet         bool      `json:"quiet,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	TurnStartedAt time.Time `json:"turn_started_at,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
	Seq           int64     `json:"seq"`
	// LastTS is the hook's clock of the newest event applied (ns). An older
	// event that arrives late is dropped, so a delayed "activity" can never
	// undo a "stop" or a "permission".
	LastTS int64 `json:"last_ts,omitempty"`
	// From the scanner (feed_scan.go): the claude.ai session id (the app
	// opens claude.ai/code/<id>), the number of background processes, and
	// where the title came from.
	BridgeID      string `json:"bridge_id,omitempty"`
	Background    int    `json:"background,omitempty"`
	CustomTitle   bool   `json:"custom_title,omitempty"`
	TitleFromScan bool   `json:"title_from_scan,omitempty"`
	// Live: the scanner saw the session's process in its last complete
	// scan. A live session is never pruned, however old its last change.
	Live bool `json:"live,omitempty"`
	// The last reply from the app (feed_reply.go): "sending", "sent" or
	// "failed: ...", and when.
	ReplyStatus string    `json:"reply_status,omitempty"`
	ReplyAt     time.Time `json:"reply_at,omitempty"`
	// A /loop session (ScheduleWakeup): between two iterations it is idle
	// but not done. Looping is true while it sleeps until its next wake
	// (a new turn clears it); LoopWake is when that wake is planned. The
	// hook clocks LoopSetTS, LastStopTS and PrevStopTS tell whether a wake
	// was set by the turn a stop ends, also when the hook children deliver
	// the two events out of order.
	Looping    bool      `json:"looping,omitempty"`
	LoopWake   time.Time `json:"loop_wake,omitempty"`
	LoopSetTS  int64     `json:"loop_set_ts,omitempty"`
	LastStopTS int64     `json:"last_stop_ts,omitempty"`
	PrevStopTS int64     `json:"prev_stop_ts,omitempty"`
	// pendingNote: a needs_input or done transition happened before the
	// scanner confirmed the session; Observe sends it at confirmation.
	// In memory only.
	pendingNote bool
}

// feedFile is the store's on-disk form: the cursor and the rows.
type feedFile struct {
	Seq  int64          `json:"seq"`
	Rows []*FeedSession `json:"rows"`
}

// FeedEvent is what the hook posts. Fields are the hook's own input, trimmed.
type FeedEvent struct {
	Event       string `json:"event"` // start | prompt | activity | permission | stop | end | loop
	SessionID   string `json:"session_id"`
	Host        string `json:"host"`
	Cwd         string `json:"cwd"`
	Prompt      string `json:"prompt,omitempty"`
	Activity    string `json:"activity,omitempty"`
	Message     string `json:"message,omitempty"`      // permission: the notification text
	LastMessage string `json:"last_message,omitempty"` // stop: the final reply
	TS          int64  `json:"ts,omitempty"`           // hook clock, ns; orders events of one session
	// loop: the ScheduleWakeup call of a /loop session. WakeIn is its delay
	// in seconds; LoopStop is its stop flag (the loop ends).
	WakeIn   int  `json:"wake_in,omitempty"`
	LoopStop bool `json:"loop_stop,omitempty"`
}

// Feed is the store.
type Feed struct {
	mu     sync.Mutex
	path   string
	rows   map[string]*FeedSession
	seq    int64
	wake   chan struct{}
	now    func() time.Time
	notify func(FeedSession)
	dirty  bool // the last save failed; the next call retries it
	// sockets maps a live session to its Claude Code messaging socket (from
	// the scanner); never written to disk or sent to a client.
	sockets map[string]string
	relay   Relay
	limits  relayLimits
	// confirm is on while the scanner runs (RunScanner). Then a row counts as
	// a session only when the scanner has seen its process with a claude.ai
	// id (BridgeID): rows without one are not shown, not notified, and pruned
	// after feedUnconfirmedKeep. Subagents never get a row (the hook skips
	// agent_id), so a loop session with many subagents counts once.
	confirm bool
}

// ConfirmByScanner turns on the confirm rule. Call it before the feed
// serves requests and start RunScanner right after.
func (f *Feed) ConfirmByScanner() {
	f.mu.Lock()
	f.confirm = true
	f.mu.Unlock()
}

// counted reports whether a row is a confirmed session (see Feed.confirm).
func (f *Feed) counted(r *FeedSession) bool { return !f.confirm || r.BridgeID != "" }

// OpenFeed loads the feed file (a missing file is an empty feed).
func OpenFeed(path string) (*Feed, error) {
	f := &Feed{path: path, rows: map[string]*FeedSession{}, wake: make(chan struct{}), sockets: map[string]string{},
		now: func() time.Time { return time.Now().UTC() }}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	// The file is {"seq":N,"rows":[...]}, so a deletion's cursor survives a
	// restart. A file written before 2026-12-06 is a bare array of rows.
	var file feedFile
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '[' {
		err = json.Unmarshal(t, &file.Rows)
	} else {
		err = json.Unmarshal(b, &file)
	}
	if err != nil {
		return nil, fmt.Errorf("feed %s: %w", path, err)
	}
	f.seq = file.Seq
	for _, r := range file.Rows {
		if r.ID == "" {
			continue
		}
		// Live means "seen by THIS process's scanner": a session that ended
		// while agentd was down is not live, and its end keeps its old time.
		r.Live = false
		f.rows[r.ID] = r
		if r.Seq > f.seq {
			f.seq = r.Seq
		}
	}
	return f, nil
}

// OnTransition installs the callback for a row that just became needs_input
// or done. It runs outside the lock, in its own goroutine. Set it before the
// feed serves requests.
func (f *Feed) OnTransition(fn func(FeedSession)) { f.notify = fn }

var feedEvents = map[string]bool{"start": true, "prompt": true, "activity": true, "permission": true, "stop": true, "end": true, "loop": true}

// loopActivity is the status line of a session that sleeps between two
// iterations of a /loop. Box local time: the app shows it as it is.
func loopActivity(wake time.Time) string {
	return "Looping, next run " + wake.In(time.Local).Format("15:04")
}

// loopPending reports whether a wake set after the stop at afterTS is still
// ahead (or inside its grace).
func (r *FeedSession) loopPending(afterTS int64, now time.Time) bool {
	return !r.LoopWake.IsZero() && r.LoopSetTS > afterTS && now.Before(r.LoopWake.Add(feedLoopGrace))
}

// loopExpired: a sleeping loop whose wake (plus grace) has passed.
func (r *FeedSession) loopExpired(now time.Time) bool {
	return r.Looping && r.State == FeedWorking && !now.Before(r.LoopWake.Add(feedLoopGrace))
}

// clearLoop ends the loop. LoopSetTS stays: it orders later loop events.
func (r *FeedSession) clearLoop() {
	r.Looping, r.LoopWake = false, time.Time{}
}

// sleepLoop shows a stopped turn as a loop waiting for its next wake.
func (r *FeedSession) sleepLoop() {
	r.State, r.Need = FeedWorking, ""
	r.Looping, r.Activity = true, loopActivity(r.LoopWake)
	r.Hidden = false
}

// applyLoopLocked folds a ScheduleWakeup event in by its own clock, never by
// LastTS: a newer activity or stop that arrived first must not drop it. It
// reports whether the row changed.
func (f *Feed) applyLoopLocked(r *FeedSession, ev FeedEvent, now time.Time) bool {
	ts := ev.TS
	if ts == 0 {
		ts = now.UnixNano()
	}
	if ts <= r.LoopSetTS {
		return false // an older loop event than the one applied
	}
	r.LoopSetTS = ts
	if ev.LoopStop {
		r.clearLoop()
		return true // LoopSetTS moved: persist it, so a replayed older wake stays out
	}
	d := time.Duration(ev.WakeIn) * time.Second
	if d < feedLoopMinWake {
		d = feedLoopMinWake
	}
	if d > feedLoopMaxWake {
		d = feedLoopMaxWake
	}
	r.LoopWake = now.Add(d)
	// Late: the stop of the turn that set this wake is already applied and
	// nothing newer happened since. That stop made the row done (and may
	// have sent its notice); it is a sleeping loop.
	if r.LastStopTS > ts && ts > r.PrevStopTS && r.LastTS == r.LastStopTS &&
		(r.State == FeedDone || r.State == FeedNeeds && r.Need == NeedQuestion) {
		r.sleepLoop()
		r.Unread = false
		r.pendingNote = false // the held "done" notice is void
	}
	return true
}

// Apply folds one hook event into the feed.
func (f *Feed) Apply(ev FeedEvent) error {
	if !validSessionID(ev.SessionID) {
		return errors.New("bad session_id")
	}
	if !feedEvents[ev.Event] {
		return fmt.Errorf("unknown event %q", ev.Event)
	}
	f.mu.Lock()
	now := f.now()
	r := f.rows[ev.SessionID]
	if r != nil && ev.Event == "loop" {
		if !f.applyLoopLocked(r, ev, now) || !f.counted(r) {
			f.mu.Unlock()
			return nil
		}
		f.seq++
		r.Seq = f.seq
		r.UpdatedAt = now
		err := f.saveLocked()
		f.wakeLocked()
		f.mu.Unlock()
		return err
	}
	if r != nil && ev.TS != 0 && ev.TS <= r.LastTS {
		// Late: a newer event of this session is already applied. A late
		// first prompt still gives the row its title (else it stays hidden).
		if ev.Event == "prompt" && r.Title == "" {
			p := oneLine(ev.Prompt)
			r.Title = clip(p, feedTitleCap)
			if r.LastPrompt == "" {
				r.LastPrompt = clip(p, feedTextCap)
			}
			if !f.counted(r) {
				f.mu.Unlock()
				return nil
			}
			f.seq++
			r.Seq = f.seq
			err := f.saveLocked()
			f.wakeLocked()
			f.mu.Unlock()
			return err
		}
		f.mu.Unlock()
		return nil
	}
	if ev.Event == "end" && r != nil && !f.counted(r) {
		// A session the scanner never confirmed (a headless child) ended:
		// it was never shown, so its row just goes.
		delete(f.rows, ev.SessionID)
		f.mu.Unlock()
		return nil
	}
	if r == nil {
		if ev.Event == "end" {
			f.mu.Unlock()
			return nil // an end for a session we never saw: nothing to close
		}
		r = &FeedSession{ID: ev.SessionID, StartedAt: now, State: FeedDone}
		f.rows[ev.SessionID] = r
	}
	if ev.TS > r.LastTS {
		r.LastTS = ev.TS
	}
	if ev.Host != "" {
		r.Host = clip(ev.Host, 40)
	}
	if ev.Cwd != "" {
		r.Project = clip(filepath.Base(filepath.Clean(ev.Cwd)), 60)
	}
	before := r.State
	switch ev.Event {
	case "start":
		// A new row stays done (idle) until its first prompt. A resumed
		// session keeps what it had.
	case "prompt":
		p := oneLine(ev.Prompt)
		if r.Title == "" {
			r.Title = clip(p, feedTitleCap)
		}
		r.LastPrompt = clip(p, feedTextCap)
		r.State, r.Need, r.Detail, r.Activity = FeedWorking, "", "", ""
		r.TurnStartedAt = now
		r.Hidden = false
		r.Looping = false // a new turn: the loop is awake
	case "activity":
		if r.Looping {
			r.Looping = false // the wake came without a prompt event
			r.TurnStartedAt = now
		}
		if r.State != FeedWorking {
			// A turn without a prompt (a background task reported back).
			r.State, r.Need, r.Detail = FeedWorking, "", ""
			r.TurnStartedAt = now
		}
		r.Activity = clip(oneLine(ev.Activity), 120)
	case "permission":
		r.State, r.Need = FeedNeeds, NeedApprove
		r.Detail = clip(oneLine(ev.Message), feedTextCap)
		r.Activity = ""
		r.Hidden = false
	case "stop":
		r.Activity = ""
		stopTS := ev.TS
		if stopTS == 0 {
			stopTS = now.UnixNano()
		}
		looping := r.loopPending(r.LastStopTS, now)
		r.PrevStopTS, r.LastStopTS = r.LastStopTS, stopTS
		if looping {
			// An iteration of a /loop ended and the next wake is set: the
			// session is not done and asks nothing (a loop goes on by
			// itself), so no notice and no "done" count between wakes.
			r.Detail = leadLine(ev.LastMessage)
			r.sleepLoop()
			break
		}
		r.clearLoop()
		if q := trailingQuestion(ev.LastMessage); q != "" {
			r.State, r.Need, r.Detail = FeedNeeds, NeedQuestion, q
		} else {
			r.State, r.Need, r.Detail = FeedDone, "", leadLine(ev.LastMessage)
		}
		r.Hidden = false
	case "loop":
		// The first event of a row we never saw. The turn goes on; its
		// stop decides.
		f.applyLoopLocked(r, ev, now)
	case "end":
		r.State, r.Need, r.Activity = FeedEnded, "", ""
		r.clearLoop()
	}
	transition := (r.State == FeedNeeds || r.State == FeedDone) && ev.Event != "start" &&
		(before != r.State || ev.Event == "permission" || ev.Event == "stop")
	if !f.counted(r) {
		// Not confirmed as an rc session (yet): kept in memory only, no
		// cursor move, no save, no wake, no notice. If the scanner confirms
		// it, Observe shows it and sends the notice it held back.
		r.pendingNote = transition || r.pendingNote && r.State != FeedWorking
		r.UpdatedAt = now
		f.mu.Unlock()
		return nil
	}
	if transition {
		r.Unread = true
	}
	f.seq++
	r.Seq = f.seq
	r.UpdatedAt = now
	f.pruneLocked(now)
	snap := *r
	err := f.saveLocked()
	f.wakeLocked()
	f.mu.Unlock()
	if transition && f.notify != nil {
		go f.notify(snap)
	}
	return err
}

// Mark sets seen (unread false) or hidden on one row, or seen on all.
func (f *Feed) Mark(id string, all, hide bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	changed := false
	for _, r := range f.rows {
		if !all && r.ID != id {
			continue
		}
		if hide && !r.Hidden {
			r.Hidden, r.Unread = true, false
		} else if !hide && r.Unread {
			r.Unread = false
		} else {
			continue
		}
		f.seq++
		r.Seq = f.seq
		changed = true
	}
	if !changed {
		if !all && f.rows[id] == nil {
			return os.ErrNotExist
		}
		if f.dirty {
			return f.saveLocked() // an earlier mark is in memory only
		}
		return nil
	}
	err := f.saveLocked()
	f.wakeLocked()
	return err
}

// Snapshot returns the visible rows, needs_input first, then working, then
// the rest, newest first inside a group, plus the cursor.
func (f *Feed) Snapshot() ([]FeedSession, int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	out := make([]FeedSession, 0, len(f.rows))
	for _, r := range f.rows {
		if r.Hidden || r.Title == "" || !f.counted(r) {
			continue // a session that never got a prompt, or not an rc session
		}
		c := *r
		c.Quiet = c.State == FeedWorking && c.Background == 0 && !c.Looping && now.Sub(c.UpdatedAt) > feedQuietAfter
		out = append(out, c)
	}
	rank := map[string]int{FeedNeeds: 0, FeedWorking: 1, FeedDone: 2, FeedEnded: 3}
	sort.Slice(out, func(i, j int) bool {
		if rank[out[i].State] != rank[out[j].State] {
			return rank[out[i].State] < rank[out[j].State]
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, f.seq
}

// Wait blocks until the feed moves past after, ctx ends or d elapses.
func (f *Feed) Wait(ctx context.Context, after int64, d time.Duration) {
	f.mu.Lock()
	if f.seq > after {
		f.mu.Unlock()
		return
	}
	wake := f.wake
	f.mu.Unlock()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-wake:
	case <-ctx.Done():
	case <-t.C:
	}
}

func (f *Feed) wakeLocked() {
	close(f.wake)
	f.wake = make(chan struct{})
}

// pruneLocked drops old rows. pruned is true when a counted (visible) row
// went, so the caller moves the cursor.
func (f *Feed) pruneLocked(now time.Time) (pruned bool) {
	drop := func(id string) {
		if f.counted(f.rows[id]) {
			pruned = true
		}
		delete(f.rows, id)
	}
	for id, r := range f.rows {
		if r.Live {
			continue
		}
		if !f.counted(r) {
			// Never confirmed by the scanner: no rc session. StartedAt is
			// when the hook row was made (UpdatedAt moves with every event).
			if now.Sub(r.StartedAt) > feedUnconfirmedKeep {
				drop(id)
			}
			continue
		}
		age := now.Sub(r.UpdatedAt)
		if (r.State == FeedEnded || r.Hidden) && age > feedEndedKeep ||
			r.State != FeedWorking && age > feedDoneKeep {
			drop(id)
		}
	}
	if len(f.rows) <= feedMaxRows {
		return
	}
	// Over the cap: drop unconfirmed rows first, then the oldest. A live
	// row is never dropped (before, a live idle session with an old status
	// time was the "oldest" row and was dropped right after each scan).
	rows := make([]*FeedSession, 0, len(f.rows))
	for _, r := range f.rows {
		if !r.Live {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		ci, cj := f.counted(rows[i]), f.counted(rows[j])
		if ci != cj {
			return !ci
		}
		return rows[i].UpdatedAt.Before(rows[j].UpdatedAt)
	})
	for i := 0; i < len(rows) && len(f.rows) > feedMaxRows; i++ {
		drop(rows[i].ID)
	}
	return
}

func (f *Feed) saveLocked() (err error) {
	if f.path == "" {
		return nil
	}
	defer func() { f.dirty = err != nil }()
	rows := make([]*FeedSession, 0, len(f.rows))
	for _, r := range f.rows {
		if f.counted(r) {
			rows = append(rows, r) // unconfirmed rows stay in memory only
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	b, err := json.Marshal(feedFile{Seq: f.seq, Rows: rows})
	if err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}

func validSessionID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// plainLine drops the markdown decoration a reply line often carries.
func plainLine(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "#>-*• ")
	s = strings.NewReplacer("**", "", "__", "", "`", "").Replace(s)
	return oneLine(s)
}

// paragraphs splits a reply into its non-empty paragraphs, code blocks and
// tables left out.
func paragraphs(msg string) []string {
	var out []string
	var cur []string
	inCode := false
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.Join(cur, " "))
			cur = nil
		}
	}
	for _, ln := range strings.Split(msg, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "```") {
			inCode = !inCode
			flush()
			continue
		}
		if inCode || strings.HasPrefix(t, "|") {
			continue
		}
		if t == "" {
			flush()
			continue
		}
		if p := plainLine(t); p != "" {
			cur = append(cur, p)
		}
	}
	flush()
	return out
}

// trailingQuestion returns the last paragraph when it asks something: it ends
// with "?" or one of its last two lines does (a numbered list of questions).
func trailingQuestion(msg string) string {
	ps := paragraphs(msg)
	if len(ps) == 0 {
		return ""
	}
	last := ps[len(ps)-1]
	if strings.HasSuffix(last, "?") {
		return clip(last, feedTextCap)
	}
	// "Your decisions" style: a short heading paragraph followed by a list
	// whose items end with "?" were joined into one paragraph above; look at
	// the raw lines too.
	lines := strings.Split(strings.TrimSpace(msg), "\n")
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-3; i-- {
		if p := plainLine(lines[i]); strings.HasSuffix(p, "?") {
			return clip(p, feedTextCap)
		}
	}
	return ""
}

// leadLine is the first paragraph of a reply, the line that says what happened.
func leadLine(msg string) string {
	ps := paragraphs(msg)
	if len(ps) == 0 {
		return ""
	}
	return clip(ps[0], feedTextCap)
}

// ---- HTTP ----

// WithFeed attaches the session feed and the token its hook posts with.
func (a *Adapter) WithFeed(f *Feed, hookToken string) *Adapter {
	a.feed, a.feedToken = f, hookToken
	return a
}

// isLoopback reports a direct request from this host. A request through the
// public proxy carries X-Forwarded-For and never counts.
func isLoopback(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (a *Adapter) handleFeedEvent(w http.ResponseWriter, r *http.Request) {
	if a.feed == nil || a.feedToken == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLoopback(r) {
		http.NotFound(w, r)
		return
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(a.feedToken)) != 1 {
		if a.fails.note(a.now()) {
			http.Error(w, "too many attempts", http.StatusTooManyRequests)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var ev FeedEvent
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, feedMaxEventLen)).Decode(&ev); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if err := a.feed.Apply(ev); err != nil {
		log.Printf("watch: feed event %q: %v", ev.Event, err)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *Adapter) handleFeed(w http.ResponseWriter, r *http.Request) {
	if a.feed == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	waitS, _ := strconv.Atoi(q.Get("wait"))
	// after=0 is a real cursor (an empty feed), so wait whenever it is given.
	if q.Has("after") && waitS > 0 {
		d := time.Duration(waitS) * time.Second
		if d > a.maxWait {
			d = a.maxWait
		}
		a.feed.Wait(r.Context(), after, d)
	}
	rows, latest := a.feed.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": rows, "latest_seq": latest, "server_time": a.now(),
	})
}

func (a *Adapter) handleFeedMark(hide bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.feed == nil {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ID  string `json:"id"`
			All bool   `json:"all"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "bad json")
			return
		}
		if (body.All && hide) || (!body.All && !validSessionID(body.ID)) {
			writeErr(w, http.StatusBadRequest, "give an id")
			return
		}
		if err := a.feed.Mark(body.ID, body.All, hide); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeErr(w, http.StatusNotFound, "no such session")
				return
			}
			writeErr(w, http.StatusInternalServerError, "feed not saved")
			return
		}
		_, latest := a.feed.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{"latest_seq": latest})
	}
}

// FeedNotice is the one-line text a transition sends to the phone.
func FeedNotice(s FeedSession) string {
	where := s.Host
	if s.Project != "" {
		where += " · " + s.Project
	}
	head := "Done"
	switch {
	case s.State == FeedNeeds && s.Need == NeedApprove:
		head = "Needs you: approve"
	case s.State == FeedNeeds:
		head = "Needs you"
	}
	text := head + ": " + s.Title + " (" + where + ")"
	if s.Detail != "" {
		text += "\n" + s.Detail
	}
	return text
}
