package watch

// Replies from the wrist into a Claude session (Joe 2026-11-28, "option 1").
// The text reaches the session as a message from ANOTHER Claude session (the
// official peer messaging of Claude Code, the SendMessage tool), not as Joe's
// own typed words: the receiving session treats it as a teammate's request
// within its own permissions. A Remote Control session refuses unsigned user
// events from anything but a trusted device, and that safeguard stays.
//
//	POST /watch/feed/reply  {"id": "<session id>", "text": "..."}  watch token
//	-> 202; the row's reply_status moves to "sending", then "sent" or "failed: ..."
//
// The relay is a short headless `claude -p` that may use ONLY SendMessage,
// addressed to the session's own messaging socket (uds:...), so a name clash
// can never deliver it elsewhere.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/kjhnns/agentd/internal/harness"
)

const (
	feedReplyMax     = 2000
	feedRelayTimeout = 120 * time.Second
	feedRelayMax     = 2  // relay processes at once, all sessions
	feedRelayPerHour = 30 // relays started per hour, all sessions
)

// ErrBusy: a reply for this session is still on its way, or the global
// limits are reached. The handler answers 429.
var ErrBusy = errors.New("busy")

// relayLimits caps the relay processes: one in flight per session, a few at
// once, and a budget per hour.
type relayLimits struct {
	mu       sync.Mutex
	inflight map[string]bool
	running  int
	window   time.Time
	started  int
}

func (l *relayLimits) take(id string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight == nil {
		l.inflight = map[string]bool{}
	}
	if now.Sub(l.window) > time.Hour {
		l.window, l.started = now, 0
	}
	if l.inflight[id] || l.running >= feedRelayMax || l.started >= feedRelayPerHour {
		return false
	}
	l.inflight[id] = true
	l.running++
	l.started++
	return true
}

func (l *relayLimits) give(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inflight, id)
	l.running--
}

// Relay delivers text to the session listening on socket (an absolute path).
type Relay func(ctx context.Context, socket, text string) error

// WithRelay enables POST /watch/feed/reply.
func (f *Feed) WithRelay(r Relay) { f.relay = r }

// socketFor returns the messaging socket the scanner saw for a live session.
func (f *Feed) socketFor(id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.rows[id]
	if r == nil || !r.Live {
		return "", false
	}
	s := f.sockets[id]
	return s, s != ""
}

func (f *Feed) setReplyStatus(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.rows[id]
	if r == nil {
		return
	}
	r.ReplyStatus = clip(status, 160)
	r.ReplyAt = f.now()
	f.seq++
	r.Seq = f.seq
	_ = f.saveLocked()
	f.wakeLocked()
}

// Reply starts the relay of one message and returns at once.
func (f *Feed) Reply(id, text string) error {
	if f.relay == nil {
		return errors.New("replies are off")
	}
	text = strings.TrimSpace(text)
	if text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > feedReplyMax {
		return errors.New("bad text")
	}
	sock, ok := f.socketFor(id)
	if !ok {
		return os.ErrNotExist
	}
	if !f.limits.take(id, f.now()) {
		return ErrBusy
	}
	f.setReplyStatus(id, "sending")
	go func() {
		defer f.limits.give(id)
		ctx, cancel := context.WithTimeout(context.Background(), feedRelayTimeout)
		defer cancel()
		if err := f.relay(ctx, sock, text); err != nil {
			f.setReplyStatus(id, "failed: "+err.Error())
			return
		}
		f.setReplyStatus(id, "sent")
	}()
	return nil
}

func (a *Adapter) handleFeedReply(w http.ResponseWriter, r *http.Request) {
	if a.feed == nil || a.feed.relay == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil || !validSessionID(body.ID) {
		writeErr(w, http.StatusBadRequest, "give id and text")
		return
	}
	switch err := a.feed.Reply(body.ID, body.Text); {
	case errors.Is(err, os.ErrNotExist):
		writeErr(w, http.StatusNotFound, "session not live")
	case errors.Is(err, ErrBusy):
		writeErr(w, http.StatusTooManyRequests, "a reply is still on its way, try again shortly")
	case err != nil:
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "sending"})
	}
}

// ClaudeRelay runs `claude -p` restricted to the SendMessage tool. bin is the
// claude binary, guard the command line of `agentd relay-guard` (see
// RelayGuard), model a small model. The prompt asks for one verbatim send, but
// the GUARD enforces it: a PreToolUse hook that allows exactly one
// SendMessage, to this socket, with exactly this text. Text that tries to
// steer the relay can therefore not reach another session or say anything
// else.
func ClaudeRelay(bin, guard, model string) Relay {
	return func(ctx context.Context, socket, text string) error {
		if !strings.HasPrefix(socket, "/") || strings.ContainsAny(socket, "\n\"'`") {
			return errors.New("bad socket")
		}
		dir, err := os.MkdirTemp("", "feed-relay-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		msg := "Joe (dictated on his Apple Watch, relayed by agentd): " + text
		msgFile := filepath.Join(dir, "message")
		if err := os.WriteFile(msgFile, []byte(msg), 0o600); err != nil {
			return err
		}
		to := "uds:" + socket
		hook, _ := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{
			"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": guard, "timeout": 10}},
		}}}})
		prompt := "You are a message relay. Read nothing else. Call SendMessage exactly once with to = " + to +
			" and as message the text between the markers, word for word, without the markers. Then answer SENT, or FAILED and the error.\n\n" +
			"BEGIN-RELAYED-TEXT\n" + msg + "\nEND-RELAYED-TEXT"
		cmd := exec.CommandContext(ctx, bin, "-p", "--model", model, "--max-turns", "3",
			"--tools", "SendMessage", "--allowedTools", "SendMessage",
			"--strict-mcp-config", "--setting-sources", "user", "--settings", string(hook),
			"--no-session-persistence", prompt)
		cmd.Dir = dir
		// Allow-listed claude environment first, then the relay's own
		// variables (later entries win, so the relay values cannot be shadowed).
		cmd.Env = append(harness.ClaudeChildEnv(), "SESSION_FEED=off",
			"AGENTD_RELAY_TO="+to, "AGENTD_RELAY_MSG_FILE="+msgFile, "AGENTD_RELAY_STATE="+filepath.Join(dir, "sent"))
		// Its own process group, killed whole on timeout, and a bounded wait
		// for pipes a stray child might hold.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.CombinedOutput()
		res := strings.TrimSpace(string(out))
		if _, serr := os.Stat(filepath.Join(dir, "sent")); serr != nil {
			if err != nil {
				return fmt.Errorf("relay: %v: %s", err, clip(oneLine(res), 120))
			}
			return fmt.Errorf("relay did not send: %s", clip(oneLine(res), 120))
		}
		if strings.Contains(strings.ToUpper(res), "FAILED") {
			return fmt.Errorf("relay: %s", clip(oneLine(res), 120))
		}
		return nil
	}
}

// RelayGuard is the PreToolUse hook of a relay run (`agentd relay-guard`).
// It allows one SendMessage whose recipient and text match the env exactly,
// and denies every other call. Exit code 0 with a JSON decision on stdout.
func RelayGuard(stdin io.Reader, stdout io.Writer) int {
	deny := func(why string) int {
		b, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": why}})
		_, _ = stdout.Write(b)
		return 0
	}
	to, msgFile, state := os.Getenv("AGENTD_RELAY_TO"), os.Getenv("AGENTD_RELAY_MSG_FILE"), os.Getenv("AGENTD_RELAY_STATE")
	if to == "" || msgFile == "" || state == "" {
		return deny("relay guard not configured")
	}
	want, err := os.ReadFile(msgFile)
	if err != nil {
		return deny("relay message missing")
	}
	var in struct {
		ToolName  string         `json:"tool_name"`
		ToolInput map[string]any `json:"tool_input"`
	}
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&in); err != nil {
		return deny("bad hook input")
	}
	if in.ToolName != "SendMessage" {
		return deny("only SendMessage")
	}
	str := func(k string) (string, bool) {
		v, ok := in.ToolInput[k]
		if !ok {
			return "", false
		}
		s, ok := v.(string)
		return s, ok
	}
	if got, _ := str("to"); got != to {
		return deny("wrong recipient")
	}
	if got, ok := str("recipient"); ok && got != to {
		return deny("wrong recipient")
	}
	if got, _ := str("message"); strings.TrimSpace(got) != strings.TrimSpace(string(want)) {
		return deny("the message must be the relayed text, word for word")
	}
	// content is the CLI's display copy of message, cut with "…" when long:
	// it must be the start of the exact text.
	if got, ok := str("content"); ok && !strings.HasPrefix(strings.TrimSpace(string(want)), strings.TrimSuffix(strings.TrimSpace(got), "…")) {
		return deny("the message must be the relayed text, word for word")
	}
	// One send only: the marker is created exclusively.
	fh, err := os.OpenFile(state, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return deny("already sent")
	}
	fh.Close()
	b, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": "allow", "permissionDecisionReason": "relay guard: exact match"}})
	_, _ = stdout.Write(b)
	return 0
}
