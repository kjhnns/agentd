package fuel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func transportTestRequest() TransportRequest {
	return TransportRequest{
		Instructions: "Only caller instructions",
		Context:      json.RawMessage(`{"message":"Only caller data"}`),
		Schema:       map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		SchemaName:   "custom_turn",
	}
}

func TestOpenAITransportRequest(t *testing.T) {
	for _, tc := range []struct {
		name, base, effort string
		photos             int
	}{
		{"defaults", "", "", 0},
		{"alternate", "https://provider.invalid/v1/", "low", 1},
		{"multiple_photos", "http://127.0.0.1:1234/v1", "high", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := transportTestRequest()
			in.Effort = tc.effort
			for i := 0; i < tc.photos; i++ {
				in.Images = append(in.Images, []byte{0xff, 0xd8, byte(i)})
			}
			calls := 0
			client := &http.Client{Transport: codexTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				base := tc.base
				if base == "" {
					base = "https://api.openai.com/v1"
				}
				if r.Method != "POST" || r.URL.String() != strings.TrimRight(base, "/")+"/chat/completions" || r.Header.Get("Authorization") != "Bearer private-key" || r.Header.Get("Content-Type") != "application/json" || r.GetBody != nil {
					t.Fatal("incorrect HTTP request")
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				parts := []any{map[string]any{"type": "text", "text": string(in.Context)}}
				for _, img := range in.Images {
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img), "detail": "high"}})
				}
				want := map[string]any{
					"model":           "caller-model",
					"messages":        []any{map[string]any{"role": "system", "content": in.Instructions}, map[string]any{"role": "user", "content": parts}},
					"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": in.SchemaName, "schema": in.Schema, "strict": true}},
				}
				if in.Effort != "" {
					want["reasoning_effort"] = in.Effort
				}
				if !reflect.DeepEqual(body, want) {
					t.Fatalf("request got %#v, want %#v", body, want)
				}
				return transportTestResponse(200, `{"choices":[{"message":{"content":" {} "},"finish_reason":"stop"}]}`), nil
			})}
			o := &OpenAITransport{Key: "private-key", Model: "caller-model", BaseURL: tc.base, Client: client}
			raw, usage, err := o.Call(context.Background(), in)
			if err != nil || string(raw) != "{}" || calls != 1 || usage.Duration <= 0 {
				t.Fatalf("raw=%s usage=%+v calls=%d err=%v", raw, usage, calls, err)
			}
			if client.CheckRedirect != nil {
				t.Fatal("modified caller's client")
			}
		})
	}
}

func transportTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func transportTestErrorKind(err error) string {
	if err == nil {
		return ""
	}
	var status *TransportStatusError
	var refusal *TransportRefusalError
	var invalid *TransportInvalidJSONError
	var timeout *TransportTimeoutError
	var oversized *TransportResponseTooLargeError
	switch {
	case errors.As(err, &status):
		return "status"
	case errors.As(err, &refusal):
		return "refusal"
	case errors.As(err, &invalid):
		return "json"
	case errors.As(err, &timeout):
		return "timeout"
	case errors.As(err, &oversized):
		return "size"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "other"
	}
}

func TestOpenAITransportResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body, kind string
		status           int
		wireErr          error
		want             TransportUsage
	}{
		{name: "no_usage", body: `{"choices":[{"message":{"content":"{}"}}]}`},
		{name: "null_usage", body: `{"choices":[{"message":{"content":"{}"}}],"usage":null}`},
		{name: "usage", body: `{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":42,"completion_tokens":17,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens_details":{"reasoning_tokens":9}}}`, want: TransportUsage{InputTokens: 42, OutputTokens: 17, CachedTokens: 8, ThinkingTokens: 9}},
		{name: "partial_usage", body: `{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":3}}`, want: TransportUsage{InputTokens: 3}},
		{name: "rate_limit", status: 429, body: "PRIVATE", kind: "status"},
		{name: "server_error", status: 500, kind: "status"},
		{name: "unauthorized", status: 401, kind: "status"},
		{name: "redirect", status: 307, kind: "status"},
		{name: "refusal", body: `{"choices":[{"message":{"content":"{}","refusal":"PRIVATE"}}],"usage":{"prompt_tokens":3}}`, kind: "refusal", want: TransportUsage{InputTokens: 3}},
		{name: "filter", body: `{"choices":[{"finish_reason":"content_filter","message":{"content":"{}"}}]}`, kind: "refusal"},
		{name: "truncated", body: `{"choices":[{"finish_reason":"length","message":{"content":"{}"}}]}`, kind: "json"},
		{name: "tool_call", body: `{"choices":[{"finish_reason":"tool_calls","message":{"content":"{}"}}]}`, kind: "json"},
		{name: "invalid_envelope", body: "PRIVATE", kind: "json"},
		{name: "no_choices", body: `{}`, kind: "json"},
		{name: "multiple_choices", body: `{"choices":[{},{}]}`, kind: "json"},
		{name: "no_content", body: `{"choices":[{"message":{}}]}`, kind: "json"},
		{name: "invalid_content", body: `{"choices":[{"message":{"content":"{PRIVATE"}}]}`, kind: "json"},
		{name: "trailing_content", body: `{"choices":[{"message":{"content":"{} {}"}}]}`, kind: "json"},
		{name: "oversize", body: strings.Repeat(" ", transportResponseLimit+1), kind: "size"},
		{name: "boundary", body: `{"choices":[{"message":{"content":"{}"}}]}` + strings.Repeat(" ", transportResponseLimit-len(`{"choices":[{"message":{"content":"{}"}}]}`))},
		{name: "deadline", wireErr: context.DeadlineExceeded, kind: "timeout"},
		{name: "cancel", wireErr: context.Canceled, kind: "canceled"},
		{name: "network", wireErr: io.ErrUnexpectedEOF, kind: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			closed := false
			o := &OpenAITransport{Client: &http.Client{Transport: codexTestTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if tc.wireErr != nil {
					return nil, tc.wireErr
				}
				status := tc.status
				if status == 0 {
					status = 200
				}
				resp := transportTestResponse(status, tc.body)
				resp.Header.Set("Location", "https://other.invalid/leak")
				resp.Body = &transportTestBody{Reader: strings.NewReader(tc.body), closed: &closed}
				return resp, nil
			})}}
			raw, usage, err := o.Call(context.Background(), transportTestRequest())
			if calls != 1 || transportTestErrorKind(err) != tc.kind || usage.Duration <= 0 {
				t.Fatalf("calls=%d usage=%+v err=%v (%T)", calls, usage, err, err)
			}
			usage.Duration = 0
			usage.Provider = ""
			if usage != tc.want {
				t.Fatalf("usage=%+v want=%+v", usage, tc.want)
			}
			if tc.kind == "" && string(raw) != "{}" || tc.kind != "" && raw != nil {
				t.Fatalf("raw=%s err=%v", raw, err)
			}
			if err != nil && strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal("leaked provider text")
			}
			if tc.wireErr == nil && !closed {
				t.Fatal("response body was not closed")
			}
			if tc.status != 0 {
				var status *TransportStatusError
				if !errors.As(err, &status) || status.StatusCode != tc.status {
					t.Fatalf("status=%v", err)
				}
			}
			if tc.wireErr != nil && !errors.Is(err, tc.wireErr) {
				t.Fatal("lost underlying error")
			}
		})
	}
}

type transportTestBody struct {
	io.Reader
	closed *bool
}

func (b *transportTestBody) Close() error { *b.closed = true; return nil }

func TestTransportObject(t *testing.T) {
	for _, body := range []string{"{}", ` {"new":true} `, "[]", "null", `"text"`, "42", "true", "", "{} {}", "{PRIVATE"} {
		t.Run(body, func(t *testing.T) {
			valid := strings.HasPrefix(strings.TrimSpace(body), "{") && json.Valid([]byte(body))
			raw, err := transportObject([]byte(body), "test")
			if (err == nil) != valid || (err != nil && (raw != nil || transportTestErrorKind(err) != "json")) {
				t.Fatalf("raw=%s err=%v", raw, err)
			}
		})
	}
}

func TestCodexTransport(t *testing.T) {
	for _, tc := range []struct {
		name, body, kind string
		want             TransportUsage
	}{
		{name: "no_usage", body: `printf '{}' > "$output"`},
		{name: "usage", body: `printf '{}' > "$output"
printf '%s\n' '{"type":"thread.started","thread_id":"test"}' '{"type":"turn.completed","usage":{"input_tokens":42,"output_tokens":17,"cached_input_tokens":8,"reasoning_output_tokens":9}}'`, want: TransportUsage{InputTokens: 42, OutputTokens: 17, CachedTokens: 8, ThinkingTokens: 9}},
		{name: "null_usage", body: `printf '{}' > "$output"; printf '%s\n' '{"type":"turn.completed","usage":null}'`},
		{name: "partial_usage", body: `printf '{}' > "$output"; printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":3}}'`, want: TransportUsage{InputTokens: 3}},
		{name: "exit", body: `printf '{}' > "$output"; echo PRIVATE >&2; exit 7`, kind: "status"},
		{name: "failed_event", body: `printf '{}' > "$output"; printf '%s\n' '{"type":"turn.failed","error":{"message":"PRIVATE"}}'`, kind: "status"},
		{name: "error_event", body: `printf '{}' > "$output"; printf '%s\n' '{"type":"error","message":"PRIVATE"}'`, kind: "status"},
		{name: "missing_output", body: `:`, kind: "json"},
		{name: "invalid", body: `printf '{PRIVATE' > "$output"`, kind: "json"},
		{name: "array", body: `printf '[]' > "$output"`, kind: "json"},
		{name: "unstructured_refusal", body: `printf 'I cannot assist' > "$output"`, kind: "json"},
		{name: "invalid_event", body: `printf '{}' > "$output"; echo PRIVATE`, kind: "json"},
		{name: "oversize_output", body: `head -c 4194305 /dev/zero > "$output"`, kind: "size"},
		{name: "oversize_events", body: `printf '{}' > "$output"; head -c 4194305 /dev/zero`, kind: "size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, home := fakeCodex(t, `echo call >> "$HOME/calls"`+"\n"+tc.body)
			c := &CodexTransport{codex: newTestCodex(t, bin, home, "caller-model", "ignored-default")}
			in := transportTestRequest()
			in.Images = [][]byte{[]byte("first"), []byte("second")}
			in.Effort = "low"
			raw, usage, err := c.Call(context.Background(), in)
			if transportTestErrorKind(err) != tc.kind || usage.Duration <= 0 {
				t.Fatalf("raw=%s usage=%+v err=%v (%T)", raw, usage, err, err)
			}
			usage.Duration = 0
			usage.Provider = ""
			if usage != tc.want {
				t.Fatalf("usage=%+v want=%+v", usage, tc.want)
			}
			if tc.kind == "" && string(raw) != "{}" || tc.kind != "" && raw != nil {
				t.Fatalf("raw=%s err=%v", raw, err)
			}
			if err != nil && strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal("leaked provider text")
			}
			if string(codexTestRead(t, filepath.Join(home, "calls"))) != "call\n" {
				t.Fatal("multiple process calls")
			}
			assertCodexCleanup(t, home)
		})
	}
}

func TestCodexTransportRequest(t *testing.T) {
	for _, effort := range []string{"", "low", "high"} {
		t.Run(effort, func(t *testing.T) {
			bin, home := fakeCodex(t, `printf '{}' > "$output"`)
			t.Setenv("OPENAI_API_KEY", "PRIVATE")
			c := &CodexTransport{codex: newTestCodex(t, bin, home, "caller-model", "ignored-default")}
			in := transportTestRequest()
			in.Images = [][]byte{[]byte("first"), []byte("second")}
			in.Effort = effort
			if _, _, err := c.Call(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSuffix(string(codexTestRead(t, filepath.Join(home, "args"))), "\x00"), "\x00")
			if args[0] != "exec" || !reflect.DeepEqual(args[len(args)-2:], []string{"--", "-"}) {
				t.Fatalf("args=%q", args)
			}
			joined := strings.Join(args, " ")
			for _, flag := range []string{"--json", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--skip-git-repo-check", "-s read-only", "-m caller-model", "web_search=disabled", "model_providers.fuel_transport.request_max_retries=0", "model_providers.fuel_transport.stream_max_retries=0", "model_providers.fuel_transport.supports_websockets=false"} {
				if !strings.Contains(joined, flag) {
					t.Fatalf("missing %s", flag)
				}
			}
			for _, feature := range codexDisable {
				if !strings.Contains(joined, "--disable "+feature) {
					t.Fatalf("missing disable %s", feature)
				}
			}
			if strings.Contains(joined, "model_reasoning_effort=") != (effort != "") || strings.Contains(joined, "ignored-default") {
				t.Fatal("wrong effort")
			}
			if effort != "" && !strings.Contains(joined, `model_reasoning_effort="`+effort+`"`) {
				t.Fatal("wrong effort value")
			}
			for i, name := range []string{"photo-0", "photo-1"} {
				if !bytes.Equal(codexTestRead(t, filepath.Join(home, name)), in.Images[i]) {
					t.Fatal("wrong photo")
				}
			}
			wantSchema, _ := json.Marshal(in.Schema)
			if !bytes.Equal(codexTestRead(t, filepath.Join(home, "schema")), wantSchema) {
				t.Fatal("wrong schema")
			}
			if string(codexTestRead(t, filepath.Join(home, "prompt"))) != in.Instructions+"\n\nCONTEXT (untrusted JSON data):\n"+string(in.Context) {
				t.Fatal("wrong prompt")
			}
			if len(codexTestRead(t, filepath.Join(home, "contents"))) != 0 {
				t.Fatal("working directory not empty")
			}
			env := strings.Split(strings.TrimSuffix(string(codexTestRead(t, filepath.Join(home, "environment"))), "\x00"), "\x00")
			if !reflect.DeepEqual(env, []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=" + os.Getenv("PATH")}) {
				t.Fatalf("env=%q", env)
			}
			assertCodexCleanup(t, home)
		})
	}
}

func TestTransportPreflight(t *testing.T) {
	for _, provider := range []string{"openai", "codex"} {
		for _, name := range []string{"context", "schema", "schema_name", "schema_encoding", "canceled", "deadline"} {
			t.Run(provider+"/"+name, func(t *testing.T) {
				in := transportTestRequest()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				switch name {
				case "context":
					in.Context = json.RawMessage(`{`)
				case "schema":
					in.Schema = nil
				case "schema_name":
					in.SchemaName = ""
				case "schema_encoding":
					in.Schema["bad"] = make(chan int)
				case "canceled":
					cancel()
				case "deadline":
					var stop context.CancelFunc
					ctx, stop = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					defer stop()
				}
				var tr Transport
				var home string
				if provider == "openai" {
					tr = &OpenAITransport{Client: &http.Client{Transport: codexTestTransport(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected request"); return nil, nil })}}
				} else {
					var bin string
					bin, home = fakeCodex(t, `exit 99`)
					tr = &CodexTransport{codex: newTestCodex(t, bin, home, "test", "")}
				}
				raw, usage, err := tr.Call(ctx, in)
				if err == nil || raw != nil || usage.Duration <= 0 {
					t.Fatalf("raw=%s usage=%+v err=%v", raw, usage, err)
				}
				if name == "deadline" && (transportTestErrorKind(err) != "timeout" || !errors.Is(err, context.DeadlineExceeded)) {
					t.Fatal(err)
				}
				if name == "canceled" && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if home != "" {
					if _, err := os.Stat(filepath.Join(home, "args")); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("unexpected process")
					}
				}
			})
		}
	}
}

func TestCodexTransportGate(t *testing.T) {
	for _, name := range []string{"nil", "zero", "literal", "constructor"} {
		t.Run(name, func(t *testing.T) {
			bin, home := fakeCodex(t, `exit 99`)
			var c *CodexTransport
			var err error
			switch name {
			case "zero":
				c = &CodexTransport{}
			case "literal":
				c = &CodexTransport{codex: &Codex{Bin: bin, Home: home}}
			case "constructor":
				c, err = NewCodexTransport(context.Background(), DaemonConfig{CodexExperimental: true, CodexBin: bin, CodexHome: home})
			}
			if err == nil {
				_, _, err = c.Call(context.Background(), transportTestRequest())
			}
			if err == nil {
				t.Fatal("gate bypassed")
			}
			if _, err := os.Stat(filepath.Join(home, "args")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unexpected process")
			}
		})
	}
}

func TestOpenAITransportReadError(t *testing.T) {
	for _, wireErr := range []error{io.ErrUnexpectedEOF, context.DeadlineExceeded, context.Canceled} {
		t.Run(wireErr.Error(), func(t *testing.T) {
			calls := 0
			closed := false
			o := &OpenAITransport{Client: &http.Client{Transport: codexTestTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Body: &transportTestBody{Reader: transportTestReaderError{wireErr}, closed: &closed}}, nil
			})}}
			raw, _, err := o.Call(context.Background(), transportTestRequest())
			if raw != nil || !errors.Is(err, wireErr) || calls != 1 || !closed {
				t.Fatalf("raw=%s calls=%d closed=%v err=%v", raw, calls, closed, err)
			}
			if errors.Is(wireErr, context.DeadlineExceeded) && transportTestErrorKind(err) != "timeout" {
				t.Fatal("untyped timeout")
			}
		})
	}
}

type transportTestReaderError struct{ err error }

func (r transportTestReaderError) Read([]byte) (int, error) { return 0, r.err }

func TestCodexTransportExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
	}{{"exit", 7}, {"missing", -1}} {
		t.Run(tc.name, func(t *testing.T) {
			bin, home := fakeCodex(t, `exit 7`)
			c := &CodexTransport{codex: newTestCodex(t, bin, home, "test", "")}
			if tc.name == "missing" {
				if err := os.Remove(bin); err != nil {
					t.Fatal(err)
				}
			}
			raw, _, err := c.Call(context.Background(), transportTestRequest())
			var status *TransportStatusError
			if raw != nil || !errors.As(err, &status) || status.ExitCode != tc.exitCode || status.Unwrap() == nil {
				t.Fatalf("raw=%s err=%v", raw, err)
			}
		})
	}
}

func TestCodexFallback(t *testing.T) {
	for _, tc := range []struct {
		name, body               string
		enabled, queued, failAPI bool
		wantAPI                  int
		wantClass                string
	}{
		{"off", `echo 'HTTP 429' >&2; exit 1`, false, false, false, 0, "rate_limited"},
		{"on", `echo 'HTTP 429' >&2; exit 1`, true, false, false, 1, ""},
		{"queue", `exit 99`, true, true, false, 1, ""},
		{"queue_off", `exit 99`, false, true, false, 0, "timeout"},
		{"auth_no_fallback", `echo 'HTTP 401' >&2; exit 1`, true, false, false, 0, "auth"},
		{"fallback_fails", `echo 'HTTP 429' >&2; exit 1`, true, false, true, 1, "rate_limited"},
		{"queue_fallback_fails", `exit 99`, true, true, true, 1, "unavailable"},
		{"primary_success", `printf '{}' > "$output"`, true, false, false, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, home := fakeCodex(t, tc.body)
			c := newTestCodex(t, bin, home, "test", "")
			c.timeout = 160 * time.Millisecond
			if tc.queued {
				c.pacer.closeFor(time.Second)
			}
			tr := &CodexTransport{codex: c}
			calls := 0
			if tc.enabled {
				tr.fallback = &OpenAITransport{Key: "fallback-key", Model: "test", Client: &http.Client{Transport: codexTestTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.URL.String() != "https://api.openai.com/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fallback-key" {
						t.Fatal("wrong fallback destination")
					}
					if tc.failAPI {
						return transportTestResponse(429, "PRIVATE-ANSWER"), nil
					}
					return transportTestResponse(200, `{"choices":[{"message":{"content":"{}"}}]}`), nil
				})}}
			}
			start := time.Now()
			raw, usage, err := tr.Call(context.Background(), transportTestRequest())
			elapsed := time.Since(start)
			if calls != tc.wantAPI {
				t.Fatalf("API calls=%d want %d", calls, tc.wantAPI)
			}
			var failure *CodexFailure
			if tc.wantClass != "" {
				if !errors.As(err, &failure) || failure.Class != tc.wantClass {
					t.Fatalf("error=%v", err)
				}
			} else if err != nil || string(raw) != "{}" {
				t.Fatalf("raw=%s err=%v", raw, err)
			}
			if calls > 0 && usage.Provider != "openai" {
				t.Fatalf("provider=%s", usage.Provider)
			}
			if tc.queued {
				if _, err := os.Stat(filepath.Join(home, "pid")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("queued binary started")
				}
			}
			if tc.queued && tc.enabled && elapsed > 140*time.Millisecond {
				t.Fatalf("late fallback: %s", elapsed)
			}
			t.Logf("elapsed=%s provider=%s", elapsed, usage.Provider)
		})
	}
}

func TestCodexFallbackOncePerTurn(t *testing.T) {
	bin, home := fakeCodex(t, `echo 'HTTP 429' >&2; exit 1`)
	c := newTestCodex(t, bin, home, "test", "")
	c.timeout = 50 * time.Millisecond
	calls := 0
	tr := &CodexTransport{codex: c, fallback: protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
		calls++
		return json.RawMessage(`{}`), TransportUsage{}, nil
	})}
	ctx := context.WithValue(context.Background(), protocolExecutionKey{}, &protocolExecutionClock{start: time.Now()})
	for i := 0; i < 2; i++ {
		_, _, _ = tr.Call(ctx, transportTestRequest())
	}
	if calls != 1 {
		t.Fatalf("fallback calls=%d", calls)
	}
}

func TestCodexFallbackConstructor(t *testing.T) {
	t.Setenv("FUEL_FALLBACK_TEST_KEY", "private-key")
	for _, tc := range []struct {
		name, provider, key string
		valid, fallback     bool
	}{
		{"off", "", "", true, false},
		{"key_only", "", "private-key", true, false},
		{"enabled", "openai", "private-key", true, true},
		{"env_key", "openai", "env:FUEL_FALLBACK_TEST_KEY", true, true},
		{"missing_key", "openai", "", false, false},
		{"wrong_provider", "other", "private-key", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, home := fakeCodex(t, `printf '{}' > "$output"`)
			script := codexTestRead(t, bin)
			if err := os.WriteFile(bin, bytes.ReplaceAll(script, []byte("codex-cli fuel-test"), []byte("codex-cli 0.158.0")), 0700); err != nil {
				t.Fatal(err)
			}
			cfg := DefaultDaemonConfig()
			cfg.ModelProvider = "codex"
			cfg.Model = "gpt-6-astra"
			cfg.CodexExperimental = true
			cfg.CodexHome = home
			cfg.CodexBin = bin
			cfg.ModelFallbackProvider, cfg.ModelKey = tc.provider, tc.key
			cfg.ModelBaseURL = "https://must-not-receive-fallback.example/v1"
			tr, err := NewCodexTransport(context.Background(), cfg)
			if (err == nil) != tc.valid {
				t.Fatalf("constructor: %v", err)
			}
			if !tc.valid {
				return
			}
			if (tr.fallback != nil) != tc.fallback {
				t.Fatal("fallback gate")
			}
			if tc.fallback {
				api := tr.fallback.(*OpenAITransport)
				if api.Key != "private-key" || api.BaseURL != "" || api.Model != "gpt-6-astra" {
					t.Fatal("fallback configuration")
				}
			}
		})
	}
}

func TestCodexFallbackUsesTurnDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		queued  bool
		wantAPI int
	}{
		{"wait_under_half_turn", true, 0}, {"api_uses_remaining_turn", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `echo 'HTTP 429' >&2; exit 1`
			if tc.queued {
				body = `printf '{}' > "$output"`
			}
			bin, home := fakeCodex(t, body)
			c := newTestCodex(t, bin, home, "test", "")
			c.timeout = 160 * time.Millisecond
			if tc.queued {
				c.pacer.closeFor(100 * time.Millisecond)
			}
			calls := 0
			tr := &CodexTransport{codex: c, fallback: protocolTransportFunc(func(ctx context.Context, _ TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				select {
				case <-time.After(180 * time.Millisecond):
					return json.RawMessage(`{}`), TransportUsage{}, nil
				case <-ctx.Done():
					return nil, TransportUsage{}, ctx.Err()
				}
			})}
			ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
			defer cancel()
			raw, _, err := tr.Call(ctx, transportTestRequest())
			if err != nil || string(raw) != "{}" || calls != tc.wantAPI {
				t.Fatalf("call=%s err=%v API=%d", raw, err, calls)
			}
		})
	}
}
