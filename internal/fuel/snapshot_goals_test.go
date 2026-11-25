package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

func goalsSnapshotJSON(t *testing.T, s Snapshot) []byte {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	for _, table := range []compat57Table{compat57Snapshot, compat57WatchSnapshot} {
		for _, problem := range compat57Check(body, table) {
			t.Error(problem)
		}
	}
	return raw
}

func goalsSnapshotInput(t *testing.T, h *harness, date string) snapInput {
	t.Helper()
	in, err := h.svc.snapInputFor(date)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.loadSnapshotGoals(&in); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestSnapshotGoalsLegacyUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		consumer bool
		doc      string
	}{
		{"disabled without document", false, ""},
		{"disabled with document", false, `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":1}}]}`},
		{"enabled without document", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Consumer = tc.consumer })
			localCheck(t, h.logText("goals-legacy", "skyr and walnuts"))
			if err := h.svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, tc.doc); err != nil {
				t.Fatal(err)
			}
			in, err := h.svc.snapInputFor("2026-10-01")
			if err != nil {
				t.Fatal(err)
			}
			before := goalsSnapshotJSON(t, computeSnapshot(in))
			weekBefore, _ := json.Marshal(in.weekView())
			if err := h.svc.loadSnapshotGoals(&in); err != nil {
				t.Fatal(err)
			}
			after := goalsSnapshotJSON(t, computeSnapshot(in))
			weekAfter, _ := json.Marshal(in.weekView())
			if !bytes.Equal(before, after) || !bytes.Equal(weekBefore, weekAfter) || in.goals != nil {
				t.Fatalf("disabled or absent goals changed the full JSON\nbefore %s\nafter %s", before, after)
			}
			got, err := h.svc.snapshotFor(in.date)
			if err != nil || !bytes.Equal(before, goalsSnapshotJSON(t, got)) {
				t.Fatalf("Service snapshot changed: %v", err)
			}
		})
	}
}

func TestSnapshotGoalsDocuments(t *testing.T) {
	for _, tc := range []struct {
		name, fields, metric, period, kind, status, reason string
		target, consumed, pace, energy                     *float64
		weight                                             bool
		minutes                                            int
		unknown                                            int
	}{
		{name: "absolute", fields: `"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":100}}]`, metric: "protein_g", kind: "floor", status: "under", target: fptr(100), consumed: fptr(32.1), pace: fptr(37)},
		{name: "per kg newest store weight", fields: `"profile":{"weight_kg":60},"targets":[{"metric":"protein_g","kind":"floor","value":{"per_kg":2}}]`, metric: "protein_g", kind: "floor", status: "under", weight: true, target: fptr(160), consumed: fptr(32.1), pace: fptr(59.3)},
		{name: "reference weight first", fields: `"profile":{"weight_kg":60,"reference_weight_kg":75},"targets":[{"metric":"protein_g","kind":"floor","value":{"per_kg":2}}]`, metric: "protein_g", kind: "floor", status: "under", weight: true, target: fptr(150), consumed: fptr(32.1), pace: fptr(55.6)},
		{name: "profile weight fallback", fields: `"profile":{"weight_kg":60},"targets":[{"metric":"protein_g","kind":"floor","value":{"per_kg":2}}]`, metric: "protein_g", kind: "floor", status: "under", target: fptr(120), consumed: fptr(32.1), pace: fptr(44.4)},
		{name: "energy fraction fixed", fields: `"energy":{"mode":"fixed","baseline_kcal":2000},"targets":[{"metric":"sat_fat_g","kind":"cap","value":{"energy_frac":0.09}}]`, metric: "sat_fat_g", kind: "cap", status: "ok", minutes: 60, target: fptr(20), consumed: fptr(2.1), energy: fptr(2000)},
		{name: "per 1000 kcal with workouts", fields: `"energy":{"mode":"baseline_plus_workouts","baseline_kcal":2000},"targets":[{"metric":"fiber_g","kind":"floor","value":{"per_1000kcal":14}}]`, metric: "fiber_g", kind: "floor", status: "under", minutes: 60, target: fptr(35), consumed: fptr(2), pace: fptr(13), energy: fptr(2500)},
		{name: "of energy and eating window", fields: `"eating_window":{"start":"08:00","end":"16:00"},"energy":{"mode":"baseline_plus_workouts","baseline_kcal":2000},"targets":[{"metric":"kcal","kind":"range","value":{"of_energy":0.8}}]`, metric: "kcal", kind: "range", status: "under", minutes: 60, target: fptr(2000), consumed: fptr(353.5), pace: fptr(1000), energy: fptr(2500)},
		{name: "conditional winner", fields: `"targets":[{"metric":"carbs_g","kind":"floor","value":{"abs":100}},{"metric":"carbs_g","kind":"floor","value":{"abs":200},"when":{"workout_minutes_min":45}},{"metric":"carbs_g","kind":"floor","value":{"abs":300},"when":{"workout_minutes_min":90}}]`, metric: "carbs_g", kind: "floor", status: "under", minutes: 60, target: fptr(200), consumed: fptr(14.1), pace: fptr(74.1)},
		{name: "conditional fallback", fields: `"targets":[{"metric":"carbs_g","kind":"floor","value":{"abs":100}},{"metric":"carbs_g","kind":"floor","value":{"abs":200},"when":{"workout_minutes_min":45}}]`, metric: "carbs_g", kind: "floor", status: "under", target: fptr(100), consumed: fptr(14.1), pace: fptr(37)},
		{name: "week absolute", fields: `"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":700},"period":"week"}]`, metric: "protein_g", period: "week", kind: "floor", status: "under", target: fptr(700), consumed: fptr(64.2), pace: fptr(337)},
		{name: "week relative", fields: `"targets":[{"metric":"protein_g","kind":"floor","value":{"per_kg":2},"period":"week"}]`, metric: "protein_g", period: "week", kind: "floor", status: "under", weight: true, target: fptr(1120), consumed: fptr(64.2), pace: fptr(539.3)},
		{name: "custom missing", fields: `"metrics":[{"id":"x_nuts","label":"Nuts","unit":"g","describe":"Tree nuts"}],"targets":[{"metric":"x_nuts","kind":"cap","value":{"abs":30}}]`, metric: "x_nuts", kind: "cap", status: "ok_incomplete", target: fptr(30), consumed: fptr(0), unknown: 2},
		{name: "sugar missing", fields: `"targets":[{"metric":"sugar_g","kind":"cap","value":{"abs":30}}]`, metric: "sugar_g", kind: "cap", status: "ok_incomplete", target: fptr(30), consumed: fptr(0), unknown: 2},
		{name: "week unknown counts", fields: `"targets":[{"metric":"sugar_g","kind":"cap","value":{"abs":210},"period":"week"}]`, metric: "sugar_g", period: "week", kind: "cap", status: "ok_incomplete", target: fptr(210), consumed: fptr(0), pace: fptr(101.1), unknown: 2},
		{name: "no energy", fields: `"targets":[{"metric":"kcal","kind":"range","value":{"of_energy":1}}]`, metric: "kcal", kind: "range", status: "on_pace", reason: "no_energy", consumed: fptr(353.5)},
		{name: "no weight", fields: `"targets":[{"metric":"protein_g","kind":"floor","value":{"per_kg":2}}]`, metric: "protein_g", kind: "floor", status: "on_pace", reason: "no_weight", consumed: fptr(32.1)},
		{name: "week no weight", fields: `"targets":[{"metric":"protein_g","kind":"floor","value":{"per_kg":2},"period":"week"}]`, metric: "protein_g", period: "week", kind: "floor", reason: "no_weight", consumed: fptr(64.2)},
		{name: "empty document"},
		{name: "conditional absent", fields: `"targets":[{"metric":"carbs_g","kind":"floor","value":{"abs":200},"when":{"workout_minutes_min":45}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			localCheck(t, h.logText("goals-today", "skyr and walnuts"))
			localCheck(t, h.post("/fuel/log", map[string]any{"client_id": "goals-yesterday", "text": "skyr and walnuts", "local_time": "2026-09-30T12:00:00+02:00"}))
			ctx := context.Background()
			if tc.weight {
				for i, kg := range []float64{70, 80, 99} {
					w, err := h.svc.local.db.UpsertWeight(ctx, sqlstore.Weight{ID: fmt.Sprint("w", i), RecordDate: "2026-10-01", Kg: kg, Source: "api", CreatedAt: h.clk.Now().Add(time.Duration(i) * time.Second)})
					if err != nil {
						t.Fatal(err)
					}
					if i == 2 {
						if err := h.svc.local.db.DeleteWeight(ctx, w.ID, h.clk.Now()); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if tc.minutes > 0 {
				for i := 0; i < 3; i++ {
					w, err := h.svc.local.db.UpsertWorkout(ctx, sqlstore.Workout{ID: fmt.Sprint("workout", i), RecordDate: "2026-10-01", Kcal: 250, Minutes: tc.minutes / 2, Source: "api", CreatedAt: h.clk.Now()})
					if err != nil {
						t.Fatal(err)
					}
					if i == 2 {
						if err := h.svc.local.db.DeleteWorkout(ctx, w.ID, h.clk.Now()); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			raw := `{"schema":"fuel.goals/1"`
			if tc.fields != "" {
				raw += "," + tc.fields
			}
			c7PutGoals(t, h, raw+"}", nil, 200)
			in := goalsSnapshotInput(t, h, "2026-10-01")
			s := computeSnapshot(in)
			goalsSnapshotJSON(t, s)
			wantDay := "rest"
			if tc.minutes > 0 {
				wantDay = "training"
			}
			if s.DayType != wantDay || !reflect.DeepEqual(s.Energy.Target, tc.energy) {
				t.Fatalf("day %s energy %s", s.DayType, num(s.Energy.Target))
			}
			if s.WeekBudgets == nil {
				t.Fatal("week budgets absent")
			}
			if tc.metric == "" {
				if len(s.Budgets) != 0 || len(s.WeekBudgets.Budgets) != 0 {
					t.Fatal("invented targets")
				}
			} else if tc.period == "week" {
				if len(s.Budgets) != 0 || len(s.WeekBudgets.Budgets) != 1 {
					t.Fatalf("day/week budgets: %+v %+v", s.Budgets, s.WeekBudgets)
				}
				b := s.WeekBudgets.Budgets[0]
				if b.Key != tc.metric || b.Kind != tc.kind || b.Status != tc.status || b.Unresolved != tc.reason || b.UnknownItems != tc.unknown || !reflect.DeepEqual(b.Target, tc.target) || b.Consumed != *tc.consumed || !reflect.DeepEqual(b.PaceNow, tc.pace) {
					t.Fatalf("week budget %+v target %s pace %s", b, num(b.Target), num(b.PaceNow))
				}
			} else {
				if len(s.Budgets) != 1 || len(s.WeekBudgets.Budgets) != 0 {
					t.Fatalf("day/week budgets: %+v %+v", s.Budgets, s.WeekBudgets)
				}
				b := s.Budgets[0]
				if b.Key != tc.metric || b.Kind != tc.kind || b.Status != tc.status || b.Unresolved != tc.reason || b.UnknownItems != tc.unknown || !reflect.DeepEqual(b.Target, tc.target) || b.Consumed != *tc.consumed || !reflect.DeepEqual(b.PaceTargetNow, tc.pace) {
					t.Fatalf("day budget %+v target %s pace %s", b, num(b.Target), num(b.PaceTargetNow))
				}
			}
			for _, m := range s.Macros {
				if m.Key != tc.metric || tc.period == "week" {
					if m.Target != nil || m.PaceTargetNow != nil || m.Status != "on_pace" {
						t.Fatalf("untargeted macro %+v", m)
					}
				}
			}
			v := in.weekView()
			data, _ := json.Marshal(v)
			var body map[string]any
			_ = json.Unmarshal(data, &body)
			for _, problem := range compat57Check(body, compat57Week) {
				t.Error(problem)
			}
		})
	}
}

func TestSnapshotGoalsItemValues(t *testing.T) {
	for _, metric := range []string{"sugar_g", "x_nuts"} {
		data := func(v any, extra map[string]any) map[string]any {
			d := map[string]any{}
			if metric == "sugar_g" {
				d[metric] = v
			} else {
				d["custom"] = map[string]any{metric: v}
			}
			for k, v := range extra {
				d[k] = v
			}
			return d
		}
		for _, tc := range []struct {
			name    string
			rows    []Value
			want    float64
			unknown int
		}{
			{"absent", []Value{row("a", map[string]any{"item": "old food"})}, 0, 1},
			{"null", []Value{row("a", data(nil, nil))}, 0, 1},
			{"zero", []Value{row("a", data(0, nil))}, 0, 0},
			{"known", []Value{row("a", data(10.25, nil))}, 10.25, 0},
			{"correction", []Value{row("a", data(10, nil)), row("bb", data(-2, map[string]any{"corrects": "a"}))}, 8, 0},
			{"unknown correction", []Value{row("a", data(10, nil)), row("bb", map[string]any{"corrects": "a"})}, 0, 1},
			{"unknown original", []Value{row("a", map[string]any{"item": "old food"}), row("bb", data(10, map[string]any{"corrects": "a"}))}, 0, 1},
			{"undo", []Value{row("a", map[string]any{"item": "old food"}), row("bb", map[string]any{"corrects": "a", "reason": "undo"})}, 0, 0},
			{"compensation", []Value{row("a", data(10, nil)), row("bb", map[string]any{"corrects": "a", "reason": "compensation"})}, 0, 0},
			{"revision base", []Value{row("a", map[string]any{"item": "old food"}), row("bb", map[string]any{"corrects": "a", "reason": "revise", "recalibrated": map[string]any{"to": data(15, nil)}}), row("ccc", data(-3, map[string]any{"corrects": "a"}))}, 12, 0},
			{"deduplicated", []Value{row("a", data(10, map[string]any{"op_id": "same"})), row("bb", data(10, map[string]any{"op_id": "same"}))}, 10, 0},
		} {
			t.Run(metric+"/"+tc.name, func(t *testing.T) {
				doc := goals.Doc{Metrics: []goals.Metric{{ID: "x_nuts"}}}
				sums, unknown := goalsIntake(doc, tc.rows)
				if sums[metric] != tc.want || unknown[metric] != tc.unknown {
					t.Fatalf("sum %g unknown %d, want %g/%d", sums[metric], unknown[metric], tc.want, tc.unknown)
				}
			})
		}
	}
}

func TestSnapshotGoalsOrderScoresAndTrends(t *testing.T) {
	for _, training := range []bool{false, true} {
		t.Run(fmt.Sprint(training), func(t *testing.T) {
			h := newConsumerHarness(t)
			for i, date := range []string{"2026-09-29", "2026-09-30", "2026-10-01"} {
				localCheck(t, h.post("/fuel/log", map[string]any{"client_id": fmt.Sprint("goals-order", i), "text": "skyr and walnuts", "local_time": date + "T12:00:00+02:00"}))
				if _, err := h.svc.local.db.UpsertWeight(context.Background(), sqlstore.Weight{ID: fmt.Sprint("weight", i), RecordDate: date, Kg: float64(78 + i), Source: "api", CreatedAt: h.clk.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			if training {
				if _, err := h.svc.local.db.UpsertWorkout(context.Background(), sqlstore.Workout{ID: "walk", RecordDate: "2026-10-01", Minutes: 1, Source: "api", CreatedAt: h.clk.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","metrics":[{"id":"x_nuts","label":"Nuts","unit":"g","describe":"Tree nuts"}],"targets":[
				{"metric":"protein_g","kind":"floor","value":{"abs":30}},
				{"metric":"fiber_g","kind":"cap","value":{"abs":1}},
				{"metric":"kcal","kind":"range","value":{"abs":400},"tolerance":0.2},
				{"metric":"x_nuts","kind":"cap","value":{"abs":0}},
				{"metric":"protein_g","kind":"floor","value":{"abs":100},"when":{"workout_minutes_min":1}},
				{"metric":"sugar_g","kind":"cap","value":{"abs":210},"period":"week"}
			]}`, nil, 200)
			in := goalsSnapshotInput(t, h, "2026-10-01")
			s := computeSnapshot(in)
			goalsSnapshotJSON(t, s)
			keys := []string{}
			for _, b := range s.Budgets {
				keys = append(keys, b.Key)
				if b.Key == "kcal" && (num(b.Low) != "320" || num(b.High) != "480" || b.Status != "ok") {
					t.Fatalf("range %+v", b)
				}
			}
			wantKeys, hits, streak := []string{"protein_g", "fiber_g", "kcal", "x_nuts"}, 2, 3
			if training {
				wantKeys, hits, streak = []string{"fiber_g", "kcal", "x_nuts", "protein_g"}, 1, 2
			}
			if !reflect.DeepEqual(keys, wantKeys) || s.DayScore != (DayScore{Hit: hits, Of: 3}) || s.BudgetScore != (DayScore{Hit: hits, Of: 4}) || s.Streaks != (Streaks{Protein: streak}) {
				t.Fatalf("order %v day %+v budget %+v streaks %+v", keys, s.DayScore, s.BudgetScore, s.Streaks)
			}
			if num(s.Weight.Avg7Kg) != "79" || len(s.Weight.Points) != 3 || num(s.Progress.Weight.Avg7Kg) != "79" || has(s.Missing, "weight") || has(s.Missing, "strava_stale") {
				t.Fatalf("weight %+v missing %v", s.Weight, s.Missing)
			}
			body := compat57HTTPResponse(t, h.get("/fuel/week"), 200, compat57Week)
			raw, _ := json.Marshal(body)
			var v WeekView
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatal(err)
			}
			if len(v.Week.Budgets) != 1 || v.Week.Budgets[0].Key != "sugar_g" || v.Week.Budgets[0].UnknownItems != 2 || v.Week.Budgets[0].Status != "ok_incomplete" || len(v.Last7.Budgets) != 1 {
				t.Fatalf("week %+v", v.Week.Budgets)
			}
			for _, cell := range v.Week.Budgets[0].Days {
				if cell.Target != nil {
					t.Fatal("invented a daily share of a week target")
				}
			}
		})
	}
}

func TestSnapshotGoalsPace(t *testing.T) {
	for _, tc := range []struct {
		name, date, at, fields string
		pace                   float64
	}{
		{"default window", "2026-10-01", "2026-10-01T10:00:00Z", "", 37},
		{"custom window", "2026-10-01", "2026-10-01T10:00:00Z", `,"eating_window":{"start":"08:00","end":"16:00"}`, 50},
		{"before start", "2026-10-01", "2026-10-01T05:00:00Z", `,"eating_window":{"start":"08:00","end":"16:00"}`, 0},
		{"after end", "2026-10-01", "2026-10-01T19:00:00Z", `,"eating_window":{"start":"08:00","end":"16:00"}`, 100},
		{"past date", "2026-09-30", "2026-10-01T10:00:00Z", `,"eating_window":{"start":"08:00","end":"16:00"}`, 100},
		{"document time zone", "2026-10-01", "2026-10-01T10:00:00Z", `,"tz":"UTC","eating_window":{"start":"08:00","end":"16:00"}`, 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			now, err := time.Parse(time.RFC3339, tc.at)
			if err != nil {
				t.Fatal(err)
			}
			h.clk.Set(now)
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":100}}]`+tc.fields+`}`, nil, 200)
			s := computeSnapshot(goalsSnapshotInput(t, h, tc.date))
			goalsSnapshotJSON(t, s)
			if num(s.Budgets[0].PaceTargetNow) != num(&tc.pace) || num(macro(s, "protein_g").PaceTargetNow) != num(&tc.pace) {
				t.Fatalf("pace %s want %g", num(s.Budgets[0].PaceTargetNow), tc.pace)
			}
		})
	}
}
