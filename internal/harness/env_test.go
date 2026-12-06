package harness

import (
	"reflect"
	"testing"
)

// TestChildEnvAllowList (hardening item 15): a model child gets only the
// allow-listed variables. agentd's other secrets, the ssh agent socket and
// systemd bookkeeping stay out; the claude list keeps its auth and switches,
// the codex list keeps the memory MCP bearer it reads by name.
func TestChildEnvAllowList(t *testing.T) {
	environ := []string{
		"HOME=/h", "PATH=/bin", "LANG=C.UTF-8", "LC_ALL=C", "XDG_RUNTIME_DIR=/run/user/1",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1/bus", "HTTPS_PROXY=http://127.0.0.1:8809",
		"CLAUDE_CODE_OAUTH_TOKEN=oauth", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_TELEMETRY=1",
		"ANTHROPIC_API_KEY=ak", "MEMORY_MCP_TOKEN=mcp", "SSH_AUTH_SOCK=/run/ssh", "GPG_AGENT_INFO=x",
		"AGENTD_WATCH_TOKEN=w", "MUTA_API_BEARER=b", "OPENAI_API_KEY=o", "INVOCATION_ID=i",
		"JOURNAL_STREAM=j", "CODEX_HOME=/c", "noequals", "=empty",
	}
	claude := ChildEnv(environ, ClaudeEnvNames, ClaudeEnvPrefixes)
	wantClaude := []string{
		"HOME=/h", "PATH=/bin", "LANG=C.UTF-8", "LC_ALL=C", "XDG_RUNTIME_DIR=/run/user/1",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1/bus", "HTTPS_PROXY=http://127.0.0.1:8809",
		"CLAUDE_CODE_OAUTH_TOKEN=oauth", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_TELEMETRY=1",
		"ANTHROPIC_API_KEY=ak",
	}
	if !reflect.DeepEqual(claude, wantClaude) {
		t.Errorf("claude env =\n%q\nwant\n%q", claude, wantClaude)
	}
	codex := ChildEnv(environ, CodexEnvNames, nil)
	wantCodex := []string{
		"HOME=/h", "PATH=/bin", "LANG=C.UTF-8", "LC_ALL=C", "XDG_RUNTIME_DIR=/run/user/1",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1/bus", "HTTPS_PROXY=http://127.0.0.1:8809",
		"MEMORY_MCP_TOKEN=mcp", "OPENAI_API_KEY=o", "CODEX_HOME=/c",
	}
	if !reflect.DeepEqual(codex, wantCodex) {
		t.Errorf("codex env =\n%q\nwant\n%q", codex, wantCodex)
	}
}
