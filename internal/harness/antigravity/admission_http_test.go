package antigravity

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type blockRunner struct{ started chan struct{} }

func (b *blockRunner) Run(ctx context.Context, t Turn) (*Result, error) {
	b.started <- struct{}{}
	<-ctx.Done()
	return nil, &TurnError{Class: ClassTimeout}
}
func (*blockRunner) Name() string               { return "block" }
func (*blockRunner) TurnTimeout() time.Duration { return 5 * time.Second }
func (*blockRunner) Parallel() int              { return 1 }

// With every admission slot taken, a new request is refused WITHOUT its body
// being read; an admitted request whose body stalls ends at the body deadline
// (r203 MEDIUM).
func TestHandlerAdmitsBeforeReadingBody(t *testing.T) {
	oldWait, oldRead := AdmitWait, BodyReadTimeout
	AdmitWait, BodyReadTimeout = 300*time.Millisecond, 500*time.Millisecond
	defer func() { AdmitWait, BodyReadTimeout = oldWait, oldRead }()
	br := &blockRunner{started: make(chan struct{}, 4)}
	srv := httptest.NewServer(Handler(br))
	defer srv.Close()
	body, _ := json.Marshal(map[string]any{"prompt": "p", "schema": json.RawMessage(testSchema), "images": []string{}, "timeout_ms": 3000})
	for i := 0; i < 2; i++ { // Parallel 1 -> 2 admission slots, both held
		go http.Post(srv.URL, "application/json", strings.NewReader(string(body)))
		<-br.started
	}
	pr, pw := io.Pipe()
	defer pw.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	start := time.Now()
	resp, err := client.Post(srv.URL, "application/json", pr) // the body never arrives
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || time.Since(start) > 3*time.Second {
		t.Fatalf("status %d after %s", resp.StatusCode, time.Since(start))
	}
}

func TestHandlerBodyReadDeadline(t *testing.T) {
	oldRead := BodyReadTimeout
	BodyReadTimeout = 300 * time.Millisecond
	defer func() { BodyReadTimeout = oldRead }()
	srv := httptest.NewServer(Handler(&blockRunner{started: make(chan struct{}, 1)}))
	defer srv.Close()
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write([]byte(`{"prompt":"p",`)) // then stall
	client := &http.Client{Timeout: 5 * time.Second}
	start := time.Now()
	resp, err := client.Post(srv.URL, "application/json", pr)
	if err == nil {
		resp.Body.Close()
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("stalled body held the handler for %s", time.Since(start))
	}
	if err == nil && resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
