package watch

// The feed scanner: Claude Code keeps one state file per running session in
// ~/.claude/sessions/<pid>.json (status busy|idle, cwd, and for a Remote
// Control session its claude.ai id). The hooks only report what happens AFTER
// they were installed and miss background work; the scanner fills that gap so
// the feed lists the same sessions as the Claude app, with the same
// working/idle state:
//   - every live rc session gets a row, titled by its custom title (a rename
//     in the app) or else its first prompt;
//   - busy, or idle with a background child process (a run_in_background
//     shell), counts as working;
//   - a session whose process is gone is ended.
// Needs-you and done-with-a-reply still come from the hooks.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// SessionObs is what the scanner saw of one live session.
type SessionObs struct {
	SessionID  string
	BridgeID   string
	Host       string
	Cwd        string
	Busy       bool
	Background int
	StatusAt   time.Time // when the CLI last wrote its status
	StartedAt  time.Time
	Title      string // custom title, else the first prompt
	TitleIsSet bool   // Title is a custom title (a rename wins over everything)
	Socket     string // the session's messaging socket (for replies)
}

// Observe folds one scan into the feed. When the scan was complete, rows of
// sessions not in live are ended (an incomplete scan ends nothing). The hooks
// own the notification moments; Observe only sends one a hook event raised
// before the session was confirmed (pendingNote).
func (f *Feed) Observe(live []SessionObs, complete bool) {
	f.mu.Lock()
	var notes []FeedSession
	defer func() {
		f.mu.Unlock()
		if f.notify != nil {
			for _, n := range notes {
				go f.notify(n)
			}
		}
	}()
	now := f.now()
	seen := map[string]bool{}
	bridgeOf := map[string]string{} // claude.ai id -> the live session id
	changed := false
	live = onePerBridge(live)
	for _, o := range live {
		if !validSessionID(o.SessionID) {
			continue
		}
		seen[o.SessionID] = true
		if o.Socket != "" {
			f.sockets[o.SessionID] = o.Socket
		}
		r := f.rows[o.SessionID]
		if r == nil {
			r = &FeedSession{ID: o.SessionID, StartedAt: o.StartedAt, State: FeedDone, UpdatedAt: o.StatusAt}
			if r.StartedAt.IsZero() {
				r.StartedAt = now
			}
			f.rows[o.SessionID] = r
			changed = true
		}
		before := *r
		r.Live = true
		if o.Host != "" {
			r.Host = clip(o.Host, 40)
		}
		if o.Cwd != "" {
			r.Project = clip(filepath.Base(filepath.Clean(o.Cwd)), 60)
		}
		if o.BridgeID != "" && validBridgeID(o.BridgeID) {
			r.BridgeID = o.BridgeID
			bridgeOf[o.BridgeID] = o.SessionID
		}
		// The scan's title always wins over a hook's prompt title: the hook
		// may only have seen a later prompt of an older session.
		// A known rename stays while a restarted scanner catches up.
		if o.Title != "" && (o.TitleIsSet || !r.CustomTitle) {
			r.Title = clip(oneLine(o.Title), feedTitleCap)
			r.CustomTitle = o.TitleIsSet
			r.TitleFromScan = true
		}
		prevBg := r.Background
		r.Background = o.Background
		// A busy/idle status older than the newest hook event says nothing
		// new. Background processes are seen live, so they always count.
		fresh := r.LastTS == 0 || o.StatusAt.UnixNano() > r.LastTS
		switch {
		case o.Busy && fresh:
			if r.Looping {
				// The wake came: a new turn of the loop runs.
				r.Looping, r.Activity = false, ""
				r.TurnStartedAt = now
			}
			if r.State != FeedWorking && !(r.State == FeedNeeds && r.Need == NeedApprove) {
				r.State, r.Need, r.Detail = FeedWorking, "", ""
				r.TurnStartedAt = now
			}
		case r.loopExpired(now):
			// A sleeping loop whose wake (plus grace) passed with no new
			// turn: the loop stopped without saying so. Done, with one
			// notice. A background shell that still runs turns the row back
			// to working on the next scan, as for any finished turn. (A
			// stale busy status says nothing new and does not block this.)
			r.clearLoop()
			r.State, r.Activity = FeedDone, ""
			r.Unread = true
			r.pendingNote = false
			notes = append(notes, *r)
		case o.Background > 0:
			// Only a row the shell alone keeps working gets the marker; an
			// active turn keeps its own activity (and its hook freshness).
			if r.State == FeedDone || r.State == FeedEnded {
				r.State, r.Activity = FeedWorking, backgroundActivity
				r.TurnStartedAt = now
			}
		case o.Busy:
			// A stale busy with no background work: nothing new to say.
		case r.Looping && r.State == FeedWorking:
			// Idle between two iterations of a /loop, wake still ahead:
			// working.
		default:
			// Idle. A working row ends when the CLI says so after the last
			// hook event, or when it was working only because of a
			// background shell that has now exited (a new prompt clears
			// that marker, so an active turn is never ended this way).
			bgOnly := prevBg > 0 && r.Activity == backgroundActivity
			if r.State == FeedEnded || r.State == FeedWorking && (fresh || bgOnly) {
				r.State, r.Activity = FeedDone, ""
			}
		}
		if before.BridgeID == "" && r.BridgeID != "" && r.pendingNote {
			// Confirmed now: send the notice a hook event held back.
			r.pendingNote = false
			if r.State == FeedNeeds || r.State == FeedDone {
				r.Unread = true
				notes = append(notes, *r)
			}
		}
		if *r != before {
			f.seq++
			r.Seq = f.seq
			if r.UpdatedAt.IsZero() || r.State != before.State {
				r.UpdatedAt = now
			}
			changed = true
		}
	}
	for id, r := range f.rows {
		// One claude.ai session, one row: after /clear or a resume the CLI
		// gives the same rc session a new session id; the old row goes.
		if cur, ok := bridgeOf[r.BridgeID]; ok && cur != id && !seen[id] {
			delete(f.rows, id)
			delete(f.sockets, id)
			f.seq++
			changed = true
			continue
		}
		wasLive := r.Live
		if complete && !seen[r.ID] && r.Live {
			r.Live = false
			delete(f.sockets, r.ID)
			changed = true
		}
		if complete && !seen[r.ID] && r.State != FeedEnded && r.BridgeID != "" {
			r.State, r.Need, r.Activity, r.Background = FeedEnded, "", "", 0
			f.seq++
			r.Seq = f.seq
			if wasLive {
				// Seen ending now. A session that ended while agentd was
				// down keeps its last time (it must not count as today's).
				r.UpdatedAt = now
			}
			changed = true
		}
	}
	// Prune on every scan, so unconfirmed rows go on time even when no
	// live row changed.
	if f.pruneLocked(now) {
		f.seq++ // a row left the list: clients must see a new cursor
		changed = true
	}
	if changed {
		_ = f.saveLocked()
		f.wakeLocked()
	}
}

const backgroundActivity = "Background task running"

// onePerBridge keeps one observation per claude.ai id: the newest process
// (StartedAt), then the larger session id. Two processes of one rc session
// (an overlap during a resume) are one session.
func onePerBridge(live []SessionObs) []SessionObs {
	best := map[string]int{}
	out := make([]SessionObs, 0, len(live))
	for _, o := range live {
		if o.BridgeID == "" {
			out = append(out, o)
			continue
		}
		i, ok := best[o.BridgeID]
		if !ok {
			best[o.BridgeID] = len(out)
			out = append(out, o)
			continue
		}
		c := out[i]
		if o.StartedAt.After(c.StartedAt) || o.StartedAt.Equal(c.StartedAt) && o.SessionID > c.SessionID {
			out[i] = o
		}
	}
	return out
}

func validBridgeID(id string) bool {
	return strings.HasPrefix(id, "session_") && validSessionID(id)
}

// Scanner reads Claude Code's session files on this host.
type Scanner struct {
	SessionsDir string // ~/.claude/sessions
	ProjectsDir string // ~/.claude/projects
	Host        string
	Proc        string // /proc
	titles      map[string]*titleCache
	// MaxReadPerScan bounds the transcript bytes read per session per scan;
	// a long transcript is caught up over several scans.
	MaxReadPerScan int64
}

const (
	scanBrokenAfter = time.Minute // an unparseable session file older than this is ignored
	scanMaxLine     = 1 << 20     // a longer transcript line is skipped, never buffered whole
	scanTitleKeep   = 200         // runes of a title kept in the cache
)

type titleCache struct {
	path   string
	offset int64
	first  string
	custom string
}

// NewScanner scans the given home directory's Claude Code state.
func NewScanner(home, host string) *Scanner {
	return &Scanner{
		SessionsDir: filepath.Join(home, ".claude", "sessions"),
		ProjectsDir: filepath.Join(home, ".claude", "projects"),
		Host:        host,
		Proc:        "/proc",
		titles:      map[string]*titleCache{},

		MaxReadPerScan: 8 << 20,
	}
}

type sessionFile struct {
	PID             json.Number `json:"pid"`
	SessionID       string      `json:"sessionId"`
	Cwd             string      `json:"cwd"`
	StartedAt       json.Number `json:"startedAt"`
	ProcStart       json.Number `json:"procStart"`
	Status          string      `json:"status"`
	StatusUpdatedAt json.Number `json:"statusUpdatedAt"`
	UpdatedAt       json.Number `json:"updatedAt"`
	BridgeSessionID string      `json:"bridgeSessionId"`
	MessagingSocket string      `json:"messagingSocketPath"`
}

func msTime(n json.Number) time.Time {
	v, err := n.Int64()
	if err != nil || v <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

// Scan lists the live Remote Control sessions. complete is false when a
// directory or a session file could not be read: then nothing may be taken
// as gone.
func (s *Scanner) Scan() (out []SessionObs, complete bool) {
	ents, err := os.ReadDir(s.SessionsDir)
	if err != nil {
		return nil, false
	}
	children, ok := s.childCounts()
	complete = ok
	live := map[string]bool{}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.SessionsDir, e.Name()))
		if err != nil {
			if !os.IsNotExist(err) {
				complete = false
			}
			continue
		}
		if len(b) > 64<<10 {
			continue
		}
		var sf sessionFile
		if json.Unmarshal(b, &sf) != nil {
			// Most likely caught mid-write: then nothing may be taken as
			// gone. A file that stays broken for a minute is residue of a
			// crash and must not block every later scan.
			if info, err := e.Info(); err != nil || time.Since(info.ModTime()) < scanBrokenAfter {
				complete = false
			}
			continue
		}
		if sf.BridgeSessionID == "" || !validSessionID(sf.SessionID) || string(sf.ProcStart) == "" {
			continue
		}
		pid, err := sf.PID.Int64()
		if err != nil || pid <= 0 {
			continue
		}
		alive, known := s.alive(pid, string(sf.ProcStart))
		if !known {
			complete = false // cannot tell: do not end it either
			continue
		}
		if !alive {
			continue
		}
		live[sf.SessionID] = true
		statusAt := msTime(sf.StatusUpdatedAt)
		if statusAt.IsZero() {
			statusAt = msTime(sf.UpdatedAt)
		}
		o := SessionObs{
			SessionID: sf.SessionID, BridgeID: sf.BridgeSessionID, Host: s.Host, Cwd: sf.Cwd,
			Busy: sf.Status == "busy", Background: children[pid], StatusAt: statusAt,
			StartedAt: msTime(sf.StartedAt),
		}
		if strings.HasPrefix(sf.MessagingSocket, "/") {
			o.Socket = sf.MessagingSocket
		}
		o.Title, o.TitleIsSet = s.title(sf.SessionID)
		out = append(out, o)
	}
	for sid := range s.titles {
		if !live[sid] {
			delete(s.titles, sid) // a closed session's cache goes
		}
	}
	return out, complete
}

// alive checks the pid runs AND is the same process (start time in clock
// ticks, field 22 of /proc/<pid>/stat), so a reused pid does not count.
// known is false when the process could not be read for another reason
// than "it does not exist".
func (s *Scanner) alive(pid int64, procStart string) (alive, known bool) {
	b, err := os.ReadFile(filepath.Join(s.Proc, strconv.FormatInt(pid, 10), "stat"))
	if os.IsNotExist(err) {
		return false, true
	}
	if err != nil {
		return false, false
	}
	f := statFields(b)
	return len(f) > 21 && f[21] == procStart, true
}

// statFields splits /proc/<pid>/stat; field 2 (comm) may hold spaces and
// parentheses, so the split starts after its closing parenthesis.
func statFields(b []byte) []string {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return nil
	}
	head := strings.Fields(string(b[:bytes.IndexByte(b, '(')]))
	return append(append(head, "comm"), strings.Fields(string(b[i+1:]))...)
}

// childCounts maps a pid to its number of background shells: live (not
// zombie) children that run a Claude Code shell snapshot. MCP servers and
// other helpers do not count.
func (s *Scanner) childCounts() (map[int64]int, bool) {
	out := map[int64]int{}
	ents, err := os.ReadDir(s.Proc)
	if err != nil {
		return out, false
	}
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.Proc, e.Name(), "stat"))
		if err != nil {
			continue
		}
		f := statFields(b)
		if len(f) <= 3 || f[2] == "Z" || f[2] == "X" {
			continue
		}
		pp, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil || pp <= 1 {
			continue
		}
		cmd, err := os.ReadFile(filepath.Join(s.Proc, e.Name(), "cmdline"))
		if err != nil || !bytes.Contains(cmd, []byte(".claude/shell-snapshots/")) {
			continue
		}
		out[pp]++
	}
	return out, true
}

// title returns the session's custom title (its newest rename) or else its
// first real prompt. Transcripts grow to tens of MB, so it reads only the
// bytes appended since the last scan.
func (s *Scanner) title(sid string) (string, bool) {
	tc := s.titles[sid]
	if tc == nil {
		m, _ := filepath.Glob(filepath.Join(s.ProjectsDir, "*", sid+".jsonl"))
		if len(m) == 0 {
			return "", false
		}
		tc = &titleCache{path: m[0]}
		s.titles[sid] = tc
	}
	f, err := os.Open(tc.path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() < tc.offset {
		tc.offset, tc.first, tc.custom = 0, "", "" // rewritten: start over
	}
	if _, err := f.Seek(tc.offset, 0); err != nil {
		return "", false
	}
	rd := bufio.NewReaderSize(io.LimitReader(f, s.MaxReadPerScan), 64<<10)
	var line []byte
	skipping := false
	for {
		chunk, err := rd.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			// A long line: keep at most scanMaxLine of it, skip the rest.
			tc.offset += int64(len(chunk))
			if !skipping && len(line)+len(chunk) <= scanMaxLine {
				line = append(line, chunk...)
			} else {
				skipping, line = true, nil
			}
			continue
		}
		if err != nil {
			// End of file or of this scan's budget. The bytes of a partial
			// line that were counted are re-read next time.
			if !skipping {
				tc.offset -= int64(len(line))
			}
			break
		}
		tc.offset += int64(len(chunk))
		if skipping {
			skipping, line = false, nil
			continue
		}
		line = append(line, chunk...)
		if bytes.Contains(line, []byte(`"custom-title"`)) {
			var e struct {
				Type        string `json:"type"`
				CustomTitle string `json:"customTitle"`
			}
			if json.Unmarshal(line, &e) == nil && e.Type == "custom-title" && strings.TrimSpace(e.CustomTitle) != "" {
				tc.custom = clip(oneLine(e.CustomTitle), scanTitleKeep)
			}
		} else if tc.first == "" && bytes.Contains(line, []byte(`"type":"user"`)) {
			tc.first = clip(firstPrompt(line), scanTitleKeep)
		}
		line = nil
	}
	if tc.custom != "" {
		return tc.custom, true
	}
	return tc.first, false
}

// firstPrompt is the text of a user line when it is a real prompt (not a
// tool result, a hook, a meta line or a task notification).
func firstPrompt(line []byte) string {
	var e struct {
		Type    string `json:"type"`
		IsMeta  bool   `json:"isMeta"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "user" || e.IsMeta {
		return ""
	}
	var text string
	var str string
	if json.Unmarshal(e.Message.Content, &str) == nil {
		text = str
	} else {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(e.Message.Content, &parts) != nil {
			return ""
		}
		for _, p := range parts {
			if p.Type == "text" {
				text += " " + p.Text
			}
		}
	}
	text = oneLine(text)
	if text == "" || strings.HasPrefix(text, "<") {
		return ""
	}
	return text
}

// RunScanner observes the sessions every interval until ctx ends.
func (f *Feed) RunScanner(ctx context.Context, s *Scanner, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		f.Observe(s.Scan())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
