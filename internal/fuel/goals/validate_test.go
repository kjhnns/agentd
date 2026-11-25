package goals

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func simple() Doc { return Doc{Schema: Schema} }
func targetDoc(metric string, value Value) Doc {
	d := simple()
	d.Targets = []Target{{Metric: metric, Kind: "floor", Value: value}}
	return d
}

func TestExample(t *testing.T) {
	d := Example()
	if errors, warnings := Validate(d); len(errors) != 0 || len(warnings) != 0 {
		t.Fatalf("errors=%v warnings=%v", errors, warnings)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if errors, _ := Validate(got); len(errors) != 0 {
		t.Fatal(errors)
	}
	*d.Profile.WeightKg = 99
	if *Example().Profile.WeightKg != 78 {
		t.Fatal("Example shares pointers")
	}
}

func TestRules(t *testing.T) {
	tests := []struct {
		name      string
		good, bad string
	}{
		{"schema", `{"schema":"fuel.goals/1"}`, `{"schema":"fuel.goals/2"}`},
		{"required_schema", `{"schema":"fuel.goals/1"}`, `{}`},
		{"timezone", `{"tz":"Europe/Zurich"}`, `{"tz":"Not/AZone"}`},
		{"timezone_local", `{"tz":"UTC"}`, `{"tz":"Local"}`},
		{"timezone_empty", `{}`, `{"tz":""}`},
		{"window_start", `{"eating_window":{"start":"00:00","end":"23:59"}}`, `{"eating_window":{"start":"24:00","end":"23:59"}}`},
		{"window_end", `{"eating_window":{"start":"00:00","end":"23:59"}}`, `{"eating_window":{"start":"00:00","end":"23:60"}}`},
		{"window_shape", `{"eating_window":{"start":"07:00","end":"20:30"}}`, `{"eating_window":{"start":"7:00","end":"20:30"}}`},
		{"window_equal", `{"eating_window":{"start":"07:00","end":"07:01"}}`, `{"eating_window":{"start":"07:00","end":"07:00"}}`},
		{"window_reverse", `{"eating_window":{"start":"07:00","end":"20:30"}}`, `{"eating_window":{"start":"20:30","end":"07:00"}}`},
		{"window_missing", `{"eating_window":{"start":"07:00","end":"20:30"}}`, `{"eating_window":{"end":"20:30"}}`},
		{"sex", `{"profile":{"sex":"other"}}`, `{"profile":{"sex":"unknown"}}`},
		{"sex_empty", `{"profile":{}}`, `{"profile":{"sex":""}}`},
		{"energy_mode", `{"energy":{"mode":"fixed","baseline_kcal":2000}}`, `{"energy":{"mode":"other","baseline_kcal":2000}}`},
		{"energy_mode_required", `{"energy":{"mode":"baseline_plus_workouts","baseline_kcal":2000}}`, `{"energy":{"baseline_kcal":2000}}`},
		{"energy_baseline_required", `{"energy":{"mode":"fixed","baseline_kcal":2000}}`, `{"energy":{"mode":"fixed"}}`},
		{"metric_id", `{"metrics":[{"id":"x_a0_","label":"A","unit":"g","describe":"A"}]}`, `{"metrics":[{"id":"a","label":"A","unit":"g","describe":"A"}]}`},
		{"metric_id_suffix", `{"metrics":[{"id":"x_a","label":"A","unit":"g","describe":"A"}]}`, `{"metrics":[{"id":"x_","label":"A","unit":"g","describe":"A"}]}`},
		{"metric_id_case", `{"metrics":[{"id":"x_a","label":"A","unit":"g","describe":"A"}]}`, `{"metrics":[{"id":"x_A","label":"A","unit":"g","describe":"A"}]}`},
		{"metric_id_punctuation", `{"metrics":[{"id":"x_a","label":"A","unit":"g","describe":"A"}]}`, `{"metrics":[{"id":"x_a-b","label":"A","unit":"g","describe":"A"}]}`},
		{"metric_unit", `{"metrics":[{"id":"x_a","label":"A","unit":"servings","describe":"A"}]}`, `{"metrics":[{"id":"x_a","label":"A","unit":"kg","describe":"A"}]}`},
		{"target_metric", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0}}]}`, `{"targets":[{"metric":"x_missing","kind":"floor","value":{"abs":0}}]}`},
		{"target_kind", `{"targets":[{"metric":"protein_g","kind":"cap","value":{"abs":0}}]}`, `{"targets":[{"metric":"protein_g","kind":"pace","value":{"abs":0}}]}`},
		{"target_period", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0},"period":"week"}]}`, `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0},"period":"month"}]}`},
		{"target_period_empty", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0}}]}`, `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0},"period":""}]}`},
		{"tolerance_kind", `{"targets":[{"metric":"protein_g","kind":"range","value":{"abs":0},"tolerance":0}]}`, `{"targets":[{"metric":"protein_g","kind":"cap","value":{"abs":0},"tolerance":0}]}`},
		{"when_period", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0},"when":{"workout_minutes_min":1}}]}`, `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0},"when":{"workout_minutes_min":1},"period":"week"}]}`},
		{"when_required", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0},"when":{"workout_minutes_min":1}}]}`, `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0},"when":{}}]}`},
		{"value_one", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0}}]}`, `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0,"per_kg":0}}]}`},
		{"value_required", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0}}]}`, `{"targets":[{"metric":"protein_g","kind":"floor"}]}`},
		{"value_empty", `{"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":0}}]}`, `{"targets":[{"metric":"protein_g","kind":"floor","value":{}}]}`},
		{"of_energy_metric", `{"targets":[{"metric":"kcal","kind":"range","value":{"of_energy":1}}]}`, `{"targets":[{"metric":"protein_g","kind":"range","value":{"of_energy":1}}]}`},
		{"energy_frac_metric", `{"targets":[{"metric":"fat_g","kind":"cap","value":{"energy_frac":0.1}}]}`, `{"targets":[{"metric":"fiber_g","kind":"cap","value":{"energy_frac":0.1}}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, tc := range []struct {
				raw   string
				valid bool
			}{{tt.good, true}, {tt.bad, false}} {
				raw := tc.raw
				if tt.name != "schema" && tt.name != "required_schema" {
					raw = `{"schema":"fuel.goals/1",` + strings.TrimPrefix(raw, "{")
					raw = strings.Replace(raw, ",}", "}", 1)
				}
				d, err := Decode([]byte(raw))
				var issues []Issue
				if err == nil {
					issues, _ = Validate(d)
				}
				if valid := err == nil && len(issues) == 0; valid != tc.valid {
					t.Fatalf("%s: decode=%v issues=%v", raw, err, issues)
				}
			}
		})
	}
}

func TestNumericBounds(t *testing.T) {
	tests := []struct {
		name      string
		low, high float64
		set       func(*Doc, float64)
	}{
		{"weight", 30, 300, func(d *Doc, v float64) { d.Profile = &Profile{WeightKg: number(v)} }},
		{"reference_weight", 30, 300, func(d *Doc, v float64) { d.Profile = &Profile{ReferenceWeightKg: number(v)} }},
		{"height", 100, 250, func(d *Doc, v float64) { d.Profile = &Profile{HeightCm: number(v)} }},
		{"baseline", 800, 6000, func(d *Doc, v float64) { d.Energy = &Energy{Mode: "fixed", BaselineKcal: number(v)} }},
		{"per_kg", 0, 10, func(d *Doc, v float64) { *d = targetDoc("protein_g", Value{PerKg: number(v)}) }},
		{"energy_frac", 0, 1, func(d *Doc, v float64) { *d = targetDoc("protein_g", Value{EnergyFrac: number(v)}) }},
		{"per_1000kcal", 0, 200, func(d *Doc, v float64) { *d = targetDoc("protein_g", Value{Per1000Kcal: number(v)}) }},
		{"of_energy", 0.3, 2, func(d *Doc, v float64) { *d = targetDoc("kcal", Value{OfEnergy: number(v)}) }},
		{"tolerance", 0, 0.5, func(d *Doc, v float64) {
			*d = targetDoc("protein_g", Value{Abs: number(10)})
			d.Targets[0].Kind = "range"
			d.Targets[0].Tolerance = number(v)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, tc := range []struct {
				v     float64
				valid bool
			}{{tt.low, true}, {tt.high, true}, {tt.low - 0.001, false}, {tt.high + 0.001, false}, {math.NaN(), false}, {math.Inf(1), false}, {math.Inf(-1), false}} {
				d := simple()
				tt.set(&d, tc.v)
				errors, _ := Validate(d)
				if (len(errors) == 0) != tc.valid {
					t.Fatalf("value=%v errors=%v", tc.v, errors)
				}
			}
		})
	}
	for _, tc := range []struct {
		year  int
		valid bool
	}{{1900, true}, {time.Now().UTC().Year(), true}, {1899, false}, {time.Now().UTC().Year() + 1, false}} {
		t.Run(fmt.Sprint("birth_year_", tc.year), func(t *testing.T) {
			d := simple()
			d.Profile = &Profile{BirthYear: &tc.year}
			errors, _ := Validate(d)
			if (len(errors) == 0) != tc.valid {
				t.Fatal(errors)
			}
		})
	}
	for _, tc := range []struct {
		n     int
		valid bool
	}{{1, true}, {600, true}, {0, false}, {601, false}} {
		t.Run(fmt.Sprint("minutes_", tc.n), func(t *testing.T) {
			d := targetDoc("protein_g", Value{Abs: number(0)})
			d.Targets[0].When = &When{tc.n}
			errors, _ := Validate(d)
			if (len(errors) == 0) != tc.valid {
				t.Fatal(errors)
			}
		})
	}
}

func TestAbsoluteBoundsAndFactors(t *testing.T) {
	maxima := map[string]float64{"kcal": 8000, "g": 1000, "ml": 10000, "mg": 1500, "count": 1000, "servings": 1000}
	for _, m := range FixedMetrics() {
		for _, p := range []string{"day", "week"} {
			t.Run(m.ID+"/"+p, func(t *testing.T) {
				max := maxima[m.Unit]
				if p == "week" {
					max *= 7
				}
				for _, tc := range []struct {
					v     float64
					valid bool
				}{{0, true}, {max, true}, {-0.001, false}, {max + 0.001, false}, {math.NaN(), false}, {math.Inf(1), false}} {
					d := targetDoc(m.ID, Value{Abs: number(tc.v)})
					d.Targets[0].Period = p
					errors, _ := Validate(d)
					if (len(errors) == 0) != tc.valid {
						t.Fatalf("%v: %v", tc.v, errors)
					}
				}
			})
		}
		t.Run(m.ID+"/factor", func(t *testing.T) {
			d := targetDoc(m.ID, Value{EnergyFrac: number(0.1)})
			errors, _ := Validate(d)
			if (len(errors) == 0) != (m.EnergyFactor > 0) {
				t.Fatal(errors)
			}
		})
	}
	for _, unit := range []string{"g", "mg", "ml", "count", "servings"} {
		for _, p := range []string{"day", "week"} {
			t.Run("custom/"+unit+"/"+p, func(t *testing.T) {
				max := maxima[unit]
				if p == "week" {
					max *= 7
				}
				for _, v := range []float64{0, max, max + 0.001, -0.001} {
					d := targetDoc("x_a", Value{Abs: number(v)})
					d.Targets[0].Period = p
					d.Metrics = []Metric{{ID: "x_a", Label: "A", Unit: unit, Describe: "A"}}
					errors, _ := Validate(d)
					if (len(errors) == 0) != (v >= 0 && v <= max) {
						t.Fatal(errors)
					}
				}
				d := targetDoc("x_a", Value{EnergyFrac: number(0.1)})
				d.Metrics = []Metric{{ID: "x_a", Label: "A", Unit: unit, Describe: "A"}}
				errors, _ := Validate(d)
				if len(errors) == 0 {
					t.Fatal("custom energy_frac accepted")
				}
			})
		}
	}
}

func TestLengthsAndCounts(t *testing.T) {
	for _, tt := range []struct {
		name     string
		min, max int
		set      func(*Doc, string)
	}{
		{"id", 1, 24, func(d *Doc, s string) { d.Metrics[0].ID = "x_" + s }},
		{"label", 1, 24, func(d *Doc, s string) { d.Metrics[0].Label = s }},
		{"describe", 1, 200, func(d *Doc, s string) { d.Metrics[0].Describe = s }},
		{"notes", 0, 500, func(d *Doc, s string) { d.Notes = s }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, n := range []int{0, tt.min, tt.max, tt.max + 1} {
				d := simple()
				d.Metrics = []Metric{{ID: "x_a", Label: "A", Unit: "g", Describe: "A"}}
				char := "ä"
				if tt.name == "id" {
					char = "a"
				}
				tt.set(&d, strings.Repeat(char, n))
				errors, _ := Validate(d)
				if (len(errors) == 0) != (n >= tt.min && n <= tt.max) {
					t.Fatalf("n=%d: %v", n, errors)
				}
			}
		})
	}
	for _, tt := range []struct {
		name string
		max  int
	}{{"metrics", 8}, {"targets", 24}} {
		t.Run(tt.name, func(t *testing.T) {
			for _, n := range []int{0, tt.max, tt.max + 1} {
				d := simple()
				for i := 0; i < n; i++ {
					if tt.name == "metrics" {
						d.Metrics = append(d.Metrics, Metric{ID: fmt.Sprintf("x_%d", i), Label: "A", Unit: "g", Describe: "A"})
					} else {
						d.Targets = append(d.Targets, Target{Metric: "protein_g", Kind: "floor", Value: Value{Abs: number(1)}, When: &When{i + 1}})
					}
				}
				errors, _ := Validate(d)
				if (len(errors) == 0) != (n <= tt.max) {
					t.Fatal(errors)
				}
			}
		})
	}
}

func TestDuplicates(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*Doc)
		valid  bool
	}{
		{"metrics", func(d *Doc) {
			d.Metrics = []Metric{{ID: "x_a", Label: "A", Unit: "g", Describe: "A"}, {ID: "x_a", Label: "B", Unit: "g", Describe: "B"}}
		}, false},
		{"metrics_distinct", func(d *Doc) {
			d.Metrics = []Metric{{ID: "x_a", Label: "A", Unit: "g", Describe: "A"}, {ID: "x_b", Label: "A", Unit: "g", Describe: "A"}}
		}, true},
		{"unconditional", func(d *Doc) { d.Targets = append(d.Targets, d.Targets[0]) }, false},
		{"default_day", func(d *Doc) { d.Targets = append(d.Targets, d.Targets[0]); d.Targets[1].Period = "day" }, false},
		{"same_threshold", func(d *Doc) { d.Targets[0].When = &When{45}; d.Targets = append(d.Targets, d.Targets[0]) }, false},
		{"different_threshold", func(d *Doc) {
			d.Targets[0].When = &When{45}
			d.Targets = append(d.Targets, d.Targets[0])
			d.Targets[1].When = &When{90}
		}, true},
		{"different_period", func(d *Doc) { d.Targets = append(d.Targets, d.Targets[0]); d.Targets[1].Period = "week" }, true},
		{"different_metric", func(d *Doc) { d.Targets = append(d.Targets, d.Targets[0]); d.Targets[1].Metric = "fat_g" }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := targetDoc("protein_g", Value{Abs: number(100)})
			tt.mutate(&d)
			errors, _ := Validate(d)
			if (len(errors) == 0) != tt.valid {
				t.Fatal(errors)
			}
		})
	}
}

func TestStrictDecode(t *testing.T) {
	for _, raw := range []string{
		`{"schema":"fuel.goals/1","extra":1}`,
		`{"schema":"fuel.goals/1","profile":{"extra":1}}`,
		`{"schema":"fuel.goals/1","energy":{"extra":1}}`,
		`{"schema":"fuel.goals/1","eating_window":{"extra":1}}`,
		`{"schema":"fuel.goals/1","metrics":[{"extra":1}]}`,
		`{"schema":"fuel.goals/1","targets":[{"extra":1}]}`,
		`{"schema":"fuel.goals/1","targets":[{"value":{"extra":1}}]}`,
		`{"schema":"fuel.goals/1","targets":[{"when":{"extra":1}}]}`,
		`{"schema":"fuel.goals/1","Schema":"fuel.goals/1"}`,
		`{"schema":"fuel.goals/1","schema":"fuel.goals/1"}`,
		`{"schema":"fuel.goals/1","profile":{"sex":"male","sex":"female"}}`,
		`{"schema":"fuel.goals/1","profile":{"Weight_Kg":80}}`,
		`{"schema":"fuel.goals/1","profile":{"birth_year":2000.5}}`,
		`{"schema":"fuel.goals/1","targets":[{"when":{"workout_minutes_min":1.5}}]}`,
		`{"schema":"fuel.goals/1","targets":[{"value":{"abs":"1"}}]}`,
		`{"schema":"fuel.goals/1","targets":[{"value":{"abs":1e999}}]}`,
		`{"schema":"fuel.goals/1","profile":[]}`,
		`{"schema":"fuel.goals/1","metrics":{}}`,
		`{"schema":"fuel.goals/1","notes":{}}`,
		`{"schema":"fuel.goals/1","notes":5}`,
		`{"schema":"fuel.goals/1","notes":null}`,
		`{"schema":"fuel.goals/1","energy":null}`,
		`{"schema":"fuel.goals/1","targets":[{"value":{"abs":null}}]}`,
		`{"schema":"fuel.goals/1"} {}`, `{"schema":"fuel.goals/1"} trailing`,
		`null`, `[]`, `{`, `{"schema":`,
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := Decode([]byte(raw)); err == nil {
				t.Fatal("accepted invalid JSON")
			}
			var d Doc
			if err := json.Unmarshal([]byte(raw), &d); err == nil {
				t.Fatal("json.Unmarshal bypassed strict decoding")
			}
		})
	}
	for _, raw := range []string{`{"schema":"fuel.goals/1"}`, `{"schema":"fuel.goals/1","profile":{},"metrics":[],"targets":[]}`} {
		t.Run("valid/"+raw, func(t *testing.T) {
			if _, err := Decode([]byte(raw)); err != nil {
				t.Fatal(err)
			}
		})
	}
}
