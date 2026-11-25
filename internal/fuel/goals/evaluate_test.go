package goals

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestValueForms(t *testing.T) {
	for _, tc := range []struct {
		name, metric string
		value        Value
		day, week    float64
	}{
		{"abs", "protein_g", Value{Abs: number(100)}, 100, 100},
		{"per_kg", "protein_g", Value{PerKg: number(2)}, 160, 1120},
		{"energy_frac", "fat_g", Value{EnergyFrac: number(0.09)}, 25, 175},
		{"per_1000kcal", "fiber_g", Value{Per1000Kcal: number(14)}, 35, 245},
		{"of_energy", "kcal", Value{OfEnergy: number(1.1)}, 2750, 19250},
	} {
		for _, p := range []string{"day", "week"} {
			t.Run(tc.name+"/"+p, func(t *testing.T) {
				d := targetDoc(tc.metric, tc.value)
				d.Targets[0].Period = p
				d.Profile = &Profile{WeightKg: number(80)}
				d.Energy = &Energy{Mode: "baseline_plus_workouts", BaselineKcal: number(2000)}
				in := Input{Date: "2026-11-25", WorkoutKcal: 500, Intake: map[string]float64{tc.metric: 12.345}, WeekIntake: map[string]float64{tc.metric: 67.891}}
				r := Evaluate(d, in)
				s := r.States[0]
				want, consumed := tc.day, 12.345
				if p == "week" {
					want, consumed = tc.week, 67.891
				}
				if *r.EnergyKcal != 2500 || s.Target == nil || *s.Target != want || s.Consumed != consumed || s.Unresolved != "" || s.Basis == "" || s.Label == "" || s.Unit == "" {
					t.Fatalf("result=%+v state=%+v", r, s)
				}
				if p == "week" && tc.name != "abs" && !strings.HasSuffix(s.Basis, " x 7 days") {
					t.Fatal(s.Basis)
				}
			})
		}
	}
}

func TestWeeklyRelativeTargetsUseDateInputs(t *testing.T) {
	for _, day := range []struct {
		date         string
		weight, kcal float64
	}{
		{"2026-11-23", 60, 0},
		{"2026-11-25", 70, 500},
		{"2026-11-29", 80, 1000},
	} {
		for _, tc := range []struct {
			name, metric string
			value        Value
			want         float64
		}{
			{"absolute", "protein_g", Value{Abs: number(100)}, 100},
			{"per_kg", "protein_g", Value{PerKg: number(2)}, 2 * day.weight * 7},
			{"energy_frac", "fat_g", Value{EnergyFrac: number(0.09)}, (2000 + day.kcal) / 100 * 7},
			{"per_1000kcal", "fiber_g", Value{Per1000Kcal: number(14)}, 14 * (2000 + day.kcal) / 1000 * 7},
			{"of_energy", "kcal", Value{OfEnergy: number(1)}, (2000 + day.kcal) * 7},
		} {
			t.Run(tc.name+"/"+day.date, func(t *testing.T) {
				d := targetDoc(tc.metric, tc.value)
				d.Targets[0].Period = "week"
				d.Profile = &Profile{WeightKg: number(50)}
				d.Energy = &Energy{Mode: "baseline_plus_workouts", BaselineKcal: number(2000)}
				s := Evaluate(d, Input{Date: day.date, WeightKg: number(day.weight), WorkoutKcal: day.kcal}).States[0]
				if s.Target == nil || *s.Target != tc.want || s.Period != "week" {
					t.Fatalf("state=%+v want=%g", s, tc.want)
				}
			})
		}
	}
}

func TestWeeklyRelativeStatusesAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		consumed float64
		status   string
	}{
		{"floor", 100, "under"}, {"floor", 699.9, "under"}, {"floor", 700, "ok"}, {"floor", 700.1, "ok"},
		{"cap", 100, "ok"}, {"cap", 699.9, "ok"}, {"cap", 700, "ok"}, {"cap", 700.1, "over"},
		{"range", 100, "under"}, {"range", 629.9, "under"}, {"range", 630, "ok"}, {"range", 770, "ok"}, {"range", 770.1, "over"},
	} {
		for _, date := range []string{"2026-11-23", "2026-11-25", "2026-11-29"} {
			for _, unknown := range []int{0, 1, 3} {
				t.Run(tc.kind+"/"+date, func(t *testing.T) {
					d := targetDoc("protein_g", Value{PerKg: number(2)})
					d.Profile = &Profile{WeightKg: number(50)}
					d.Targets[0].Kind, d.Targets[0].Period = tc.kind, "week"
					s := Evaluate(d, Input{
						Date:       date,
						Intake:     map[string]float64{"protein_g": 9999},
						WeekIntake: map[string]float64{"protein_g": tc.consumed},
						Unknown:    map[string]int{"protein_g": unknown, "fat_g": 99},
					}).States[0]
					want := tc.status
					if unknown > 0 && tc.kind != "floor" && want == "ok" {
						want = "ok_incomplete"
					}
					if s.Target == nil || *s.Target != 700 || s.Consumed != tc.consumed || s.UnknownItems != unknown || s.Status != want {
						t.Fatalf("state=%+v unknown=%d want=%s", s, unknown, want)
					}
					if tc.kind == "range" && (s.Low == nil || *s.Low != 630 || s.High == nil || *s.High != 770) {
						t.Fatalf("range limits: %+v", s)
					}
				})
			}
		}
	}
}

func TestEnergyAndMass(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want *float64
	}{{"", nil}, {"fixed", number(2000)}, {"baseline_plus_workouts", number(2500)}} {
		t.Run(tc.mode, func(t *testing.T) {
			d := simple()
			if tc.mode != "" {
				d.Energy = &Energy{Mode: tc.mode, BaselineKcal: number(2000)}
			}
			r := Evaluate(d, Input{WorkoutKcal: 500})
			if !reflect.DeepEqual(r.EnergyKcal, tc.want) {
				t.Fatal(r)
			}
		})
	}
	for _, tc := range []struct {
		name                       string
		reference, newest, profile *float64
		want                       *float64
	}{
		{"reference", number(80), number(70), number(60), number(160)},
		{"newest", nil, number(70), number(60), number(140)},
		{"profile", nil, nil, number(60), number(120)},
		{"no_profile", nil, number(70), nil, number(140)},
		{"absent", nil, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := targetDoc("protein_g", Value{PerKg: number(2)})
			if tc.reference != nil || tc.profile != nil {
				d.Profile = &Profile{ReferenceWeightKg: tc.reference, WeightKg: tc.profile}
			}
			s := Evaluate(d, Input{WeightKg: tc.newest}).States[0]
			if !reflect.DeepEqual(s.Target, tc.want) {
				t.Fatalf("%+v", s)
			}
		})
	}
}

func TestThresholdSelection(t *testing.T) {
	d := targetDoc("carbs_g", Value{Abs: number(300)})
	d.Targets = []Target{
		{Metric: "carbs_g", Kind: "floor", Value: Value{Abs: number(600)}, When: &When{90}},
		{Metric: "protein_g", Kind: "floor", Value: Value{Abs: number(100)}},
		{Metric: "carbs_g", Kind: "floor", Value: Value{Abs: number(300)}},
		{Metric: "carbs_g", Kind: "floor", Value: Value{Abs: number(500)}, When: &When{45}},
		{Metric: "carbs_g", Kind: "cap", Value: Value{Abs: number(3000)}, Period: "week"},
	}
	for _, tc := range []struct {
		minutes float64
		want    float64
		metrics []string
	}{{0, 300, []string{"protein_g", "carbs_g", "carbs_g"}}, {44.99, 300, []string{"protein_g", "carbs_g", "carbs_g"}}, {45, 500, []string{"protein_g", "carbs_g", "carbs_g"}}, {89.99, 500, []string{"protein_g", "carbs_g", "carbs_g"}}, {90, 600, []string{"carbs_g", "protein_g", "carbs_g"}}, {600, 600, []string{"carbs_g", "protein_g", "carbs_g"}}} {
		t.Run("threshold", func(t *testing.T) {
			r := Evaluate(d, Input{WorkoutMinutes: tc.minutes})
			var metrics []string
			var got float64
			for _, s := range r.States {
				metrics = append(metrics, s.Metric)
				if s.Metric == "carbs_g" && s.Period == "day" {
					got = *s.Target
				}
			}
			if !reflect.DeepEqual(metrics, tc.metrics) || got != tc.want {
				t.Fatalf("minutes=%g metrics=%v target=%g", tc.minutes, metrics, got)
			}
		})
	}
	for _, minutes := range []float64{0, 44.99, 45} {
		t.Run("no_fallback", func(t *testing.T) {
			d := targetDoc("carbs_g", Value{Abs: number(300)})
			d.Targets[0].When = &When{45}
			r := Evaluate(d, Input{WorkoutMinutes: minutes})
			want := 0
			if minutes >= 45 {
				want = 1
			}
			if len(r.States) != want {
				t.Fatal(r)
			}
		})
	}
}

func TestUnresolved(t *testing.T) {
	for _, tc := range []struct {
		name, metric, reason string
		value                Value
	}{{"mass", "protein_g", "no_weight", Value{PerKg: number(0)}}, {"fraction", "fat_g", "no_energy", Value{EnergyFrac: number(0)}}, {"density", "fiber_g", "no_energy", Value{Per1000Kcal: number(0)}}, {"energy", "kcal", "no_energy", Value{OfEnergy: number(1)}}} {
		for _, p := range []string{"day", "week"} {
			t.Run(tc.name+"/"+p, func(t *testing.T) {
				d := targetDoc(tc.metric, tc.value)
				d.Targets[0].Period = p
				d.Targets[0].Kind = "range"
				s := Evaluate(d, Input{Unknown: map[string]int{tc.metric: 2}}).States[0]
				if s.Unresolved != tc.reason || s.Target != nil || s.Low != nil || s.High != nil || s.Status != "" || s.UnknownItems != 2 {
					t.Fatalf("%+v", s)
				}
				raw, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"target", "low", "high", "status"} {
					if _, ok := fields[key]; ok {
						t.Fatalf("unresolved includes %s: %s", key, raw)
					}
				}
			})
		}
	}
}

func TestStatusesAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		consumed float64
		status   string
	}{
		{"floor", 99.9, "under"}, {"floor", 100, "ok"}, {"floor", 100.1, "ok"},
		{"cap", 99.9, "ok"}, {"cap", 100, "ok"}, {"cap", 100.1, "over"},
		{"range", 89.9, "under"}, {"range", 90, "ok"}, {"range", 100, "ok"}, {"range", 110, "ok"}, {"range", 110.1, "over"},
	} {
		for _, p := range []string{"day", "week"} {
			for _, unknown := range []int{0, 1, 3} {
				t.Run(tc.kind+"/"+p, func(t *testing.T) {
					d := targetDoc("protein_g", Value{Abs: number(100)})
					d.Targets[0].Kind = tc.kind
					d.Targets[0].Period = p
					in := Input{Intake: map[string]float64{"protein_g": tc.consumed}, WeekIntake: map[string]float64{"protein_g": tc.consumed}, Unknown: map[string]int{"protein_g": unknown, "unknown_metric": 99}}
					s := Evaluate(d, in).States[0]
					want := tc.status
					if unknown > 0 && tc.kind != "floor" && want == "ok" {
						want = "ok_incomplete"
					}
					if s.Status != want || s.UnknownItems != unknown || s.Consumed != tc.consumed {
						t.Fatalf("%+v want=%s", s, want)
					}
					if tc.kind != "range" && (s.Low != nil || s.High != nil) {
						t.Fatal("non-range has limits")
					}
				})
			}
		}
	}
	for _, tol := range []float64{0, 0.5} {
		t.Run("tolerance", func(t *testing.T) {
			d := targetDoc("protein_g", Value{Abs: number(100)})
			d.Targets[0].Kind = "range"
			d.Targets[0].Tolerance = number(tol)
			s := Evaluate(d, Input{}).States[0]
			if *s.Low != 100*(1-tol) || *s.High != 100*(1+tol) {
				t.Fatal(s)
			}
		})
	}
	t.Run("missing_intake", func(t *testing.T) {
		d := targetDoc("protein_g", Value{Abs: number(0)})
		s := Evaluate(d, Input{}).States[0]
		if s.Status != "ok" || s.Consumed != 0 || s.UnknownItems != 0 {
			t.Fatal(s)
		}
	})
	t.Run("custom_unknown", func(t *testing.T) {
		d := targetDoc("x_nuts", Value{Abs: number(10)})
		d.Metrics = []Metric{{ID: "x_nuts", Label: "My nuts", Unit: "g", Describe: "Nuts"}}
		d.Targets[0].Kind = "cap"
		s := Evaluate(d, Input{Unknown: map[string]int{"x_nuts": 4}}).States[0]
		if s.Label != "My nuts" || s.Unit != "g" || s.Status != "ok_incomplete" {
			t.Fatal(s)
		}
	})
}

func TestRounding(t *testing.T) {
	for _, tc := range []struct {
		unit     string
		in, want float64
	}{{"g", 1.25, 1.3}, {"g", -1.25, -1.3}, {"g", 1.24, 1.2}, {"kcal", 1.5, 2}, {"ml", 1.5, 2}, {"mg", 1.5, 2}, {"kcal", -1.5, -2}, {"ml", -1.5, -2}, {"mg", -1.5, -2}, {"count", 1.25, 1.25}, {"servings", 1.25, 1.25}} {
		t.Run(tc.unit, func(t *testing.T) {
			if got := roundMetric(tc.in, tc.unit); got != tc.want {
				t.Fatalf("%g -> %g, want %g", tc.in, got, tc.want)
			}
		})
	}
	for _, p := range []string{"day", "week"} {
		t.Run("round_once/"+p, func(t *testing.T) {
			d := targetDoc("protein_g", Value{PerKg: number(0.025)})
			d.Profile = &Profile{WeightKg: number(50)}
			d.Targets[0].Period = p
			d.Targets[0].Kind = "range"
			d.Targets[0].Tolerance = number(0.5)
			s := Evaluate(d, Input{Intake: map[string]float64{"protein_g": 0.6}}).States[0]
			want, lo, hi := 1.3, 0.6, 1.9
			if p == "week" {
				want, lo, hi = 8.8, 4.4, 13.1
			}
			if *s.Target != want || *s.Low != lo || *s.High != hi {
				t.Fatalf("target=%g low=%g high=%g", *s.Target, *s.Low, *s.High)
			}
			if p == "day" && s.Status != "ok" {
				t.Fatal("status did not compare rounded bounds")
			}
		})
	}
}

func TestFixedMetricTable(t *testing.T) {
	want := map[string]FixedMetric{
		"kcal": {"kcal", "Energy", "kcal", 0}, "protein_g": {"protein_g", "Protein", "g", 4}, "carbs_g": {"carbs_g", "Carbohydrate", "g", 4}, "net_carbs_g": {"net_carbs_g", "Net carbohydrate", "g", 4}, "fat_g": {"fat_g", "Fat", "g", 9}, "sat_fat_g": {"sat_fat_g", "Saturated fat", "g", 9}, "fiber_g": {"fiber_g", "Fibre", "g", 0}, "sugar_g": {"sugar_g", "Sugar", "g", 4}, "water_ml": {"water_ml", "Water", "ml", 0}, "caffeine_mg": {"caffeine_mg", "Caffeine", "mg", 0}, "alcohol_g": {"alcohol_g", "Alcohol", "g", 7},
	}
	if len(FixedMetrics()) != len(want) {
		t.Fatal("wrong metric count")
	}
	for _, m := range FixedMetrics() {
		t.Run(m.ID, func(t *testing.T) {
			if m != want[m.ID] {
				t.Fatal(m)
			}
			if m.EnergyFactor > 0 {
				d := targetDoc(m.ID, Value{EnergyFrac: number(0.1)})
				d.Energy = &Energy{Mode: "fixed", BaselineKcal: number(2000)}
				s := Evaluate(d, Input{}).States[0]
				if math.Abs(*s.Target-math.Round(200/m.EnergyFactor*10)/10) > 1e-9 {
					t.Fatal(s)
				}
			}
		})
	}
	copy := FixedMetrics()
	copy[0].Label = "changed"
	if FixedMetrics()[0].Label == "changed" {
		t.Fatal("table is mutable")
	}
}

func TestEvaluationDoesNotMutateInputs(t *testing.T) {
	for _, minutes := range []float64{0, 45, 90} {
		t.Run("immutable", func(t *testing.T) {
			doc := Example()
			in := Input{Date: "2026-11-25", WeightKg: number(75), WorkoutMinutes: minutes,
				Intake:     map[string]float64{"protein_g": 123.456},
				WeekIntake: map[string]float64{"alcohol_g": 12.345}, Unknown: map[string]int{"sat_fat_g": 2}}
			before, err := json.Marshal(struct {
				Doc   Doc
				Input Input
			}{doc, in})
			if err != nil {
				t.Fatal(err)
			}
			first := Evaluate(doc, in)
			second := Evaluate(doc, in)
			if !reflect.DeepEqual(first, second) {
				t.Fatal("evaluation is not deterministic")
			}
			*first.EnergyKcal = 0
			*first.States[0].Target = 0
			after, err := json.Marshal(struct {
				Doc   Doc
				Input Input
			}{doc, in})
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatal("evaluation mutated its inputs")
			}
		})
	}
}
