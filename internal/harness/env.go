package harness

import (
	"os"
	"strings"
)

// The environment of a MODEL child process (the claude or codex CLI and every
// tool the model runs) is built from an allow list, never inherited whole:
// agentd's own environment holds secrets the model does not need (another
// MCP bearer, channel tokens resolved through `env:` config references) and an
// ssh agent socket. A variable not listed here does not reach the model.

// baseEnvNames are what any CLI child and its tools need: identity, locale,
// paths, the user session bus (systemctl --user, keyrings), gpg and pass
// locations, proxies (muta's egress proxy) and CA bundles.
var baseEnvNames = []string{
	"HOME", "USER", "LOGNAME", "SHELL", "PATH", "LANG", "LANGUAGE", "TZ", "TERM", "TMPDIR",
	"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME",
	"XDG_DATA_DIRS", "XDG_CONFIG_DIRS", "DBUS_SESSION_BUS_ADDRESS", "GNUPGHOME", "PASSWORD_STORE_DIR",
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "no_proxy", "all_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR",
}

var basePrefixes = []string{"LC_"}

// ClaudeEnvNames and ClaudeEnvPrefixes are what the Claude Code CLI adds: its
// auth (CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY), its config dir and its
// switches (CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC, DISABLE_TELEMETRY,
// DISABLE_AUTOUPDATER and friends, set by the muta unit). The memory MCP
// bearer is NOT here: the claude config carries its own header.
var (
	ClaudeEnvNames    = []string{"CLAUDE_CONFIG_DIR"}
	ClaudeEnvPrefixes = []string{"CLAUDE_CODE_", "ANTHROPIC_", "DISABLE_"}
)

// CodexEnvNames is what the Codex CLI adds: its home, its API-key auth, and
// MEMORY_MCP_TOKEN, which its memory MCP entry reads through
// bearer_token_env_var.
var CodexEnvNames = []string{"CODEX_HOME", "OPENAI_API_KEY", "OPENAI_BASE_URL", "MEMORY_MCP_TOKEN"}

// ChildEnv keeps the entries of environ (KEY=value) whose key is a base name,
// has a base prefix, or is in names or has one of prefixes. Order follows
// environ; a later duplicate key wins, as in exec.
func ChildEnv(environ, names, prefixes []string) []string {
	allow := make(map[string]bool, len(baseEnvNames)+len(names))
	for _, n := range baseEnvNames {
		allow[n] = true
	}
	for _, n := range names {
		allow[n] = true
	}
	pre := append(append([]string(nil), basePrefixes...), prefixes...)
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if allow[k] || hasAnyPrefix(k, pre) {
			out = append(out, kv)
		}
	}
	return out
}

func hasAnyPrefix(k string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// ClaudeChildEnv is the environment of a claude CLI child of this process.
func ClaudeChildEnv() []string {
	return ChildEnv(os.Environ(), ClaudeEnvNames, ClaudeEnvPrefixes)
}

// CodexChildEnv is the environment of a codex CLI child of this process.
func CodexChildEnv() []string {
	return ChildEnv(os.Environ(), CodexEnvNames, nil)
}
