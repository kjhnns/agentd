package fuel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DaemonConfig is fueld's own config file (docs/specs/2026-10-fuel-api.md
// section 15). Flat TOML: `key = "string"` or `test_mode = true|false`,
// comments with #. Unknown keys are refused.
type DaemonConfig struct {
	SiteTestflightURL string
	SiteBackupDays    int
	SiteOperator      string
	SiteContact       string

	TrustedProxies     []string
	AccountsEnabled    bool
	AccountsRoot       string
	AppleAudience      string
	AppleTeamID        string
	AppleKeyID         string
	ApplePrivateKey    string
	Signup             string
	InviteCodesFile    string
	QuotaTurnsDay      int
	QuotaPhotoTurnsDay int
	ModelSlots         int
	ServicesMaxOpen    int
	ServiceIdle        string

	ConsumerEnabled     bool
	TurnProtocolEnabled bool
	ProtocolDebugDir    string
	ProtocolDebugAll    bool
	// TurnProtocolOptimized turns on the provider profile of round 14: a
	// stable request prefix, a smaller context for a plain log, short names.
	TurnProtocolOptimized bool

	Listen       string
	Token        string // literal or "env:VAR"
	VariablesURL string
	VariablesKey string // literal or "env:VAR"
	FoodLogVar   string
	BodyVar      string
	// BPVar and SymptomVar name the record variables (spec 18.4). No
	// defaults: an absent key means that record type is not set up.
	BPVar         string
	SymptomVar    string
	ModelProvider string
	Model         string
	ModelKey      string // literal or "env:VAR"
	WhisperKey    string // literal or "env:VAR"
	ModelEffort   string
	// ProtocolEffortText and ProtocolEffortPhoto set the reasoning effort of the
	// new chat path for turns without and with photos. Empty means ModelEffort.
	ProtocolEffortText  string
	ProtocolEffortPhoto string
	ModelBaseURL        string
	CodexBin            string
	CodexHome           string
	// Empty selects 45s for text and 75s for photos.
	CodexCallTimeout      string
	CodexRateCalls        int
	CodexRateWindow       string
	CodexRateCooldown     string
	ModelFallbackProvider string

	CodexExperimental bool
	// ModelChat / ModelChatEffort: the model for non-log intents (spec 17
	// G). Both empty = the fast model answers everything.
	ModelChat       string
	ModelChatEffort string
	// LogBudget is the whole POST /fuel/log after the body is read;
	// ModelTimeout is one model call (Go durations).
	LogBudget       string
	ModelTimeout    string
	WhisperModel    string
	TargetsFile     string
	StaplesFile     string
	StateDir        string
	StorePath       string
	StoreMode       string
	ExportVariables bool
	StravaDir       string
	TestMode        bool

	// Second-opinion recalibration of photo meals (spec section 16).
	RecalibrateEnabled     bool
	RecalibrateAgentdURL   string
	RecalibrateAgentdToken string // literal or "env:VAR"
	RecalibrateTimeout     string // Go duration ("10m")
	RecalibrateMinInterval string // Go duration ("30s")
	RecalibrateKillFile    string

	// Questions through an agent session (spec 21). The agent daemon is the
	// one of recalibrate_agentd_url and recalibrate_agentd_token.
	QuestionBackend      string // "model" (default) | "agent"
	QuestionAgentTimeout string // Go duration ("120s")
	QuestionAgentModel   string // the model named in POST /sessions ("" = the daemon's)

	// The agent chat broker (spec 22).
	ChatBackend        string // "estimator" (default) | "agent"
	ChatAgentURL       string
	ChatAgentToken     string // literal or "env:VAR": the API bearer of the agent daemon
	ChatAgentWorkspace string
	ChatAgentModel     string
	ChatAgentTimeout   string // Go duration ("130s")
	AgentOpToken       string // literal or "env:VAR": the agent token of the turn-bound routes

	// The web app (spec 23). Default off: no static route, no session route,
	// cookies ignored.
	WebEnabled            bool
	PublicOrigin          string // "https://fuel.gojoe.run"
	WebInsecureTestCookie bool   // test instances on plain http only; refused with https or without test_mode

	// The Fuel Telegram bot (spec 24).
	TelegramEnabled   bool
	TelegramGauges    bool   // send macro charts, default true
	TelegramToken     string // literal or "env:VAR": the bot token
	TelegramAllowUser string // the ONE Telegram user id served, digits
	TelegramAPI       string // the Bot API base; another value only with test_mode (an e2e fake)
	// TelegramBotUsername is shown to clients for the connect link (t.me/<name>). Optional.
	TelegramBotUsername string
}

// DefaultConfigPath is where fueld looks without -config.
func DefaultConfigPath() string { return expandHome("~/.config/fueld/config.toml") }

// DefaultDaemonConfig returns the built-in values.
func DefaultDaemonConfig() DaemonConfig {
	return DaemonConfig{
		SiteBackupDays: 30,

		Signup: "closed", QuotaTurnsDay: 60, QuotaPhotoTurnsDay: 30,
		ModelSlots: 4, ServicesMaxOpen: 50, ServiceIdle: "30m",
		CodexRateCalls: 5, CodexRateWindow: "30s", CodexRateCooldown: "60s",

		Listen:          "100.120.65.8:8796",
		VariablesURL:    "https://app.logvariables.com/api/ext",
		FoodLogVar:      "Food log",
		BodyVar:         "Body composition",
		ModelProvider:   "openai",
		Model:           "gpt-5.1",
		CodexBin:        "codex",
		WhisperModel:    "whisper-1",
		TargetsFile:     "~/.agentd/fuel-targets.json",
		StaplesFile:     "~/.agentd/fuel-staples.json",
		StateDir:        "~/.local/state/fueld",
		StoreMode:       "off",
		ExportVariables: true,
		StravaDir:       "~/warehouse/raw-sources/strava",

		TelegramGauges: true,

		RecalibrateAgentdURL: "http://127.0.0.1:8798",
		LogBudget:            "90s",
		ModelTimeout:         "60s",

		RecalibrateTimeout:     "10m",
		RecalibrateMinInterval: "30s",

		QuestionBackend:      "model",
		QuestionAgentTimeout: "120s",
		QuestionAgentModel:   "claude-opus-5-5",

		ChatBackend:        "estimator",
		ChatAgentURL:       "http://127.0.0.1:8798",
		ChatAgentWorkspace: "fuel",
		ChatAgentModel:     "claude-opus-5-5",
		ChatAgentTimeout:   "130s",
	}
}

// LoadDaemonConfig reads and parses the config file. The file may hold
// literal secrets, so it must not be readable by group or others (0600).
func LoadDaemonConfig(path string) (DaemonConfig, error) {
	f, err := os.Open(expandHome(path))
	if err != nil {
		return DaemonConfig{}, err
	}
	defer f.Close()
	fi, err := f.Stat() // the descriptor we read, not the path again
	if err != nil {
		return DaemonConfig{}, err
	}
	if !fi.Mode().IsRegular() {
		return DaemonConfig{}, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if fi.Mode().Perm() != 0o600 {
		return DaemonConfig{}, fmt.Errorf("%s is mode %o; it may hold secrets, chmod 600 it", filepath.Base(path), fi.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return DaemonConfig{}, err
	}
	return ParseDaemonConfig(b)
}

// ParseDaemonConfig parses config bytes. Errors never echo a value (it may
// be a token with a typo).
func ParseDaemonConfig(b []byte) (DaemonConfig, error) {
	c := DefaultDaemonConfig()
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			return c, fmt.Errorf("line %d: sections are not used in the fueld config", n)
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return c, fmt.Errorf("line %d: expected key = value", n)
		}
		key := strings.TrimSpace(line[:eq])
		raw := stripTOMLComment(strings.TrimSpace(line[eq+1:]))
		if b := map[string]*bool{"protocol_debug_all": &c.ProtocolDebugAll, "accounts_enabled": &c.AccountsEnabled, "consumer_enabled": &c.ConsumerEnabled, "turn_protocol_enabled": &c.TurnProtocolEnabled, "turn_protocol_optimized": &c.TurnProtocolOptimized, "codex_experimental": &c.CodexExperimental, "export_variables": &c.ExportVariables, "test_mode": &c.TestMode, "recalibrate_enabled": &c.RecalibrateEnabled,
			"web_enabled": &c.WebEnabled, "web_insecure_test_cookie": &c.WebInsecureTestCookie,
			"telegram_enabled": &c.TelegramEnabled, "telegram_gauges": &c.TelegramGauges}[key]; b != nil {
			v, err := strconv.ParseBool(raw)
			if err != nil {
				return c, fmt.Errorf("line %d: %s expects true or false", n, key)
			}
			*b = v
			continue
		}
		if dst := map[string]*int{"codex_rate_calls": &c.CodexRateCalls, "site_backup_days": &c.SiteBackupDays, "quota_turns_day": &c.QuotaTurnsDay, "quota_photo_turns_day": &c.QuotaPhotoTurnsDay, "model_slots": &c.ModelSlots, "services_max_open": &c.ServicesMaxOpen}[key]; dst != nil {
			v, err := strconv.Atoi(raw)
			if err != nil {
				return c, fmt.Errorf("line %d: %s expects an integer", n, key)
			}
			*dst = v
			continue
		}
		if key == "trusted_proxies" {
			if err := json.Unmarshal([]byte(raw), &c.TrustedProxies); err != nil || strings.TrimSpace(raw) == "null" {
				return c, fmt.Errorf("line %d: trusted_proxies expects a list of quoted addresses", n)
			}
			for _, value := range c.TrustedProxies {
				if net.ParseIP(value) == nil {
					if _, _, err := net.ParseCIDR(value); err != nil {
						return c, errors.New("trusted_proxies contains an invalid address or CIDR")
					}
				}
			}
			continue
		}
		if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
			return c, fmt.Errorf("line %d: %s expects a quoted string", n, key)
		}
		v := raw[1 : len(raw)-1]
		dst := map[string]*string{
			"site_testflight_url": &c.SiteTestflightURL, "site_operator": &c.SiteOperator, "site_contact": &c.SiteContact,
			"accounts_root": &c.AccountsRoot, "apple_audience": &c.AppleAudience,
			"apple_team_id": &c.AppleTeamID, "apple_key_id": &c.AppleKeyID,
			"apple_private_key": &c.ApplePrivateKey, "signup": &c.Signup,
			"invite_codes_file": &c.InviteCodesFile, "service_idle": &c.ServiceIdle,

			"listen": &c.Listen, "token": &c.Token, "variables_url": &c.VariablesURL,
			"variables_key": &c.VariablesKey, "food_log_var": &c.FoodLogVar, "body_var": &c.BodyVar,
			"bp_var": &c.BPVar, "symptom_var": &c.SymptomVar,
			"model_provider": &c.ModelProvider, "model": &c.Model, "model_key": &c.ModelKey,
			"model_effort": &c.ModelEffort, "protocol_debug_dir": &c.ProtocolDebugDir, "protocol_effort_text": &c.ProtocolEffortText, "protocol_effort_photo": &c.ProtocolEffortPhoto, "model_chat": &c.ModelChat, "model_chat_effort": &c.ModelChatEffort,
			"codex_call_timeout": &c.CodexCallTimeout, "codex_rate_window": &c.CodexRateWindow, "codex_rate_cooldown": &c.CodexRateCooldown, "model_fallback_provider": &c.ModelFallbackProvider,
			"model_base_url": &c.ModelBaseURL, "codex_bin": &c.CodexBin, "codex_home": &c.CodexHome,
			"log_budget": &c.LogBudget, "model_timeout": &c.ModelTimeout,
			"whisper_key":   &c.WhisperKey,
			"whisper_model": &c.WhisperModel,
			"targets_file":  &c.TargetsFile, "staples_file": &c.StaplesFile,
			"store_path": &c.StorePath, "store_mode": &c.StoreMode,
			"state_dir": &c.StateDir, "strava_dir": &c.StravaDir,
			"recalibrate_agentd_url": &c.RecalibrateAgentdURL, "recalibrate_agentd_token": &c.RecalibrateAgentdToken,
			"recalibrate_timeout": &c.RecalibrateTimeout, "recalibrate_min_interval": &c.RecalibrateMinInterval,
			"recalibrate_kill_file": &c.RecalibrateKillFile,
			"question_backend":      &c.QuestionBackend, "question_agent_timeout": &c.QuestionAgentTimeout,
			"question_agent_model": &c.QuestionAgentModel,
			"chat_backend":         &c.ChatBackend, "chat_agent_url": &c.ChatAgentURL, "chat_agent_token": &c.ChatAgentToken,
			"chat_agent_workspace": &c.ChatAgentWorkspace, "chat_agent_model": &c.ChatAgentModel,
			"chat_agent_timeout": &c.ChatAgentTimeout, "agent_op_token": &c.AgentOpToken,
			"public_origin":  &c.PublicOrigin,
			"telegram_token": &c.TelegramToken, "telegram_allow_user": &c.TelegramAllowUser, "telegram_api": &c.TelegramAPI, "telegram_bot_username": &c.TelegramBotUsername,
		}[key]
		if dst == nil {
			return c, fmt.Errorf("line %d: unknown key %q", n, key)
		}
		*dst = v
	}
	if err := sc.Err(); err != nil {
		return c, err
	}
	if err := c.ValidateAccounts(); err != nil {
		return c, err
	}
	if c.StoreMode != "off" && c.StoreMode != "shadow" && c.StoreMode != "local" {
		return c, errors.New("store_mode must be off, shadow or local")
	}
	if c.TurnProtocolEnabled && !c.AccountsEnabled && c.StoreMode != "local" {
		return c, errors.New("turn_protocol_enabled requires a consumer local store")
	}
	if c.StorePath == "" {
		c.StorePath = filepath.Join(c.StateDir, "fuel.sqlite")
	}
	if c.Listen == "" {
		return c, errors.New("listen is empty")
	}
	for k, v := range map[string]string{"recalibrate_timeout": c.RecalibrateTimeout, "recalibrate_min_interval": c.RecalibrateMinInterval,
		"log_budget": c.LogBudget, "model_timeout": c.ModelTimeout, "question_agent_timeout": c.QuestionAgentTimeout,
		"chat_agent_timeout": c.ChatAgentTimeout} {
		if d, err := time.ParseDuration(v); err != nil || d <= 0 {
			return c, fmt.Errorf("%s %q is not a positive duration", k, v)
		}
	}
	if c.QuestionBackend != "model" && c.QuestionBackend != "agent" {
		return c, fmt.Errorf("question_backend %q is not \"model\" or \"agent\"", c.QuestionBackend)
	}
	if d, _ := time.ParseDuration(c.QuestionAgentTimeout); d > 135*time.Second {
		// The app polls for 60 s after the 75 s wait of the request.
		return c, fmt.Errorf("question_agent_timeout %q is over 135s", c.QuestionAgentTimeout)
	}
	if c.QuestionBackend == "agent" && c.RecalibrateAgentdToken == "" {
		return c, errors.New("question_backend \"agent\" needs recalibrate_agentd_token")
	}
	if c.RecalibrateEnabled || c.QuestionBackend == "agent" {
		u, err := url.Parse(c.RecalibrateAgentdURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return c, fmt.Errorf("recalibrate_agentd_url %q is not an http(s) URL", c.RecalibrateAgentdURL)
		}
		if c.RecalibrateEnabled && c.RecalibrateAgentdToken == "" {
			return c, errors.New("recalibrate_enabled needs recalibrate_agentd_token")
		}
	}
	// The agent chat broker (spec 22.1).
	if c.TelegramEnabled {
		if c.TelegramToken == "" {
			return c, errors.New("telegram_enabled needs telegram_token")
		}
		if n, err := strconv.ParseInt(c.TelegramAllowUser, 10, 64); !c.AccountsEnabled && (err != nil || n <= 0) {
			return c, errors.New("telegram_enabled needs telegram_allow_user (a Telegram user id)")
		}
		if c.TelegramToken == c.Token {
			return c, errors.New("telegram_token must not be the app token")
		}
		if c.TelegramAPI != "" && c.TelegramAPI != "https://api.telegram.org" {
			u, err := url.Parse(c.TelegramAPI)
			if !c.TestMode || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return c, errors.New("telegram_api is only for a test instance (test_mode) and must be an http(s) URL")
			}
		}
	}
	if c.ChatBackend != "estimator" && c.ChatBackend != "agent" {
		return c, fmt.Errorf("chat_backend %q is not \"estimator\" or \"agent\"", c.ChatBackend)
	}
	if d, _ := time.ParseDuration(c.ChatAgentTimeout); d > 300*time.Second {
		return c, fmt.Errorf("chat_agent_timeout %q is over 300s", c.ChatAgentTimeout)
	}
	if c.AgentOpToken != "" && c.AgentOpToken == c.Token {
		return c, errors.New("agent_op_token must not be the app token")
	}
	if c.ChatBackend == "agent" {
		if c.ChatAgentToken == "" {
			return c, errors.New("chat_backend \"agent\" needs chat_agent_token")
		}
		if c.AgentOpToken == "" {
			return c, errors.New("chat_backend \"agent\" needs agent_op_token")
		}
		if c.ChatAgentWorkspace == "" || strings.ContainsAny(c.ChatAgentWorkspace, "/: ") {
			return c, errors.New("chat_agent_workspace must be a plain name")
		}
		u, err := url.Parse(c.ChatAgentURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return c, fmt.Errorf("chat_agent_url %q is not an http(s) URL", c.ChatAgentURL)
		}
	}
	if err := (WebOptions{Enabled: c.WebEnabled, PublicOrigin: c.PublicOrigin, InsecureTestCookie: c.WebInsecureTestCookie}).validate(c.TestMode); err != nil {
		return c, errors.New(strings.TrimPrefix(err.Error(), "fuel: "))
	}
	if c.ModelBaseURL != "" {
		u, err := url.Parse(c.ModelBaseURL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return c, errors.New("model_base_url must be an https base URL or http on loopback, without credentials, query or fragment")
		}
		host := strings.ToLower(u.Hostname())
		loopback := strings.TrimSuffix(host, ".") == "localhost" || net.ParseIP(host).IsLoopback()
		if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
			return c, errors.New("model_base_url must use https or http on loopback")
		}
	}
	if c.ModelProvider != "openai" && c.ModelProvider != "codex" {
		return c, fmt.Errorf("model_provider %q is not supported (openai, codex)", c.ModelProvider)
	}
	if c.ModelFallbackProvider != "" && (c.ModelFallbackProvider != "openai" || c.ModelProvider != "codex" || ResolveSecret(c.ModelKey) == "") {
		return c, errors.New("model_fallback_provider requires codex, openai and a model_key")
	}
	if c.CodexRateCalls < 1 {
		return c, errors.New("codex_rate_calls must be positive")
	}
	for key, value := range map[string]string{"codex_call_timeout": c.CodexCallTimeout, "codex_rate_window": c.CodexRateWindow, "codex_rate_cooldown": c.CodexRateCooldown} {
		if key == "codex_call_timeout" && value == "" {
			continue
		}
		if d, err := time.ParseDuration(value); err != nil || d <= 0 {
			return c, fmt.Errorf("%s must be a positive duration", key)
		}
	}
	if c.ModelProvider == "codex" {
		if !c.CodexExperimental {
			return c, errors.New("codex provider is experimental; set codex_experimental = true")
		}
		if !filepath.IsAbs(c.CodexHome) {
			return c, errors.New("codex provider needs an absolute codex_home")
		}
		if c.CodexBin == "" {
			return c, errors.New("codex provider needs codex_bin")
		}
	}
	return c, nil
}

// ResolvedWhisperKey keeps alternate model credentials away from OpenAI.
func (c DaemonConfig) ResolvedWhisperKey() string {
	if key := ResolveSecret(c.WhisperKey); key != "" {
		return key
	}
	if c.ModelProvider == "openai" && c.ModelBaseURL == "" {
		return ResolveSecret(c.ModelKey)
	}
	return ""
}

func stripTOMLComment(raw string) string {
	in := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			in = !in
		case '#':
			if !in {
				return strings.TrimSpace(raw[:i])
			}
		}
	}
	return strings.TrimSpace(raw)
}

// ResolveSecret expands "env:VAR"; a literal is returned unchanged.
func ResolveSecret(v string) string {
	if strings.HasPrefix(v, "env:") {
		return os.Getenv(strings.TrimPrefix(v, "env:"))
	}
	return v
}

// ValidateAccounts checks only the enabled consumer configuration.
func (c DaemonConfig) ValidateAccounts() error {
	if !c.AccountsEnabled {
		return nil
	}
	if c.SiteBackupDays < 0 {
		return errors.New("site_backup_days must be nonnegative")
	}
	for _, value := range c.TrustedProxies {
		if net.ParseIP(value) == nil {
			if _, _, err := net.ParseCIDR(value); err != nil {
				return errors.New("trusted_proxies contains an invalid address or CIDR")
			}
		}
	}
	if c.InviteCodesFile != "" {
		return errors.New("invite_codes_file is obsolete; use admin invite create N")
	}
	if !filepath.IsAbs(c.AccountsRoot) {
		return errors.New("accounts_root must be absolute")
	}
	if c.AppleAudience == "" || c.AppleTeamID == "" || c.AppleKeyID == "" || ResolveSecret(c.ApplePrivateKey) == "" {
		return errors.New("accounts_enabled needs apple_audience, apple_team_id, apple_key_id and apple_private_key")
	}
	if c.Signup != "open" && c.Signup != "invite" && c.Signup != "closed" {
		return errors.New("signup must be open, invite or closed")
	}
	if c.QuotaTurnsDay < 0 || c.QuotaPhotoTurnsDay < 0 || c.ModelSlots <= 0 || c.ServicesMaxOpen <= 0 {
		return errors.New("quotas must be nonnegative; model_slots and services_max_open must be positive")
	}
	if d, err := time.ParseDuration(c.ServiceIdle); err != nil || d <= 0 {
		return errors.New("service_idle must be a positive duration")
	}
	return nil
}
