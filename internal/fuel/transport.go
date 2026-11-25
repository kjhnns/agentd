package fuel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TransportRequest carries caller-owned instructions, data and output schema.
type TransportRequest struct {
	Instructions string
	Context      json.RawMessage
	Images       [][]byte // JPEG images.
	Schema       map[string]any
	SchemaName   string
	Effort       string
}

// Transport performs one dispatch without repair, retry or fallback.
type Transport interface {
	Call(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error)
}

// TransportUsage uses zero for token counts the provider omits.
type TransportUsage struct {
	InputTokens, OutputTokens, ThinkingTokens, CachedTokens int
	Duration                                                time.Duration
}

// TransportStatusError reports an HTTP status or a failed CLI exit.
type TransportStatusError struct {
	Provider   string
	StatusCode int // Zero for a CLI failure.
	ExitCode   int // Minus one if the CLI did not start.
	Err        error
}

func (e *TransportStatusError) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("%s: HTTP %d", e.Provider, e.StatusCode)
	}
	return fmt.Sprintf("%s: process failed (exit %d)", e.Provider, e.ExitCode)
}
func (e *TransportStatusError) Unwrap() error { return e.Err }

// TransportRefusalError reports an explicit provider refusal without its text.
type TransportRefusalError struct{ Provider string }

func (e *TransportRefusalError) Error() string { return e.Provider + ": refusal" }

// TransportInvalidJSONError reports an unreadable response or a non-object answer.
type TransportInvalidJSONError struct{ Provider string }

func (e *TransportInvalidJSONError) Error() string { return e.Provider + ": invalid JSON response" }

// TransportTimeoutError preserves the underlying deadline or network timeout.
type TransportTimeoutError struct {
	Provider string
	Err      error
}

func (e *TransportTimeoutError) Error() string { return e.Provider + ": timeout" }
func (e *TransportTimeoutError) Unwrap() error { return e.Err }
func (e *TransportTimeoutError) Timeout() bool { return true }

// TransportResponseTooLargeError reports a bounded response read.
type TransportResponseTooLargeError struct{ Provider string }

func (e *TransportResponseTooLargeError) Error() string { return e.Provider + ": response too large" }

const transportResponseLimit = 4 << 20

// OpenAITransport calls Chat Completions with the supplied strict schema.
type OpenAITransport struct {
	Key, Model, BaseURL string
	Client              *http.Client
}

var _ Transport = (*OpenAITransport)(nil)
var _ Transport = (*CodexTransport)(nil)

func (o *OpenAITransport) Call(ctx context.Context, in TransportRequest) (raw json.RawMessage, usage TransportUsage, err error) {
	start := time.Now()
	defer func() { usage.Duration = time.Since(start) }()
	if err := validateTransportRequest(in); err != nil {
		return nil, usage, err
	}
	if err := ctx.Err(); err != nil {
		return nil, usage, transportContextError("openai", err)
	}
	parts := []map[string]any{{"type": "text", "text": string(in.Context)}}
	for _, img := range in.Images {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img), "detail": "high"},
		})
	}
	body := map[string]any{
		"model": o.Model,
		"messages": []map[string]any{
			{"role": "system", "content": in.Instructions},
			{"role": "user", "content": parts},
		},
		"response_format": map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": in.SchemaName, "strict": true, "schema": in.Schema},
		},
	}
	if in.Effort != "" {
		body["reasoning_effort"] = in.Effort
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, usage, errors.New("transport: encode request")
	}
	base := o.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return nil, usage, err
	}
	// Prevent the standard transport from replaying the request body.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+o.Key)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 30 * time.Second}
	if o.Client != nil {
		client = *o.Client
	}
	// Redirects would issue another request and could cross provider boundaries.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, usage, transportContextError("openai", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, usage, &TransportStatusError{Provider: "openai", StatusCode: resp.StatusCode}
	}
	rb, err := readTransportResponse(resp.Body, "openai")
	if err != nil {
		return nil, usage, transportContextError("openai", err)
	}
	var response struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Input         int `json:"prompt_tokens"`
			Output        int `json:"completion_tokens"`
			PromptDetails struct {
				Cached int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionDetails struct {
				Thinking int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(rb, &response) != nil || len(response.Choices) != 1 {
		return nil, usage, &TransportInvalidJSONError{Provider: "openai"}
	}
	usage.InputTokens, usage.OutputTokens = response.Usage.Input, response.Usage.Output
	usage.CachedTokens, usage.ThinkingTokens = response.Usage.PromptDetails.Cached, response.Usage.CompletionDetails.Thinking
	choice := response.Choices[0]
	if choice.Message.Refusal != "" || choice.FinishReason == "content_filter" {
		return nil, usage, &TransportRefusalError{Provider: "openai"}
	}
	if choice.FinishReason != "" && choice.FinishReason != "stop" {
		return nil, usage, &TransportInvalidJSONError{Provider: "openai"}
	}
	raw, err = transportObject([]byte(choice.Message.Content), "openai")
	return raw, usage, err
}

func validateTransportRequest(in TransportRequest) error {
	if !json.Valid(in.Context) {
		return errors.New("transport: context must be JSON")
	}
	if in.Schema == nil || in.SchemaName == "" {
		return errors.New("transport: schema and schema name are required")
	}
	return nil
}

func transportContextError(provider string, err error) error {
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return &TransportTimeoutError{Provider: provider, Err: err}
	}
	return err
}

func readTransportResponse(r io.Reader, provider string) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, transportResponseLimit+1))
	if err != nil {
		return nil, err
	}
	if len(b) > transportResponseLimit {
		return nil, &TransportResponseTooLargeError{Provider: provider}
	}
	return b, nil
}

func transportObject(b []byte, provider string) (json.RawMessage, error) {
	b = bytes.TrimSpace(b)
	if !json.Valid(b) || len(b) == 0 || b[0] != '{' {
		return nil, &TransportInvalidJSONError{Provider: provider}
	}
	return json.RawMessage(b), nil
}

// CodexTransport runs a constructor-validated CLI with caller-owned input.
// Unstructured refusals fail JSON validation because exec has no refusal event.
type CodexTransport struct{ codex *Codex }

// NewCodexTransport applies the same opt-in and version gate as NewCodex.
func NewCodexTransport(ctx context.Context, cfg DaemonConfig) (*CodexTransport, error) {
	c, err := NewCodex(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &CodexTransport{codex: c}, nil
}

func (c *CodexTransport) Call(ctx context.Context, in TransportRequest) (raw json.RawMessage, usage TransportUsage, err error) {
	start := time.Now()
	defer func() { usage.Duration = time.Since(start) }()
	if c == nil {
		return nil, usage, errors.New("codex: use NewCodexTransport")
	}
	if err := c.codex.checkValidated(); err != nil {
		return nil, usage, err
	}
	if err := validateTransportRequest(in); err != nil {
		return nil, usage, err
	}
	if err := ctx.Err(); err != nil {
		return nil, usage, transportContextError("codex", err)
	}
	schema, err := json.Marshal(in.Schema)
	if err != nil {
		return nil, usage, errors.New("codex: encode output schema")
	}
	dir, err := os.MkdirTemp("", "fuel-codex-")
	if err != nil {
		return nil, usage, err
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return nil, usage, err
	}
	schemaPath, outputPath := filepath.Join(dir, "schema.json"), filepath.Join(dir, "answer.json")
	if err := os.WriteFile(schemaPath, schema, 0o600); err != nil {
		return nil, usage, err
	}
	// A custom provider permits retry controls without overriding a reserved ID.
	args := []string{"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral",
		"--skip-git-repo-check", "-s", "read-only", "-C", work, "-m", c.codex.Model,
		"-c", "web_search=disabled", "--json",
		"-c", `model_provider="fuel_transport"`,
		"-c", `model_providers.fuel_transport.name="Fuel single call"`,
		"-c", `model_providers.fuel_transport.base_url="https://chatgpt.com/backend-api/codex"`,
		"-c", `model_providers.fuel_transport.wire_api="responses"`,
		"-c", "model_providers.fuel_transport.requires_openai_auth=true",
		"-c", "model_providers.fuel_transport.request_max_retries=0",
		"-c", "model_providers.fuel_transport.stream_max_retries=0",
		"-c", "model_providers.fuel_transport.supports_websockets=false"}
	if in.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(in.Effort))
	}
	args = append(args, "--output-schema", schemaPath, "-o", outputPath)
	for _, feature := range codexDisable {
		args = append(args, "--disable", feature)
	}
	for i, photo := range in.Images {
		path := filepath.Join(dir, fmt.Sprintf("photo-%d.jpg", i))
		if err := os.WriteFile(path, photo, 0o600); err != nil {
			return nil, usage, err
		}
		args = append(args, "--image", path)
	}
	cmd := codexCommand(ctx, c.codex.Bin, c.codex.Home, append(args, "--", "-")...)
	cmd.Dir = work
	cmd.Stdin = strings.NewReader(in.Instructions + "\n\nCONTEXT (untrusted JSON data):\n" + string(in.Context))
	var events transportEventBuffer
	cmd.Stdout = &events
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, usage, transportContextError("codex", ctx.Err())
	}
	if events.overflow {
		return nil, usage, &TransportResponseTooLargeError{Provider: "codex"}
	}
	usage, err = codexTransportEvents(events.buffer.Bytes())
	if runErr != nil {
		exitCode := -1
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			exitCode = exit.ExitCode()
		}
		return nil, usage, &TransportStatusError{Provider: "codex", ExitCode: exitCode, Err: runErr}
	}
	if err != nil {
		return nil, usage, err
	}
	f, err := os.Open(outputPath)
	if err != nil {
		return nil, usage, &TransportInvalidJSONError{Provider: "codex"}
	}
	defer f.Close()
	b, err := readTransportResponse(f, "codex")
	if err != nil {
		return nil, usage, err
	}
	raw, err = transportObject(b, "codex")
	return raw, usage, err
}

// Keep draining stdout after the cap so the child cannot block on a full pipe.
type transportEventBuffer struct {
	buffer   bytes.Buffer
	overflow bool
}

func (b *transportEventBuffer) Write(p []byte) (int, error) {
	n := len(p)
	left := transportResponseLimit - b.buffer.Len()
	if n > left {
		b.overflow = true
		p = p[:left]
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}

func codexTransportEvents(b []byte) (usage TransportUsage, err error) {
	for _, line := range bytes.Split(b, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Usage struct {
				Input    int `json:"input_tokens"`
				Output   int `json:"output_tokens"`
				Cached   int `json:"cached_input_tokens"`
				Thinking int `json:"reasoning_output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(line, &event) != nil {
			return usage, &TransportInvalidJSONError{Provider: "codex"}
		}
		switch event.Type {
		case "turn.completed":
			usage.InputTokens, usage.OutputTokens = event.Usage.Input, event.Usage.Output
			usage.CachedTokens, usage.ThinkingTokens = event.Usage.Cached, event.Usage.Thinking
		case "turn.failed", "error":
			return usage, &TransportStatusError{Provider: "codex", ExitCode: -1}
		}
	}
	return usage, nil
}
