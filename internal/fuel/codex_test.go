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
	"sort"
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
		{"success", `printf ' {"text":"PRIVATE-ANSWER"}\n' > "$output"`, `{"text":"PRIVATE-ANSWER"}`, "", "0"},
		{"empty_object", `printf '{}' > "$output"`, `{}`, "", "0"},
		{"large_stdout", `head -c 4194305 /dev/zero; printf '{}' > "$output"`, `{}`, "", "0"},
		{"nonzero", `printf '{}' > "$output"; echo PRIVATE-STDERR >&2; echo PRIVATE-STDOUT; exit 7`, "", "failed", "7"},
		{"missing_output", `printf '{}'`, "", "failed", "0"},
		{"array", `printf '[]' > "$output"`, "", "failed", "0"},
		{"null", `printf 'null' > "$output"`, "", "failed", "0"},
		{"string", `printf '"PRIVATE-ANSWER"' > "$output"`, "", "failed", "0"},
		{"number", `printf '42' > "$output"`, "", "failed", "0"},
		{"bool", `printf 'true' > "$output"`, "", "failed", "0"},
		{"invalid", `printf '{PRIVATE-ANSWER' > "$output"`, "", "failed", "0"},
		{"trailing", `printf '{} {}' > "$output"`, "", "failed", "0"},
		{"empty", `: > "$output"`, "", "failed", "0"},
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
			if strings.Count(line, "\n") != 1 || !strings.Contains(line, "duration=") || !strings.Contains(line, "exit="+tc.exit) {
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
			want = append(want,
				"-c", `model_provider="fuel_transport"`,
				"-c", `model_providers.fuel_transport.name="Fuel single call"`,
				"-c", `model_providers.fuel_transport.base_url="https://chatgpt.com/backend-api/codex"`,
				"-c", `model_providers.fuel_transport.wire_api="responses"`,
				"-c", "model_providers.fuel_transport.requires_openai_auth=true",
				"-c", "model_providers.fuel_transport.request_max_retries=0",
				"-c", "model_providers.fuel_transport.stream_max_retries=0",
				"-c", fmt.Sprintf("model_providers.fuel_transport.stream_idle_timeout_ms=%d", c.callTimeout(len(tc.images)+len(tc.refs) > 0).Milliseconds()),
				"-c", "model_providers.fuel_transport.supports_websockets=false")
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
			if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "exit=-1") {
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
						s := &Service{serviceState: &serviceState{o: Options{ASR: asr, StateDir: t.TempDir(), ASRTimeout: time.Second}}}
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
	c.pacer = newCodexPacer(5, 30*time.Second, 60*time.Second)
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

func TestCodexLoadFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body, class string
		deadline          time.Duration
	}{
		{"rate_stderr", `echo 'ERROR: exceeded retry limit, last status: 429 Too Many Requests' >&2; exit 1`, "rate_limited", 0},
		{"usage_stdout", `echo 'usage limit reached'; exit 1`, "rate_limited", 0},
		{"rate_event", `printf '%s\n' '{"type":"error","message":"HTTP 429"}'; printf '{}' > "$output"`, "rate_limited", 0},
		{"rate_answer", `echo 'HTTP 429' > "$output"`, "rate_limited", 0},
		{"deadline", `sleep 30`, "timeout", 80 * time.Millisecond},
		{"login", `echo 'not logged in' >&2; exit 1`, "auth", 0},
		{"401", `echo 'HTTP 401' >&2; exit 1`, "auth", 0},
		{"403", `echo '403 Forbidden' >&2; exit 1`, "auth", 0},
		{"500", `echo 'HTTP 500' >&2; exit 1`, "unavailable", 0},
		{"503", `echo 'HTTP 503' >&2; exit 1`, "unavailable", 0},
		{"network", `echo 'network connection reset' >&2; exit 1`, "unavailable", 0},
		{"unknown", `echo 'PRIVATE-PROMPT /home/private/file sk-secret abcDEF123456 failed 731 12345678901234567890' >&2; exit 7`, "failed", 0},
	} {
		for _, adapter := range []string{"legacy", "transport"} {
			if adapter == "legacy" && tc.name == "rate_event" {
				continue
			}
			t.Run(tc.name+"/"+adapter, func(t *testing.T) {
				bin, home := fakeCodex(t, tc.body)
				c := newTestCodex(t, bin, home, "test", "")
				if tc.deadline != 0 {
					c.timeout = tc.deadline
				}
				var logs bytes.Buffer
				old := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(old)
				start := time.Now()
				var err error
				if adapter == "legacy" {
					_, err = c.Estimate(context.Background(), ModelInput{Text: "PRIVATE-PROMPT"})
				} else {
					_, _, err = (&CodexTransport{codex: c}).Call(context.Background(), transportTestRequest())
				}
				elapsed := time.Since(start)
				var failure *CodexFailure
				if !errors.As(err, &failure) || failure.Class != tc.class || failure.DurationMS <= 0 {
					t.Fatalf("failure: %#v (%v)", failure, err)
				}
				if elapsed > 5*time.Second {
					t.Fatalf("slow failure: %s", elapsed)
				}
				if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "class="+tc.class) || !strings.Contains(logs.String(), "queue=0 oldest_wait=0s") {
					t.Fatalf("logs: %s", logs.String())
				}
				stored, _ := json.Marshal(failure)
				for _, secret := range []string{"PRIVATE-PROMPT", "/home/private/file", "sk-secret", "abcDEF123456", "12345678901234567890"} {
					if strings.Contains(logs.String()+string(stored)+err.Error(), secret) {
						t.Fatalf("leaked %s", secret)
					}
				}
				if tc.name == "unknown" && (strings.Contains(failure.Detail, "731") || failure.ExitCode != 7) {
					t.Fatalf("diagnostics: %+v", failure)
				}
				t.Logf("fake binary elapsed=%s class=%s exit=%d", elapsed, failure.Class, failure.ExitCode)
			})
		}
	}
}

func TestCodexSafeDetail(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{"earlier secret\nERROR: failed 429", ""},
		{"failed 12345678901234567890", ""},
		{"failed /srv/file token=731", ""},
		{"status: 429 private 731", "http_status=429"},
		{"HTTP/1.1 503 secret", "http_status=503"},
		{"", ""},
	} {
		t.Run(tc.line, func(t *testing.T) {
			if got := codexSafeDetail([]byte(tc.line)); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestCodexLoadConfig(t *testing.T) {
	for _, tc := range []struct {
		setting string
		valid   bool
	}{
		{"", true},
		{`codex_call_timeout = "12s"`, true},
		{`codex_call_timeout = "0s"`, false},
		{`codex_call_timeout = "bad"`, false},
		{`codex_rate_calls = 0`, false},
		{`codex_rate_calls = -1`, false},
		{`codex_rate_calls = 3`, true},
		{`codex_rate_window = "0s"`, false},
		{`codex_rate_window = "1m"`, true},
		{`codex_rate_cooldown = "-1s"`, false},
		{`codex_rate_cooldown = "2m"`, true},
		{`model_fallback_provider = "openai"`, false},
		{`model_fallback_provider = "other"`, false},
		{"model_provider = \"codex\"\ncodex_experimental = true\ncodex_home = \"/srv/codex\"\nmodel_fallback_provider = \"openai\"\nmodel_key = \"test-key\"", true},
		{"model_provider = \"codex\"\ncodex_experimental = true\ncodex_home = \"/srv/codex\"\nmodel_fallback_provider = \"openai\"", false},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			_, err := ParseDaemonConfig([]byte(tc.setting))
			if (err == nil) != tc.valid {
				t.Fatalf("config: %v", err)
			}
		})
	}
	for _, tc := range []struct {
		timeout time.Duration
		photos  bool
		want    time.Duration
	}{
		{0, false, 45 * time.Second}, {0, true, 75 * time.Second}, {12 * time.Second, false, 12 * time.Second}, {12 * time.Second, true, 12 * time.Second},
	} {
		if got := (&Codex{timeout: tc.timeout}).callTimeout(tc.photos); got != tc.want {
			t.Fatalf("timeout: %s", got)
		}
	}
	a, err := processCodexPacer(DefaultDaemonConfig())
	if err != nil {
		t.Fatal(err)
	}
	b, err := processCodexPacer(DefaultDaemonConfig())
	if err != nil || a != b {
		t.Fatal("bucket is not process-wide")
	}
	cfg := DefaultDaemonConfig()
	cfg.CodexRateCalls++
	if _, err := processCodexPacer(cfg); err == nil {
		t.Fatal("conflicting rate accepted")
	}
}

func waitCodexQueue(t *testing.T, p *codexPacer, count int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		n, _ := p.status()
		if n == count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue=%d, want %d", n, count)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCodexBucketOrder(t *testing.T) {
	for _, tc := range []struct {
		name           string
		accounts, want []string
	}{
		{"fifo", []string{"a", "a", "a"}, []string{"a0", "a1", "a2"}},
		{"last_account", []string{"a", "a", "b"}, []string{"b2", "a0", "a1"}},
		{"fair", []string{"a", "a", "a", "b", "b"}, []string{"a0", "b3", "a1", "b4", "a2"}},
		{"three_accounts", []string{"a", "a", "b", "b", "c", "c"}, []string{"a0", "b2", "c4", "a1", "b3", "c5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCodexPacer(1, 30*time.Millisecond, time.Second)
			if tc.name == "last_account" {
				if err := p.wait(WithPrincipal(context.Background(), Principal{AccountID: "a"}), time.Time{}); err != nil {
					t.Fatal(err)
				}
			}
			p.closeFor(150 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			got := make(chan string, len(tc.accounts))
			for i, a := range tc.accounts {
				go func(i int, a string) {
					err := p.wait(WithPrincipal(ctx, Principal{AccountID: a}), time.Time{})
					if err != nil {
						got <- err.Error()
					} else {
						got <- fmt.Sprintf("%s%d", a, i)
					}
				}(i, a)
				waitCodexQueue(t, p, i+1)
			}
			n, oldest := p.status()
			if n != len(tc.accounts) || oldest <= 0 {
				t.Fatalf("status=%d,%s", n, oldest)
			}
			for _, want := range tc.want {
				if v := <-got; v != want {
					t.Fatalf("order got %s want %s", v, want)
				}
			}
			waitCodexQueue(t, p, 0)
		})
	}
}

func TestCodexBucketDeadlineAndCooldown(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cooldown, timeout time.Duration
		want              error
	}{
		{"refill", 0, 200 * time.Millisecond, nil},
		{"deadline", 0, 10 * time.Millisecond, context.DeadlineExceeded},
		{"cooldown", 80 * time.Millisecond, 200 * time.Millisecond, nil},
		{"cooldown_deadline", time.Second, 20 * time.Millisecond, context.DeadlineExceeded},
		{"cancel", 0, time.Second, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCodexPacer(2, 100*time.Millisecond, time.Second)
			for i := 0; i < 2; i++ {
				if err := p.wait(context.Background(), time.Time{}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cooldown > 0 {
				p.closeFor(tc.cooldown)
			}
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			if tc.name == "cancel" {
				cancel()
			}
			start := time.Now()
			err := p.wait(ctx, time.Time{})
			elapsed := time.Since(start)
			if !errors.Is(err, tc.want) {
				t.Fatalf("wait: %v", err)
			}
			if tc.want == nil {
				min := 45 * time.Millisecond
				if tc.cooldown > 0 {
					min = tc.cooldown
				}
				if elapsed < min {
					t.Fatalf("early permit: %s", elapsed)
				}
			}
			if n, _ := p.status(); n != 0 {
				t.Fatalf("waiter leaked: %d", n)
			}
			t.Logf("wait=%s", elapsed)
		})
	}
}

func TestCodexRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		line string
		want time.Duration
	}{
		{"Retry-After: 17", 17 * time.Second},
		{`{"retry_after":3}`, 3 * time.Second},
		{"Retry-After: 0", 0},
		{"Retry-After: Wed, 25 Nov 2026 12:01:00 GMT", time.Minute},
		{"Retry-After: Wed, 25 Nov 2026 11:59:00 GMT", 0},
		{"Retry-After: nope", -1},
		{"Retry-After: -2", -1},
		{"Retry-After: 999999999999999999999999", -1},
		{"no header", -1},
	} {
		t.Run(tc.line, func(t *testing.T) {
			if got := codexRetryDelay(tc.line, now); got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		body string
		want time.Duration
	}{
		{`echo 'HTTP 429' >&2; exit 1`, time.Second},
		{`echo 'HTTP 429' >&2; echo 'Retry-After: 2'; exit 1`, 2 * time.Second},
		{`echo 'HTTP 429' >&2; echo 'Retry-After: 0' >&2; exit 1`, 0},
	} {
		t.Run(tc.body, func(t *testing.T) {
			bin, home := fakeCodex(t, tc.body)
			c := newTestCodex(t, bin, home, "test", "")
			c.pacer = newCodexPacer(5, time.Second, time.Second)
			_, _, err := (&CodexTransport{codex: c}).Call(context.Background(), transportTestRequest())
			if err == nil {
				t.Fatal("missing failure")
			}
			left := time.Until(c.pacer.closedUntil)
			if left > tc.want || left < tc.want-100*time.Millisecond {
				t.Fatalf("cooldown=%s want %s", left, tc.want)
			}
		})
	}
}

func TestCodexDiagnosticTail(t *testing.T) {
	for _, tc := range []struct{ prefix, class string }{
		{"HTTP 429\n", "rate_limited"}, {"HTTP 401\n", "auth"}, {"HTTP 503\n", "unavailable"},
	} {
		t.Run(tc.class, func(t *testing.T) {
			var b codexDiagnosticBuffer
			_, _ = b.Write([]byte(tc.prefix[:5]))
			_, _ = b.Write([]byte(tc.prefix[5:]))
			_, _ = b.Write([]byte(strings.Repeat("private ", 10000)))
			if len(b.Bytes()) > 16<<10 {
				t.Fatal("unbounded tail")
			}
			failure := codexFailure(errors.New("failed"), nil, 1, time.Second, b.Bytes(), b.signals())
			if failure.Class != tc.class {
				t.Fatalf("lost early status: %s", failure.Class)
			}
		})
	}
}

func TestCodexFastFailureSettings(t *testing.T) {
	for _, adapter := range []string{"legacy", "transport"} {
		t.Run(adapter, func(t *testing.T) {
			bin, home := fakeCodex(t, `for setting in request_max_retries=0 stream_max_retries=0 stream_idle_timeout_ms=45000; do
    grep -aq "model_providers.fuel_transport.$setting" "$HOME/args" || sleep 30
done
echo 'HTTP 429' >&2
exit 1`)
			c := newTestCodex(t, bin, home, "test", "")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			var err error
			if adapter == "legacy" {
				_, err = c.Estimate(ctx, ModelInput{})
			} else {
				_, _, err = (&CodexTransport{codex: c}).Call(ctx, transportTestRequest())
			}
			var failure *CodexFailure
			if !errors.As(err, &failure) || failure.Class != "rate_limited" {
				t.Fatalf("fast failure: %v", err)
			}
			t.Logf("fake binary fast failure=%s", time.Since(start))
		})
	}
}

func TestCodexLaunchSlotsAndBucket(t *testing.T) {
	for _, accounts := range [][]string{{"a", "a", "a", "a", "a", "a"}, {"a", "a", "b", "b", "c", "c"}} {
		t.Run(strings.Join(accounts, ""), func(t *testing.T) {
			p := newCodexPacer(2, 400*time.Millisecond, time.Second)
			slots := make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, codexSlotsKey{}, slots)
			request := TransportRequest{Context: json.RawMessage(`{}`), Schema: outputSchema(), SchemaName: "test"}
			type launch struct {
				name, home string
				tr         *CodexTransport
			}
			makeLaunch := func(name, sleep string) launch {
				bin, home := fakeCodex(t, `date +%s%N > "$HOME/start"
`+sleep+`
printf '{}' > "$output"`)
				c := newTestCodex(t, bin, home, "gpt-6-astra", "")
				c.pacer = p
				return launch{name, home, &CodexTransport{codex: c}}
			}
			first := makeLaunch("z", "sleep 0.8")
			results := make(chan error, len(accounts)+1)
			go func() {
				_, _, err := first.tr.Call(WithPrincipal(ctx, Principal{AccountID: "z"}), request)
				results <- err
			}()
			deadline := time.Now().Add(time.Second)
			for {
				if _, err := os.Stat(filepath.Join(first.home, "start")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("first process did not start")
				}
				time.Sleep(time.Millisecond)
			}
			launches := []launch{first}
			for i, a := range accounts {
				l := makeLaunch(fmt.Sprintf("%s%d", a, i), "")
				launches = append(launches, l)
				go func() { _, _, err := l.tr.Call(WithPrincipal(ctx, Principal{AccountID: a}), request); results <- err }()
				waitCodexQueue(t, p, i+1)
			}
			for range launches {
				if err := <-results; err != nil {
					t.Fatal(err)
				}
			}
			type started struct {
				name string
				at   int64
			}
			starts := []started{}
			for _, l := range launches {
				raw := codexTestRead(t, filepath.Join(l.home, "start"))
				at, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				starts = append(starts, started{l.name, at})
			}
			sort.Slice(starts, func(i, j int) bool { return starts[i].at < starts[j].at })
			want := []string{"z", "a0", "a1", "a2", "a3", "a4", "a5"}
			if accounts[2] == "b" {
				want = []string{"z", "a0", "b2", "c4", "a1", "b3", "c5"}
			}
			for i, start := range starts {
				if start.name != want[i] {
					t.Fatalf("start order %v, want %v", starts, want)
				}
			}
			for i := 1; i < len(starts); i++ {
				for j := i; j < len(starts); j++ {
					elapsed := time.Duration(starts[j].at - starts[i].at)
					minimum := time.Duration(max(0, j-i+1-p.capacity)) * p.window / time.Duration(p.capacity)
					if elapsed+30*time.Millisecond < minimum {
						t.Fatalf("launch burst %d..%d: %s, minimum %s", i, j, elapsed, minimum)
					}
				}
			}
		})
	}
}

func TestCodexSlotWaitFallbackDeadline(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprint(fallback), func(t *testing.T) {
			bin, home := fakeCodex(t, `date +%s%N > "$HOME/start"; printf '{}' > "$output"`)
			c := newTestCodex(t, bin, home, "gpt-6-astra", "")
			c.pacer = newCodexPacer(5, time.Second, time.Second)
			c.timeout = 400 * time.Millisecond
			slots := make(chan struct{}, 1)
			slots <- struct{}{}
			tr := &CodexTransport{codex: c}
			starts := make(chan time.Time, 1)
			if fallback {
				tr.fallback = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
					starts <- time.Now()
					return json.RawMessage(`{}`), TransportUsage{}, nil
				})
			}
			ctx := context.WithValue(context.Background(), codexSlotsKey{}, slots)
			done := make(chan error, 1)
			start := time.Now()
			go func() {
				_, _, err := tr.Call(ctx, TransportRequest{Context: json.RawMessage(`{}`), Schema: outputSchema(), SchemaName: "test"})
				done <- err
			}()
			waitCodexQueue(t, c.pacer, 1)
			if fallback {
				time.Sleep(240 * time.Millisecond)
				waitCodexQueue(t, c.pacer, 0)
				<-slots
			}
			err := <-done
			if fallback {
				if err != nil {
					t.Fatal(err)
				}
				at := <-starts
				if at.Sub(start) < 190*time.Millisecond || at.Sub(start) >= 390*time.Millisecond {
					t.Fatalf("fallback launched at %s", at.Sub(start))
				}
			} else {
				var failure *CodexFailure
				if !errors.As(err, &failure) || failure.Class != "timeout" {
					t.Fatal(err)
				}
				<-slots
			}
			if _, err := os.Stat(filepath.Join(home, "start")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("Codex started while its slot was occupied")
			}
			waitCodexQueue(t, c.pacer, 0)
		})
	}
}
