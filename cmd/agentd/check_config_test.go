package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckConfig(t *testing.T) {
	t.Setenv("AGENTD_CHECK_MISSING_BEARER", "")
	for _, tc := range []struct {
		name, src, problem string
		code               int
	}{
		{"defaults", "", "note:", 0},
		{"codex", "[[harness]]\nkind = \"codex\"", "note:", 0},
		{"missing env", "[server]\napi_bearer = \"env:AGENTD_CHECK_MISSING_BEARER\"", "note:", 0},
		{"harness", "[[harness]]\nkind = \"typo\"", "unsupported harness kind", 1},
		{"multiple harnesses", "[[harness]]\n[[harness]]", "exactly one", 1},
		{"codex prompt file", "[[harness]]\nkind = \"codex\"\nprompt_dir = \"prompts\"", "prompt_dir", 1},
		{"unknown key", "[server]\nunknown = 1", "unknown [server] key", 1},
		{"unknown channel", "[[channel]]\nkind = \"whatsapp\"", "unknown channel kind", 1},
		{"missing channel kind", "[[channel]]", "unknown channel kind", 1},
		{"schedule", "[[job]]\nname = \"bad\"\nschedule = \"oops\"\nprompt = \"task\"", "job", 1},
		{"trigger", "[[job]]\nname = \"bad\"\ntrigger = \"file\"", "unknown trigger", 1},
		{"timezone", "[[job]]\nname = \"bad\"\nschedule = \"@daily 07:00\"\ntz = \"Not/A/Zone\"", "tz", 1},
		{"notify", "[[job]]\nname = \"bad\"\nnotify = \"sometimes\"", "notify", 1},
		{"name", "[[job]]", "name is required", 1},
		{"prompt", "[[job]]\nname = \"bad\"\nschedule = \"@every 1h\"", "prompt is required", 1},
		{"valid jobs and channels", "[[job]]\nname = \"daily\"\nschedule = \"@daily 07:00\"\nprompt = \"task\"\n[[channel]]\nkind = \"watch\"\n[[channel]]\nkind = \"web\"\n[[channel]]\nkind = \"telegram\"", "note:", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state := filepath.Join(dir, "state")
			src := "[server]\nstate_dir = \"" + state + "\"\n" + tc.src
			path := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, diagnostic bytes.Buffer
			code := checkConfig([]string{"-config", path}, &out, &diagnostic, false)
			if code != tc.code || !strings.Contains(diagnostic.String(), tc.problem) {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), diagnostic.String())
			}
			if tc.code == 0 && out.String() != "ok\n" || tc.code != 0 && out.Len() != 0 {
				t.Fatalf("stdout = %q", out.String())
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("checker created state: %v", err)
			}
		})
	}
}

func TestCheckConfigReportsAllProblems(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	src := "[[harness]]\nkind = \"typo\"\n[[job]]\nname = \"bad\"\ntrigger = \"file\"\n[[job]]\nname = \"bad\"\ntrigger = \"webhook\"\n[[channel]]\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	if code := checkConfig([]string{"-config", path}, &out, &diagnostic, false); code != 1 {
		t.Fatal(code)
	}
	for _, problem := range []string{"unsupported harness", "duplicate job name", "unknown trigger kind \"file\"", "unknown trigger kind \"webhook\"", "unknown channel kind"} {
		if !strings.Contains(diagnostic.String(), problem) {
			t.Fatalf("missing %q in %s", problem, diagnostic.String())
		}
	}
	if len(strings.Split(strings.TrimSpace(diagnostic.String()), "\n")) != 6 {
		t.Fatalf("expected one line per problem and note: %q", diagnostic.String())
	}
}

func TestCheckConfigSecrets(t *testing.T) {
	for _, tc := range []struct{ header, key string }{
		{"[server]", "api_bearer"}, {"[[channel]]", "token"}, {"[media]", "whisper_key"},
	} {
		for _, value := range []string{"TOP_SECRET", `"TOP_SECRET" trailing`, `"TOP_SECRET"`} {
			t.Run(tc.key+value, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.toml")
				if err := os.WriteFile(path, []byte(tc.header+"\n"+tc.key+" = "+value), 0o600); err != nil {
					t.Fatal(err)
				}
				var out, diagnostic bytes.Buffer
				checkConfig([]string{"-config", path}, &out, &diagnostic, false)
				if strings.Contains(out.String()+diagnostic.String(), "TOP_SECRET") {
					t.Fatalf("secret leaked: %s%s", &out, &diagnostic)
				}
			})
		}
	}
}

func TestServePreflight(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	state := filepath.Join(dir, "state")
	if err := os.WriteFile(path, []byte("[server]\nstate_dir = \""+state+"\""), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	if code := checkConfig([]string{"-config", path}, &out, &diagnostic, true); code != 1 || !strings.Contains(diagnostic.String(), "refusing to start") {
		t.Fatalf("code=%d stderr=%s", code, &diagnostic)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("preflight created state: %v", err)
	}
}

func TestCheckConfigCommandErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"-help"}, 0},
		{[]string{"-unknown"}, 1},
		{[]string{"unexpected"}, 1},
		{[]string{"-config", filepath.Join(t.TempDir(), "missing.toml")}, 1},
	} {
		var out, diagnostic bytes.Buffer
		if code := checkConfig(tc.args, &out, &diagnostic, false); code != tc.code || diagnostic.Len() == 0 || out.Len() != 0 {
			t.Fatalf("args=%v: code=%d stdout=%q stderr=%q", tc.args, code, out.String(), diagnostic.String())
		}
	}
}

func TestCheckConfigRedactsResolvedSecrets(t *testing.T) {
	t.Setenv("AGENTD_CHECK_SECRET", "secret-value")
	for _, src := range []string{
		"[server]\napi_bearer \"secret-value\"",
		"[server]\napi_bearer = \"env:AGENTD_CHECK_SECRET\"\n[[harness]]\nkind = \"secret-value\"",
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, diagnostic bytes.Buffer
		if code := checkConfig([]string{"-config", path}, &out, &diagnostic, false); code != 1 {
			t.Fatal(code)
		}
		if strings.Contains(out.String()+diagnostic.String(), "secret-value") || strings.Contains(diagnostic.String(), "env:AGENTD_CHECK_SECRET") {
			t.Fatalf("secret leaked: %s%s", &out, &diagnostic)
		}
	}
}
