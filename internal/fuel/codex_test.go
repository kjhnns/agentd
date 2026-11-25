package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/media"
)

func fakeCodex(t *testing.T, body string) (string, string) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
set -eu
if [ "${1-}" = "--version" ]; then
    printf 'codex-cli fuel-test\n'
    exit 0
fi
printf '%s\000' "$@" > "$HOME/args"
cat /proc/$$/environ > "$HOME/environment"
pwd > "$HOME/work"
ls -A > "$HOME/contents"
printf '%s\n' "$$" > "$HOME/pid"
n=0
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) shift; output=$1 ;;
        --output-schema) shift; cp "$1" "$HOME/schema" ;;
        --image) shift; cp "$1" "$HOME/photo-$n"; n=$((n+1)) ;;
    esac
    shift
done
cat > "$HOME/prompt"
` + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, home
}

func codexTestRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func assertCodexCleanup(t *testing.T, home string) {
	t.Helper()
	work := strings.TrimSpace(string(codexTestRead(t, filepath.Join(home, "work"))))
	if _, err := os.Stat(filepath.Dir(work)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary files remain: %v", err)
	}
}

func TestCodexEstimate(t *testing.T) {
	for _, tc := range []struct {
		name, body, want, errText, exit string
	}{
		{"success", `printf ' {"text":"PRIVATE-ANSWER"}\n' > "$output"`, `{"text":"PRIVATE-ANSWER"}`, "", "exit status 0"},
		{"empty_object", `printf '{}' > "$output"`, `{}`, "", "exit status 0"},
		{"nonzero", `printf '{}' > "$output"; echo PRIVATE-STDERR >&2; echo PRIVATE-STDOUT; exit 7`, "", "execution failed", "exit status 7"},
		{"missing_output", `printf '{}'`, "", "read output", "exit status 0"},
		{"array", `printf '[]' > "$output"`, "", "not a JSON object", "exit status 0"},
		{"null", `printf 'null' > "$output"`, "", "not a JSON object", "exit status 0"},
		{"string", `printf '"PRIVATE-ANSWER"' > "$output"`, "", "not a JSON object", "exit status 0"},
		{"number", `printf '42' > "$output"`, "", "not a JSON object", "exit status 0"},
		{"bool", `printf 'true' > "$output"`, "", "not a JSON object", "exit status 0"},
		{"invalid", `printf '{PRIVATE-ANSWER' > "$output"`, "", "not a JSON object", "exit status 0"},
		{"trailing", `printf '{} {}' > "$output"`, "", "not a JSON object", "exit status 0"},
		{"empty", `: > "$output"`, "", "not a JSON object", "exit status 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, home := fakeCodex(t, tc.body)
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			c := newTestCodex(t, bin, home, "test-model", "low")
			raw, err := c.Estimate(context.Background(), ModelInput{Text: "PRIVATE-PROMPT", Images: [][]byte{[]byte("photo")}})
			if tc.errText == "" {
				if err != nil || string(raw) != tc.want {
					t.Fatalf("got %s, %v", raw, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.errText) || raw != nil {
				t.Fatalf("got %s, %v; want %s", raw, err, tc.errText)
			}
			line := logs.String()
			if strings.Count(line, "\n") != 1 || !strings.Contains(line, "duration=") || !strings.Contains(line, "exit="+tc.exit) || !strings.Contains(line, "photos=1") {
				t.Fatalf("unexpected log: %s", line)
			}
			for _, secret := range []string{"PRIVATE-PROMPT", "PRIVATE-ANSWER", "PRIVATE-STDERR", "PRIVATE-STDOUT"} {
				if strings.Contains(line+fmt.Sprint(err), secret) {
					t.Fatalf("leaked %s", secret)
				}
			}
			assertCodexCleanup(t, home)
		})
	}
}

func TestCodexInvocation(t *testing.T) {
	for _, tc := range []struct {
		name, effort string
		images, refs [][]byte
		defaultBin   bool
	}{
		{name: "default_binary_and_effort", defaultBin: true},
		{name: "one_photo", images: [][]byte{[]byte("first")}},
		{name: "photos", effort: "low", images: [][]byte{[]byte("first"), []byte("second")}},
		{name: "stored_photos", effort: "high", images: [][]byte{[]byte("new")}, refs: [][]byte{[]byte("stored")}},
		{name: "stored_only", refs: [][]byte{[]byte("stored")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, home := fakeCodex(t, `printf '{}' > "$output"`)
			t.Setenv("CODEX_HOME", "/must-not-inherit")
			t.Setenv("HOME", "/must-not-inherit")
			t.Setenv("OPENAI_API_KEY", "PRIVATE-API-KEY")
			t.Setenv("FUEL_TOKEN", "PRIVATE-TOKEN")
			t.Setenv("PATH", filepath.Dir(bin)+":/usr/bin:/bin")
			if tc.defaultBin {
				bin = ""
			}
			in := ModelInput{Text: "food\n--model=untrusted", Images: tc.images, RefImages: tc.refs, Hint: "retry hint"}
			c := newTestCodex(t, bin, home, "test-model", tc.effort)
			if _, err := c.Estimate(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			work := strings.TrimSpace(string(codexTestRead(t, filepath.Join(home, "work"))))
			dir := filepath.Dir(work)
			want := []string{"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral",
				"--skip-git-repo-check", "-s", "read-only", "-C", work, "-m", "test-model",
				"-c", "web_search=disabled"}
			if tc.effort != "" {
				want = append(want, "-c", "model_reasoning_effort="+strconv.Quote(tc.effort))
			}
			want = append(want, "--output-schema", filepath.Join(dir, "schema.json"), "-o", filepath.Join(dir, "answer.json"))
			// Pin the reference list independently of the adapter.
			for _, feature := range strings.Fields(`shell_tool unified_exec unified_exec_tty apps browser_use
browser_use_external browser_use_full_cdp_access computer_use image_generation multi_agent plugins remote_plugin
plugin_sharing skill_search tool_suggest view_image hooks in_app_browser in_app_chat in_app_dictation
in_app_local_automation code_mode_host goals sleep_tool worktrees workspace_dependencies skill_mcp_dependency_install realtime_conversation`) {
				want = append(want, "--disable", feature)
			}
			photos := append(append([][]byte{}, tc.images...), tc.refs...)
			for i, photo := range photos {
				want = append(want, "--image", filepath.Join(dir, fmt.Sprintf("photo-%d.jpg", i)))
				if got := codexTestRead(t, filepath.Join(home, fmt.Sprintf("photo-%d", i))); !bytes.Equal(got, photo) {
					t.Fatalf("photo %d: %q", i, got)
				}
			}
			want = append(want, "--", "-")
			got := strings.Split(strings.TrimSuffix(string(codexTestRead(t, filepath.Join(home, "args"))), "\x00"), "\x00")
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("args\ngot  %q\nwant %q", got, want)
			}
			env := strings.Split(strings.TrimSuffix(string(codexTestRead(t, filepath.Join(home, "environment"))), "\x00"), "\x00")
			wantEnv := []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=" + os.Getenv("PATH")}
			if !reflect.DeepEqual(env, wantEnv) {
				t.Fatalf("environment: %q, want %q", env, wantEnv)
			}
			if contents := codexTestRead(t, filepath.Join(home, "contents")); len(contents) != 0 {
				t.Fatalf("working directory is not empty: %s", contents)
			}
			wantSchema, _ := json.Marshal(outputSchema())
			if got := codexTestRead(t, filepath.Join(home, "schema")); !bytes.Equal(got, wantSchema) {
				t.Fatal("wrong output schema")
			}
			wantPrompt := systemFor(in) + "\n\n" + userContent(in)[0]["text"].(string)
			if got := string(codexTestRead(t, filepath.Join(home, "prompt"))); got != wantPrompt {
				t.Fatal("wrong prompt")
			}
			assertCodexCleanup(t, home)
		})
	}
}

func TestCodexCancellation(t *testing.T) {
	for _, adapter := range []string{"legacy", "transport"} {
		for _, name := range []string{"deadline", "cancel"} {
			t.Run(adapter+"/"+name, func(t *testing.T) {
				bin, home := fakeCodex(t, `sleep 30 &
printf '%s\n' "$!" > "$HOME/child"
printf '{}' > "$output"
wait`)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				result := make(chan error, 1)
				c := newTestCodex(t, bin, home, "test", "")
				go func() {
					var raw json.RawMessage
					var err error
					if adapter == "legacy" {
						raw, err = c.Estimate(ctx, ModelInput{})
					} else {
						raw, _, err = (&CodexTransport{codex: c}).Call(ctx, transportTestRequest())
					}
					if raw != nil {
						result <- errors.New("returned output after cancellation")
						return
					}
					result <- err
				}()
				ready := time.Now().Add(3 * time.Second)
				for {
					if _, err := os.Stat(filepath.Join(home, "child")); err == nil {
						break
					}
					if time.Now().After(ready) {
						t.Fatal("child did not start")
					}
					time.Sleep(5 * time.Millisecond)
				}
				want := context.DeadlineExceeded
				if name == "cancel" {
					cancel()
					want = context.Canceled
				}
				select {
				case err := <-result:
					if adapter == "transport" && name == "deadline" && transportTestErrorKind(err) != "timeout" {
						t.Fatalf("untyped timeout: %v", err)
					}
					if !errors.Is(err, want) {
						t.Fatalf("got %v, want %v", err, want)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("process did not stop")
				}
				for _, file := range []string{"pid", "child"} {
					pid, err := strconv.Atoi(strings.TrimSpace(string(codexTestRead(t, filepath.Join(home, file)))))
					if err != nil || pid <= 0 {
						t.Fatalf("bad pid: %d, %v", pid, err)
					}
					deadline := time.Now().Add(time.Second)
					for {
						// An orphan can remain a zombie until init reaps it.
						stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
						if errors.Is(err, os.ErrNotExist) || (err == nil && strings.Contains(string(stat), ") Z ")) {
							break
						}
						if time.Now().After(deadline) {
							_ = syscall.Kill(pid, syscall.SIGKILL)
							t.Fatalf("%s process %d survived cancellation", file, pid)
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
				assertCodexCleanup(t, home)
			})
		}
	}
}

func TestCodexBeforeStart(t *testing.T) {
	for _, name := range []string{"missing_binary", "relative_home", "canceled"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bin, home := fakeCodex(t, `exit 99`)
			c := newTestCodex(t, bin, home, "test", "")
			if name == "missing_binary" {
				if err := os.Remove(bin); err != nil {
					t.Fatal(err)
				}
			}
			if name == "relative_home" {
				c.Home = "relative"
			}
			if name == "canceled" {
				cancel()
			}
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			if raw, err := c.Estimate(ctx, ModelInput{}); err == nil || raw != nil {
				t.Fatalf("got %s, %v", raw, err)
			}
			if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "exit=not_started photos=0") {
				t.Fatalf("unexpected log: %s", logs.String())
			}
		})
	}
}

func TestCodexProviderConfig(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		valid        bool
	}{
		{"default", "", true},
		{"openai", `model_provider = "openai"`, true},
		{"codex", "codex_experimental = true\nmodel_provider = \"codex\"\ncodex_home = \"/srv/codex\"", true},
		{"all_keys", "codex_experimental = true\nmodel_provider = \"codex\"\ncodex_home = \"/srv/codex\"\ncodex_bin = \"/opt/codex\"\nmodel = \"test-model\"\nmodel_effort = \"low\"", true},
		{"missing_home", `model_provider = "codex"`, false},
		{"empty_home", "model_provider = \"codex\"\ncodex_home = \"\"", false},
		{"relative_home", "model_provider = \"codex\"\ncodex_home = \"relative\"", false},
		{"tilde_home", "model_provider = \"codex\"\ncodex_home = \"~/.codex\"", false},
		{"empty_binary", "model_provider = \"codex\"\ncodex_home = \"/srv/codex\"\ncodex_bin = \"\"", false},
		{"unused_codex_keys", "codex_home = \"relative\"\ncodex_bin = \"\"", true},
		{"unsupported", `model_provider = "anthropic"`, false},
		{"empty_provider", `model_provider = ""`, false},
		{"case_sensitive", `model_provider = "CODEX"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := tc.config
			if strings.Contains(config, `model_provider = "codex"`) && !tc.valid {
				config += "\ncodex_experimental = true"
			}
			c, err := ParseDaemonConfig([]byte(config))
			if (err == nil) != tc.valid {
				t.Fatalf("config: %v", err)
			}
			if tc.name == "default" && (c.ModelProvider != "openai" || c.Model != "gpt-5.1" || c.ModelBaseURL != "" || c.CodexBin != "codex" || c.CodexHome != "" || c.ModelEffort != "" || c.WhisperKey != "" || c.CodexExperimental) {
				t.Fatalf("defaults: %+v", c)
			}
			if tc.name == "all_keys" && (c.CodexBin != "/opt/codex" || c.CodexHome != "/srv/codex" || c.Model != "test-model" || c.ModelEffort != "low" || !c.CodexExperimental) {
				t.Fatalf("keys: %+v", c)
			}
		})
	}
}

type codexTestTransport func(*http.Request) (*http.Response, error)

func TestCodexExperimentalConfig(t *testing.T) {
	for _, tc := range []struct {
		setting string
		valid   bool
	}{
		{"", false},
		{"codex_experimental = false", false},
		{"codex_experimental = true", true},
		{`codex_experimental = "true"`, false},
		{"codex_experimental = PRIVATE", false},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			_, err := ParseDaemonConfig([]byte("model_provider = \"codex\"\ncodex_home = \"/srv/codex\"\n" + tc.setting))
			if (err == nil) != tc.valid || (err != nil && strings.Contains(err.Error(), "PRIVATE")) {
				t.Fatalf("config: %v", err)
			}
		})
	}
}

func TestCodexVersion(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		verified     []string
		valid        bool
	}{
		{"production_list", "codex-cli 0.158.0\n", codexVerifiedVersions, true},
		{"production_list_other_version", "codex-cli 0.159.0\n", codexVerifiedVersions, false},
		{"verified", "codex-cli 0.158.0\n", []string{"0.158.0"}, true},
		{"different", "codex-cli 0.159.0\n", []string{"0.158.0"}, false},
		{"suffix", "codex-cli 0.158.0-dev\n", []string{"0.158.0"}, false},
		{"bare", "0.158.0", []string{"0.158.0"}, false},
		{"extra_line", "codex-cli 0.158.0\nother", []string{"0.158.0"}, false},
		{"empty", "", []string{"0.158.0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkCodexVersion(tc.output, tc.verified)
			if (err == nil) != tc.valid || (err != nil && !strings.Contains(err.Error(), "TestCodexToolInventory")) {
				t.Fatalf("version: %v", err)
			}
		})
	}
}

func TestValidateCodex(t *testing.T) {
	for _, tc := range []struct {
		name, provider, body, want string
		optIn, runs, canceled      bool
		model                      string
	}{
		{name: "default", provider: "openai"},
		{name: "unused_opt_in", provider: "openai", optIn: true},
		{name: "no_opt_in", provider: "codex", want: "codex_experimental = true"},
		{name: "unverified", provider: "codex", optIn: true, runs: true, body: "printf 'codex-cli 0.157.0\\n'", want: "unverified version"},
		{name: "unverified_model", provider: "codex", optIn: true, runs: true, body: "printf 'codex-cli 0.158.0\\n'", model: "gpt-5.1", want: "unverified model"},
		{name: "verified_pair", provider: "codex", optIn: true, runs: true, body: "printf 'codex-cli 0.158.0\\n'", model: "gpt-6-astra"},
		{name: "failed", provider: "codex", optIn: true, runs: true, body: "exit 7", want: "--version failed"},
		{name: "empty", provider: "codex", optIn: true, runs: true, want: "unverified version"},
		{name: "canceled", provider: "codex", optIn: true, canceled: true, want: "--version failed"},
		{name: "missing_binary", provider: "codex", optIn: true, want: "--version failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			bin := filepath.Join(t.TempDir(), "codex")
			if tc.name != "missing_binary" {
				script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/args\"\n" + tc.body + "\n"
				if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			c := DefaultDaemonConfig()
			c.ModelProvider, c.CodexBin, c.CodexHome, c.CodexExperimental = tc.provider, bin, home, tc.optIn
			if tc.model != "" {
				c.Model = tc.model
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			err := c.ValidateCodex(ctx)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
			args, readErr := os.ReadFile(filepath.Join(home, "args"))
			if tc.runs {
				if readErr != nil || string(args) != "--version\n" {
					t.Fatalf("args %q: %v", args, readErr)
				}
			} else if !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("unexpected binary invocation: %q, %v", args, readErr)
			}
		})
	}
}

func TestWhisperKeyConfig(t *testing.T) {
	t.Setenv("FUEL_TEST_WHISPER", "whisper-secret")
	t.Setenv("FUEL_TEST_MODEL", "model-secret")
	t.Setenv("FUEL_TEST_EMPTY", "")
	for _, provider := range []string{"openai", "codex"} {
		for _, base := range []string{"", "https://api.openai.com/v1", "https://example.com/v1"} {
			for _, modelKey := range []string{"", "model-secret", "env:FUEL_TEST_MODEL", "env:FUEL_TEST_EMPTY"} {
				for _, whisperKey := range []string{"", "whisper-secret", "env:FUEL_TEST_WHISPER", "env:FUEL_TEST_EMPTY"} {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", provider, base, modelKey, whisperKey), func(t *testing.T) {
						raw := fmt.Sprintf("model_provider = %q\nmodel_base_url = %q\nmodel_key = %q\nwhisper_key = %q\ncodex_home = \"/srv/codex\"\ncodex_experimental = true\n", provider, base, modelKey, whisperKey)
						c, err := ParseDaemonConfig([]byte(raw))
						if err != nil {
							t.Fatal(err)
						}
						want := ""
						if whisperKey == "whisper-secret" || whisperKey == "env:FUEL_TEST_WHISPER" {
							want = "whisper-secret"
						} else if provider == "openai" && base == "" && (modelKey == "model-secret" || modelKey == "env:FUEL_TEST_MODEL") {
							want = "model-secret"
						}
						key := c.ResolvedWhisperKey()
						if key != want {
							t.Fatalf("key %q, want %q", key, want)
						}
						calls := 0
						var asr media.Transcriber
						if key != "" {
							w := media.NewWhisper(key, c.WhisperModel, "")
							w.Client = &http.Client{Transport: codexTestTransport(func(r *http.Request) (*http.Response, error) {
								calls++
								if r.URL.String() != "https://api.openai.com/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer "+want {
									t.Fatalf("unexpected transcription destination or credential")
								}
								return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"text":"two eggs","duration":1}`))}, nil
							})}
							asr = w
						}
						s := &Service{o: Options{ASR: asr, StateDir: t.TempDir(), ASRTimeout: time.Second}}
						text, apiErr := s.transcribe(context.Background(), []byte("audio"), ".wav")
						if want == "" {
							if calls != 0 || apiErr == nil || !strings.Contains(fmt.Sprint(apiErr), "voice transcription is not configured") {
								t.Fatalf("disabled voice: calls=%d error=%v", calls, apiErr)
							}
						} else if calls != 1 || apiErr != nil || text != "two eggs" {
							t.Fatalf("voice: calls=%d text=%q error=%v", calls, text, apiErr)
						}
					})
				}
			}
		}
	}
}

func (f codexTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestModelBaseURLConfig(t *testing.T) {
	for _, tc := range []struct {
		url   string
		valid bool
	}{
		{"", true},
		{"https://generativelanguage.googleapis.com/v1beta/openai", true},
		{"https://example.com:8443/v1/", true},
		{"http://localhost:8080/v1", true},
		{"http://LOCALHOST./v1", true},
		{"http://127.0.0.1:8080/v1", true},
		{"http://127.5.6.7/v1", true},
		{"http://[::1]:8080/v1", true},
		{"http://[::ffff:127.0.0.1]/v1", true},
		{"http://example.com/v1", false},
		{"http://localhost.example.com/v1", false},
		{"http://127.0.0.1./v1", false},
		{"http://192.168.1.2/v1", false},
		{"http://0.0.0.0/v1", false},
		{"http://[::]/v1", false},
		{"ftp://localhost/v1", false},
		{"/v1", false},
		{"https:///v1", false},
		{"https://:443/v1", false},
		{"https://example.com:bad/v1", false},
		{"https://example.com/%zz", false},
		{"https://user:PRIVATE@example.com/v1", false},
		{"https://example.com/v1?key=PRIVATE", false},
		{"https://example.com/v1?", false},
		{"https://example.com/v1#PRIVATE", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			c, err := ParseDaemonConfig([]byte("model_base_url = \"" + tc.url + "\""))
			if (err == nil) != tc.valid || (err != nil && strings.Contains(err.Error(), "PRIVATE")) {
				t.Fatalf("config: %v", err)
			}
			if !tc.valid {
				return
			}
			base := tc.url
			if base == "" {
				base = "https://api.openai.com/v1"
			}
			calls := 0
			client := &http.Client{Transport: codexTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != strings.TrimRight(base, "/")+"/chat/completions" {
					t.Fatalf("request URL: %s", r.URL)
				}
				if r.Header.Get("Authorization") != "Bearer test-key" {
					t.Fatal("missing API key")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"{}"}}]}`))}, nil
			})}
			o := &OpenAI{BaseURL: c.ModelBaseURL, Key: "test-key", Model: c.Model, Client: client}
			if raw, err := o.Estimate(context.Background(), ModelInput{}); err != nil || string(raw) != "{}" || calls != 1 {
				t.Fatalf("estimate: %s, %v, calls=%d", raw, err, calls)
			}
		})
	}
}

func newTestCodex(t *testing.T, bin, home, model, effort string) *Codex {
	t.Helper()
	cfg := DaemonConfig{CodexExperimental: true, CodexBin: bin, CodexHome: home, Model: model, ModelEffort: effort}
	c, err := newCodex(context.Background(), cfg, []string{"fuel-test"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCodexConstructorGate(t *testing.T) {
	for _, name := range []string{"literal", "nil", "no_opt_in", "unverified", "wrong_provider", "changed_binary", "changed_home", "changed_model", "changed_effort"} {
		t.Run(name, func(t *testing.T) {
			bin, home := fakeCodex(t, `printf '{}' > "$output"`)
			cfg := DaemonConfig{CodexExperimental: true, CodexBin: bin, CodexHome: home}
			var c *Codex
			var err error
			switch name {
			case "literal":
				c = &Codex{Bin: bin, Home: home}
			case "nil":
			case "no_opt_in":
				cfg.CodexExperimental = false
				c, err = newCodex(context.Background(), cfg, []string{"fuel-test"})
			case "unverified":
				c, err = NewCodex(context.Background(), cfg)
			case "wrong_provider":
				cfg.ModelProvider = "openai"
				c, err = NewCodex(context.Background(), cfg)
			default:
				c = newTestCodex(t, bin, home, "test", "low")
				switch name {
				case "changed_binary":
					c.Bin += "-other"
				case "changed_home":
					c.Home = t.TempDir()
				case "changed_model":
					c.Model = "other"
				case "changed_effort":
					c.Effort = "high"
				}
			}
			if err == nil {
				_, err = c.Estimate(context.Background(), ModelInput{})
			}
			if err == nil {
				t.Fatal("gate accepted an unvalidated adapter")
			}
			if _, err := os.Stat(filepath.Join(home, "args")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("binary executed: %v", err)
			}
		})
	}
}

// The provider starts only for a model the tool inventory test has covered.
func TestCodexModelGate(t *testing.T) {
	if err := checkCodexModel("gpt-6-astra"); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"", "gpt-5.1", "gpt-5.3-codex", "gpt-6-astra-mini", "GPT-6-ASTRA"} {
		if err := checkCodexModel(model); err == nil || !strings.Contains(err.Error(), "TestCodexToolInventory") {
			t.Fatalf("model %q: %v", model, err)
		}
	}
}
