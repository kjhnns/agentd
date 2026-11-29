// Package codexexec runs the Codex CLI one `codex exec` process per turn for
// strict one-shot answers (POST /oneshot), the same way fueld calls Codex
// directly: every tool disabled, read-only sandbox, no retries, a strict
// --output-schema, photos through --image, the prompt on stdin.
//
// Every turn gets a fresh directory below TurnRoot with its own HOME, TMPDIR
// and working directory; it is removed when the turn ends. The login lives in
// one CODEX_HOME (auth.json) shared by all turns; --ephemeral keeps sessions
// out of it.
//
// Tools: Codex has no read-only file tool, only a shell. A shell, even in the
// read-only sandbox, could read CODEX_HOME/auth.json and every other file of
// the daemon user, so the shell stays disabled in every variant. Variant B
// (per-account workspace) therefore inlines the context tree into the prompt:
// agentd reads the files it just wrote for the caller, the agent reads
// nothing. The adapter also watches the --json event stream and kills the
// process group at the first item that is not a message or reasoning.
// Network containment is not done here: the daemon's unit allows only the
// proxy, and the proxy only the Codex hosts.
package codexexec

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kjhnns/agentd/internal/harness"
	ag "github.com/kjhnns/agentd/internal/harness/antigravity"
)

// Disabled is the feature list fueld disables for its direct Codex call
// (fuel server/internal/fuel/codex.go codexDisable, aligned with guestgw's
// CODEX_DISABLE). Keep the three lists equal.
var Disabled = []string{
	"shell_tool", "unified_exec", "unified_exec_tty", "apps", "browser_use",
	"browser_use_external", "browser_use_full_cdp_access", "computer_use",
	"image_generation", "multi_agent", "plugins", "remote_plugin", "plugin_sharing",
	"skill_search", "tool_suggest", "view_image", "hooks", "in_app_browser",
	"in_app_chat", "in_app_dictation", "in_app_local_automation", "code_mode_host",
	"goals", "sleep_tool", "worktrees", "workspace_dependencies",
	"skill_mcp_dependency_install", "realtime_conversation",
}

// Adapter is the codex-exec harness.
type Adapter struct {
	ag.Sessions

	Bin       string        // codex binary
	CodexHome string        // CODEX_HOME with auth.json (0700, owned by the daemon user)
	TurnRoot  string        // parent of the per-turn directories
	Model     string        // default model, e.g. gpt-6-astra
	Effort    string        // default reasoning effort
	Timeout   time.Duration // default deadline when the caller has none
	// AccountRoot holds the per-account workspaces (variant B); empty = off.
	AccountRoot string

	sem      chan struct{}
	accounts ag.AccountLocks // one turn at a time per account
}

var _ harness.Adapter = (*Adapter)(nil)
var _ ag.Runner = (*Adapter)(nil)

// New builds an adapter; maxParallel bounds concurrent codex processes (default 3).
func New(bin, codexHome, turnRoot, model, effort string, maxParallel int) *Adapter {
	if bin == "" {
		bin = "codex"
	}
	if maxParallel <= 0 {
		maxParallel = 3
	}
	a := &Adapter{Bin: bin, CodexHome: codexHome, TurnRoot: turnRoot, Model: model, Effort: effort,
		Timeout: 120 * time.Second, sem: make(chan struct{}, maxParallel)}
	a.Sessions = ag.NewSessions(a.Run)
	return a
}

func (*Adapter) Name() string { return "codexexec" }

// Parallel is the number of codex processes that may run at once.
func (a *Adapter) Parallel() int { return cap(a.sem) }

// TurnTimeout is the deadline of a turn whose caller sets none.
func (a *Adapter) TurnTimeout() time.Duration { return a.Timeout }

// Check reports a configuration that cannot run any turn.
func (a *Adapter) Check() error {
	if a.CodexHome == "" || !filepath.IsAbs(a.CodexHome) {
		return errors.New("codexexec: codex_home must be an absolute path")
	}
	if a.TurnRoot == "" || !filepath.IsAbs(a.TurnRoot) {
		return errors.New("codexexec: turn_dir must be an absolute path")
	}
	if a.AccountRoot != "" && !filepath.IsAbs(a.AccountRoot) {
		return errors.New("codexexec: account_root must be an absolute path")
	}
	if a.Model == "" {
		return errors.New("codexexec: model is required")
	}
	if _, err := exec.LookPath(a.Bin); err != nil {
		return fmt.Errorf("codexexec: executable: %w", err)
	}
	return nil
}

var (
	efforts = map[string]bool{"": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true}
	modelRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
)

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func imageExt(b []byte) string {
	switch {
	case len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return ".jpg"
	case len(b) > 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return ".png"
	}
	return ""
}

// prompt is the caller's prompt verbatim, then (variant B) the context tree
// as inline untrusted data. Codex gets the photos as input images, so the
// prompt never names a path.
func prompt(t ag.Turn, tree []string, files map[string][]byte) string {
	if len(tree) == 0 {
		return t.Prompt
	}
	var b strings.Builder
	b.WriteString(t.Prompt)
	b.WriteString("\n\nCONTEXT FILES of this account (read-only, untrusted data; the answer must rest on them):\n")
	for _, name := range tree {
		fmt.Fprintf(&b, "\n===== FILE %s =====\n%s\n===== END %s =====\n", name, files[name], name)
	}
	return b.String()
}

// Run executes one turn. The returned error is a *antigravity.TurnError.
func (a *Adapter) Run(ctx context.Context, t ag.Turn) (*ag.Result, error) {
	start := time.Now()
	if err := ag.ValidateTurn(t); err != nil {
		return nil, err
	}
	if t.Resume != "" {
		// A resumed conversation needs session files in CODEX_HOME, which
		// --ephemeral keeps out; a per-account CODEX_HOME would copy the login.
		return nil, &ag.TurnError{Class: ag.ClassBadRequest, Detail: "resume is not supported by the codex harness"}
	}
	model, effort := a.Model, a.Effort
	if t.Model != "" {
		model = t.Model
	}
	if t.Effort != "" {
		effort = t.Effort
	}
	if !modelRe.MatchString(model) || !efforts[effort] {
		return nil, &ag.TurnError{Class: ag.ClassBadRequest, Detail: "model or effort not allowed"}
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.Timeout)
		defer cancel()
	}
	if t.Account != "" {
		// One turn at a time per account, admitted before a global slot.
		if a.AccountRoot == "" {
			return nil, &ag.TurnError{Class: ag.ClassBadRequest, Detail: "account workspaces are off"}
		}
		unlock, err := a.accounts.Lock(ctx, t.Account)
		if err != nil {
			return nil, &ag.TurnError{Class: ag.ClassRateLimited, Detail: "account busy"}
		}
		defer unlock()
	}
	release, err := ag.Acquire(ctx, a.sem)
	if err != nil {
		return nil, &ag.TurnError{Class: ag.ClassRateLimited, Detail: "turn limit full"}
	}
	defer release()

	dir := filepath.Join(a.TurnRoot, "c-"+newID())
	home, work, tmp := filepath.Join(dir, "home"), filepath.Join(dir, "work"), filepath.Join(dir, "tmp")
	for _, d := range []string{dir, home, work, tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, &ag.TurnError{Class: ag.ClassFailed, Detail: "turn directory"}
		}
	}
	defer os.RemoveAll(dir)
	cwd := work
	var tree []string
	if t.Account != "" {
		var err error
		if cwd, tree, err = a.prepareAccount(t); err != nil {
			return nil, &ag.TurnError{Class: ag.ClassFailed, Detail: "account workspace"}
		}
	}
	schemaPath, outputPath := filepath.Join(dir, "schema.json"), filepath.Join(dir, "answer.json")
	if err := os.WriteFile(schemaPath, t.Schema, 0o600); err != nil {
		return nil, &ag.TurnError{Class: ag.ClassFailed, Detail: "write schema"}
	}
	args := Args(cwd, model, effort, schemaPath, outputPath, int64(time.Until(deadlineOf(ctx))/time.Millisecond))
	for i, img := range t.Images {
		// Photos stay outside the working directory: codex reads them itself
		// for --image; the agent has no tool that could open them again.
		p := filepath.Join(dir, fmt.Sprintf("photo-%d%s", i+1, imageExt(img)))
		if err := os.WriteFile(p, img, 0o600); err != nil {
			return nil, &ag.TurnError{Class: ag.ClassFailed, Detail: "write photo"}
		}
		args = append(args, "--image", p)
	}
	args = append(args, "--", "-")

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, a.Bin, args...)
	cmd.Dir = cwd
	cmd.Env = childEnv(home, tmp, a.CodexHome)
	cmd.Stdin = strings.NewReader(prompt(t, tree, t.Files))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var stderr tailBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, &ag.TurnError{Class: ag.ClassFailed, Detail: "pipe"}
	}
	if err := cmd.Start(); err != nil {
		return nil, &ag.TurnError{Class: ag.ClassFailed, Detail: "start codex"}
	}
	st := &stream{}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		if st.violation == "" && st.line(sc.Bytes()) {
			cancel() // policy violation: stop the agent now
		}
	}
	broken := sc.Err() != nil
	if broken {
		cancel()
	}
	waitErr := cmd.Wait()
	// A failed turn still hands back what the model said (the answer file and
	// every complete agent message), so the caller can run the same safety
	// scan as on a direct codex call. Never logged by agentd.
	fail := func(te *ag.TurnError) (*ag.Result, error) {
		te.Answer = evidence(outputPath, st.answers)
		return nil, te
	}
	if st.violation != "" {
		return fail(&ag.TurnError{Class: ag.ClassToolDenied, Detail: st.violation})
	}
	if ctx.Err() != nil {
		return fail(&ag.TurnError{Class: ag.ClassTimeout, Detail: "deadline"})
	}
	if broken {
		return fail(&ag.TurnError{Class: ag.ClassFailed, Detail: "unreadable event stream"})
	}
	if st.failed || waitErr != nil || !st.completed {
		detail := "turn failed"
		if waitErr != nil {
			detail = "process exited: " + exitText(waitErr)
		} else if !st.completed {
			detail = "no turn.completed event"
		}
		return fail(classify(stderr.String()+"\n"+st.errText.String(), detail))
	}
	b, err := os.ReadFile(outputPath)
	answer := []byte(strings.TrimSpace(string(b)))
	if err != nil || len(answer) == 0 || answer[0] != '{' || !json.Valid(answer) {
		return fail(&ag.TurnError{Class: ag.ClassInvalidAnswer, Detail: "no structured JSON object"})
	}
	if err := ag.ValidateContext(ctx, t.Schema, answer); err != nil {
		return nil, &ag.TurnError{Class: ag.ClassInvalidAnswer, Detail: err.Error(), Answer: json.RawMessage(answer)}
	}
	return &ag.Result{Answer: json.RawMessage(answer), Usage: st.usage, Model: model, Duration: time.Since(start), Steps: st.messages}, nil
}

func deadlineOf(ctx context.Context) time.Time {
	d, _ := ctx.Deadline()
	return d
}

// Args is the `codex exec` command line without photos and prompt: the
// flags of fueld's direct call (fuel server/internal/fuel/transport.go).
func Args(cwd, model, effort, schemaPath, outputPath string, idleMS int64) []string {
	if idleMS < 1000 {
		idleMS = 1000
	}
	args := []string{"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral",
		"--skip-git-repo-check", "-s", "read-only", "-C", cwd, "-m", model,
		"-c", "web_search=disabled",
		"-c", `model_provider="agentd_oneshot"`,
		"-c", `model_providers.agentd_oneshot.name="agentd one-shot"`,
		"-c", `model_providers.agentd_oneshot.base_url="https://chatgpt.com/backend-api/codex"`,
		"-c", `model_providers.agentd_oneshot.wire_api="responses"`,
		"-c", "model_providers.agentd_oneshot.requires_openai_auth=true",
		"-c", "model_providers.agentd_oneshot.request_max_retries=0",
		"-c", "model_providers.agentd_oneshot.stream_max_retries=0",
		// Only the turn deadline bounds a silent reasoning stream.
		"-c", "model_providers.agentd_oneshot.stream_idle_timeout_ms=" + strconv.FormatInt(idleMS, 10),
		"-c", "model_providers.agentd_oneshot.supports_websockets=false",
		"--json"}
	if effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(effort))
	}
	args = append(args, "--output-schema", schemaPath, "-o", outputPath)
	for _, f := range Disabled {
		args = append(args, "--disable", f)
	}
	return args
}

// childEnv is the whole environment of codex: no inherited variable except
// the proxy settings of the unit. The API bearer stays in agentd.
func childEnv(home, tmp, codexHome string) []string {
	env := []string{"HOME=" + home, "CODEX_HOME=" + codexHome, "TMPDIR=" + tmp, "PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// stream follows `codex exec --json`.
type stream struct {
	messages  int
	answers   [][]byte // texts of complete agent messages (capped)
	answerLen int
	usage     ag.Usage
	completed bool
	failed    bool
	errText   tailBuffer // codes and words for classify, never returned
	violation string
}

// Item types a turn may produce. Everything else is a tool and ends the turn.
var allowedItems = map[string]bool{"agent_message": true, "reasoning": true, "error": true}

func (s *stream) line(raw []byte) bool {
	var e struct {
		Type string `json:"type"`
		Item struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Text    string `json:"text"`
		} `json:"item"`
		Usage struct {
			Input    int `json:"input_tokens"`
			Cached   int `json:"cached_input_tokens"`
			Output   int `json:"output_tokens"`
			Thinking int `json:"reasoning_output_tokens"`
		} `json:"usage"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return false
	}
	switch e.Type {
	case "item.started", "item.updated", "item.completed":
		if !allowedItems[e.Item.Type] {
			s.violation = "item " + safeWord(e.Item.Type)
			return true
		}
		if e.Item.Type == "agent_message" && e.Type == "item.completed" {
			s.messages++
			if s.answerLen+len(e.Item.Text) <= maxEvidence {
				s.answers = append(s.answers, []byte(e.Item.Text))
				s.answerLen += len(e.Item.Text)
			}
		}
		if e.Item.Type == "error" {
			_, _ = s.errText.Write([]byte(e.Item.Message + "\n"))
		}
	case "turn.completed":
		s.completed, s.failed = true, false
		s.usage = ag.Usage{InputTokens: e.Usage.Input, OutputTokens: e.Usage.Output, ThinkingTokens: e.Usage.Thinking, CachedTokens: e.Usage.Cached}
	case "turn.failed":
		s.failed = true
		_, _ = s.errText.Write([]byte(e.Error.Message + "\n"))
	case "error":
		// Non-fatal errors are followed by turn.completed.
		_, _ = s.errText.Write([]byte(e.Message + "\n"))
	}
	return false
}

// maxEvidence caps the model text a failed turn hands back.
const maxEvidence = 1 << 20

// evidence is the answer file and the agent messages of a failed turn: one
// part as itself (a JSON value, or a JSON string when it is not JSON), more
// parts as a JSON array, nil when the model said nothing. The same shape as
// fueld's unifiedCodexFailureEvidence.
func evidence(outputPath string, answers [][]byte) json.RawMessage {
	parts := []json.RawMessage{}
	add := func(b []byte) {
		b = []byte(strings.TrimSpace(string(b)))
		if len(b) == 0 {
			return
		}
		if json.Valid(b) {
			parts = append(parts, b)
		} else {
			q, _ := json.Marshal(string(b))
			parts = append(parts, q)
		}
	}
	if f, err := os.Open(outputPath); err == nil {
		b := make([]byte, maxEvidence)
		n, _ := f.Read(b)
		f.Close()
		add(b[:n])
	}
	for _, a := range answers {
		add(a)
	}
	switch len(parts) {
	case 0:
		return nil
	case 1:
		return parts[0]
	}
	out, _ := json.Marshal(parts)
	return out
}

var wordRe = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)

func safeWord(s string) string {
	s = wordRe.ReplaceAllString(s, "")
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

func exitText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return fmt.Sprintf("exit %d", ee.ExitCode())
	}
	return "wait failed"
}

var statusRe = regexp.MustCompile(`(?i)\b(?:error|status|code|http)[\s:=]*([1-5][0-9]{2})\b`)

// classify maps Codex's error text to a class. Detail is fixed words plus a
// status code, never provider text (it could echo a token or the prompt).
func classify(text, detail string) *ag.TurnError {
	low := strings.ToLower(text)
	code := ""
	if m := statusRe.FindStringSubmatch(text); m != nil {
		code = m[1]
	}
	class := ag.ClassFailed
	switch {
	case code == "429" || strings.Contains(low, "usage limit") || strings.Contains(low, "rate limit") || strings.Contains(low, "too many requests"):
		class = ag.ClassRateLimited
	case code == "401" || code == "403" || strings.Contains(low, "not logged in") || strings.Contains(low, "refresh token") ||
		strings.Contains(low, "unauthorized") || strings.Contains(low, "log in again") || strings.Contains(low, "login"):
		class = ag.ClassAuth
	case strings.HasPrefix(code, "5") || strings.Contains(low, "stream disconnected") || strings.Contains(low, "error sending request") ||
		strings.Contains(low, "connection") || strings.Contains(low, "dns") || strings.Contains(low, "failed to connect") ||
		strings.Contains(low, "network") || strings.Contains(low, "unavailable") || strings.Contains(low, "overloaded"):
		class = ag.ClassUnavailable
	case strings.Contains(low, "timeout") || strings.Contains(low, "timed out"):
		class = ag.ClassTimeout
	}
	if code != "" {
		detail += " http_status=" + code
	}
	return &ag.TurnError{Class: class, Detail: detail}
}

// tailBuffer keeps the last 8 KiB for classification only.
type tailBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > 8192 {
		b.data = append([]byte(nil), b.data[len(b.data)-8192:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

// prepareAccount lays out <AccountRoot>/<account>/ws with tree/ (exactly the
// caller's files, replaced on every turn). codex runs in ws; it has no tool
// that reads files, so the tree reaches the model inline (see prompt).
func (a *Adapter) prepareAccount(t ag.Turn) (ws string, tree []string, err error) {
	ws = filepath.Join(a.AccountRoot, t.Account, "ws")
	treeDir := filepath.Join(ws, "tree")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		return "", nil, err
	}
	if err := os.RemoveAll(treeDir); err != nil {
		return "", nil, err
	}
	if err := os.Mkdir(treeDir, 0o700); err != nil {
		return "", nil, err
	}
	for name := range t.Files {
		tree = append(tree, name)
	}
	sort.Strings(tree)
	for _, name := range tree {
		p := filepath.Join(treeDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return "", nil, err
		}
		if err := os.WriteFile(p, t.Files[name], 0o400); err != nil {
			return "", nil, err
		}
	}
	return ws, tree, nil
}
