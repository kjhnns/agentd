// Package config parses agentd's single config.toml (design 3.10: one config
// file, nothing coordinates through a shared global settings file).
//
// It implements a small, dependency-free subset of TOML sufficient for our
// schema: a [server] table, [[harness]] and [[channel]] arrays-of-tables, and
// string / bool / int / string-array values. This keeps agentd a pure-stdlib
// single static binary (design 3.11) with no third-party parser to vendor.
package config

import (
	"bufio"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Server is the [server] table.
type Server struct {
	Bind      string `conf:"bind"`       // e.g. "127.0.0.1:8787", or "unix:/run/x/api.sock" (socket mode 0660)
	APIBearer string `conf:"api_bearer"` // bearer token gating the local API
	StateDir  string `conf:"state_dir"`  // durable state dir (run-log, etc.)
	// PublicBind is an OPTIONAL second listener that serves ONLY the public
	// routes (today: the watch channel under /watch/, gated by its own token).
	// Meant for a tailnet address that a public HTTPS proxy forwards to; the
	// code-executing API never appears on it. "" = off.
	PublicBind string `conf:"public_bind"`
}

// Harness is one [[harness]] entry.
type Harness struct {
	Bin             string `conf:"bin"`              // optional CLI executable path; defaults to the backend command
	Kind            string `conf:"kind"`             // "claude-code", "codex", ...
	Model           string `conf:"model"`            // per-session default model (optional)
	Cwd             string `conf:"cwd"`              // default working dir for sessions
	SkipPermissions bool   `conf:"skip_permissions"` // bypass the harness's own tool-approval prompts
	PromptDir       string `conf:"prompt_dir"`       // claude-code: pass the system prompt through a 0600 file in this dir, not argv
	// antigravity only: one agy process per turn in a fresh directory below
	// TurnDir; APIKey (literal or env:VAR) goes to the child only.
	TurnDir     string `conf:"turn_dir"`
	Effort      string `conf:"effort"`
	APIKey      string `conf:"api_key"`
	MaxParallel int    `conf:"max_parallel"`
	AccountRoot string `conf:"account_root"` // per-account workspaces with a caller-written context tree; "" = off
	MaxRetries  int    `conf:"max_retries"`  // N > 0: end the turn after N provider retries; 0 = agy's own policy
	// antigravity only: agy tools that ignore its permission system (web
	// search, image generation, subagents) can act before agentd's kill
	// lands, and all account trees share one uid. The harness refuses to
	// start unless this key acknowledges that risk (review r203 HIGH).
	AntigravityUnsafeToolsAck bool `conf:"antigravity_unsafe_tools_ack"`
	// codex-exec only (with turn_dir, effort, max_parallel, account_root):
	// the CODEX_HOME that holds the login (auth.json).
	CodexHome string `conf:"codex_home"`
}

// Workspace is the [workspace] table: where agent workspaces live and which
// one sessions use by default. See internal/workspace.
type Workspace struct {
	Root          string `conf:"root"`           // dir holding workspaces; default ~/.agentd/workspaces
	Default       string `conf:"default"`        // workspace name used when a session names none; default "default"
	GitAutocommit bool   `conf:"git_autocommit"` // commit workspace changes after each completed turn (default true)
	HandoffKiB    int    `conf:"handoff_kib"`    // context.md injection budget in KiB (4..64; default 32)
}

// Session is the [session] table: the SESSION LIFECYCLE + CONTEXT-RESET tuning.
// agentd keeps ONE warm session per workspace and, instead of compacting, owns
// a controlled RESET (checkpoint-flush -> teardown -> fresh re-hydrated process)
// when a threshold trips. These are the config-tunable triggers + backstops.
type Session struct {
	ContextResetPressure float64       `conf:"context_reset_pressure"` // reset when context pressure (0..1) crosses this after a turn (default 0.75)
	IdleTimeout          time.Duration `conf:"idle_timeout"`           // a session idle this long is checkpoint-flushed + reclaimed (default 30m)
	MaxTurns             int           `conf:"max_turns"`              // hard backstop: force a reset after this many turns (0 = off; default 200)
	MaxWallclock         time.Duration `conf:"max_wallclock"`          // hard backstop: force a reset after this session age (0 = off; default 8h)
	ContextWindow        int           `conf:"context_window"`         // model context window (tokens) for real pressure (default 200000)
	GCInterval           time.Duration `conf:"gc_interval"`            // how often the sweeper enforces idle/dead reclaim (default 1m)
	CheckpointTimeout    time.Duration `conf:"checkpoint_timeout"`     // bound on the checkpoint-flush turn before teardown proceeds anyway (default 120s)
	TurnTimeout          time.Duration `conf:"turn_timeout"`           // QUIET window on ONE inbound turn: abandoned after this long with NO progress event; progress resets it (default 15m)
	TurnCeiling          time.Duration `conf:"turn_ceiling"`           // absolute wallclock backstop on one turn, so the inactivity bound cannot make a runaway unkillable (default 2h; negative = off)
	// SummaryBudget is the character budget of the LAST message of a reply, the
	// part a wrist notification previews. Above it, the agent is asked to send
	// the full answer first and a summary after it. 0 = off (one verbatim reply).
	SummaryBudget int `conf:"summary_budget"`
}

// Channel is one [[channel]] entry.
type Channel struct {
	Kind    string   `conf:"kind"`    // "telegram", "web", ...
	Token   string   `conf:"token"`   // literal, or "env:VAR" (resolve with ResolveToken)
	Allow   []string `conf:"allow"`   // chat-id allowlist, server-enforced
	Enabled bool     `conf:"enabled"` // default true; enabled=false parks the channel
	Title   string   `conf:"title"`   // web / watch channel: UI title
	// ShareSession (watch channel) routes wrist messages into the Telegram
	// chat's session instead of a session of its own: one brain, two surfaces.
	ShareSession bool `conf:"share_session"`
	// Mirror (watch channel) echoes every wrist transcript and reply into the
	// Telegram chat, so the phone keeps the record and pushes replies.
	Mirror bool `conf:"mirror"`
	// FeedToken (watch channel) turns on the agent session feed: the token the
	// Claude Code hook posts session events with (literal or "env:VAR").
	FeedToken string `conf:"feed_token"`
	// FeedNotify (watch channel) sends a Telegram line when a feed session
	// needs Joe or is done.
	FeedNotify bool `conf:"feed_notify"`
	// Reactions toggles emoji progress feedback on the user's own inbound
	// message (telegram: setMessageReaction 👀 -> ⚡ -> 👍 / 😱). Default true.
	Reactions bool `conf:"reactions"`
}

// Job is one [[job]] entry: a declaratively configured proactive job for the
// scheduler (internal/scheduler). A job = a trigger + a target workspace + a
// task prompt; a job run is an ordinary harness turn on the workspace's warm
// session.
type Job struct {
	Name      string `conf:"name"`      // unique job name (also its id in the API/CLI)
	Enabled   bool   `conf:"enabled"`   // default true; enabled = false parks the job
	Trigger   string `conf:"trigger"`   // "schedule" (default)
	Schedule  string `conf:"schedule"`  // schedule spec: "@every 30m" | "@daily 07:00" | "M H DOM MON DOW"
	TZ        string `conf:"tz"`        // IANA tz for @daily/cron (default: server local time)
	Workspace string `conf:"workspace"` // target workspace ("" = the default workspace)
	Prompt    string `conf:"prompt"`    // the task told to the harness
	Notify    string `conf:"notify"`    // "issues" (default) | "always" | "never"
}

// Media is the [media] table: the CORE multimodal media capability
// (internal/media). Channel-agnostic by design; channels only acquire bytes.
type Media struct {
	Enabled      bool          `conf:"enabled"`       // default true; false parks all media handling
	WhisperKey   string        `conf:"whisper_key"`   // OpenAI API key: literal or "env:VAR" (ResolveToken)
	WhisperModel string        `conf:"whisper_model"` // default "gpt-4o-transcribe" (OPS-81)
	WhisperLang  string        `conf:"whisper_lang"`  // optional ISO-639-1 hint; "" = auto-detect
	MaxFileMB    int           `conf:"max_file_mb"`   // per-file cap in MB (default 20)
	Retention    time.Duration `conf:"retention"`     // media files older than this are swept (default 168h)
	Dir          string        `conf:"media_dir"`     // storage override; empty = <default workspace>/work/media
}

// DefaultMedia returns the built-in media settings applied when [media] is
// absent or partial.
func DefaultMedia() Media {
	return Media{
		Enabled:      true,
		WhisperModel: "gpt-4o-transcribe",
		MaxFileMB:    20,
		Retention:    168 * time.Hour,
	}
}

// Config is the whole parsed file.
type Config struct {
	Server    Server    `conf:"server"`
	Workspace Workspace `conf:"workspace"`
	Session   Session   `conf:"session"`
	Media     Media     `conf:"media"`
	Harness   []Harness `conf:"harness"`
	Channel   []Channel `conf:"channel"`
	Job       []Job     `conf:"job"`
}

// DefaultSession returns the built-in session-lifecycle tuning applied when
// [session] is absent or only partially specified.
func DefaultSession() Session {
	return Session{
		ContextResetPressure: 0.75,
		IdleTimeout:          30 * time.Minute,
		MaxTurns:             200,
		MaxWallclock:         8 * time.Hour,
		ContextWindow:        200000,
		GCInterval:           time.Minute,
		CheckpointTimeout:    120 * time.Second,
		TurnTimeout:          15 * time.Minute,
		TurnCeiling:          2 * time.Hour,
		SummaryBudget:        200,
	}
}

// ResolveToken expands an "env:VAR" reference to the environment variable's
// value; a literal token is returned unchanged. Empty is returned (no error) so
// the caller can decide whether an absent token is fatal for its channel.
func ResolveToken(token string) string {
	if strings.HasPrefix(token, "env:") {
		return os.Getenv(strings.TrimPrefix(token, "env:"))
	}
	return token
}

// Load reads and parses a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// ParseError records a config error and its source location.
type ParseError struct {
	Line    int
	Section string
	Key     string
	Err     error
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("config line %d: %v", e.Line, e.Err)
}

func (e *ParseError) Unwrap() error { return e.Err }

// Diagnostic omits secret values and malformed source lines.
func (e *ParseError) Diagnostic() string {
	if e.Key == "" {
		return fmt.Sprintf("config line %d: invalid section or key = value syntax", e.Line)
	}
	switch e.Key {
	case "api_bearer", "token", "whisper_key":
		return fmt.Sprintf("config line %d: invalid [%s] %s", e.Line, e.Section, e.Key)
	}
	return e.Error()
}

// Parse parses config bytes.
func Parse(data []byte) (*Config, error) {
	cfg := &Config{
		Server:    Server{Bind: "127.0.0.1:8787", StateDir: "state"},
		Workspace: Workspace{GitAutocommit: true, HandoffKiB: 32}, // Root/Default resolved by workspace.NewStore
		Session:   DefaultSession(),
		Media:     DefaultMedia(),
	}
	section := "" // "server" or "" (top-level)
	var curHarness *Harness
	var curChannel *Channel
	var curJob *Job

	sc := bufio.NewScanner(strings.NewReader(string(data)))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Array-of-tables header: [[name]]
		if strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]") {
			name := strings.TrimSpace(line[2 : len(line)-2])
			switch name {
			case "harness":
				cfg.Harness = append(cfg.Harness, Harness{})
				curHarness = &cfg.Harness[len(cfg.Harness)-1]
				curChannel = nil
				curJob = nil
				section = "harness"
			case "channel":
				// enabled + reactions both default true
				cfg.Channel = append(cfg.Channel, Channel{Enabled: true, Reactions: true})
				curChannel = &cfg.Channel[len(cfg.Channel)-1]
				curHarness = nil
				curJob = nil
				section = "channel"
			case "job":
				cfg.Job = append(cfg.Job, Job{Enabled: true}) // enabled defaults true
				curJob = &cfg.Job[len(cfg.Job)-1]
				curHarness = nil
				curChannel = nil
				section = "job"
			default:
				return nil, &ParseError{Line: lineNo, Section: name, Err: fmt.Errorf("unknown array table [[%s]]", name)}
			}
			continue
		}
		// Table header: [name]
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			switch section {
			case "server", "workspace", "session", "media":
			default:
				return nil, &ParseError{Line: lineNo, Section: section, Err: fmt.Errorf("unknown table [%s]", section)}
			}
			curHarness = nil
			curChannel = nil
			curJob = nil
			continue
		}
		// key = value
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return nil, &ParseError{Line: lineNo, Section: section, Err: fmt.Errorf("expected key = value, got %q", line)}
		}
		key := strings.TrimSpace(line[:eq])
		raw := strings.TrimSpace(line[eq+1:])
		if err := assign(cfg, section, curHarness, curChannel, curJob, key, raw); err != nil {
			return nil, &ParseError{Line: lineNo, Section: section, Key: key, Err: err}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// sectionFields indexes each section's keys from its field tags.
var sectionFields = func() map[string]map[string]int {
	tables := make(map[string]map[string]int)
	t := reflect.TypeOf(Config{})
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		section := f.Type
		if section.Kind() == reflect.Slice {
			section = section.Elem()
		}
		fields := make(map[string]int)
		for j := 0; j < section.NumField(); j++ {
			if key := section.Field(j).Tag.Get("conf"); key != "" {
				fields[key] = j
			}
		}
		tables[f.Tag.Get("conf")] = fields
	}
	return tables
}()

// valueHooks keep per-key rules beside the field table.
var valueHooks = map[string]func(reflect.Value) error{
	"channel.kind": func(v reflect.Value) error {
		switch v.String() {
		case "telegram", "web", "watch":
			return nil
		default:
			return fmt.Errorf("unknown channel kind %q (want telegram, web or watch)", v.String())
		}
	},
	"workspace.handoff_kib": func(v reflect.Value) error {
		if v.Int() < 4 || v.Int() > 64 {
			return fmt.Errorf("handoff_kib must be between 4 and 64")
		}
		return nil
	},
}

func assign(cfg *Config, section string, h *Harness, ch *Channel, j *Job, key, raw string) error {
	targets := map[string]any{
		"server": &cfg.Server, "workspace": &cfg.Workspace,
		"session": &cfg.Session, "media": &cfg.Media,
		"harness": h, "channel": ch, "job": j,
	}
	target, ok := targets[section]
	if !ok {
		return fmt.Errorf("key %q outside a known section [%s]", key, section)
	}
	label := "[" + section + "]"
	if section == "harness" || section == "channel" || section == "job" {
		label = "[" + label + "]"
	}
	i, ok := sectionFields[section][key]
	if !ok {
		return fmt.Errorf("unknown %s key %q", label, key)
	}
	v := reflect.ValueOf(target)
	if v.IsNil() {
		return fmt.Errorf("key %q requires %s", key, label)
	}
	field := v.Elem().Field(i)
	value, err := parseValue(field.Type(), raw)
	if err != nil {
		if field.Kind() == reflect.String || field.Kind() == reflect.Slice {
			return err
		}
		return fmt.Errorf("%s: %w", key, err)
	}
	parsed := reflect.ValueOf(value).Convert(field.Type())
	if hook := valueHooks[section+"."+key]; hook != nil {
		if err := hook(parsed); err != nil {
			return err
		}
	}
	field.Set(parsed)
	return nil
}

func parseValue(t reflect.Type, raw string) (any, error) {
	if t == reflect.TypeOf(time.Duration(0)) {
		return asDuration(raw)
	}
	switch t.Kind() {
	case reflect.String:
		return asString(raw)
	case reflect.Bool:
		return asBool(raw)
	case reflect.Int, reflect.Int64:
		return asInt(raw)
	case reflect.Float64:
		return asFloat(raw)
	case reflect.Slice:
		if t.Elem().Kind() == reflect.String {
			return asStringArray(raw)
		}
	}
	return nil, fmt.Errorf("unsupported config type %s", t)
}

// stripComment removes a trailing "# ..." comment that is not inside a string.
func stripComment(raw string) string {
	inStr := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			inStr = !inStr
		case '#':
			if !inStr {
				return strings.TrimSpace(raw[:i])
			}
		}
	}
	return strings.TrimSpace(raw)
}

func asString(raw string) (string, error) {
	raw = stripComment(raw)
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1], nil
	}
	// tolerate bare booleans/ints coerced to string context? No: require quotes.
	return "", fmt.Errorf("expected quoted string, got %q", raw)
}

func asStringArray(raw string) ([]string, error) {
	raw = stripComment(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return nil, fmt.Errorf("expected [ ... ] array, got %q", raw)
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return nil, nil
	}
	var out []string
	for _, part := range strings.Split(inner, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
			out = append(out, p[1:len(p)-1])
		} else {
			return nil, fmt.Errorf("array element not a quoted string: %q", p)
		}
	}
	return out, nil
}

// asInt parses a bare integer value (trailing comment tolerated).
func asInt(raw string) (int64, error) {
	return strconv.ParseInt(stripComment(raw), 10, 64)
}

// asBool parses a bare boolean value (trailing comment tolerated).
func asBool(raw string) (bool, error) {
	return strconv.ParseBool(stripComment(raw))
}

// asFloat parses a bare float value (trailing comment tolerated).
func asFloat(raw string) (float64, error) {
	return strconv.ParseFloat(stripComment(raw), 64)
}

// asDuration parses a duration. It accepts a quoted or bare Go duration string
// ("30m", "8h", "120s"); a bare integer is treated as seconds for convenience.
func asDuration(raw string) (time.Duration, error) {
	s := stripComment(raw)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("expected a duration like \"30m\" or a number of seconds, got %q", s)
	}
	return d, nil
}
