//go:build integration

package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Run outside the sandbox:
// unshare -rn sh -c 'ip link set lo up && go test -tags=integration ./internal/fuel -run "^TestCodexToolInventory$" -count=1 -v'
// A successful run is required before adding that version to codexVerifiedVersions.
func TestCodexToolInventory(t *testing.T) {
	requireCodexInventoryIsolation(t)
	bin := os.Getenv("FUEL_CODEX_BIN")
	if bin == "" {
		bin = "codex"
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	versionCmd := codexCommand(ctx, bin, home, "--version")
	version, err := versionCmd.Output()
	if err != nil {
		t.Fatalf("codex --version: %v", err)
	}
	t.Logf("tool inventory binary: %s (%s)", bin, strings.TrimSpace(string(version)))
	var photo bytes.Buffer
	if err := jpeg.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"gpt-5.1", "gpt-5.3-codex", "gpt-6-astra"} {
		for _, tc := range []struct {
			name         string
			images, refs int
		}{
			{"text", 0, 0},
			{"one_photo", 1, 0},
			{"several_photos", 2, 1},
		} {
			for _, adapter := range []string{"legacy", "transport"} {
				t.Run(model+"/"+tc.name+"/"+adapter, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					var mu sync.Mutex
					var requests [][]byte
					var failures []string
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
							failures = append(failures, r.Method+" "+r.URL.Path)
							cancel()
							http.Error(w, "unexpected endpoint", http.StatusNotFound)
							return
						}
						body, err := io.ReadAll(io.LimitReader(r.Body, (8<<20)+1))
						if err != nil || len(body) > 8<<20 || !json.Valid(body) {
							failures = append(failures, fmt.Sprintf("invalid request body (encoding %q): %v", r.Header.Get("Content-Encoding"), err))
							cancel()
							http.Error(w, "invalid request", http.StatusBadRequest)
							return
						}
						requests = append(requests, body)
						codexInventoryResponse(w)
					}))
					defer server.Close()

					// The wrapper changes only transport settings, leaving adapter tool controls intact.
					// CLI -c overrides use TOML values and dotted paths (codex exec --help).
					// Provider fields: https://developers.openai.com/codex/config-reference/
					overrides := []string{
						`model_provider="fuel_inventory"`,
						`model_providers.fuel_inventory.name="Fuel inventory fixture"`,
						`model_providers.fuel_inventory.base_url="` + server.URL + `/v1"`,
						`model_providers.fuel_inventory.wire_api="responses"`,
						`model_providers.fuel_inventory.requires_openai_auth=false`,
						`model_providers.fuel_inventory.supports_websockets=false`,
						`model_providers.fuel_inventory.request_max_retries=0`,
						`model_providers.fuel_inventory.stream_max_retries=0`,
						`model_providers.fuel_inventory.stream_idle_timeout_ms=5000`,
						`features.enable_request_compression=false`,
					}
					dir := t.TempDir()
					stderr := filepath.Join(dir, "stderr")
					wrapper := filepath.Join(dir, "codex")
					script := codexInventoryWrapper(bin, stderr, overrides)
					if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
						t.Fatal(err)
					}
					in := ModelInput{Text: "FUEL-INVENTORY-STDIN: one egg"}
					for i := 0; i < tc.images; i++ {
						in.Images = append(in.Images, photo.Bytes())
					}
					for i := 0; i < tc.refs; i++ {
						in.RefImages = append(in.RefImages, photo.Bytes())
					}
					// This probe admits only its observed version, without changing the production list.
					cfg := DaemonConfig{CodexExperimental: true, CodexBin: wrapper, CodexHome: t.TempDir(), Model: model, ModelEffort: "low"}
					c, err := newCodex(ctx, cfg, []string{strings.TrimPrefix(strings.TrimSpace(string(version)), "codex-cli ")})
					if err != nil {
						t.Fatal(err)
					}
					noRequestTimer := time.AfterFunc(3*time.Second, func() {
						mu.Lock()
						missing := len(requests) == 0
						mu.Unlock()
						if missing {
							cancel()
						}
					})
					defer noRequestTimer.Stop()
					var out json.RawMessage
					var runErr error
					if adapter == "legacy" {
						out, runErr = c.Estimate(ctx, in)
					} else {
						request := transportTestRequest()
						request.Context = json.RawMessage(`{"message":"FUEL-INVENTORY-STDIN: one egg"}`)
						request.Images = append(in.Images, in.RefImages...)
						request.Effort = "low"
						out, _, runErr = (&CodexTransport{codex: c}).Call(ctx, request)
					}
					mu.Lock()
					captured := append([][]byte(nil), requests...)
					problems := append([]string(nil), failures...)
					mu.Unlock()
					for _, problem := range problems {
						t.Errorf("fake provider: %s", problem)
					}
					if len(captured) == 0 {
						diagnostic, _ := os.ReadFile(stderr)
						t.Fatalf("no Responses request captured: %v\ncodex stderr:\n%s", runErr, diagnostic)
					}
					if len(captured) != 1 {
						t.Errorf("got %d provider requests, want exactly one", len(captured))
					}
					for i, body := range captured {
						var request struct {
							Model string            `json:"model"`
							Tools []json.RawMessage `json:"tools"`
							Input json.RawMessage   `json:"input"`
						}
						if err := json.Unmarshal(body, &request); err != nil {
							t.Errorf("request %d: %v", i, err)
							continue
						}
						for _, tool := range request.Tools {
							codexInventoryLogTools(t, tool, "")
						}
						t.Logf("request %d: %d tools", i, len(request.Tools))
						if len(request.Tools) != 0 {
							// A verified model must carry no tools. Other models are listed for information.
							if codexInventoryVerified(model) {
								t.Errorf("request %d carries tools; remove %s or %s from the verified lists", i, strings.TrimSpace(string(version)), model)
							} else {
								t.Logf("request %d carries tools; keep model %s out of codexVerifiedModels", i, model)
							}
						}
						if request.Model != model {
							t.Errorf("model = %q, want %q", request.Model, model)
						}
						if !bytes.Contains(request.Input, []byte("FUEL-INVENTORY-STDIN")) {
							t.Error("stdin prompt missing")
						}
						var input any
						if err := json.Unmarshal(request.Input, &input); err != nil {
							t.Fatal(err)
						}
						if n := codexInventoryImageCount(input); n != tc.images+tc.refs {
							t.Errorf("input_image count = %d, want %d", n, tc.images+tc.refs)
						}
					}
					if runErr != nil || string(out) != "{}" {
						diagnostic, _ := os.ReadFile(stderr)
						t.Fatalf("adapter output=%q error=%v\ncodex stderr:\n%s", out, runErr, diagnostic)
					}
				})
			}
		}
	}
}

func codexInventoryQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func codexInventoryLogTools(t *testing.T, raw json.RawMessage, prefix string) {
	t.Helper()
	var tool struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &tool); err != nil {
		t.Errorf("invalid tool: %s", raw)
		return
	}
	name := tool.Name
	if name == "" {
		name = tool.Function.Name
	}
	if name == "" {
		name = tool.Type
	}
	t.Logf("tool: %s%s (type=%s)", prefix, name, tool.Type)
	for _, nested := range tool.Tools {
		codexInventoryLogTools(t, nested, prefix+name+".")
	}
}

func codexInventoryImageCount(value any) int {
	n := 0
	switch v := value.(type) {
	case map[string]any:
		if v["type"] == "input_image" {
			n++
		}
		for _, child := range v {
			n += codexInventoryImageCount(child)
		}
	case []any:
		for _, child := range v {
			n += codexInventoryImageCount(child)
		}
	}
	return n
}

func codexInventoryResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	part := map[string]any{"type": "output_text", "text": "{}", "annotations": []any{}}
	item := map[string]any{"id": "msg_inventory", "type": "message", "role": "assistant", "status": "completed", "content": []any{part}}
	events := []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": "resp_inventory", "object": "response", "status": "in_progress", "output": []any{}}},
		{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": "msg_inventory", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}},
		{"type": "response.content_part.added", "item_id": "msg_inventory", "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}},
		{"type": "response.output_text.delta", "item_id": "msg_inventory", "output_index": 0, "content_index": 0, "delta": "{}"},
		{"type": "response.output_text.done", "item_id": "msg_inventory", "output_index": 0, "content_index": 0, "text": "{}"},
		{"type": "response.content_part.done", "item_id": "msg_inventory", "output_index": 0, "content_index": 0, "part": part},
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": map[string]any{"id": "resp_inventory", "object": "response", "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
	}
	for i, event := range events {
		event["sequence_number"] = i
		data, _ := json.Marshal(event)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
	}
}

// A firewall or a sandbox denial does not prove network namespace isolation.
func requireCodexInventoryIsolation(t *testing.T) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("cannot verify loopback-only network namespace: %v; run with unshare -rn", err)
	}
	if len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("inventory requires a network namespace with only loopback up; run with unshare -rn")
	}
	start := time.Now()
	conn, err := net.DialTimeout("tcp4", "1.1.1.1:443", 250*time.Millisecond)
	if conn != nil {
		conn.Close()
	}
	if time.Since(start) >= 250*time.Millisecond || (!errors.Is(err, syscall.ENETUNREACH) && !errors.Is(err, syscall.EHOSTUNREACH)) {
		t.Fatalf("public dial must fail immediately with no route, got %v", err)
	}
}

func codexInventoryWrapper(bin, stderr string, overrides []string) string {
	script := "#!/bin/sh\nif [ \"${1-}\" = \"--version\" ]; then exec " + codexInventoryQuote(bin) + " \"$@\"; fi\n[ \"$1\" = exec ] || exit 99\nshift\nn=$#\nwhile [ \"$n\" -gt 2 ]; do arg=$1; shift; set -- \"$@\" \"$arg\"; n=$((n-1)); done\n[ \"$1\" = -- ] && [ \"$2\" = - ] || exit 98\nshift 2\nexec " + codexInventoryQuote(bin) + " exec \"$@\""
	for _, setting := range overrides {
		script += " -c " + codexInventoryQuote(setting)
	}
	script += " -- - 2>" + codexInventoryQuote(stderr) + "\n"
	return script
}

func TestCodexInventoryWrapper(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"version", []string{"--version"}},
		{"text", []string{"exec", "-m", "model", "--", "-"}},
		{"one_photo", []string{"exec", "--image", "one photo.jpg", "--", "-"}},
		{"photos", []string{"exec", "--image", "one.jpg", "--image", "two'photos.jpg", "--", "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			bin := filepath.Join(t.TempDir(), "fake'codex")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\000' \"$@\" > \"$HOME/args\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			wrapper := filepath.Join(t.TempDir(), "wrapper")
			overrides := []string{`model_provider="fuel_inventory"`, `model_providers.fuel_inventory.name="Fixture's provider"`}
			if err := os.WriteFile(wrapper, []byte(codexInventoryWrapper(bin, filepath.Join(home, "stderr"), overrides)), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := codexCommand(ctx, wrapper, home, tc.args...).Run(); err != nil {
				t.Fatal(err)
			}
			want := append([]string{}, tc.args...)
			if tc.name != "version" {
				want = want[:len(want)-2]
				for _, setting := range overrides {
					want = append(want, "-c", setting)
				}
				want = append(want, "--", "-")
			}
			got := strings.Split(strings.TrimSuffix(string(codexTestRead(t, filepath.Join(home, "args"))), "\x00"), "\x00")
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("args=%q want=%q", got, want)
			}
		})
	}
}

func codexInventoryVerified(model string) bool {
	for _, m := range codexVerifiedModels {
		if m == model {
			return true
		}
	}
	return false
}
