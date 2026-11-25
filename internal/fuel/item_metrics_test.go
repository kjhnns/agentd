package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These bytes were captured before optional item metrics were implemented.
func TestItemMetricsLegacyGolden(t *testing.T) {
	h := newHarnessMode(t, true)
	h.svc.Stop()
	h.vars.add("var-food", "2026-10-01", map[string]any{"item_id": "it_golden", "item": "rice", "source": "agentd", "kind": "food", "portion_g": 100.0, "kcal": 130.0, "protein_g": 3.0, "carbs_g": 28.0, "fat_g": 0.3, "sat_fat_g": 0.1, "fiber_g": 0.4, "eaten_at": "2026-10-01T09:00:00Z"})
	if err := h.svc.cache.RefreshDay(context.Background(), "2026-10-01"); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"day", "week", "snapshot", "recent"} {
		t.Run(route, func(t *testing.T) {
			rec := h.get("/fuel/" + route)
			if rec.Code != 200 {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			path := filepath.Join("testdata", "item_metrics_legacy", route+".json")
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, rec.Body.Bytes()) {
				t.Fatalf("legacy %s response changed", route)
			}
		})
	}
}

func metricRows(payloads ...string) []Value {
	rows := make([]Value, len(payloads))
	for i, payload := range payloads {
		var data map[string]any
		if err := json.Unmarshal([]byte(payload), &data); err != nil {
			panic(err)
		}
		data["source"] = "fuel"
		if i == 0 {
			data["item_id"] = "it_metrics"
		} else {
			data["corrects"] = "it_metrics"
		}
		rows[i] = Value{ID: fmt.Sprintf("value_%d", i), Data: data, CreatedAt: time.Date(2026, 10, 1, 10, i, 0, 0, time.UTC)}
	}
	return rows
}

func TestItemMetricValue(t *testing.T) {
	for _, tt := range []struct {
		name   string
		data   map[string]any
		metric string
		want   float64
		known  bool
	}{
		{"old", map[string]any{}, "sugar_g", 0, false},
		{"null", map[string]any{"sugar_g": nil}, "sugar_g", 0, false},
		{"zero", map[string]any{"sugar_g": 0.0}, "sugar_g", 0, true},
		{"number", map[string]any{"sugar_g": json.Number("1.25")}, "sugar_g", 1.25, true},
		{"delta", map[string]any{"sugar_g": -1.0}, "sugar_g", -1, true},
		{"custom", map[string]any{"custom": map[string]any{"x_nuts": 2.5}}, "x_nuts", 2.5, true},
		{"custom null", map[string]any{"custom": map[string]any{"x_nuts": nil}}, "x_nuts", 0, false},
		{"non number", map[string]any{"sugar_g": "2"}, "sugar_g", 0, false},
		{"nan", map[string]any{"sugar_g": math.NaN()}, "sugar_g", 0, false},
		{"infinity", map[string]any{"sugar_g": math.Inf(1)}, "sugar_g", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ItemMetricValue(tt.data, tt.metric)
			if ok != tt.known || (ok && got != tt.want) {
				t.Fatalf("got %v,%v want %v,%v", got, ok, tt.want, tt.known)
			}
		})
	}
}

func TestItemMetricValidation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		metrics ItemMetrics
		carbs   float64
		valid   bool
	}{
		{"absent", ItemMetrics{}, 0, true},
		{"zero", ItemMetrics{SugarG: fptr(0)}, 0, true},
		{"upper sugar", ItemMetrics{SugarG: fptr(300)}, 300, true},
		{"above sugar", ItemMetrics{SugarG: fptr(300.1)}, 400, false},
		{"above carbs", ItemMetrics{SugarG: fptr(5)}, 4, false},
		{"negative sugar", ItemMetrics{SugarG: fptr(-0.1)}, 100, false},
		{"nan sugar", ItemMetrics{SugarG: fptr(math.NaN())}, 100, false},
		{"infinite sugar", ItemMetrics{SugarG: fptr(math.Inf(1))}, 100, false},
		{"custom zero", ItemMetrics{Custom: map[string]*float64{"x_a": fptr(0)}}, 0, true},
		{"custom null", ItemMetrics{Custom: map[string]*float64{"x_a": nil}}, 0, true},
		{"custom fractional", ItemMetrics{Custom: map[string]*float64{"x_a": fptr(0.0125)}}, 0, true},
		{"custom negative", ItemMetrics{Custom: map[string]*float64{"x_a": fptr(-1)}}, 0, false},
		{"custom nan", ItemMetrics{Custom: map[string]*float64{"x_a": fptr(math.NaN())}}, 0, false},
		{"custom infinite", ItemMetrics{Custom: map[string]*float64{"x_a": fptr(math.Inf(1))}}, 0, false},
		{"id minimum", ItemMetrics{Custom: map[string]*float64{"x_0": nil}}, 0, true},
		{"id maximum", ItemMetrics{Custom: map[string]*float64{"x_" + strings.Repeat("a", 24): nil}}, 0, true},
		{"id long", ItemMetrics{Custom: map[string]*float64{"x_" + strings.Repeat("a", 25): nil}}, 0, false},
		{"id empty", ItemMetrics{Custom: map[string]*float64{"x_": nil}}, 0, false},
		{"id prefix", ItemMetrics{Custom: map[string]*float64{"nuts": nil}}, 0, false},
		{"id uppercase", ItemMetrics{Custom: map[string]*float64{"x_Nuts": nil}}, 0, false},
		{"id punctuation", ItemMetrics{Custom: map[string]*float64{"x_a-b": nil}}, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.metrics.validate(tt.carbs)
			if (err == nil) != tt.valid {
				t.Fatalf("validation: %v", err)
			}
		})
	}
}

func TestItemMetricsPayloadAndScale(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		factor    float64
		want      string
	}{
		{"old", "{}", 0.5, "{}"},
		{"unknown", `{"custom":{"x_a":null}}`, 0.5, `{"custom":{"x_a":null}}`},
		{"fraction", `{"sugar_g":5,"custom":{"x_a":0.125,"x_b":null}}`, 0.5, `{"custom":{"x_a":0.0625,"x_b":null},"sugar_g":2.5}`},
		{"portion", `{"sugar_g":5,"custom":{"x_a":0.125}}`, 2, `{"custom":{"x_a":0.25},"sugar_g":10}`},
		{"copy", `{"sugar_g":5,"custom":{"x_a":0.125}}`, 1, `{"custom":{"x_a":0.125},"sugar_g":5}`},
		{"undo delta", `{"sugar_g":5,"custom":{"x_a":0.125}}`, -1, `{"custom":{"x_a":-0.125},"sugar_g":-5}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var data map[string]any
			_ = json.Unmarshal([]byte(tt.raw), &data)
			m := itemMetricsFromData(data)
			scaled := m.scale(tt.factor)
			out := map[string]any{}
			scaled.putInto(out)
			got, _ := json.Marshal(out)
			if string(got) != tt.want {
				t.Fatalf("got %s want %s", got, tt.want)
			}
			// Transformations must not mutate the source or its custom map.
			before := map[string]any{}
			m.putInto(before)
			b, _ := json.Marshal(before)
			var original map[string]any
			_ = json.Unmarshal([]byte(tt.raw), &original)
			want, _ := json.Marshal(original)
			if !bytes.Equal(b, want) {
				t.Fatalf("mutated source: %s", b)
			}
			it := Item{ItemMetrics: m, Orig: Macros{Carbs: known(1000)}}
			b, err := json.Marshal(it)
			if err != nil {
				t.Fatal(err)
			}
			var restored Item
			if err := json.Unmarshal(b, &restored); err != nil {
				t.Fatal(err)
			}
			row := originalRowData(restored, "op_metrics", "")
			for _, key := range []string{"sugar_g", "x_a", "x_b"} {
				v, ok := ItemMetricValue(row, key)
				want, known := ItemMetricValue(data, key)
				if ok != known || v != want {
					t.Fatalf("round trip %s: %v,%v want %v,%v", key, v, ok, want, known)
				}
			}
		})
	}
}

func TestItemMetricReductions(t *testing.T) {
	const original = `{"sugar_g":10,"custom":{"x_a":20,"x_b":null}}`
	for _, tt := range []struct {
		name          string
		payloads      []string
		sugar, custom float64
		known         bool
	}{
		{"old", []string{`{}`}, 0, 0, false},
		{"original", []string{original}, 10, 20, true},
		{"portion", []string{original, `{"reason":"fix","sugar_g":10,"custom":{"x_a":20}}`}, 20, 40, true},
		{"fraction", []string{original, `{"reason":"fraction","sugar_g":-5,"custom":{"x_a":-10}}`}, 5, 10, true},
		{"missing delta", []string{original, `{"reason":"fix"}`}, 10, 20, false},
		{"revision known", []string{original, `{"reason":"revise","recalibrated":{"to":{"sugar_g":4,"custom":{"x_a":8}}}}`}, 4, 8, true},
		{"revision unknown", []string{original, `{"reason":"revise","recalibrated":{"to":{}}}`}, 0, 0, false},
		{"old revision known", []string{`{}`, `{"reason":"revise","recalibrated":{"to":{"sugar_g":4,"custom":{"x_a":8}}}}`}, 4, 8, true},
		{"revision then fraction", []string{original, `{"reason":"revise","recalibrated":{"to":{"sugar_g":4,"custom":{"x_a":8}}}}`, `{"reason":"fix","sugar_g":-2,"custom":{"x_a":-4}}`}, 2, 4, true},
		{"undo", []string{original, `{"reason":"undo","sugar_g":-10,"custom":{"x_a":-20}}`}, 0, 0, true},
		{"revert", []string{original, `{"reason":"recalibrate","op_id":"op_recal","recalibrated":{"from":{"sugar_g":10,"custom":{"x_a":20}},"to":{}}}`, `{"reason":"recalibrate_revert","reverts":"op_recal"}`}, 10, 20, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := groupRows(metricRows(tt.payloads...))[0]
			for key, want := range map[string]float64{"sugar_g": tt.sugar, "x_a": tt.custom} {
				got, ok := itemMetricAmount(g, key)
				if ok != tt.known || (ok && got != want) {
					t.Fatalf("%s: %v,%v want %v,%v", key, got, ok, want, tt.known)
				}
			}
		})
	}
}

func TestItemMetricTotals(t *testing.T) {
	for _, tt := range []struct {
		name string
		undo bool
	}{{"day", false}, {"undo", true}} {
		t.Run(tt.name, func(t *testing.T) {
			rows := metricRows(`{"sugar_g":5,"custom":{"x_a":0,"x_b":null}}`)
			rows = append(rows, Value{ID: "old", Data: map[string]any{"item": "old"}})
			if tt.undo {
				r := metricRows(`{}`, `{"reason":"undo"}`)[1]
				rows = append(rows, r)
			}
			totals := itemMetricTotals(rows, "sugar_g", "x_a", "x_b", "x_missing")
			wantSugar := 5.0
			wantUnknown := 2
			if tt.undo {
				wantSugar = 0
				wantUnknown = 1
			}
			if totals["sugar_g"] != (itemMetricTotal{wantSugar, 1}) || totals["x_a"] != (itemMetricTotal{0, 1}) || totals["x_b"] != (itemMetricTotal{0, wantUnknown}) || totals["x_missing"] != (itemMetricTotal{0, wantUnknown}) {
				t.Fatalf("totals: %+v", totals)
			}
		})
	}
}

func seedMetricItem(t *testing.T, h *harness, id string, metrics ItemMetrics) Item {
	t.Helper()
	now := h.clk.Now()
	entry := Entry{ID: "en_" + id, ClientID: "client_" + id, Date: "2026-10-01", EatenAt: now, CreatedAt: now, Intent: "log", ItemIDs: []string{id}, PhotoIDs: []string{}}
	it := Item{ItemMetrics: metrics, ID: id, EntryID: entry.ID, Date: entry.Date, Name: id, PortionG: fptr(100), Basis: "stated", EatenAt: now,
		Orig: Macros{Kcal: known(1000), Protein: known(100), Carbs: known(200), NetCarbs: known(180), Fat: known(30), SatFat: known(10), Fiber: known(20)}}
	op := Op{ID: "op_" + id, Kind: "original", EntryID: entry.ID, ItemID: id, RowItemID: id, Date: entry.Date, Data: originalRowData(it, "op_"+id, ""), Macros: it.Orig, CreatedAt: now, State: OpPending}
	if err := h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Entry: &entry, Items: []Item{it}, Ops: []Op{op}}); err != nil {
		t.Fatal(err)
	}
	return it
}

func TestItemMetricsServiceReadsRelogUndo(t *testing.T) {
	for _, consumer := range []bool{false, true} {
		t.Run(fmt.Sprint(consumer), func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Consumer = consumer })
			it := seedMetricItem(t, h, "it_known", ItemMetrics{SugarG: fptr(10), Custom: map[string]*float64{"x_a": fptr(0.125), "x_b": nil}})
			seedMetricItem(t, h, "it_old", ItemMetrics{})
			day := h.get("/fuel/day")
			localCheck(t, day)
			var page struct {
				Items   []DayItem                  `json:"items"`
				Metrics map[string]itemMetricTotal `json:"item_metrics"`
			}
			if err := json.Unmarshal(day.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			week := h.week(t, "")
			state := h.svc.viewItem(it).state
			var recent struct {
				Items []RecentItem `json:"items"`
			}
			rec := h.get("/fuel/recent")
			localCheck(t, rec)
			if err := json.Unmarshal(rec.Body.Bytes(), &recent); err != nil {
				t.Fatal(err)
			}
			var src RecentItem
			for _, item := range recent.Items {
				if item.Item == it.Name {
					src = item
				}
			}
			if !consumer {
				if state.SugarG != nil || src.SugarG != nil || page.Metrics != nil || week.Week.ItemMetrics != nil {
					t.Fatal("disabled mode exposed metrics")
				}
				return
			}
			if state.SugarG == nil || *state.SugarG != 10 || src.SugarG == nil || *src.SugarG != 10 {
				t.Fatalf("per-item values: %+v %+v", state, src)
			}
			for name, totals := range map[string]map[string]itemMetricTotal{"day": page.Metrics, "week": week.Week.ItemMetrics, "last7": week.Last7.ItemMetrics} {
				if totals["sugar_g"] != (itemMetricTotal{10, 1}) || totals["x_a"] != (itemMetricTotal{0.125, 1}) || totals["x_b"] != (itemMetricTotal{0, 2}) {
					t.Fatalf("%s: %+v", name, totals)
				}
			}
			h.clk.Add(time.Minute)
			relog := h.post("/fuel/relog", map[string]any{"client_id": "metrics-relog", "key": src.Key, "scale": 0.5})
			localCheck(t, relog)
			response := decode[LogResponse](t, relog)
			if len(response.Items) != 1 || response.Items[0].SugarG == nil || *response.Items[0].SugarG != 5 || *response.Items[0].Custom["x_a"] != 0.0625 || response.Items[0].Custom["x_b"] != nil {
				t.Fatalf("relog %+v", response.Items)
			}
			stored, _ := h.svc.journal.Item(response.Items[0].ItemID)
			if stored.SugarG == nil || *stored.SugarG != 5 {
				t.Fatalf("journal lost metrics: %+v", stored)
			}
			h.clk.Add(time.Minute)
			localCheck(t, h.mutate("undo", "metrics-undo", response.Items[0].ItemID, nil))
			ops := h.svc.journal.ItemOps(response.Items[0].ItemID)
			var undo Op
			for _, op := range ops {
				if op.Reason == "undo" {
					undo = op
				}
			}
			if v, ok := ItemMetricValue(undo.Data, "sugar_g"); !ok || v != -5 {
				t.Fatalf("undo data %+v", undo.Data)
			}
			week = h.week(t, "")
			if week.Week.ItemMetrics["sugar_g"] != (itemMetricTotal{10, 1}) {
				t.Fatalf("undo totals %+v", week.Week.ItemMetrics)
			}
			h.restart()
			h.svc.Stop()
			restored, _ := h.svc.journal.Item(it.ID)
			if restored.SugarG == nil || *restored.SugarG != 10 || *restored.Custom["x_a"] != 0.125 {
				t.Fatalf("restart lost values: %+v", restored)
			}
		})
	}
}

func TestItemMetricsLegacyReaderAndModelUnchanged(t *testing.T) {
	for _, raw := range []string{`{}`, `{"sugar_g":10,"custom":{"x_a":5}}`} {
		t.Run(raw, func(t *testing.T) {
			var data map[string]any
			_ = json.Unmarshal([]byte(raw), &data)
			data["kcal"] = 100.0
			if got := macrosFromData(data); got != (Macros{Kcal: known(1000)}) {
				t.Fatalf("legacy macros changed: %+v", got)
			}
		})
	}
	for _, key := range []string{"sugar_g", "custom"} {
		t.Run(key, func(t *testing.T) {
			var out map[string]any
			if err := json.Unmarshal([]byte(skyrWalnuts), &out); err != nil {
				t.Fatal(err)
			}
			item := out["items"].([]any)[0].(map[string]any)
			item[key] = 1.0
			if key == "custom" {
				item[key] = map[string]any{"x_a": 1.0}
			}
			b, _ := json.Marshal(out)
			if _, err := validateOutput(b); err == nil {
				t.Fatal("legacy model accepted optional metrics")
			}
		})
	}
}

func TestItemMetricsNoInputsGateBytes(t *testing.T) {
	h := newConsumerHarness(t)
	seedMetricItem(t, h, "it_old_only", ItemMetrics{})
	for _, route := range []string{"day", "week", "snapshot", "recent"} {
		t.Run(route, func(t *testing.T) {
			h.svc.o.Consumer = false
			before := h.get("/fuel/" + route)
			localCheck(t, before)
			h.svc.o.Consumer = true
			after := h.get("/fuel/" + route)
			localCheck(t, after)
			if !bytes.Equal(before.Body.Bytes(), after.Body.Bytes()) {
				t.Fatalf("gate changed legacy %s bytes", route)
			}
		})
	}
}
