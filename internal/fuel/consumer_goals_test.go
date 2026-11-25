package fuel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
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

func TestC7GoalsPublicationRollback(t *testing.T) {
	for _, phase := range []string{"first metric", "second metric", "publication", "cancel after first metric"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			doc := `{"schema":"fuel.goals/1","metrics":[{"id":"x_a","unit":"g","label":"A","describe":"A"},{"id":"x_b","unit":"g","label":"B","describe":"B"}]}`
			body := `{"goals":` + doc + `,"base_revision":null}`
			switch phase {
			case "first metric", "second metric":
				id := "x_a"
				if phase == "second metric" {
					id = "x_b"
				}
				c7SQL(t, h, fmt.Sprintf(`CREATE TRIGGER fail_goals BEFORE INSERT ON metric_registry WHEN NEW.id=%q BEGIN SELECT RAISE(ABORT,'injected metric failure'); END`, id))
			case "publication":
				c7SQL(t, h, `CREATE TRIGGER fail_goals BEFORE INSERT ON store_metadata WHEN NEW.key='consumer.goals/1' BEGIN SELECT RAISE(ABORT,'injected publication failure'); END`)
			}
			if phase == "cancel after first metric" {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				now := h.svc.o.Now
				calls := 0
				h.svc.o.Now = func() time.Time {
					calls++
					if calls == 2 {
						cancel()
					}
					return now()
				}
				_, err := h.svc.consumerPutGoals(httptest.NewRequest("PUT", "/fuel/goals", nil).WithContext(ctx), h.svc.local.db, []byte(body), h.svc.o.Now())
				h.svc.o.Now = now
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel error: %v", err)
				}
			} else {
				c7Request(t, h, "PUT", "/fuel/goals", body, 503)
			}
			h.restart()
			h.svc.Stop()
			if phase != "cancel after first metric" {
				c7SQL(t, h, `DROP TRIGGER fail_goals`)
			}
			docRead, revision, err := h.svc.consumerGoals(context.Background())
			if err != nil || docRead != nil || revision != "" {
				t.Fatalf("failed document persisted: %+v %q %v", docRead, revision, err)
			}
			metrics, err := h.svc.local.db.ListMetricDefinitions(context.Background())
			if err != nil || len(metrics) != 0 {
				t.Fatalf("reserved metrics: %+v %v", metrics, err)
			}
			c7PutGoals(t, h, strings.ReplaceAll(doc, `"unit":"g"`, `"unit":"mg"`), nil, 200)
		})
	}
}

func TestC7GoalsDeleteRollbackAndReader(t *testing.T) {
	for _, phase := range []string{"stale", "failed", "cancelled", "success"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			// Consumer reads never fall back to a stale goals file.
			if err := os.WriteFile(filepath.Join(h.opts.StateDir, "goals.json"), []byte(`{"schema":"fuel.goals/1","tz":"UTC"}`), 0600); err != nil {
				t.Fatal(err)
			}
			raw := `{ "schema":"fuel.goals/1", "metrics":[{"id":"x_a","unit":"g","label":"A","describe":"A"}] }`
			put := c7PutGoals(t, h, raw, nil, 200)
			doc, revision, err := h.svc.consumerGoals(context.Background())
			if err != nil || doc == nil || revision != *put.Revision || revision != *consumerRevision(raw) {
				t.Fatalf("reader mismatch: %+v %q %v", doc, revision, err)
			}
			rev, _ := json.Marshal(put.Revision)
			body := `{"base_revision":` + string(rev) + `}`
			switch phase {
			case "stale":
				c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":null}`, 409)
			case "failed":
				c7SQL(t, h, `CREATE TRIGGER fail_delete BEFORE UPDATE ON store_metadata WHEN NEW.key='consumer.goals/1' BEGIN SELECT RAISE(ABORT,'injected delete failure'); END`)
				c7Request(t, h, "DELETE", "/fuel/goals", body, 503)
			case "cancelled":
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				_, err := h.svc.consumerDeleteGoals(httptest.NewRequest("DELETE", "/fuel/goals", nil).WithContext(ctx), h.svc.local.db, []byte(body))
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			case "success":
				c7Request(t, h, "DELETE", "/fuel/goals", body, 200)
			}
			doc, revision, err = h.svc.consumerGoals(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if phase == "success" {
				if doc != nil || revision != "" {
					t.Fatalf("targets remain active: %+v %q", doc, revision)
				}
			} else if doc == nil || revision != *put.Revision {
				t.Fatalf("failed delete changed goals: %+v %q", doc, revision)
			}
			metrics, err := h.svc.local.db.ListMetricDefinitions(context.Background())
			if err != nil || len(metrics) != 1 {
				t.Fatalf("delete changed registry: %+v %v", metrics, err)
			}
		})
	}
}

func TestC7GoalsStoreRevisionRace(t *testing.T) {
	for _, methods := range [][2]string{{"PUT", "PUT"}, {"PUT", "DELETE"}, {"DELETE", "DELETE"}} {
		t.Run(methods[0]+"/"+methods[1], func(t *testing.T) {
			h := newConsumerHarness(t)
			first := c7PutGoals(t, h, `{"schema":"fuel.goals/1"}`, nil, 200)
			other, err := sqlstore.Open(h.svc.o.StorePath, sqlstore.WithConsumerSchema())
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			rev, _ := json.Marshal(first.Revision)
			results := make(chan error, 2)
			start := make(chan struct{})
			for i, db := range []*sqlstore.Store{h.svc.local.db, other} {
				go func(i int, db *sqlstore.Store) {
					<-start
					body := `{"base_revision":` + string(rev) + `}`
					handler := h.svc.consumerDeleteGoals
					if methods[i] == "PUT" {
						body = fmt.Sprintf(`{"base_revision":%s,"goals":{"schema":"fuel.goals/1","metrics":[{"id":"x_%d","unit":"g","label":"A","describe":"A"}]}}`, rev, i)
						handler = func(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
							return h.svc.consumerPutGoals(r, db, raw, h.svc.o.Now())
						}
					}
					_, err := handler(httptest.NewRequest(methods[i], "/fuel/goals", nil), db, []byte(body))
					results <- err
				}(i, db)
			}
			close(start)
			succeeded, conflicted := 0, 0
			for i := 0; i < 2; i++ {
				err := <-results
				var api *apiError
				if err == nil {
					succeeded++
				} else if errors.As(err, &api) && api.status == 409 {
					conflicted++
				} else {
					t.Fatalf("race: %v", err)
				}
			}
			if succeeded != 1 || conflicted != 1 {
				t.Fatalf("race results: %d successes, %d conflicts", succeeded, conflicted)
			}
			doc, _, err := h.svc.consumerGoals(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defs, err := h.svc.local.db.ListMetricDefinitions(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if doc != nil {
				want = len(doc.Metrics)
			}
			if len(defs) != want {
				t.Fatalf("losing PUT reserved metrics: %+v", defs)
			}
		})
	}
}

func TestC7GoalsRegistryConflictIssues(t *testing.T) {
	for _, field := range []string{"unit", "describe"} {
		t.Run(field, func(t *testing.T) {
			h := newConsumerHarness(t)
			// A registry definition can outlive every active goals document.
			_, err := h.svc.local.db.RegisterMetric(context.Background(), sqlstore.MetricDefinition{ID: "x_old", Unit: "g", Describe: "Original", FirstSeen: h.clk.Now()})
			if err != nil {
				t.Fatal(err)
			}
			metric := map[string]string{"id": "x_old", "unit": "g", "label": "Old", "describe": "Original"}
			if field == "unit" {
				metric[field] = "mg"
			} else {
				metric[field] = "Different"
			}
			raw, _ := json.Marshal(metric)
			body := fmt.Sprintf(`{"base_revision":null,"goals":{"schema":"fuel.goals/1","metrics":[{"id":"x_new","unit":"g","label":"New","describe":"New"},%s]}}`, raw)
			rec := c7Request(t, h, "PUT", "/fuel/goals", body, 422)
			var out struct {
				Error struct {
					Issues []goals.Issue `json:"issues"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if len(out.Error.Issues) != 1 || out.Error.Issues[0].Path != "metrics[1]."+field || out.Error.Issues[0].Code != "immutable" {
				t.Fatalf("issues: %+v", out)
			}
			defs, err := h.svc.local.db.ListMetricDefinitions(context.Background())
			if err != nil || len(defs) != 1 || defs[0].ID != "x_old" {
				t.Fatalf("conflict reserved new metric: %+v %v", defs, err)
			}
			doc, revision, err := h.svc.consumerGoals(context.Background())
			if err != nil || doc != nil || revision != "" {
				t.Fatalf("conflict published goals: %+v %q %v", doc, revision, err)
			}
		})
	}
}
