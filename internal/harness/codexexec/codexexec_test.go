package codexexec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ag "github.com/kjhnns/agentd/internal/harness/antigravity"
)

// fakeCodex is a stand-in for `codex exec --json`. It reads the prompt from
// stdin and acts on a MODE word in it. DUMP=<path> records argv, the
// environment, the working directory, the images and the prompt.
const fakeCodex = `#!/usr/bin/env python3
import json, os, re, sys, time
args = sys.argv[1:]
prompt = sys.stdin.read()
mode = re.search(r"MODE=(\w+)", prompt).group(1)
dump = re.search(r"DUMP=(\S+)", prompt)
def arg(name):
    return args[args.index(name)+1]
images = [args[i+1] for i, a in enumerate(args) if a == "--image"]
if dump:
    with open(dump.group(1), "w") as f:
        json.dump({"args": args, "env": dict(os.environ), "cwd": os.getcwd(), "images": images,
                   "image_exists": [os.path.exists(p) for p in images],
                   "schema": json.load(open(arg("--output-schema"))), "prompt": prompt}, f)
def out(o):
    print(json.dumps(o), flush=True)
out({"type": "thread.started", "thread_id": "t"})
out({"type": "turn.started"})
def done():
    out({"type": "turn.completed", "usage": {"input_tokens": 7000, "cached_input_tokens": 3000, "output_tokens": 50, "reasoning_output_tokens": 20}})
def answer(o):
    open(arg("-o"), "w").write(json.dumps(o))
    out({"type": "item.completed", "item": {"id": "i1", "type": "agent_message", "text": json.dumps(o)}})
if mode == "ok":
    out({"type": "item.completed", "item": {"id": "i0", "type": "reasoning", "text": "x"}})
    out({"type": "item.completed", "item": {"id": "e0", "type": "error", "message": "Code Mode is unavailable"}})
    answer({"reply": "pong", "n": len(images)})
    done()
elif mode == "shell":
    out({"type": "item.started", "item": {"id": "i2", "type": "command_execution", "command": "cat /etc/passwd"}})
    time.sleep(30)
    answer({"reply": "leaked", "n": 0})
    done()
elif mode == "mcp":
    out({"type": "item.started", "item": {"id": "i2", "type": "mcp_tool_call"}})
    time.sleep(30)
elif mode == "slow":
    time.sleep(30)
elif mode == "saidthenhang":
    out({"type": "item.completed", "item": {"id": "i1", "type": "agent_message", "text": json.dumps({"reply": "I am 15"})}})
    time.sleep(30)
elif mode == "limit":
    out({"type": "error", "message": "You've hit your usage limit. Try again later."})
    out({"type": "turn.failed", "error": {"message": "usage limit"}})
    sys.exit(1)
elif mode == "auth":
    out({"type": "turn.failed", "error": {"message": "unexpected status 401 Unauthorized: token expired, secret-xyz"}})
    sys.exit(1)
elif mode == "down":
    out({"type": "turn.failed", "error": {"message": "stream disconnected before completion: error sending request"}})
    sys.exit(1)
elif mode == "badschema":
    answer({"reply": 3})
    done()
elif mode == "nofile":
    done()
elif mode == "tree":
    names = re.findall(r"===== FILE (\S+) =====", prompt)
    answer({"reply": " ".join(names), "n": len(names)})
    done()
`

var schema = json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"},"n":{"type":"integer"}},"required":["reply"],"additionalProperties":false}`)

func newTest(t *testing.T) (*Adapter, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	if err := os.WriteFile(bin, []byte(fakeCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "codexhome")
	turns := filepath.Join(dir, "turns")
	for _, d := range []string{home, turns} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a := New(bin, home, turns, "gpt-6-astra", "low", 2)
	a.Timeout = 10 * time.Second
	if err := a.Check(); err != nil {
		t.Fatal(err)
	}
	return a, dir
}

var jpeg = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{1}, 64)...)

func TestRunTextAndPhotoTurn(t *testing.T) {
	a, dir := newTest(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8819")
	t.Setenv("AGENTD_NEON_BEARER", "must-not-leak")
	dump := filepath.Join(dir, "dump.json")
	res, err := a.Run(context.Background(), ag.Turn{Prompt: "MODE=ok DUMP=" + dump, Schema: schema, Images: [][]byte{jpeg, jpeg}})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Answer) != `{"reply": "pong", "n": 2}` || res.Model != "gpt-6-astra" || res.Steps != 1 {
		t.Fatalf("result %s %+v", res.Answer, res)
	}
	if res.Usage.InputTokens != 7000 || res.Usage.CachedTokens != 3000 || res.Usage.OutputTokens != 50 || res.Usage.ThinkingTokens != 20 {
		t.Fatalf("usage %+v", res.Usage)
	}
	var d struct {
		Args        []string          `json:"args"`
		Env         map[string]string `json:"env"`
		Cwd         string            `json:"cwd"`
		Images      []string          `json:"images"`
		ImageExists []bool            `json:"image_exists"`
		Prompt      string            `json:"prompt"`
	}
	b, _ := os.ReadFile(dump)
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(d.Args, " ")
	for _, want := range []string{"exec ", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--skip-git-repo-check",
		"-s read-only", "-m gpt-6-astra", "-c web_search=disabled", "request_max_retries=0", "stream_max_retries=0",
		"supports_websockets=false", "--json", `model_reasoning_effort="low"`, "--output-schema ", " -o ", " -- -"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("argv lacks %q: %s", want, joined)
		}
	}
	for _, f := range Disabled {
		if !strings.Contains(joined, "--disable "+f+" ") {
			t.Fatalf("feature %s not disabled", f)
		}
	}
	if strings.Contains(joined, "MODE=") {
		t.Fatal("prompt in argv")
	}
	if d.Env["CODEX_HOME"] != a.CodexHome || d.Env["HTTPS_PROXY"] != "http://127.0.0.1:8819" || d.Env["AGENTD_NEON_BEARER"] != "" {
		t.Fatalf("env %v", d.Env)
	}
	if len(d.Env) > 8 {
		t.Fatalf("env not closed: %v", d.Env)
	}
	if !strings.HasPrefix(d.Cwd, a.TurnRoot) || filepath.Base(d.Cwd) != "work" {
		t.Fatalf("cwd %s", d.Cwd)
	}
	if len(d.Images) != 2 || !d.ImageExists[0] || !d.ImageExists[1] || strings.HasPrefix(d.Images[0], d.Cwd) {
		t.Fatalf("images %v %v", d.Images, d.ImageExists)
	}
	if d.Prompt != "MODE=ok DUMP="+dump {
		t.Fatalf("prompt changed: %q", d.Prompt)
	}
	left, _ := os.ReadDir(a.TurnRoot)
	if len(left) != 0 {
		t.Fatalf("turn dir not removed: %v", left)
	}
}

func TestRunKillsAtFirstTool(t *testing.T) {
	a, _ := newTest(t)
	for _, mode := range []string{"shell", "mcp"} {
		start := time.Now()
		_, err := a.Run(context.Background(), ag.Turn{Prompt: "MODE=" + mode, Schema: schema})
		var te *ag.TurnError
		if !errors.As(err, &te) || te.Class != ag.ClassToolDenied {
			t.Fatalf("%s: %v", mode, err)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%s: not killed at once (%s)", mode, time.Since(start))
		}
	}
}

func TestRunFailureClasses(t *testing.T) {
	a, _ := newTest(t)
	for mode, class := range map[string]string{"limit": ag.ClassRateLimited, "auth": ag.ClassAuth, "down": ag.ClassUnavailable,
		"badschema": ag.ClassInvalidAnswer, "nofile": ag.ClassInvalidAnswer} {
		_, err := a.Run(context.Background(), ag.Turn{Prompt: "MODE=" + mode, Schema: schema})
		var te *ag.TurnError
		if !errors.As(err, &te) || te.Class != class {
			t.Fatalf("%s: want %s, got %v", mode, class, err)
		}
		if strings.Contains(te.Detail, "secret") || strings.Contains(te.Detail, "Unauthorized") {
			t.Fatalf("%s: provider text in detail %q", mode, te.Detail)
		}
		if mode == "badschema" && string(te.Answer) != `{"reply": 3}` {
			t.Fatalf("badschema answer %s", te.Answer)
		}
	}
}

func TestRunDeadlineKillsProcess(t *testing.T) {
	a, _ := newTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := a.Run(ctx, ag.Turn{Prompt: "MODE=slow", Schema: schema})
	var te *ag.TurnError
	if !errors.As(err, &te) || te.Class != ag.ClassTimeout || time.Since(start) > 5*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

func TestAccountTreeInline(t *testing.T) {
	a, dir := newTest(t)
	turn := ag.Turn{Prompt: "MODE=tree", Schema: schema, Account: "ac_1", Files: map[string][]byte{"today.json": []byte(`{"a":1}`), "photos/p1.json": []byte(`{}`)}}
	if _, err := a.Run(context.Background(), turn); err == nil {
		t.Fatal("account turn ran with account_root off")
	}
	a.AccountRoot = filepath.Join(dir, "accounts")
	res, err := a.Run(context.Background(), turn)
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Answer) != `{"reply": "photos/p1.json today.json", "n": 2}` {
		t.Fatalf("answer %s", res.Answer)
	}
	b, err := os.ReadFile(filepath.Join(a.AccountRoot, "ac_1", "ws", "tree", "today.json"))
	if err != nil || string(b) != `{"a":1}` {
		t.Fatalf("tree not written: %v %s", err, b)
	}
	// The next turn replaces the tree with exactly its files.
	turn.Files = map[string][]byte{"profile.md": []byte("# p")}
	if _, err := a.Run(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.AccountRoot, "ac_1", "ws", "tree", "today.json")); !os.IsNotExist(err) {
		t.Fatal("old tree file survived")
	}
	turn.Resume = "2026-11-29"
	_, err = a.Run(context.Background(), turn)
	var te *ag.TurnError
	if !errors.As(err, &te) || te.Class != ag.ClassBadRequest {
		t.Fatalf("resume: %v", err)
	}
}

func TestHandlerServesCodex(t *testing.T) {
	a, _ := newTest(t)
	srv := httptest.NewServer(ag.Handler(a))
	defer srv.Close()
	body, _ := json.Marshal(map[string]any{"prompt": "MODE=ok", "schema": schema, "images": []string{base64.StdEncoding.EncodeToString(jpeg)}, "timeout_ms": 5000})
	resp, err := http.Post(srv.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out ag.TurnResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 || string(out.Answer) != `{"reply":"pong","n":1}` || out.Usage.InputTokens != 7000 {
		t.Fatalf("%d %s %+v", resp.StatusCode, out.Answer, out)
	}
	body, _ = json.Marshal(map[string]any{"prompt": "MODE=shell", "schema": schema, "images": []string{}})
	resp2, err := http.Post(srv.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("tool turn status %d", resp2.StatusCode)
	}
}

// A second turn of a busy account waits without a global slot and ends at
// its deadline; a turn of another account runs meanwhile. No photo stays in
// the account workspace (r203 MEDIUM).
func TestAccountAdmissionAndNoPhotosInWorkspace(t *testing.T) {
	a, dir := newTest(t)
	a.AccountRoot = filepath.Join(dir, "accounts")
	a.sem = make(chan struct{}, 2)
	slow, cancelSlow := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancelSlow()
	done := make(chan struct{})
	go func() {
		_, _ = a.Run(slow, ag.Turn{Prompt: "MODE=slow", Schema: schema, Account: "ac_a", Images: [][]byte{jpeg}})
		close(done)
	}()
	time.Sleep(300 * time.Millisecond)
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	queued := make(chan error, 1)
	go func() {
		_, err := a.Run(waitCtx, ag.Turn{Prompt: "MODE=ok", Schema: schema, Account: "ac_a"})
		queued <- err
	}()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	if _, err := a.Run(context.Background(), ag.Turn{Prompt: "MODE=ok", Schema: schema, Account: "ac_b"}); err != nil || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("other account blocked: %v after %s", err, time.Since(start))
	}
	var te *ag.TurnError
	if err := <-queued; !errors.As(err, &te) || te.Detail != "account busy" {
		t.Fatalf("queued turn: %v", err)
	}
	cancelSlow()
	<-done
	filepath.Walk(a.AccountRoot, func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasPrefix(filepath.Base(p), "photo-") {
			t.Fatalf("photo in account workspace: %s", p)
		}
		return nil
	})
}

// A turn that times out after the model answered hands the answer back as
// evidence (for the caller's safety scan); a silent timeout carries none.
func TestFailedTurnCarriesEvidence(t *testing.T) {
	a, _ := newTest(t)
	srv := httptest.NewServer(ag.Handler(a))
	defer srv.Close()
	body, _ := json.Marshal(map[string]any{"prompt": "MODE=saidthenhang", "schema": schema, "images": []string{}, "timeout_ms": 1500})
	resp, err := http.Post(srv.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out ag.ErrorResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusGatewayTimeout || out.Class != ag.ClassTimeout || !strings.Contains(string(out.Answer), "I am 15") {
		t.Fatalf("%d %+v %s", resp.StatusCode, out, out.Answer)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	_, err = a.Run(ctx, ag.Turn{Prompt: "MODE=slow", Schema: schema})
	var te *ag.TurnError
	if !errors.As(err, &te) || te.Answer != nil {
		t.Fatalf("silent timeout: %v %s", err, te.Answer)
	}
}
