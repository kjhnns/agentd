package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/config"
	"github.com/kjhnns/agentd/internal/harness/antigravity"
	"github.com/kjhnns/agentd/internal/harness/codexexec"
)

func TestConfiguredHarness(t *testing.T) {
	for _, kind := range []string{"", "claude-code", "codex", "typo"} {
		cfg := &config.Config{Harness: []config.Harness{{Kind: kind}}}
		a, err := configuredHarness(cfg)
		if kind == "typo" {
			if err == nil {
				t.Fatal("unknown backend accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := kind
		if want == "" {
			want = "claude-code"
		}
		if a.Name() != want {
			t.Fatal(a.Name())
		}
	}
	if _, err := configuredHarness(&config.Config{Harness: make([]config.Harness, 2)}); err == nil {
		t.Fatal("multiple backends silently ignored")
	}
	cfg, err := config.Parse([]byte("[[harness]]\nkind = \"codex\"\nbin = \"/opt/bin/codex\"\nmodel = \"example-model\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Harness[0].Bin != "/opt/bin/codex" {
		t.Fatal(cfg.Harness)
	}
	if _, err = configuredHarness(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredHarnessAntigravity(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEON_TEST_KEY", "k-0123456789")
	cfg, err := config.Parse([]byte("[[harness]]\nkind = \"antigravity\"\nbin = \"" + bin + "\"\nmodel = \"gemini-4-neon\"\neffort = \"low\"\nturn_dir = \"" + dir + "\"\napi_key = \"env:NEON_TEST_KEY\"\nmax_parallel = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Without the explicit risk acknowledgement the harness does not start.
	if _, err := configuredHarness(cfg); err == nil || !strings.Contains(err.Error(), "antigravity_unsafe_tools_ack") {
		t.Fatalf("antigravity started without the ack: %v", err)
	}
	cfg, err = config.Parse([]byte("[[harness]]\nkind = \"antigravity\"\nbin = \"" + bin + "\"\nmodel = \"gemini-4-neon\"\neffort = \"low\"\nturn_dir = \"" + dir + "\"\napi_key = \"env:NEON_TEST_KEY\"\nmax_parallel = 2\nantigravity_unsafe_tools_ack = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := configuredHarness(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ag, ok := a.(*antigravity.Adapter)
	if !ok || ag.Name() != "antigravity" || ag.APIKey != "k-0123456789" || ag.Effort != "low" || ag.TurnRoot != dir {
		t.Fatalf("adapter %+v", a)
	}
	// An empty key or a relative turn dir refuses to start.
	cfg.Harness[0].APIKey = "env:NEON_TEST_UNSET"
	if _, err := configuredHarness(cfg); err == nil {
		t.Fatal("empty api key accepted")
	}
	cfg.Harness[0].APIKey, cfg.Harness[0].TurnDir = "literal-key", "turns"
	if _, err := configuredHarness(cfg); err == nil {
		t.Fatal("relative turn_dir accepted")
	}
}

func TestConfiguredHarnessCodexExec(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte("[[harness]]\nkind = \"codex-exec\"\nbin = \"" + bin + "\"\nmodel = \"gpt-6-astra\"\neffort = \"low\"\nturn_dir = \"" + dir + "\"\ncodex_home = \"" + dir + "/codex\"\naccount_root = \"" + dir + "/accounts\"\nmax_parallel = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := configuredHarness(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cx, ok := a.(*codexexec.Adapter)
	if !ok || cx.Name() != "codexexec" || cx.CodexHome != dir+"/codex" || cx.Effort != "low" || cx.TurnRoot != dir || cx.AccountRoot != dir+"/accounts" {
		t.Fatalf("adapter %+v", a)
	}
	for _, bad := range []func(){
		func() { cfg.Harness[0].CodexHome = "codex" },
		func() { cfg.Harness[0].CodexHome, cfg.Harness[0].TurnDir = dir, "turns" },
		func() { cfg.Harness[0].TurnDir, cfg.Harness[0].AccountRoot = dir, "accounts" },
	} {
		bad()
		if _, err := configuredHarness(cfg); err == nil {
			t.Fatalf("bad config accepted: %+v", cfg.Harness[0])
		}
	}
}

func TestListenAPIUnixSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.sock")
	// A stale socket from an earlier run is replaced.
	old, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	old.Close()
	ln, err := listenAPI("unix:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fi, err := os.Stat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode %v err %v", fi.Mode(), err)
	}
	if ln.Addr().Network() != "unix" {
		t.Fatal(ln.Addr().Network())
	}
	// A regular file at the path is never removed.
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenAPI("unix:" + plain); err == nil {
		t.Fatal("regular file replaced by a socket")
	}
	if _, err := listenAPI("unix:relative.sock"); err == nil {
		t.Fatal("relative socket path accepted")
	}
}
