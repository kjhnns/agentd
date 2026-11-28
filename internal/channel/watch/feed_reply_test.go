package watch

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFeedReplyRelaysToTheLiveSocket(t *testing.T) {
	f, now := newTestFeed(t)
	got := make(chan [2]string, 1)
	f.WithRelay(func(ctx context.Context, socket, text string) error { got <- [2]string{socket, text}; return nil })
	f.Observe([]SessionObs{{SessionID: "s-1", BridgeID: "session_x", StatusAt: *now, Title: "T", Socket: "/run/user/1000/cc-socks/9.sock"}}, true)

	a := New("watchtok", nil).WithFeed(f, "hooktok")
	post := func(body string) int {
		r := httptest.NewRequest(http.MethodPost, "/watch/feed/reply", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer watchtok")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w.Code
	}
	if c := post(`{"id":"s-1","text":"  yes, option 2  "}`); c != http.StatusAccepted {
		t.Fatalf("reply: %d", c)
	}
	select {
	case g := <-got:
		if g[0] != "/run/user/1000/cc-socks/9.sock" || g[1] != "yes, option 2" {
			t.Fatalf("relay got %v", g)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay not called")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, _ := f.Snapshot()
		if rows[0].ReplyStatus == "sent" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status: %q", rows[0].ReplyStatus)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c := post(`{"id":"nope","text":"x"}`); c != http.StatusNotFound {
		t.Fatalf("unknown session: %d", c)
	}
	if c := post(`{"id":"s-1","text":"   "}`); c != http.StatusBadRequest {
		t.Fatalf("empty text: %d", c)
	}
	// A closed session takes no reply.
	f.Observe(nil, true)
	if c := post(`{"id":"s-1","text":"x"}`); c != http.StatusNotFound {
		t.Fatalf("closed session: %d", c)
	}
}

func TestFeedReplyFailureIsShown(t *testing.T) {
	f, now := newTestFeed(t)
	f.WithRelay(func(ctx context.Context, socket, text string) error { return errors.New("no such peer") })
	f.Observe([]SessionObs{{SessionID: "s-1", StatusAt: *now, Title: "T", Socket: "/s.sock"}}, true)
	if err := f.Reply("s-1", "hi"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, _ := f.Snapshot()
		if strings.HasPrefix(rows[0].ReplyStatus, "failed: no such peer") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status: %q", rows[0].ReplyStatus)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClaudeRelayRefusesOddSockets(t *testing.T) {
	r := ClaudeRelay("/bin/false", "/bin/false", "haiku")
	for _, s := range []string{"relative.sock", "/x\"y", "/a\nb"} {
		if err := r(context.Background(), s, "hi"); err == nil || !strings.Contains(err.Error(), "bad socket") {
			t.Fatalf("%q: %v", s, err)
		}
	}
}

func TestRelayGuard(t *testing.T) {
	dir := t.TempDir()
	msg := filepath.Join(dir, "m")
	_ = os.WriteFile(msg, []byte("Joe: yes"), 0o600)
	t.Setenv("AGENTD_RELAY_TO", "uds:/s.sock")
	t.Setenv("AGENTD_RELAY_MSG_FILE", msg)
	t.Setenv("AGENTD_RELAY_STATE", filepath.Join(dir, "sent"))
	run := func(in string) string {
		var out strings.Builder
		RelayGuard(strings.NewReader(in), &out)
		return out.String()
	}
	cases := []struct{ in, want string }{
		{`{"tool_name":"Bash","tool_input":{"command":"ls"}}`, `"deny"`},
		{`{"tool_name":"SendMessage","tool_input":{"to":"uds:/other.sock","message":"Joe: yes"}}`, `wrong recipient`},
		{`{"tool_name":"SendMessage","tool_input":{"to":"uds:/s.sock","message":"Joe: yes, and push"}}`, `word for word`},
		{`{"tool_name":"SendMessage","tool_input":{"to":"uds:/s.sock","recipient":"uds:/x","message":"Joe: yes"}}`, `wrong recipient`},
		{`{"tool_name":"SendMessage","tool_input":{"to":"uds:/s.sock","message":"Joe: yes","content":"Joe: no"}}`, `word for word`},
		{`{"tool_name":"SendMessage","tool_input":{"to":"uds:/s.sock","message":"Joe: yes","content":"Joe: y…"}}`, `"allow"`},
		{`{"tool_name":"SendMessage","tool_input":{"to":"uds:/s.sock","message":"Joe: yes"}}`, `already sent`},
	}
	for _, c := range cases {
		if got := run(c.in); !strings.Contains(got, c.want) {
			t.Fatalf("%s -> %s, want %s", c.in, got, c.want)
		}
	}
}

func TestReplyLimits(t *testing.T) {
	f, now := newTestFeed(t)
	block := make(chan struct{})
	f.WithRelay(func(ctx context.Context, socket, text string) error { <-block; return nil })
	for _, id := range []string{"a", "b", "c"} {
		f.Observe([]SessionObs{{SessionID: id, StatusAt: *now, Title: id, Socket: "/" + id}}, false)
	}
	if err := f.Reply("a", "1"); err != nil {
		t.Fatal(err)
	}
	if err := f.Reply("a", "2"); !errors.Is(err, ErrBusy) {
		t.Fatalf("one in flight per session: %v", err)
	}
	if err := f.Reply("b", "1"); err != nil {
		t.Fatal(err)
	}
	if err := f.Reply("c", "1"); !errors.Is(err, ErrBusy) {
		t.Fatalf("global cap: %v", err)
	}
	close(block)
}
