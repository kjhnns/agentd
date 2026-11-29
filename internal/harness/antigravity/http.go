package antigravity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"
)

// TurnRequest is the body of POST /oneshot.
type TurnRequest struct {
	Prompt    string          `json:"prompt"`
	Schema    json.RawMessage `json:"schema"`
	Images    []string        `json:"images"` // base64 (standard encoding) JPEG or PNG
	Model     string          `json:"model,omitempty"`
	Effort    string          `json:"effort,omitempty"`
	TimeoutMS int             `json:"timeout_ms,omitempty"`
	// Variant B: per-account workspace with a context tree (see Turn).
	Account string            `json:"account,omitempty"`
	Files   map[string]string `json:"files,omitempty"`
	Resume  string            `json:"resume,omitempty"`
}

// TurnResponse is the 200 body of POST /oneshot.
type TurnResponse struct {
	Answer     json.RawMessage `json:"answer"`
	Usage      Usage           `json:"usage"`
	Model      string          `json:"model"`
	DurationMS int64           `json:"duration_ms"`
	ToolCalls  int             `json:"tool_calls"`
	Steps      int             `json:"model_steps"`
	Retries    int             `json:"retries"`
}

// ErrorResponse is the body of every non-200 answer.
type ErrorResponse struct {
	Class  string          `json:"error_class"`
	Detail string          `json:"detail,omitempty"`
	Answer json.RawMessage `json:"answer,omitempty"` // invalid_answer only: the object that failed the schema
}

// MaxTurnTimeout caps the deadline a caller may ask for.
const MaxTurnTimeout = 180 * time.Second

func statusFor(class string) int {
	switch class {
	case ClassBadRequest:
		return http.StatusBadRequest
	case ClassTimeout:
		return http.StatusGatewayTimeout
	case ClassRateLimited:
		return http.StatusTooManyRequests
	case ClassUnavailable:
		return http.StatusServiceUnavailable
	case ClassAuth:
		return http.StatusBadGateway
	case ClassInvalidAnswer, ClassToolDenied:
		return http.StatusUnprocessableEntity
	}
	return http.StatusInternalServerError
}

// Runner is a harness that runs one-shot turns: the antigravity adapter and
// the codexexec adapter. Handler serves either.
type Runner interface {
	Run(ctx context.Context, t Turn) (*Result, error)
	Name() string
	TurnTimeout() time.Duration
	Parallel() int // process slots; the handler admits twice as many requests
}

// Admission limits of the handler (variables for tests). A request waits at
// most AdmitWait for one of 2*Parallel() admission slots BEFORE its body is
// read, so concurrent large bodies cannot exhaust memory; the body must then
// arrive within BodyReadTimeout.
var (
	AdmitWait       = 30 * time.Second
	BodyReadTimeout = 30 * time.Second
)

// Handler serves POST /oneshot: one turn, one fresh harness process. Mount it
// behind the API bearer; it carries no auth of its own.
func Handler(a Runner) http.Handler {
	slots := a.Parallel() * 2
	if slots < 1 {
		slots = 1
	}
	admit := make(chan struct{}, slots)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}
		fail := func(class, detail string) {
			write(statusFor(class), ErrorResponse{Class: class, Detail: detail})
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			fail(ClassBadRequest, "method")
			return
		}
		actx, acancel := context.WithTimeout(r.Context(), AdmitWait)
		release, err := Acquire(actx, admit)
		acancel()
		if err != nil {
			// The body stays unread: close the connection instead of letting
			// the server drain it.
			w.Header().Set("Connection", "close")
			fail(ClassRateLimited, "admission full")
			return
		}
		defer release()
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(BodyReadTimeout))
		// Base64 grows by 4/3; the prompt and schema add at most a few MiB.
		r.Body = http.MaxBytesReader(w, r.Body, int64(MaxImages*MaxImageBytes)*4/3+MaxPromptLen+MaxSchemaLen+1<<20)
		var req TurnRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			w.Header().Set("Connection", "close")
			fail(ClassBadRequest, "body is not a turn request")
			return
		}
		// The turn may run longer than the body deadline.
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		if len(req.Images) > MaxImages {
			fail(ClassBadRequest, "too many images")
			return
		}
		turn := Turn{Prompt: req.Prompt, Schema: req.Schema, Model: req.Model, Effort: req.Effort, Account: req.Account, Resume: req.Resume}
		if len(req.Files) > 0 {
			turn.Files = map[string][]byte{}
			for name, content := range req.Files {
				turn.Files[name] = []byte(content)
			}
		}
		for _, s := range req.Images {
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				fail(ClassBadRequest, "image is not base64")
				return
			}
			turn.Images = append(turn.Images, b)
		}
		timeout := a.TurnTimeout()
		if req.TimeoutMS > 0 {
			timeout = time.Duration(req.TimeoutMS) * time.Millisecond
		}
		if timeout > MaxTurnTimeout {
			timeout = MaxTurnTimeout
		}
		// The request context ends when the caller hangs up: agy is killed then.
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		start := time.Now()
		res, err := a.Run(ctx, turn)
		if err != nil {
			var te *TurnError
			if !errors.As(err, &te) {
				te = &TurnError{Class: ClassFailed}
			}
			log.Printf("%s: turn class=%s duration=%s images=%d detail=%q", a.Name(), te.Class, time.Since(start).Round(time.Millisecond), len(turn.Images), te.Detail)
			write(statusFor(te.Class), ErrorResponse{Class: te.Class, Detail: te.Detail, Answer: te.Answer})
			return
		}
		log.Printf("%s: turn class=ok duration=%s images=%d reads=%d steps=%d retries=%d in=%d out=%d thinking=%d cached=%d",
			a.Name(), res.Duration.Round(time.Millisecond), len(turn.Images), res.ToolCalls, res.Steps, res.Retries, res.Usage.InputTokens, res.Usage.OutputTokens, res.Usage.ThinkingTokens, res.Usage.CachedTokens)
		write(http.StatusOK, TurnResponse{Answer: res.Answer, Usage: res.Usage, Model: res.Model, DurationMS: res.Duration.Milliseconds(), ToolCalls: res.ToolCalls, Steps: res.Steps, Retries: res.Retries})
	})
}
