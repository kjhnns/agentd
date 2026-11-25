package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func metricTestFood() map[string]any {
	return map[string]any{"item": "rice", "portion_g": 100, "kcal": 130, "protein_g": 3, "carbs_g": 28, "fat_g": 0.3, "sat_fat_g": 0.1, "fiber_g": 0.4, "needs_fraction": true}
}

func metricTestRevision() map[string]any {
	return map[string]any{"item": "rice", "portion_g": 100, "kcal": 130, "protein_g": 3, "carbs_g": 28, "net_carbs_g": 27.6, "fat_g": 0.3, "sat_fat_g": 0.1, "fiber_g": 0.4, "food_class": "grain_starch", "levers": nil}
}

func TestItemMetricsMutationLegacyGolden(t *testing.T) {
	for _, tc := range []struct {
		name, route string
		fields      map[string]any
	}{
		{"portion", "fix", map[string]any{"portion_g": 200}},
		{"share", "fix", map[string]any{"share": 0.5}},
		{"fraction", "fraction", map[string]any{"fraction": 0.5}},
		{"revised", "fix", map[string]any{"revised": metricTestRevision()}},
		{"additive", "fix", map[string]any{"portion_g_delta": 50}},
		{"undo", "undo", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			added := h.post("/fuel/items", map[string]any{"client_id": "metrics-golden-add", "items": []any{metricTestFood()}})
			localCheck(t, added)
			it := decode[LogResponse](t, added).Items[0]
			body := map[string]any{"client_id": "metrics-golden-mutate", "item_id": it.ItemID}
			for k, v := range tc.fields {
				body[k] = v
			}
			rec := h.post("/fuel/"+tc.route, body)
			localCheck(t, rec)
			// Only random identities and their derived revision hashes vary per run.
			stable := regexp.MustCompile(`(?:it_|en_|op_)[a-f0-9]{20,}`).ReplaceAll(rec.Body.Bytes(), []byte("ID"))
			stable = regexp.MustCompile(`"revision":"[^"]*"`).ReplaceAll(stable, []byte(`"revision":"REVISION"`))
			path := filepath.Join("testdata", "item_metrics_legacy", "mutation_"+tc.name+".json")
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, stable) {
				t.Fatalf("legacy mutation %s changed: %s", tc.name, stable)
			}
			h.svc.o.Consumer = false
			replay := h.post("/fuel/"+tc.route, body)
			localCheck(t, replay)
			if !bytes.Equal(rec.Body.Bytes(), replay.Body.Bytes()) {
				t.Fatal("gate changed mutation replay bytes")
			}
			var response MutationResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			stored, _ := h.svc.journal.Item(it.ItemID)
			before, _ := json.Marshal(h.svc.mutationResponse(stored, tc.route, 0, nil))
			h.svc.o.Consumer = true
			after, _ := json.Marshal(h.svc.mutationResponse(stored, tc.route, 0, nil))
			if !bytes.Equal(before, after) {
				t.Fatal("gate changed rendered mutation bytes")
			}
		})
	}
}

func registerTestItemMetrics(t *testing.T, h *harness) {
	t.Helper()
	for _, id := range []string{"x_a", "x_b"} {
		if _, err := h.svc.local.db.RegisterMetric(context.Background(), sqlstore.MetricDefinition{ID: id, Unit: "g", Describe: id, FirstSeen: h.clk.Now()}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestItemMetricsRouteValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		consumer bool
		fields   map[string]any
		code     int
		message  string
	}{
		{"legacy absent", false, nil, 200, ""},
		{"consumer absent", true, nil, 200, ""},
		{"legacy sugar", false, map[string]any{"sugar_g": 1}, 400, "consumer store"},
		{"legacy null", false, map[string]any{"sugar_g": nil}, 400, "consumer store"},
		{"legacy custom", false, map[string]any{"custom": map[string]any{"x_a": 1}}, 400, "consumer store"},
		{"legacy empty", false, map[string]any{"custom": map[string]any{}}, 400, "consumer store"},
		{"known zero", true, map[string]any{"sugar_g": 0, "custom": map[string]any{"x_a": 0, "x_b": nil}}, 200, ""},
		{"known fraction", true, map[string]any{"sugar_g": 1.25, "custom": map[string]any{"x_a": 0.125}}, 200, ""},
		{"null", true, map[string]any{"sugar_g": nil, "custom": nil}, 200, ""},
		{"sugar negative", true, map[string]any{"sugar_g": -1}, 400, "sugar_g"},
		{"sugar over max", true, map[string]any{"sugar_g": 301}, 400, "sugar_g"},
		{"sugar over carbs", true, map[string]any{"sugar_g": 29}, 400, "carbs_g"},
		{"sugar type", true, map[string]any{"sugar_g": "1"}, 400, "sugar_g"},
		{"custom unknown", true, map[string]any{"custom": map[string]any{"x_missing": 1}}, 400, "unknown custom"},
		{"custom unknown null", true, map[string]any{"custom": map[string]any{"x_missing": nil}}, 400, "unknown custom"},
		{"custom invalid id", true, map[string]any{"custom": map[string]any{"nuts": 1}}, 400, "invalid custom"},
		{"custom negative", true, map[string]any{"custom": map[string]any{"x_a": -1}}, 400, "nonnegative"},
		{"custom type", true, map[string]any{"custom": map[string]any{"x_a": "1"}}, 400, "custom"},
		{"custom array", true, map[string]any{"custom": []any{1}}, 400, "custom"},
		{"unknown key", true, map[string]any{"surprise": 1}, 400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Consumer = tc.consumer })
			if tc.consumer {
				registerTestItemMetrics(t, h)
			}
			food := metricTestFood()
			for k, v := range tc.fields {
				food[k] = v
			}
			rec := h.post("/fuel/items", map[string]any{"client_id": "metrics-validation", "items": []any{metricTestFood(), food}})
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.message) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tc.code != 200 && len(h.day("").Items) != 0 {
				t.Fatal("invalid batch wrote an item")
			}
			if tc.code == 200 {
				before := rec.Body.String()
				again := h.post("/fuel/items", map[string]any{"client_id": "metrics-validation", "items": []any{metricTestFood(), food}})
				if again.Code != 200 || again.Body.String() != before {
					t.Fatalf("replay %d %s", again.Code, again.Body)
				}
				if tc.fields != nil {
					food["sugar_g"] = 2.0
					conflict := h.post("/fuel/items", map[string]any{"client_id": "metrics-validation", "items": []any{metricTestFood(), food}})
					if conflict.Code != 409 {
						t.Fatalf("changed metrics replay: %d %s", conflict.Code, conflict.Body)
					}
				}
			}
		})
	}
}

func TestItemMetricsTransformationWalk(t *testing.T) {
	h := newConsumerHarness(t)
	registerTestItemMetrics(t, h)
	var id, relogged string
	type totals struct {
		sugar, custom   float64
		unknown, active int
	}
	for i, step := range []struct {
		name, route      string
		fields           map[string]any
		today, yesterday totals
	}{
		{"add", "items", nil, totals{10, 20, 1, 2}, totals{}},
		{"portion", "fix", map[string]any{"portion_g": 200}, totals{20, 40, 1, 2}, totals{}},
		{"share", "fix", map[string]any{"share": 0.75}, totals{7.5, 15, 1, 2}, totals{}},
		{"fraction", "fraction", map[string]any{"fraction": 0.5}, totals{5, 10, 1, 2}, totals{}},
		{"revised with values", "fix", nil, totals{8, 16, 1, 2}, totals{}},
		{"share revised base", "fix", map[string]any{"share": 0.5}, totals{4, 8, 1, 2}, totals{}},
		{"revised without values", "fix", map[string]any{"revised": metricTestRevision()}, totals{0, 0, 2, 2}, totals{}},
		{"additive unknown", "fix", map[string]any{"portion_g_delta": 50}, totals{0, 0, 2, 2}, totals{}},
		{"restore values", "fix", nil, totals{8, 16, 1, 2}, totals{}},
		{"additive known", "fix", map[string]any{"count_delta": 1}, totals{16, 32, 1, 2}, totals{}},
		{"move", "move", map[string]any{"day": "yesterday"}, totals{0, 0, 1, 1}, totals{16, 32, 0, 1}},
		{"relog", "relog", nil, totals{8, 16, 1, 2}, totals{16, 32, 0, 1}},
		{"undo", "undo", nil, totals{0, 0, 1, 1}, totals{16, 32, 0, 1}},
	} {
		t.Run(step.name, func(t *testing.T) {
			h.clk.Add(time.Minute)
			body := map[string]any{"client_id": fmt.Sprintf("metrics-walk-%02d", i), "item_id": id}
			for k, v := range step.fields {
				body[k] = v
			}
			switch step.name {
			case "add":
				delete(body, "item_id")
				food := metricTestFood()
				food["sugar_g"] = 10
				food["custom"] = map[string]any{"x_a": 20, "x_b": nil}
				old := metricTestFood()
				old["item"] = "old rice"
				body["items"] = []any{food, old}
			case "revised with values", "restore values":
				rev := metricTestRevision()
				rev["sugar_g"] = 8
				rev["custom"] = map[string]any{"x_a": 16, "x_b": nil}
				body["revised"] = rev
			case "relog":
				delete(body, "item_id")
				for _, item := range h.recent("").Items {
					if item.Item == "rice" {
						body["key"] = item.Key
					}
				}
				body["scale"] = 0.5
			case "undo":
				body["item_id"] = relogged
			}
			rec := h.post("/fuel/"+step.route, body)
			localCheck(t, rec)
			if step.route == "items" {
				id = decode[LogResponse](t, rec).Items[0].ItemID
			}
			if step.route == "relog" {
				relogged = decode[LogResponse](t, rec).Items[0].ItemID
			}
			for date, want := range map[string]totals{"2026-10-01": step.today, "2026-09-30": step.yesterday} {
				day := h.get("/fuel/day?date=" + date)
				localCheck(t, day)
				var page struct {
					Metrics map[string]itemMetricTotal `json:"item_metrics"`
				}
				if err := json.Unmarshal(day.Body.Bytes(), &page); err != nil {
					t.Fatal(err)
				}
				// An untouched day has no optional response fields.
				if want.active == 0 && page.Metrics == nil {
					continue
				}
				for key, expected := range map[string]itemMetricTotal{"sugar_g": {want.sugar, want.unknown}, "x_a": {want.custom, want.unknown}, "x_b": {0, want.active}} {
					if page.Metrics[key] != expected {
						t.Errorf("%s %s got %+v want %+v", date, key, page.Metrics[key], expected)
					}
				}
			}
			week := h.week(t, "")
			for key, expected := range map[string]itemMetricTotal{"sugar_g": {step.today.sugar + step.yesterday.sugar, step.today.unknown + step.yesterday.unknown}, "x_a": {step.today.custom + step.yesterday.custom, step.today.unknown + step.yesterday.unknown}} {
				if week.Week.ItemMetrics[key] != expected {
					t.Errorf("week %s got %+v want %+v", key, week.Week.ItemMetrics[key], expected)
				}
			}
			h.restart()
			h.svc.Stop()
		})
	}
}

func TestItemMetricsRevisionReplacement(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fields        map[string]any
		sugar, custom *float64
		code          int
	}{
		{"metrics only", map[string]any{"sugar_g": 2, "custom": map[string]any{"x_a": 4}}, fptr(2), fptr(4), 200},
		{"sugar only", map[string]any{"sugar_g": 2}, fptr(2), nil, 200},
		{"custom only", map[string]any{"custom": map[string]any{"x_a": 4}}, nil, fptr(4), 200},
		{"zero", map[string]any{"sugar_g": 0, "custom": map[string]any{"x_a": 0}}, fptr(0), fptr(0), 200},
		{"absent", nil, nil, nil, 200},
		{"null", map[string]any{"sugar_g": nil, "custom": map[string]any{"x_a": nil}}, nil, nil, 200},
		{"unknown id", map[string]any{"custom": map[string]any{"x_missing": 2}}, nil, nil, 400},
		{"above carbs", map[string]any{"sugar_g": 29}, nil, nil, 400},
		{"negative", map[string]any{"custom": map[string]any{"x_a": -1}}, nil, nil, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			registerTestItemMetrics(t, h)
			food := metricTestFood()
			food["sugar_g"] = 10
			food["custom"] = map[string]any{"x_a": 20}
			added := h.post("/fuel/items", map[string]any{"client_id": "metrics-revise-add", "items": []any{food}})
			localCheck(t, added)
			id := decode[LogResponse](t, added).Items[0].ItemID
			rev := metricTestRevision()
			for k, v := range tc.fields {
				rev[k] = v
			}
			body := map[string]any{"client_id": "metrics-revise-fix", "item_id": id, "revised": rev}
			before := h.get("/fuel/day").Body.String()
			rec := h.post("/fuel/fix", body)
			if rec.Code != tc.code {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tc.code != 200 {
				if h.get("/fuel/day").Body.String() != before {
					t.Fatal("rejected revision changed day")
				}
				return
			}
			got := decode[MutationResponse](t, rec).Item.ItemMetrics
			equal := func(a, b *float64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
			if !equal(got.SugarG, tc.sugar) || !equal(got.Custom["x_a"], tc.custom) {
				t.Fatalf("revised metrics %+v", got)
			}
			rows, _, _ := h.svc.cache.Rows("2026-10-01")
			g := itemGroup(rows, id)
			if len(g.rows) != 2 || g.rows[1].Data["reason"] != "revise" {
				t.Fatalf("metrics-only revision not saved: %+v", g.rows)
			}
			for key, want := range map[string]*float64{"sugar_g": tc.sugar, "x_a": tc.custom} {
				if want == nil {
					continue
				}
				old := 10.0
				if key == "x_a" {
					old = 20
				}
				delta, ok := ItemMetricValue(g.rows[1].Data, key)
				if !ok || delta != *want-old {
					t.Fatalf("%s delta %v %v", key, delta, ok)
				}
			}
			h.restart()
			h.svc.Stop()
			replay := h.post("/fuel/fix", body)
			localCheck(t, replay)
			if replay.Body.String() != rec.Body.String() {
				t.Fatal("revision replay changed after restart")
			}
			rev["sugar_g"] = 3.0
			conflict := h.post("/fuel/fix", body)
			if conflict.Code != 409 {
				t.Fatalf("changed metrics: %d %s", conflict.Code, conflict.Body)
			}
		})
	}
}

func TestItemMetricsAgentTurn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		consumer bool
		code     int
	}{
		{"consumer", true, 200}, {"legacy", false, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Consumer = tc.consumer; o.Chat.OpToken = opTok })
			if tc.consumer {
				registerTestItemMetrics(t, h)
			}
			now := h.clk.Now()
			entry := Entry{ID: "en_metrics_turn", ClientID: "metrics-turn", Intent: "log", Date: "2026-10-01", CreatedAt: now, EatenAt: now, PhotoIDs: []string{}}
			if err := h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Entry: &entry}); err != nil {
				t.Fatal(err)
			}
			turn := h.svc.turnOpen(entry, now)
			defer h.svc.turnClose(turn)
			food := metricTestFood()
			food["sugar_g"] = 2
			food["custom"] = map[string]any{"x_a": 4}
			body := map[string]any{"client_id": "metrics-turn-items", "items": []any{food}}
			rec := h.op("POST", "/fuel/items", turn.cap, body)
			if rec.Code != tc.code {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tc.code != 200 {
				return
			}
			got := decode[turnWriteResponse](t, rec)
			if len(got.Items) != 1 || got.Items[0].SugarG == nil || *got.Items[0].SugarG != 2 || *got.Items[0].Custom["x_a"] != 4 {
				t.Fatalf("turn values %+v", got)
			}
			again := h.op("POST", "/fuel/items", turn.cap, body)
			localCheck(t, again)
			if again.Body.String() != rec.Body.String() {
				t.Fatal("turn replay changed")
			}
			food["sugar_g"] = 3
			if conflict := h.op("POST", "/fuel/items", turn.cap, body); conflict.Code != 409 {
				t.Fatalf("turn conflict %d %s", conflict.Code, conflict.Body)
			}
		})
	}
}

func TestItemMetricsChatRevisionUnknown(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		consumer, values, wantOp bool
	}{
		{"known", true, true, true}, {"absent", true, false, false}, {"disabled", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Consumer = tc.consumer })
			metrics := ItemMetrics{}
			if tc.values {
				metrics = ItemMetrics{SugarG: fptr(2), Custom: map[string]*float64{"x_a": fptr(4)}}
			}
			it := seedMetricItem(t, h, "it_chat_metrics", metrics)
			r := ModelRevised{Item: it.Name, PortionG: it.PortionG, Kcal: it.Orig.Kcal.ptr(), ProteinG: it.Orig.Protein.ptr(), CarbsG: it.Orig.Carbs.ptr(), NetCarbsG: it.Orig.NetCarbs.ptr(), FatG: it.Orig.Fat.ptr(), SatFatG: it.Orig.SatFat.ptr(), FiberG: it.Orig.Fiber.ptr()}
			fixes, unlock, err := h.svc.planChatCorrections(context.Background(), []ModelCorrection{{Ref: it.ID, Revised: &r}}, nil, false)
			defer unlock()
			if err != nil || len(fixes) != 1 {
				t.Fatalf("plan %+v %v", fixes, err)
			}
			if (fixes[0].op != nil) != tc.wantOp {
				t.Fatalf("op %+v note %s", fixes[0].op, fixes[0].note)
			}
			if tc.wantOp {
				to := metricObject(metricObject(fixes[0].op.Data["recalibrated"])["to"])
				for _, key := range []string{"sugar_g", "x_a"} {
					if _, ok := ItemMetricValue(to, key); ok {
						t.Fatalf("retained %s after revision", key)
					}
				}
			}
		})
	}
}

func TestItemMetricsStapleCarbsValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sugar float64
		code  int
	}{
		{"within label carbs", 2, 200}, {"above label carbs", 10, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t, func(o *Options) {
				raw := `[{"key":"rice","aliases":["rice"],"default_g":100,"per_100g":{"kcal":100,"protein_g":10,"carbs_g":4,"fat_g":5,"sat_fat_g":1,"fiber_g":0}}]`
				if err := os.WriteFile(o.StaplesFile, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			})
			food := metricTestFood()
			food["staple_key"] = "rice"
			food["sugar_g"] = tc.sugar
			rec := h.post("/fuel/items", map[string]any{"client_id": "metrics-staple", "items": []any{food}})
			if rec.Code != tc.code {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tc.code != 200 && len(h.day("").Items) != 0 {
				t.Fatal("invalid staple wrote an item")
			}
		})
	}
}
