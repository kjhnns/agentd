//go:build integration

package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Run outside the sandbox:
// FUEL_CODEX_BIN=/absolute/path/to/codex go test -tags=integration ./internal/fuel -run '^TestCodexToolInventory$' -count=1 -v
// A successful run is required before adding that version to codexVerifiedVersions.
func TestCodexToolInventory(t *testing.T) {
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
	versionCmd := exec.CommandContext(ctx, bin, "--version")
	versionCmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=" + os.Getenv("PATH")}
	version, err := versionCmd.Output()
	if err != nil {
		t.Fatalf("codex --version: %v", err)
	}
	t.Logf("tool inventory binary: %s (%s)", bin, strings.TrimSpace(string(version)))
	var photo bytes.Buffer
	if err := jpeg.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"gpt-5.1", "gpt-5.3-codex"} {
		for _, tc := range []struct {
			name         string
			images, refs int
		}{
			{"text", 0, 0},
			{"one_photo", 1, 0},
			{"several_photos", 2, 1},
		} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var requests [][]byte
				var failures []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
						failures = append(failures, r.Method+" "+r.URL.Path)
						http.Error(w, "unexpected endpoint", http.StatusNotFound)
						return
					}
					body, err := io.ReadAll(io.LimitReader(r.Body, (8<<20)+1))
					if err != nil || len(body) > 8<<20 || !json.Valid(body) {
						failures = append(failures, fmt.Sprintf("invalid request body (encoding %q): %v", r.Header.Get("Content-Encoding"), err))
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
				script := "#!/bin/sh\nexec " + codexInventoryQuote(bin)
				for _, setting := range overrides {
					script += " -c " + codexInventoryQuote(setting)
				}
				script += " \"$@\" 2>" + codexInventoryQuote(stderr) + "\n"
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
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				c := &Codex{Bin: wrapper, Home: t.TempDir(), Model: model, Effort: "low"}
				out, runErr := c.Estimate(ctx, in)
				mu.Lock()
				captured := append([][]byte(nil), requests...)
				problems := append([]string(nil), failures...)
				mu.Unlock()
				for _, problem := range problems {
					t.Errorf("fake provider: %s", problem)
				}
				if len(captured) == 0 {
					t.Error("no Responses request captured; this is not a passing inventory test")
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
						t.Errorf("request %d carries tools; keep %s out of codexVerifiedVersions", i, strings.TrimSpace(string(version)))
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
