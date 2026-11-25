package fuel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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

// Transport dispatches a caller-owned request.
type Transport interface {
	Call(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error)
}

// TransportUsage uses zero for token counts the provider omits.
type TransportUsage struct {
	InputTokens, OutputTokens, ThinkingTokens, CachedTokens int
	Duration                                                time.Duration
	Provider                                                string
	fallbackUsed                                            bool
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
type CodexTransport struct {
	codex    *Codex
	fallback Transport
}

// NewCodexTransport applies the same opt-in and version gate as NewCodex.
func NewCodexTransport(ctx context.Context, cfg DaemonConfig) (*CodexTransport, error) {
	c, err := NewCodex(ctx, cfg)
	if err != nil {
		return nil, err
	}
	t := &CodexTransport{codex: c}
	if cfg.ModelFallbackProvider != "" {
		if cfg.ModelFallbackProvider != "openai" || ResolveSecret(cfg.ModelKey) == "" {
			return nil, errors.New("codex: fallback requires openai and model_key")
		}
		t.fallback = &OpenAITransport{Key: ResolveSecret(cfg.ModelKey), Model: cfg.Model, Client: &http.Client{}}
	}
	return t, nil
}

func (c *CodexTransport) Call(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
	start := time.Now()
	if c == nil {
		return nil, TransportUsage{}, errors.New("codex: use NewCodexTransport")
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.codex.callTimeout(len(in.Images) > 0))
		defer cancel()
	}
	raw, usage, err := c.call(ctx, in, in.Instructions+"\n\nCONTEXT (untrusted JSON data):\n"+string(in.Context), true)
	var failure *CodexFailure
	if c.canFallback(ctx) && (errors.Is(err, errCodexFallback) || errors.As(err, &failure) && failure.Class == "rate_limited") && ctx.Err() == nil {
		if slots, ok := ctx.Value(codexSlotsKey{}).(chan struct{}); ok {
			release, slotErr := takeModelSlot(ctx, slots)
			if slotErr != nil {
				return nil, usage, codexFailure(transportContextError("codex", slotErr), ctx.Err(), -1, time.Since(start), nil, nil)
			}
			defer release()
		}
		if clock, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock); ok {
			clock.usage.fallbackUsed = true
		}
		primaryErr := err
		raw, usage, err = c.fallback.Call(ctx, in)
		if err != nil {
			if errors.As(primaryErr, &failure) {
				err = primaryErr
			} else {
				err = &CodexFailure{Class: "unavailable", ExitCode: -1, DurationMS: float64(time.Since(start)) / float64(time.Millisecond), err: err}
			}
		}
		usage.Provider = "openai"
		usage.Duration = time.Since(start)
	}
	return raw, usage, err
}

func (c *CodexTransport) call(ctx context.Context, in TransportRequest, prompt string, eventsEnabled bool) (raw json.RawMessage, usage TransportUsage, err error) {
	start := time.Now()
	if c == nil {
		return nil, usage, errors.New("codex: use NewCodexTransport")
	}
	fallbackAt := time.Time{}
	if c.canFallback(ctx) {
		deadline, bounded := ctx.Deadline()
		if !bounded {
			deadline = start.Add(c.codex.callTimeout(len(in.Images) > 0))
		}
		turnStart := start
		if clock, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock); ok && !clock.start.IsZero() {
			turnStart = clock.start
		}
		fallbackAt = turnStart.Add(deadline.Sub(turnStart) / 2)
	}
	ctx, cancel := context.WithTimeout(ctx, c.codex.callTimeout(len(in.Images) > 0))
	defer cancel()
	exitCode := -1
	var stderr, events codexDiagnosticBuffer
	defer func() {
		usage.Duration = time.Since(start)
		if err == nil && ctx.Err() != nil {
			raw, err = nil, transportContextError("codex", ctx.Err())
		}
		class, detail := "ok", ""
		if err != nil && !errors.Is(err, errCodexFallback) {
			evidence := append(append([]byte(nil), events.Bytes()...), stderr.signals()...)
			evidence = append(evidence, events.signals()...)
			failure := codexFailure(err, ctx.Err(), exitCode, usage.Duration, stderr.Bytes(), evidence)
			for _, at := range []time.Time{stderr.retryUntil, events.retryUntil} {
				if !at.IsZero() {
					failure.retryAfter = max(0, time.Until(at))
				}
			}
			err, class, detail = failure, failure.Class, failure.Detail
			if failure.Class == "rate_limited" && c.codex != nil && c.codex.pacer != nil {
				c.codex.pacer.closeFor(failure.retryAfter)
			}
		}
		queue, oldest := 0, time.Duration(0)
		if c.codex != nil {
			queue, oldest = c.codex.pacer.status()
		}
		if errors.Is(err, errCodexFallback) {
			class = "queue_fallback"
		}
		log.Printf("fuel: codex class=%s exit=%d duration=%s queue=%d oldest_wait=%s detail=%q", class, exitCode, usage.Duration, queue, oldest, detail)
	}()
	if err := c.codex.checkValidated(); err != nil {
		return nil, usage, err
	}
	if err := validateTransportRequest(in); err != nil {
		return nil, usage, err
	}
	release, err := c.codex.acquire(ctx, fallbackAt)
	if err != nil {
		return nil, usage, transportContextError("codex", err)
	}
	defer release()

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
		"-c", "web_search=disabled",
		"-c", `model_provider="fuel_transport"`,
		"-c", `model_providers.fuel_transport.name="Fuel single call"`,
		"-c", `model_providers.fuel_transport.base_url="https://chatgpt.com/backend-api/codex"`,
		"-c", `model_providers.fuel_transport.wire_api="responses"`,
		"-c", "model_providers.fuel_transport.requires_openai_auth=true",
		"-c", "model_providers.fuel_transport.request_max_retries=0",
		"-c", "model_providers.fuel_transport.stream_max_retries=0",
		"-c", "model_providers.fuel_transport.stream_idle_timeout_ms=5000",
		"-c", "model_providers.fuel_transport.supports_websockets=false"}
	if eventsEnabled {
		args = append(args, "--json")
	}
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
	cmd.Stdin = strings.NewReader(prompt)
	var eventStream transportEventBuffer
	cmd.Stdout = io.MultiWriter(&eventStream, &events)
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	if ctx.Err() != nil {
		return nil, usage, transportContextError("codex", ctx.Err())
	}
	if eventsEnabled && eventStream.overflow {
		return nil, usage, &TransportResponseTooLargeError{Provider: "codex"}
	}
	if eventsEnabled {
		usage, err = codexTransportEvents(eventStream.buffer.Bytes())
	}
	usage.Provider = "codex"
	if runErr != nil {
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
	var b []byte
	if eventsEnabled {
		b, err = readTransportResponse(f, "codex")
	} else {
		b, err = io.ReadAll(f)
	}
	if err != nil {
		return nil, usage, err
	}
	raw, err = transportObject(b, "codex")
	if err != nil {
		_, _ = events.Write(b)
	}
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

// CodexFailure contains only safe diagnostics for storage and logs.
type CodexFailure struct {
	Class      string  `json:"class"`
	ExitCode   int     `json:"exit_code"`
	DurationMS float64 `json:"duration_ms"`
	Detail     string  `json:"detail,omitempty"`
	err        error
	retryAfter time.Duration
}

func (e *CodexFailure) Error() string { return fmt.Sprintf("codex: %s (exit %d)", e.Class, e.ExitCode) }
func (e *CodexFailure) Unwrap() error { return e.err }

// Retain only the tail while draining both pipes to completion.
type codexDiagnosticBuffer struct {
	tail                    []byte
	rate, auth, unavailable bool
	retryUntil              time.Time
}

func (b *codexDiagnosticBuffer) Write(p []byte) (int, error) {
	n := len(p)
	// A short overlap catches diagnostics split between pipe reads.
	overlap := b.tail
	if len(overlap) > 512 {
		overlap = overlap[len(overlap)-512:]
	}
	evidence := append(append([]byte(nil), overlap...), p...)
	lower := strings.ToLower(string(evidence))
	if strings.ContainsAny(lower, "123456789") || strings.Contains(lower, "usage limit") || strings.Contains(lower, "not logged in") || codexNetworkFailure(lower) {
		failure := codexFailure(nil, nil, -1, 0, nil, evidence)
		b.rate = b.rate || failure.Class == "rate_limited"
		b.auth = b.auth || failure.Class == "auth"
		b.unavailable = b.unavailable || failure.Class == "unavailable"
	}
	if strings.Contains(lower, "retry") {
		if delay := codexRetryDelay(string(evidence), time.Now()); delay >= 0 {
			b.retryUntil = time.Now().Add(delay)
		}
	}
	const limit = 16 << 10
	if n >= limit {
		b.tail = append(b.tail[:0], p[n-limit:]...)
		return n, nil
	}
	if len(b.tail)+n > limit {
		b.tail = b.tail[len(b.tail)+n-limit:]
	}
	b.tail = append(b.tail, p...)
	return n, nil
}
func (b *codexDiagnosticBuffer) Bytes() []byte { return b.tail }
func (b *codexDiagnosticBuffer) signals() []byte {
	var s string
	if b.rate {
		s += "\nstatus: 429"
	}
	if b.auth {
		s += "\nstatus: 401"
	}
	if b.unavailable {
		s += "\nstatus: 503"
	}
	return []byte(s)
}

var codexStatus = regexp.MustCompile(`(?i)(?:status|http(?:/[0-9.]+)?|code)[\s"':=]+([1-5][0-9]{2})\b|\b([1-5][0-9]{2})\s+(?:too many|unauthorized|forbidden|internal server|bad gateway|service unavailable|gateway timeout)`)
var codexRetryAfter = regexp.MustCompile(`(?i)retry[-_ ]after["\s]*[:=]["\s]*([^\r\n"}]+)`)

func codexFailure(err, contextErr error, exit int, duration time.Duration, stderr, output []byte) *CodexFailure {
	f := &CodexFailure{Class: "failed", ExitCode: exit, DurationMS: float64(duration) / float64(time.Millisecond), err: err, retryAfter: -1}
	s := strings.ToLower(string(stderr) + "\n" + string(output))
	rate, auth, unavailable := strings.Contains(s, "usage limit"), strings.Contains(s, "not logged in"), false
	for _, match := range codexStatus.FindAllStringSubmatch(s, -1) {
		code := match[1] + match[2]
		rate = rate || code == "429"
		auth = auth || code == "401" || code == "403"
		unavailable = unavailable || strings.HasPrefix(code, "5")
	}
	unavailable = unavailable || codexNetworkFailure(s)
	switch {
	case errors.Is(contextErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
		f.Class = "timeout"
	case rate:
		f.Class = "rate_limited"
	case auth:
		f.Class = "auth"
	case unavailable:
		f.Class = "unavailable"
	default:
		f.Detail = codexSafeDetail(stderr)
	}
	if f.Class == "rate_limited" {
		f.retryAfter = codexRetryDelay(string(stderr)+"\n"+string(output), time.Now())
	}
	return f
}

func codexRetryDelay(text string, now time.Time) time.Duration {
	for _, m := range codexRetryAfter.FindAllStringSubmatch(text, -1) {
		value := strings.TrimSpace(m[1])
		if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
			return time.Duration(seconds) * time.Second
		}
		if at, err := http.ParseTime(value); err == nil {
			if at.Before(now) {
				return 0
			}
			return at.Sub(now)
		}
	}
	return -1
}

func codexSafeDetail(stderr []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	line := lines[len(lines)-1]
	prefix := []rune(line)
	if len(prefix) > 120 {
		line = string(prefix[:120])
	}
	// Keep diagnostic words and numbers; arbitrary stderr may echo user text.
	const safe = " error failed failure fatal status exit code process signal killed invalid missing output json object request response stream retry limit exceeded unknown unexpected permission denied timed out timeout unavailable internal server bad gateway too many requests warning "
	words := strings.Fields(line)
	for i, word := range words {
		plain := strings.Trim(word, ":,;.!()[]")
		numeric := plain != "" && strings.Trim(plain, "0123456789") == ""
		if !numeric && (plain == "" || !strings.Contains(safe, " "+strings.ToLower(plain)+" ")) {
			words[i] = "[redacted]"
		}
	}
	out := []rune(strings.Join(words, " "))
	if len(out) > 120 {
		out = out[:120]
	}
	return string(out)
}

func (c *CodexTransport) canFallback(ctx context.Context) bool {
	if c.fallback == nil {
		return false
	}
	if clock, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock); ok {
		return !clock.usage.fallbackUsed
	}
	return true
}

func codexNetworkFailure(s string) bool {
	for _, text := range []string{"network", "connection", "dns", "failed to lookup", "error sending request", "stream disconnected", "failed to connect", "connect error"} {
		if strings.Contains(s, text) {
			return true
		}
	}
	return false
}
