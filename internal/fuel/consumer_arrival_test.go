package fuel

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A goals PUT is decided on the instant it reached the server, not on the
// instant it left the account gate. The gate records the arrival in the
// request context; the route reads it.
func TestConsumerGoalsPutUsesTheRecordedArrival(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Date(2026, 11, 24, 23, 59, 0, 0, loc)
	h := round23Setup(t, "America/New_York", "0", before)
	_, revision, err := h.svc.consumerGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"goals":{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]},"base_revision":%q}`, revision)
	put := func(ctx context.Context) int {
		req := httptest.NewRequest("PUT", "/fuel/goals", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.h.ServeHTTP(rec, req)
		return rec.Code
	}
	// The server clock is now after local midnight.
	h.clk.Add(2 * time.Minute)
	if code := put(context.Background()); code == 200 {
		t.Fatalf("a PUT that arrives after midnight must be decided on the new date, got %d", code)
	}
	if code := put(consumerWithArrival(context.Background(), before)); code != 200 {
		t.Fatalf("a PUT that arrived before midnight must be decided on its arrival date, got %d", code)
	}
	if got := consumerArrival(context.Background(), before); !got.Equal(before) {
		t.Fatalf("fallback: %v", got)
	}
}
