package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Codex runs one isolated CLI process using the login in Home.
type Codex struct {
	Bin       string
	Home      string
	Model     string
	Effort    string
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
	start := time.Now()
	exit := "not_started"
	defer func() {
		log.Printf("fuel: codex duration=%s exit=%s photos=%d", time.Since(start), exit, len(in.Images)+len(in.RefImages))
	}()
	if err := c.checkValidated(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(c.Home) {
		return nil, errors.New("codex: home must be absolute")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "fuel-codex-")
	if err != nil {
		return nil, fmt.Errorf("codex: create temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return nil, fmt.Errorf("codex: create working directory: %w", err)
	}
	schema, err := json.Marshal(outputSchema())
	if err != nil {
		return nil, errors.New("codex: encode output schema")
	}
	schemaPath, outputPath := filepath.Join(dir, "schema.json"), filepath.Join(dir, "answer.json")
	if err := os.WriteFile(schemaPath, schema, 0o600); err != nil {
		return nil, fmt.Errorf("codex: write schema: %w", err)
	}
	args := []string{"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral",
		"--skip-git-repo-check", "-s", "read-only", "-C", work, "-m", c.Model,
		"-c", "web_search=disabled"}
	if c.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(c.Effort))
	}
	args = append(args, "--output-schema", schemaPath, "-o", outputPath)
	for _, feature := range codexDisable {
		args = append(args, "--disable", feature)
	}
	photos := append(append([][]byte{}, in.Images...), in.RefImages...)
	for i, photo := range photos {
		path := filepath.Join(dir, fmt.Sprintf("photo-%d.jpg", i))
		if err := os.WriteFile(path, photo, 0o600); err != nil {
			return nil, fmt.Errorf("codex: write photo: %w", err)
		}
		args = append(args, "--image", path)
	}
	prompt := systemFor(in)
	for _, part := range userContent(in) {
		if part["type"] == "text" {
			prompt += "\n\n" + part["text"].(string)
		}
	}
	bin := c.Bin
	if bin == "" {
		bin = "codex"
	}
	cmd := codexCommand(ctx, bin, c.Home, append(args, "--", "-")...)
	cmd.Dir = work
	cmd.Stdin = strings.NewReader(prompt)
	err = cmd.Run()
	if cmd.ProcessState != nil {
		exit = cmd.ProcessState.String()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("codex: execution failed: %w", err)
	}
	raw, err := os.ReadFile(outputPath)
	if err != nil {
		return nil, fmt.Errorf("codex: read output: %w", err)
	}
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) || len(raw) == 0 || raw[0] != '{' {
		return nil, errors.New("codex: output is not a JSON object")
	}
	return json.RawMessage(raw), nil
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
