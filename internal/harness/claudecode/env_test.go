package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/harness"
)

// TestStartScrubsChildEnv (hardening item 15): the real Start path hands the
// claude child the allow-listed environment. A fake claude writes its
// variable names to a file.
func TestStartScrubsChildEnv(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "env.txt")
	bin := filepath.Join(dir, "fake-claude")
	script := "#!/bin/sh\nenv | cut -d= -f1 > " + out + ".tmp && mv " + out + ".tmp " + out + "\nwhile IFS= read -r _line; do :; done\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth")
	t.Setenv("MEMORY_MCP_TOKEN", "mcp")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv("AGENTD_SECRET_FOR_TEST", "x")

	a := New(bin)
	h, err := a.Start(context.Background(), harness.SessionConfig{SessionID: "env", Cwd: dir})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Teardown(h)

	var names []string
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(out); err == nil {
			names = strings.Fields(string(b))
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake claude did not write its env")
		}
		time.Sleep(20 * time.Millisecond)
	}
	has := map[string]bool{}
	for _, n := range names {
		has[n] = true
	}
	if !has["CLAUDE_CODE_OAUTH_TOKEN"] || !has["PATH"] || !has["HOME"] {
		t.Errorf("child lacks a needed variable: %v", names)
	}
	for _, n := range []string{"MEMORY_MCP_TOKEN", "SSH_AUTH_SOCK", "AGENTD_SECRET_FOR_TEST"} {
		if has[n] {
			t.Errorf("child got %s", n)
		}
	}
}
