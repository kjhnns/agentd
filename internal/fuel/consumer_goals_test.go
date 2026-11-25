package fuel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
)

type c7GoalsResponse struct {
	Goals    *goals.Doc    `json:"goals"`
	Revision *string       `json:"revision"`
	Warnings []goals.Issue `json:"warnings"`
}

func c7PutGoals(t *testing.T, h *harness, doc string, base *string, status int) c7GoalsResponse {
	t.Helper()
	rev, _ := json.Marshal(base)
	rec := c7Request(t, h, "PUT", "/fuel/goals", fmt.Sprintf(`{"goals":%s,"base_revision":%s}`, doc, rev), status)
	if status != 200 {
		return c7GoalsResponse{}
	}
	return decode[c7GoalsResponse](t, rec)
}
func TestC7GoalsLifecycle(t *testing.T) {
	h := newConsumerHarness(t)
	empty := decode[c7GoalsResponse](t, c7Request(t, h, "GET", "/fuel/goals", "", 200))
	if empty.Goals != nil || empty.Revision != nil || empty.Warnings == nil {
		t.Fatalf("empty: %+v", empty)
	}
	raw := `{ "schema": "fuel.goals/1", "targets":[{"metric":"fiber_g","kind":"floor","value":{"abs":1}}] }`
	put := c7PutGoals(t, h, raw, nil, 200)
	sum := sha256.Sum256([]byte(raw))
	want := hex.EncodeToString(sum[:])
	if put.Revision == nil || *put.Revision != want || len(put.Warnings) != 1 || put.Warnings[0].Code != "fiber_low" {
		t.Fatalf("put: %+v", put)
	}
	for _, phase := range []string{"current", "restart"} {
		t.Run(phase, func(t *testing.T) {
			if phase == "restart" {
				h.restart()
				h.svc.Stop()
			}
			got := decode[c7GoalsResponse](t, c7Request(t, h, "GET", "/fuel/goals", "", 200))
			if got.Goals == nil || got.Revision == nil || *got.Revision != want || len(got.Warnings) != 1 {
				t.Fatalf("get: %+v", got)
			}
			c7PutGoals(t, h, raw, nil, 409)
			c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":null}`, 409)
		})
	}
	rev, _ := json.Marshal(put.Revision)
	c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":`+string(rev)+`}`, 200)
	got := decode[c7GoalsResponse](t, c7Request(t, h, "GET", "/fuel/goals", "", 200))
	if got.Goals != nil || got.Revision != nil {
		t.Fatalf("delete: %+v", got)
	}
	c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":null}`, 200)
}
func TestC7GoalsRetainMetricMeanings(t *testing.T) {
	for _, phase := range []string{"active", "omitted", "deleted", "restart"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			doc := func(unit, meaning, label string) string {
				return fmt.Sprintf(`{"schema":"fuel.goals/1","metrics":[{"id":"x_nuts","unit":%q,"describe":%q,"label":%q}]}`, unit, meaning, label)
			}
			first := c7PutGoals(t, h, doc("g", "Tree nuts", "Nuts"), nil, 200)
			base := first.Revision
			if phase == "omitted" {
				base = c7PutGoals(t, h, `{"schema":"fuel.goals/1"}`, base, 200).Revision
			}
			if phase == "deleted" || phase == "restart" {
				rev, _ := json.Marshal(base)
				c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":`+string(rev)+`}`, 200)
				base = nil
			}
			if phase == "restart" {
				h.restart()
				h.svc.Stop()
			}
			for _, conflict := range []struct{ unit, meaning string }{{"mg", "Tree nuts"}, {"g", "Peanuts"}} {
				c7PutGoals(t, h, doc(conflict.unit, conflict.meaning, "Nuts"), base, 422)
			}
			changed := c7PutGoals(t, h, doc("g", "Tree nuts", "Tree nuts"), base, 200)
			if changed.Revision == nil {
				t.Fatal("compatible label change failed")
			}
		})
	}
}
