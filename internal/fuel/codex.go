package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Codex runs one isolated CLI process using the login in Home.
type Codex struct {
	Bin       string
	Home      string
	Model     string
	Effort    string
	pacer     *codexPacer
	timeout   time.Duration
	validated *codexSettings
}

type codexSettings struct {
	bin, home, model, effort string
}

// NewCodex validates opt-in, the model and the binary before allowing execution.
func NewCodex(ctx context.Context, cfg DaemonConfig) (*Codex, error) {
	c, err := newCodex(ctx, cfg, codexVerifiedVersions)
	if err != nil {
		return nil, err
	}
	if err := checkCodexModel(cfg.Model); err != nil {
		return nil, err
	}
	return c, nil
}

func newCodex(ctx context.Context, cfg DaemonConfig, verified []string) (*Codex, error) {
	cfg.ModelProvider = "codex"
	if cfg.CodexBin == "" {
		cfg.CodexBin = "codex"
	}
	if !filepath.IsAbs(cfg.CodexHome) {
		return nil, errors.New("codex: home must be absolute")
	}
	if !cfg.CodexExperimental {
		return nil, errors.New("codex provider is experimental; set codex_experimental = true")
	}
	bin, err := exec.LookPath(cfg.CodexBin)
	if err != nil {
		return nil, err
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		return nil, err
	}
	cfg.CodexBin = bin
	if err := validateCodex(ctx, cfg, verified); err != nil {
		return nil, err
	}
	c := &Codex{Bin: bin, Home: cfg.CodexHome, Model: cfg.Model, Effort: cfg.ModelEffort}
	if cfg.CodexCallTimeout != "" {
		c.timeout, err = time.ParseDuration(cfg.CodexCallTimeout)
		if err != nil || c.timeout <= 0 {
			return nil, errors.New("codex: invalid call timeout")
		}
	}
	c.pacer, err = processCodexPacer(cfg)
	if err != nil {
		return nil, err
	}
	c.validated = &codexSettings{c.Bin, c.Home, c.Model, c.Effort}
	return c, nil
}

func (c *Codex) checkValidated() error {
	if c == nil || c.validated == nil || *c.validated != (codexSettings{c.Bin, c.Home, c.Model, c.Effort}) {
		return errors.New("codex: use NewCodex with experimental opt-in and a verified version")
	}
	return nil
}

var _ Model = (*Codex)(nil)

// Add a version or a model only after TestCodexToolInventory passes for that pair on the
// deployment machine. The tool list of a request depends on the model.
// 2026-11-25, box: codex-cli 0.158.0 sends no tools for gpt-6-astra, in text and photo turns.
// The same version sends one tool (request_user_input) for gpt-5.1 and gpt-5.3-codex.
var codexVerifiedVersions = []string{"0.158.0"}
var codexVerifiedModels = []string{"gpt-6-astra"}

// ValidateCodex checks the experimental opt-in, the model and the installed binary at startup.
func (c DaemonConfig) ValidateCodex(ctx context.Context) error {
	if err := validateCodex(ctx, c, codexVerifiedVersions); err != nil {
		return err
	}
	if c.ModelProvider == "codex" {
		return checkCodexModel(c.Model)
	}
	return nil
}

func checkCodexModel(model string) error {
	for _, m := range codexVerifiedModels {
		if model == m {
			return nil
		}
	}
	return fmt.Errorf("codex: unverified model %q; run TestCodexToolInventory (build tag integration) for this model before adding it to codexVerifiedModels", model)
}

func validateCodex(ctx context.Context, c DaemonConfig, verified []string) error {
	if c.ModelProvider != "codex" {
		return nil
	}
	if !c.CodexExperimental {
		return errors.New("codex provider is experimental; set codex_experimental = true")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := codexCommand(ctx, c.CodexBin, c.CodexHome, "--version")
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("codex: --version failed: %w; TestCodexToolInventory (build tag integration) must pass before enabling this provider", err)
	}
	return checkCodexVersion(string(out), verified)
}

func checkCodexVersion(output string, verified []string) error {
	version := strings.TrimSpace(output)
	for _, v := range verified {
		if version == "codex-cli "+v {
			return nil
		}
	}
	return fmt.Errorf("codex: unverified version %q; run TestCodexToolInventory (build tag integration) on this machine before adding a version to codexVerifiedVersions", version)
}

// Keep this list aligned with guestgw's CODEX_DISABLE.
var codexDisable = []string{
	"shell_tool", "unified_exec", "unified_exec_tty", "apps", "browser_use",
	"browser_use_external", "browser_use_full_cdp_access", "computer_use",
	"image_generation", "multi_agent", "plugins", "remote_plugin", "plugin_sharing",
	"skill_search", "tool_suggest", "view_image", "hooks", "in_app_browser",
	"in_app_chat", "in_app_dictation", "in_app_local_automation", "code_mode_host",
	"goals", "sleep_tool", "worktrees", "workspace_dependencies",
	"skill_mcp_dependency_install", "realtime_conversation",
}

func (c *Codex) Estimate(ctx context.Context, in ModelInput) (json.RawMessage, error) {
	prompt := systemFor(in)
	for _, part := range userContent(in) {
		if part["type"] == "text" {
			prompt += "\n\n" + part["text"].(string)
		}
	}
	effort := ""
	if c != nil {
		effort = c.Effort
	}
	request := TransportRequest{Context: json.RawMessage(`{}`), Schema: outputSchema(), SchemaName: "fuel_estimate", Effort: effort,
		Images: append(append([][]byte{}, in.Images...), in.RefImages...)}
	raw, _, err := (&CodexTransport{codex: c}).call(ctx, request, prompt, false)
	return raw, err
}

func codexCommand(ctx context.Context, bin, home string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=" + os.Getenv("PATH")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}

// The daemon owns one bucket across service opens, chat models and repairs.
var codexProcess struct {
	sync.Mutex
	pacer *codexPacer
}

func processCodexPacer(cfg DaemonConfig) (*codexPacer, error) {
	calls, window, cooldown := cfg.CodexRateCalls, 30*time.Second, 60*time.Second
	if calls == 0 {
		calls = 5
	}
	var err error
	if cfg.CodexRateWindow != "" {
		window, err = time.ParseDuration(cfg.CodexRateWindow)
	}
	if err != nil || calls < 1 || window <= 0 {
		return nil, errors.New("codex: invalid rate")
	}
	if cfg.CodexRateCooldown != "" {
		cooldown, err = time.ParseDuration(cfg.CodexRateCooldown)
	}
	if err != nil || cooldown <= 0 {
		return nil, errors.New("codex: invalid cooldown")
	}
	codexProcess.Lock()
	defer codexProcess.Unlock()
	if codexProcess.pacer == nil {
		codexProcess.pacer = newCodexPacer(calls, window, cooldown)
	}
	p := codexProcess.pacer
	if p.capacity != calls || p.window != window || p.cooldown != cooldown {
		return nil, errors.New("codex: all providers must share the process rate settings")
	}
	return p, nil
}

type codexWaiter struct {
	account string
	at      time.Time
}

type codexPacer struct {
	mu                   sync.Mutex
	capacity             int
	window, cooldown     time.Duration
	tokens               float64
	updated, closedUntil time.Time
	queue                []*codexWaiter
	accounts             []string
	last                 string
	changed              chan struct{}
}

func newCodexPacer(calls int, window, cooldown time.Duration) *codexPacer {
	return &codexPacer{capacity: calls, window: window, cooldown: cooldown, tokens: float64(calls), updated: time.Now(), changed: make(chan struct{})}
}

func (p *codexPacer) signal() { close(p.changed); p.changed = make(chan struct{}) }

func (p *codexPacer) remove(w *codexWaiter, served bool) {
	for i, q := range p.queue {
		if q == w {
			p.queue = append(p.queue[:i], p.queue[i+1:]...)
			break
		}
	}
	more := false
	for _, q := range p.queue {
		if q.account == w.account {
			more = true
			break
		}
	}
	for i, a := range p.accounts {
		if a == w.account && (served || !more) {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			if more {
				p.accounts = append(p.accounts, a)
			}
			break
		}
	}
	if served {
		p.last = w.account
	}
	p.signal()
}

func (p *codexPacer) head() *codexWaiter {
	if len(p.accounts) == 0 {
		return nil
	}
	a := p.accounts[0]
	if a == p.last && len(p.accounts) > 1 {
		a = p.accounts[1]
	}
	for _, q := range p.queue {
		if q.account == a {
			return q
		}
	}
	return nil
}

// A queue switch is local scheduling, not a failed provider call.
var errCodexFallback = errors.New("codex: queue fallback")

func (p *codexPacer) wait(ctx context.Context, fallbackAt time.Time) error {
	return p.waitSlot(ctx, fallbackAt, nil)
}

func (p *codexPacer) waitSlot(ctx context.Context, fallbackAt time.Time, slots chan struct{}) error {
	principal, _ := PrincipalFromContext(ctx)
	w := &codexWaiter{account: principal.AccountID, at: time.Now()}
	p.mu.Lock()
	found := false
	for _, a := range p.accounts {
		if a == w.account {
			found = true
			break
		}
	}
	if !found {
		p.accounts = append(p.accounts, w.account)
	}
	p.queue = append(p.queue, w)
	p.signal()
	for {
		now := time.Now()
		if err := ctx.Err(); err != nil {
			p.remove(w, false)
			p.mu.Unlock()
			return err
		}
		if !fallbackAt.IsZero() && !now.Before(fallbackAt) {
			p.remove(w, false)
			p.mu.Unlock()
			return errCodexFallback
		}
		if !now.Before(p.closedUntil) && now.After(p.updated) {
			p.tokens = math.Min(float64(p.capacity), p.tokens+now.Sub(p.updated).Seconds()*float64(p.capacity)/p.window.Seconds())
			p.updated = now
		}
		if !now.Before(p.closedUntil) && p.tokens >= 1 && p.head() == w {
			available := slots == nil
			if slots != nil {
				select {
				case slots <- struct{}{}:
					available = true
				default:
				}
			}
			if available {
				p.tokens--
				p.remove(w, true)
				p.mu.Unlock()
				return nil
			}
		}
		delay := time.Duration(math.Ceil(math.Max(0, 1-p.tokens) * float64(p.window) / float64(p.capacity)))
		if now.Before(p.closedUntil) {
			delay = p.closedUntil.Sub(now)
		}
		if !fallbackAt.IsZero() && delay > 0 && now.Add(delay).After(fallbackAt) {
			p.remove(w, false)
			p.mu.Unlock()
			return errCodexFallback
		}
		if delay <= 0 {
			delay = time.Hour
		}
		// Other providers share these slots and do not signal this queue.
		if slots != nil && delay > 5*time.Millisecond {
			delay = 5 * time.Millisecond
		}
		if !fallbackAt.IsZero() && fallbackAt.Sub(now) < delay {
			delay = fallbackAt.Sub(now)
		}
		changed := p.changed
		p.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
		p.mu.Lock()
	}
}

func (p *codexPacer) closeFor(retryAfter time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if retryAfter < 0 {
		retryAfter = p.cooldown
	}
	until := time.Now().Add(retryAfter)
	if until.After(p.closedUntil) {
		p.closedUntil = until
		// Resume with one token, then refill at the normal pace.
		p.tokens, p.updated = 1, until
	}
	p.signal()
}

func (p *codexPacer) status() (int, time.Duration) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) == 0 {
		return 0, 0
	}
	return len(p.queue), time.Since(p.queue[0].at)
}

func (c *Codex) callTimeout(photos bool) time.Duration {
	if c != nil && c.timeout > 0 {
		return c.timeout
	}
	if photos {
		return 75 * time.Second
	}
	return 45 * time.Second
}

func (c *Codex) acquire(ctx context.Context, fallbackAt time.Time) (func(), error) {
	slots, _ := ctx.Value(codexSlotsKey{}).(chan struct{})
	if slots != nil && cap(slots) == 0 {
		return nil, errors.New("fuel: model semaphore has no slots")
	}
	if err := c.pacer.waitSlot(ctx, fallbackAt, slots); err != nil {
		return nil, err
	}
	return func() {
		if slots != nil {
			<-slots
		}
		c.pacer.mu.Lock()
		c.pacer.signal()
		c.pacer.mu.Unlock()
	}, nil
}
