package goals

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func conversionExample(t *testing.T) []byte {
	t.Helper()
	// The fixture copies the permitted fueld-e2e fuel-targets.json example.
	raw, err := os.ReadFile("testdata/targets_v2.json")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestFromTargetsV2Example(t *testing.T) {
	d, notes, err := FromTargetsV2(conversionExample(t))
	if err != nil {
		t.Fatal(err)
	}
	if errors, _ := Validate(d); len(errors) != 0 {
		t.Fatal(errors)
	}
	wantNotes := []string{
		"clinician", "eating_window", "energy.calibration", "energy.deficit_kcal",
		"energy.energy_density_kcal_per_kg", "energy.maintenance", "energy.run_cost_kcal_per_kg_km",
		"info_url", "kcal.training", "levers.avg_min_covered_days", "levers.coffee_default_brew_method",
		"levers.estimator", "net_carbs_g", "strength", "strength_per_week", "weight_band_kg",
	}
	for i := range wantNotes {
		wantNotes[i] += ": not represented in goals"
	}
	sort.Strings(wantNotes)
	if !reflect.DeepEqual(notes, wantNotes) {
		t.Fatalf("notes=%q want=%q", notes, wantNotes)
	}
	if d.Schema != Schema || d.TZ != "Europe/Zurich" || d.EatingWindow != nil || *d.Profile.ReferenceWeightKg != 80 || d.Energy.Mode != "baseline_plus_workouts" || *d.Energy.BaselineKcal != 2600 || len(d.Metrics) != 4 {
		t.Fatalf("doc=%+v", d)
	}
	for _, tc := range []struct {
		minutes float64
		carbs   float64
	}{{0, 240}, {45, 400}, {90, 480}} {
		t.Run("converted_day", func(t *testing.T) {
			r := Evaluate(d, Input{WorkoutMinutes: tc.minutes, WorkoutKcal: 400})
			want := map[string]float64{"protein_g": 160, "fiber_g": 35, "caffeine_mg": 400, "alcohol_g": 30, "sat_fat_g": 23.3, "kcal": 3000, "carbs_g": tc.carbs, "x_psyllium_g": 10, "x_beta_glucan_g": 3.5, "x_nuts_g": 30, "x_pulses_g": 130}
			if len(r.States) != len(want) {
				t.Fatal(r)
			}
			for _, s := range r.States {
				v, ok := want[s.Metric]
				if !ok || s.Target == nil || *s.Target != v {
					t.Fatalf("%+v expected %g", s, v)
				}
				if s.Metric == "alcohol_g" && s.Period != "week" {
					t.Fatal(s)
				}
			}
		})
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d, roundTrip) {
		t.Fatalf("round trip changed doc: %s", raw)
	}
	if errors, _ := Validate(roundTrip); len(errors) > 0 {
		t.Fatal(errors)
	}
	if !reflect.DeepEqual(Evaluate(d, Input{}), Evaluate(roundTrip, Input{})) {
		t.Fatal("round trip changed evaluation")
	}
}

func TestConversionUnknownKeys(t *testing.T) {
	for _, tc := range []struct{ name, raw, path string }{
		{"root", `{"schema":2,"future":{"any":[1,2]}}`, "future"},
		{"target", `{"schema":2,"protein_g":{"kind":"floor","value":100,"future":{"any":true}}}`, "protein_g.future"},
		{"sat", `{"schema":2,"sat_fat_g":{"kind":"budget","energy_frac":0.07,"future":true}}`, "sat_fat_g.future"},
		{"carbs", `{"schema":2,"carbs_g":{"future":true}}`, "carbs_g.future"},
		{"rate", `{"schema":2,"carbs_g":{"g_per_kg":{"future":true}}}`, "carbs_g.g_per_kg.future"},
		{"minutes", `{"schema":2,"carbs_g":{"class_minutes":{"future":true}}}`, "carbs_g.class_minutes.future"},
		{"levers", `{"schema":2,"levers":{"future":true}}`, "levers.future"},
		{"reference", `{"schema":2,"levers":{"reference":{"future":true}}}`, "levers.reference.future"},
		{"energy", `{"schema":2,"energy":{"future":true}}`, "energy.future"},
		{"activity", `{"schema":2,"energy":{"activity":{"anything":true}}}`, "energy.activity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, notes, err := FromTargetsV2([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(notes, []string{tc.path + ": not represented in goals"}) {
				t.Fatal(notes)
			}
		})
	}
}

func TestConversionVariants(t *testing.T) {
	for _, tc := range []struct {
		name, raw, metric, period string
		value                     float64
		note                      string
	}{
		{"water", `{"schema":2,"water_ml":{"kind":"floor","value":2500}}`, "water_ml", "day", 2500, ""},
		{"split_water", `{"schema":2,"water_ml":{"kind":"floor","rest":2500,"training":3000}}`, "water_ml", "day", 2500, "water_ml.training"},
		{"split_protein", `{"schema":2,"protein_g":{"kind":"floor","rest":100,"training":160}}`, "protein_g", "day", 100, "protein_g.training"},
		{"fixed_sat", `{"schema":2,"sat_fat_g":{"kind":"cap","value":20}}`, "sat_fat_g", "day", 20, ""},
		{"value_kcal", `{"schema":2,"kcal":{"kind":"pace","value":2000}}`, "kcal", "day", 2000, ""},
		{"plant", `{"schema":2,"levers":{"reference":{"plant_protein_g":30}}}`, "x_plant_protein_g", "day", 30, ""},
		{"weekly", `{"schema":2,"alcohol_g_week":{"kind":"cap","value":30}}`, "alcohol_g", "week", 30, ""},
		{"changed_kind", `{"schema":2,"protein_g":{"kind":"pace","value":100}}`, "protein_g", "day", 100, "protein_g.kind"},
		{"changed_unit", `{"schema":2,"reference_mass_kg":80,"carbs_g":{"unit":"available","g_per_kg":{"low":3}}}`, "carbs_g", "day", 240, "carbs_g.unit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, notes, err := FromTargetsV2([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			r := Evaluate(d, Input{})
			if len(r.States) != 1 {
				t.Fatal(r)
			}
			s := r.States[0]
			if s.Metric != tc.metric || s.Period != tc.period || s.Target == nil || *s.Target != tc.value {
				t.Fatalf("%+v", s)
			}
			if tc.note == "" {
				if len(notes) > 0 {
					t.Fatal(notes)
				}
			} else if len(notes) != 1 || !strings.HasPrefix(notes[0], tc.note+":") {
				t.Fatal(notes)
			}
		})
	}
	for _, tc := range []struct {
		name, raw      string
		targets, notes int
	}{
		{"null_reference", `{"schema":2,"reference_mass_kg":null,"levers":{"reference":{"nuts_g":null}}}`, 0, 0},
		{"null_targets", `{"schema":2,"protein_g":{"kind":"floor","value":null}}`, 0, 0},
		{"class_missing", `{"schema":2,"carbs_g":{"g_per_kg":{"low":3,"moderate":5},"class_minutes":null}}`, 1, 1},
		{"class_null", `{"schema":2,"carbs_g":{"g_per_kg":{"low":3,"moderate":null},"class_minutes":{"moderate":45}}}`, 1, 1},
		{"no_reference", `{"schema":2,"carbs_g":{"g_per_kg":{"low":3}}}`, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, notes, err := FromTargetsV2([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Targets) != tc.targets || len(notes) != tc.notes {
				t.Fatalf("doc=%+v notes=%v", d, notes)
			}
			if tc.name == "no_reference" && Evaluate(d, Input{}).States[0].Unresolved != "no_weight" {
				t.Fatal("invented a mass")
			}
		})
	}
}

func TestConversionErrors(t *testing.T) {
	for _, raw := range []string{
		`{`, `[]`, `null`, `{}`, `{"schema":1}`, `{"schema":"2"}`, `{"schema":2.5}`, `{"schema":2} {}`,
		`{"schema":2,"protein_g":42}`,
		`{"schema":2,"protein_g":{"value":"100"}}`,
		`{"schema":2,"protein_g":{"value":1001}}`,
		`{"schema":2,"reference_mass_kg":10}`,
		`{"schema":2,"carbs_g":{"g_per_kg":{"low":11}}}`,
		`{"schema":2,"carbs_g":{"g_per_kg":{"moderate":5},"class_minutes":{"moderate":601}}}`,
		`{"schema":2,"carbs_g":{"g_per_kg":{"moderate":5},"class_minutes":{"moderate":1.5}}}`,
		`{"schema":2,"kcal":{"rest":700}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			if _, _, err := FromTargetsV2([]byte(raw)); err == nil {
				t.Fatal("accepted invalid conversion")
			}
		})
	}
}

func TestConvertedLeverDefinitions(t *testing.T) {
	for _, tc := range []struct {
		key   string
		rules []string
	}{
		{"psyllium_g", []string{"grams of psyllium husk product", "logged item"}},
		{"beta_glucan_g", []string{"grams of oat or barley beta-glucan", "label or stated amounts", "supplied estimator factors", "unknown without them"}},
		{"nuts_g", []string{"grams of tree nuts", "whole, chopped or as 100% nut butter", "exclude peanuts and seeds (0)"}},
		{"pulses_g", []string{"cooked-equivalent grams", "beans, lentils, chickpeas and dried peas", "exclude soy foods (0)", "their protein as plant protein", "dry weights only with a supplied factor"}},
		{"plant_protein_g", []string{"item's protein from plants", "pulses, soy, nuts, seeds, grains, plant protein powder", "equals protein_g when no protein comes from animals"}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			d, notes, err := FromTargetsV2([]byte(`{"schema":2,"levers":{"reference":{"` + tc.key + `":10}}}`))
			if err != nil || len(notes) != 0 || len(d.Metrics) != 1 {
				t.Fatalf("doc=%+v notes=%v error=%v", d, notes, err)
			}
			m := d.Metrics[0]
			if m.ID != "x_"+tc.key || m.Unit != "g" {
				t.Fatalf("metric=%+v", m)
			}
			for _, rule := range tc.rules {
				if !strings.Contains(strings.ToLower(m.Describe), rule) {
					t.Errorf("description %q lacks rule %q", m.Describe, rule)
				}
			}
		})
	}
}
