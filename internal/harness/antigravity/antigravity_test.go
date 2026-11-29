package antigravity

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
)

// fakeAgy is a stand-in for agy. It reads the one stream-json user message
// from stdin and acts on a MODE word in the prompt. DUMP=<path> makes it
// record its argv, environment, working directory, settings and prompt.
const fakeAgy = `#!/usr/bin/env python3
import json, os, re, sys, time
args = sys.argv[1:]
msg = json.loads(sys.stdin.readline())
prompt = msg["message"]["content"]
mode = re.search(r"MODE=(\w+)", prompt).group(1)
dump = re.search(r"DUMP=(\S+)", prompt)
def arg(name):
    return args[args.index(name)+1]
if dump:
    with open(dump.group(1), "w") as f:
        json.dump({"args": args, "env": dict(os.environ), "cwd": os.getcwd(),
                   "settings": json.load(open(arg("--settings"))),
                   "schema": json.load(open(arg("--json-schema"))),
                   "files": sorted(os.listdir(os.getcwd())), "prompt": prompt}, f)
photos = re.findall(r"Photo \d+: (\S+)", prompt)
tree = re.findall(r"^- (/\S+)$", prompt, re.M)
conv = "0123abcd-4567-89ab" if "MODE=resume" in prompt else "c"
def out(o):
    print(json.dumps(o), flush=True)
out({"event": "init", "init": {"model": arg("--model"), "tools": ["read_file", "search_web"]}})
def step(kind, **kw):
    d = {"conversation_id": "c", "step_index": 0, "state": kw.pop("state", "DONE"), "step_type": kind}
    d.update(kw)
    out({"event": "step_update", "step_update": d})
def result(status="SUCCESS", structured=None, error=None, denied=None):
    r = {"conversation_id": conv, "status": status, "response": "", "usage": {"input_tokens": 9500, "output_tokens": 60, "thinking_tokens": 40, "cache_read_tokens": 0}}
    if structured is not None: r["structured_output"] = structured
    if error: r["error"] = error
    if denied: r["denied_actions"] = denied
    out({"event": "result", "result": r})
for p in photos:
    step("tool", state="ACTIVE", tool_name="read_file", tool_info={"name": "read_file", "parameters": {"Path": p}})
    step("tool", tool_name="read_file", tool_info={"name": "read_file", "parameters": {"Path": p}})
if mode in ("tree", "crossread", "resume"):
    for p in tree:
        step("tool", tool_name="read_file", tool_info={"name": "read_file", "parameters": {"Path": p}})
    if mode == "crossread":
        other = re.search(r"OTHER=(\S+)", prompt).group(1)
        step("tool", state="ACTIVE", tool_name="read_file", tool_info={"name": "read_file", "parameters": {"Path": other}})
        time.sleep(30)
    result(structured={"reply": " ".join(sorted(os.path.basename(p) for p in tree)), "n": len(tree)})
elif mode == "ok":
    result(structured={"reply": "pong", "n": len(photos)})
elif mode == "denied":
    print("jetski: no output produced, a tool required the read_file permission", file=sys.stderr)
    result(denied=[{"action": "read_file", "display_name": "ReadFile"}])
elif mode == "empty":
    result()
elif mode == "search":
    step("tool", state="ACTIVE", tool_name="search_web", tool_info={"name": "search_web", "parameters": {"query": "x"}})
    time.sleep(30)
    result(structured={"reply": "leaked", "n": 0})
elif mode == "readother":
    step("tool", state="ACTIVE", tool_name="read_file", tool_info={"name": "read_file", "parameters": {"Path": "/etc/passwd"}})
    time.sleep(30)
elif mode == "subagent":
    step("subagent", state="ACTIVE")
    time.sleep(30)
elif mode == "busy":
    result(status="ERROR", error="API error (attempt 4): Error 503, Message: This model is currently experiencing high demand. Status: UNAVAILABLE")
    sys.exit(1)
elif mode == "quota":
    result(status="ERROR", error="API error: Error 429, Message: Resource has been exhausted. Status: RESOURCE_EXHAUSTED")
    sys.exit(1)
elif mode == "badkey":
    result(status="ERROR", error="API error: Error 400, Message: API key not valid. Please pass a valid API key.")
    sys.exit(1)
elif mode == "schema":
    result(structured={"reply": 5})
elif mode in ("overload", "quotaretry"):
    code, word = ("503", "UNAVAILABLE") if mode == "overload" else ("429", "RESOURCE_EXHAUSTED")
    logdir = os.path.join(os.environ["HOME"], ".gemini", "antigravity-cli", "log")
    os.makedirs(logdir)
    with open(os.path.join(logdir, "cli-1.log"), "w") as f:
        for i in range(1, 4):
            f.write("I1129 run.go:308] Run: attempt %d failed (Error %s, Message: busy secret-prompt-text, Status: %s, Details: []), retrying in 4s\n" % (i, code, word))
    for i in range(3):
        step("error_message")
    time.sleep(30)
elif mode == "hang":
    time.sleep(60)
elif mode == "crash":
    sys.exit(3)
`

const testSchema = `{"type":"object","properties":{"reply":{"type":"string"},"n":{"type":"integer"}},"required":["reply"],"additionalProperties":false}`

var jpeg = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10, 'J', 'F', 'I', 'F', 0}

func newTestAdapter(t *testing.T) (*Adapter, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(fakeAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "turns")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	a := New(bin, root, "gemini-4-neon", "low", "test-gemini-key-0123456789", 2)
	if err := a.Check(); err != nil {
		t.Fatal(err)
	}
	return a, root
}

func run(t *testing.T, a *Adapter, prompt string, images int) (*Result, error) {
	t.Helper()
	turn := Turn{Prompt: prompt, Schema: json.RawMessage(testSchema)}
	for i := 0; i < images; i++ {
		turn.Images = append(turn.Images, jpeg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return a.Run(ctx, turn)
}

func class(err error) string {
	var te *TurnError
	if errors.As(err, &te) {
		return te.Class
	}
	return "none"
}

func TestRunPhotosIsolatedTurn(t *testing.T) {
	a, root := newTestAdapter(t)
	t.Setenv("AGENTD_NEON_BEARER", "bearer-must-not-reach-the-child")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8819")
	dump := filepath.Join(t.TempDir(), "dump.json")
	res, err := run(t, a, "MODE=ok DUMP="+dump, 2)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if string(res.Answer) != `{"reply": "pong", "n": 2}` && !strings.Contains(string(res.Answer), `"n": 2`) {
		t.Fatalf("answer %s", res.Answer)
	}
	if res.ToolCalls != 2 || res.Usage.InputTokens != 9500 || res.Model != "gemini-4-neon" {
		t.Fatalf("result %+v", res)
	}
	var d struct {
		Args     []string          `json:"args"`
		Env      map[string]string `json:"env"`
		Cwd      string            `json:"cwd"`
		Files    []string          `json:"files"`
		Prompt   string            `json:"prompt"`
		Settings struct {
			ToolPermission string `json:"toolPermission"`
			NonWorkspace   bool   `json:"allowNonWorkspaceAccess"`
			Permissions    struct {
				Allow []string `json:"allow"`
				Deny  []string `json:"deny"`
			} `json:"permissions"`
		} `json:"settings"`
	}
	b, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	// Only that turn's photos in the working directory.
	if strings.Join(d.Files, ",") != "photo-1.jpg,photo-2.jpg" {
		t.Fatalf("turn dir files %v", d.Files)
	}
	// The child environment is closed: key and proxy in, the bearer out.
	if d.Env["GEMINI_API_KEY"] != "test-gemini-key-0123456789" || d.Env["HTTPS_PROXY"] != "http://127.0.0.1:8819" {
		t.Fatalf("child env lacks key or proxy")
	}
	if _, leaked := d.Env["AGENTD_NEON_BEARER"]; leaked {
		t.Fatal("daemon secret leaked into the agent environment")
	}
	if !strings.HasPrefix(d.Env["HOME"], root+"/") || !strings.HasPrefix(d.Cwd, root+"/") {
		t.Fatalf("home %q cwd %q not below the turn root", d.Env["HOME"], d.Cwd)
	}
	// Settings: review everything, allow only the two photos.
	if d.Settings.ToolPermission != "request-review" || d.Settings.NonWorkspace || len(d.Settings.Permissions.Allow) != 2 {
		t.Fatalf("settings %+v", d.Settings)
	}
	for _, rule := range d.Settings.Permissions.Allow {
		if !strings.HasPrefix(rule, "read_file("+d.Cwd+"/photo-") {
			t.Fatalf("allow rule %q", rule)
		}
	}
	if !strings.Contains(strings.Join(d.Settings.Permissions.Deny, " "), "command(*)") {
		t.Fatal("no shell deny rule")
	}
	// The prompt is on stdin, not in argv; --print= is the last argument.
	if d.Args[len(d.Args)-1] != "--print=" || strings.Contains(strings.Join(d.Args, " "), "MODE=") {
		t.Fatalf("args %v", d.Args)
	}
	// Nothing of the turn survives it.
	left, _ := os.ReadDir(root)
	if len(left) != 0 {
		t.Fatalf("turn root not empty after the turn: %d entries", len(left))
	}
}

func TestRunFailureClasses(t *testing.T) {
	a, root := newTestAdapter(t)
	for _, tc := range []struct{ mode, class string }{
		{"denied", ClassToolDenied},    // the agy trap: exit 0, SUCCESS, no output
		{"empty", ClassInvalidAnswer},  // SUCCESS without an answer
		{"search", ClassToolDenied},    // a tool outside the permission system
		{"readother", ClassToolDenied}, // read_file outside the turn's photos
		{"subagent", ClassToolDenied},  // subagents count as tools
		{"busy", ClassUnavailable},     // provider 503
		{"quota", ClassRateLimited},    // provider 429
		{"badkey", ClassAuth},          // key rejected
		{"schema", ClassInvalidAnswer}, // answer does not match the schema
		{"crash", ClassFailed},         // no result event
	} {
		start := time.Now()
		_, err := run(t, a, "MODE="+tc.mode, 1)
		if class(err) != tc.class {
			t.Errorf("%s: class %q (%v), want %q", tc.mode, class(err), err, tc.class)
		}
		// Killed at once, not after the fake's 30 s sleep.
		if time.Since(start) > 8*time.Second {
			t.Errorf("%s: took %s", tc.mode, time.Since(start))
		}
	}
	left, _ := os.ReadDir(root)
	if len(left) != 0 {
		t.Fatalf("turn root not empty: %d", len(left))
	}
}

func TestRunDeadlineKillsProcess(t *testing.T) {
	a, _ := newTestAdapter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := a.Run(ctx, Turn{Prompt: "MODE=hang", Schema: json.RawMessage(testSchema)})
	if class(err) != ClassTimeout {
		t.Fatalf("class %q (%v)", class(err), err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("deadline not enforced: %s", time.Since(start))
	}
}

func TestRunRejectsBadTurns(t *testing.T) {
	a, _ := newTestAdapter(t)
	for name, turn := range map[string]Turn{
		"empty prompt": {Prompt: " ", Schema: json.RawMessage(testSchema)},
		"no schema":    {Prompt: "MODE=ok"},
		"array schema": {Prompt: "MODE=ok", Schema: json.RawMessage(`[]`)},
		"not an image": {Prompt: "MODE=ok", Schema: json.RawMessage(testSchema), Images: [][]byte{[]byte("#!/bin/sh")}},
		"bad effort":   {Prompt: "MODE=ok", Schema: json.RawMessage(testSchema), Effort: "--yolo"},
		"bad model":    {Prompt: "MODE=ok", Schema: json.RawMessage(testSchema), Model: "../x"},
	} {
		if _, err := a.Run(context.Background(), turn); class(err) != ClassBadRequest {
			t.Errorf("%s: class %q", name, class(err))
		}
	}
}

func TestHandler(t *testing.T) {
	a, _ := newTestAdapter(t)
	h := Handler(a)
	post := func(body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oneshot", bytes.NewReader(b)))
		return rec
	}
	img := base64.StdEncoding.EncodeToString(jpeg)
	rec := post(TurnRequest{Prompt: "MODE=ok", Schema: json.RawMessage(testSchema), Images: []string{img, img, img}})
	if rec.Code != 200 {
		t.Fatalf("ok: %d %s", rec.Code, rec.Body)
	}
	var ok TurnResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ok); err != nil || !strings.Contains(string(ok.Answer), `"n":3`) || ok.ToolCalls != 3 {
		t.Fatalf("ok body %s", rec.Body)
	}
	for _, tc := range []struct {
		mode  string
		code  int
		class string
	}{{"busy", 503, ClassUnavailable}, {"quota", 429, ClassRateLimited}, {"denied", 422, ClassToolDenied}, {"badkey", 502, ClassAuth}} {
		rec := post(TurnRequest{Prompt: "MODE=" + tc.mode, Schema: json.RawMessage(testSchema)})
		var e ErrorResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		if rec.Code != tc.code || e.Class != tc.class {
			t.Errorf("%s: %d %s", tc.mode, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "high demand") || strings.Contains(rec.Body.String(), "API key not valid") {
			t.Errorf("%s: provider text in the response", tc.mode)
		}
	}
	// A schema failure returns the object, so a caller with its own validator can repair.
	rec = post(TurnRequest{Prompt: "MODE=schema", Schema: json.RawMessage(testSchema)})
	var inv ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil || rec.Code != 422 || inv.Class != ClassInvalidAnswer || string(inv.Answer) != `{"reply":5}` {
		t.Fatalf("invalid answer: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oneshot", strings.NewReader(`{"prompt":"x","schema":{},"extra":1}`)))
	if rec.Code != 400 {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oneshot", nil))
	if rec.Code != 400 {
		t.Fatalf("GET: %d", rec.Code)
	}
}

func TestValidate(t *testing.T) {
	schema := `{"type":"object","$defs":{"food":{"type":"object","properties":{"kcal":{"type":["number","null"],"minimum":0},"kind":{"enum":["food","drink"]}},"required":["kcal","kind"],"additionalProperties":false}},
	"properties":{"foods":{"type":"array","items":{"$ref":"#/$defs/food"},"maxItems":2},"reply":{"anyOf":[{"type":"string","pattern":"^[a-z ]+$"},{"type":"null"}]},"id":{"const":"cx1"}},
	"required":["foods","reply","id"],"additionalProperties":false}`
	for answer, want := range map[string]bool{
		`{"foods":[{"kcal":120,"kind":"food"}],"reply":"ok","id":"cx1"}`:                                                true,
		`{"foods":[{"kcal":null,"kind":"drink"}],"reply":null,"id":"cx1"}`:                                              true,
		`{"foods":[{"kcal":-1,"kind":"food"}],"reply":"ok","id":"cx1"}`:                                                 false,
		`{"foods":[{"kcal":1,"kind":"meal"}],"reply":"ok","id":"cx1"}`:                                                  false,
		`{"foods":[{"kcal":1,"kind":"food","x":1}],"reply":"ok","id":"cx1"}`:                                            false,
		`{"foods":[],"reply":"OK!","id":"cx1"}`:                                                                         false,
		`{"foods":[],"reply":"ok","id":"cx2"}`:                                                                          false,
		`{"foods":[],"reply":"ok"}`:                                                                                     false,
		`{"foods":[{"kcal":1,"kind":"food"},{"kcal":1,"kind":"food"},{"kcal":1,"kind":"food"}],"reply":"a","id":"cx1"}`: false,
	} {
		err := Validate([]byte(schema), []byte(answer))
		if (err == nil) != want {
			t.Errorf("%s: err %v, want valid=%v", answer, err, want)
		}
	}
}

func TestRunStopsAfterMaxRetries(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.MaxRetries = 1
	for mode, want := range map[string]string{"overload": ClassUnavailable, "quotaretry": ClassRateLimited} {
		start := time.Now()
		_, err := run(t, a, "MODE="+mode, 0)
		if class(err) != want || time.Since(start) > 8*time.Second {
			t.Fatalf("%s: class %q after %s (%v)", mode, class(err), time.Since(start), err)
		}
		if strings.Contains(err.Error(), "secret-prompt-text") {
			t.Fatal("provider message text in the error")
		}
	}
	// Without a limit agy's own retries run on (here: until the deadline).
	a.MaxRetries = -1
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if _, err := a.Run(ctx, Turn{Prompt: "MODE=overload", Schema: json.RawMessage(testSchema)}); class(err) != ClassTimeout {
		t.Fatalf("no limit: %v", err)
	}
}

func TestAccountTreeWorkspace(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.AccountRoot = filepath.Join(t.TempDir(), "accounts")
	if err := os.Mkdir(a.AccountRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"today.json": []byte(`{"items":[]}`), "profile.md": []byte("# goals"), "photos/ph_1.json": []byte(`{}`)}
	dump := filepath.Join(t.TempDir(), "dump.json")
	turn := Turn{Prompt: "MODE=tree DUMP=" + dump, Schema: json.RawMessage(testSchema), Account: "ac_1", Files: files, Images: [][]byte{jpeg}}
	res, err := a.Run(context.Background(), turn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.Answer), "ph_1.json profile.md today.json") || res.ToolCalls != 4 {
		t.Fatalf("answer %s reads %d", res.Answer, res.ToolCalls)
	}
	b, _ := os.ReadFile(dump)
	var d struct {
		Cwd      string `json:"cwd"`
		Settings struct {
			Permissions struct {
				Allow []string `json:"allow"`
			} `json:"permissions"`
		} `json:"settings"`
	}
	_ = json.Unmarshal(b, &d)
	ws := filepath.Join(a.AccountRoot, "ac_1", "ws")
	if d.Cwd != ws || len(d.Settings.Permissions.Allow) != 4 {
		t.Fatalf("cwd %s allow %v", d.Cwd, d.Settings.Permissions.Allow)
	}
	// The tree is exactly the caller's files of the latest turn.
	turn.Files = map[string][]byte{"today.json": []byte(`{}`)}
	turn.Prompt = "MODE=tree"
	if _, err := a.Run(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, "tree", "profile.md")); !os.IsNotExist(err) {
		t.Fatal("a file of an earlier turn survived in the tree")
	}
	// Another account's tree is never readable: the read kills the turn.
	other := filepath.Join(a.AccountRoot, "ac_2", "ws", "tree", "today.json")
	if err := os.MkdirAll(filepath.Dir(other), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(other, []byte(`{"secret":1}`), 0o600)
	start := time.Now()
	_, err = a.Run(context.Background(), Turn{Prompt: "MODE=crossread OTHER=" + other, Schema: json.RawMessage(testSchema), Account: "ac_1", Files: files})
	if class(err) != ClassToolDenied || time.Since(start) > 8*time.Second {
		t.Fatalf("cross-account read: %v", err)
	}
	// Bad names and ids are refused before anything is written.
	for name, bad := range map[string]Turn{
		"traversal": {Prompt: "MODE=tree", Schema: json.RawMessage(testSchema), Account: "ac_1", Files: map[string][]byte{"../ac_2/x.json": nil}},
		"deep path": {Prompt: "MODE=tree", Schema: json.RawMessage(testSchema), Account: "ac_1", Files: map[string][]byte{"a/b/c.json": nil}},
		"account":   {Prompt: "MODE=tree", Schema: json.RawMessage(testSchema), Account: "../ac_2"},
		"no acct":   {Prompt: "MODE=tree", Schema: json.RawMessage(testSchema), Files: files},
		"resume":    {Prompt: "MODE=tree", Schema: json.RawMessage(testSchema), Account: "ac_1", Resume: "today"},
	} {
		if _, err := a.Run(context.Background(), bad); class(err) != ClassBadRequest {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAccountResumeConversation(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.AccountRoot = t.TempDir()
	dump := filepath.Join(t.TempDir(), "dump.json")
	args := func() string {
		b, _ := os.ReadFile(dump)
		var d struct {
			Args []string `json:"args"`
			Env  map[string]string
		}
		_ = json.Unmarshal(b, &d)
		return strings.Join(d.Args, " ") + " HOME=" + d.Env["HOME"]
	}
	turn := Turn{Prompt: "MODE=resume DUMP=" + dump, Schema: json.RawMessage(testSchema), Account: "ac_1", Resume: "2026-11-29", Files: map[string][]byte{"today.json": []byte(`{}`)}}
	if _, err := a.Run(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(args(), "--conversation") {
		t.Fatal("first turn of the day resumed something")
	}
	if _, err := a.Run(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(args(), "--conversation 0123abcd-4567-89ab") || !strings.Contains(args(), "home-2026-11-29") {
		t.Fatalf("second turn did not resume: %s", args())
	}
	// A new day starts a new conversation and drops the old home.
	turn.Resume = "2026-11-30"
	if _, err := a.Run(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(args(), "--conversation") {
		t.Fatal("new day resumed the old conversation")
	}
	if _, err := os.Stat(filepath.Join(a.AccountRoot, "ac_1", "home-2026-11-29")); !os.IsNotExist(err) {
		t.Fatal("old day home kept")
	}
}
