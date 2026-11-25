package goals

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func fp[T any](v T) *T { return &v }
func basisFacts() Facts {
	return Facts{Aim: fp("maintain"), Sex: fp("male"), AgeYears: fp(40), HeightCM: fp(180.0), WeightKG: fp(80.0), Activity: fp("moderate"), Pace: fp("normal"), Diet: fp(""), TZ: "Europe/Zurich"}
}

func TestBasisHandComputed(t *testing.T) {
	for _, tc := range []struct {
		sex               *string
		activity          string
		bmr, tdee, factor float64
	}{
		{fp("male"), "sedentary", 1730, 2076, 1.2}, {fp("female"), "light", 1564, 2150.5, 1.375}, {fp(""), "moderate", 1647, 2552.85, 1.55}, {fp(""), "high", 1647, 2841.075, 1.725},
	} {
		t.Run(tc.activity, func(t *testing.T) {
			f := basisFacts()
			f.Sex = tc.sex
			f.Activity = fp(tc.activity)
			b := Basis(f)
			if !b.Complete || b.BMRKcal != tc.bmr || abs(b.TDEEKcal-tc.tdee) > 1e-9 || b.ActivityFactor != tc.factor {
				t.Fatalf("%+v", b)
			}
		})
	}
	order := []string{"aim"}
	if got := Basis(Facts{}); got.Complete || !reflect.DeepEqual(got.Missing, order) {
		t.Fatal(got)
	}
	f := basisFacts()
	for _, tc := range []struct {
		name     string
		clear    func(*Facts)
		complete bool
	}{
		{"aim", func(f *Facts) { f.Aim = nil }, true}, {"sex", func(f *Facts) { f.Sex = nil }, false}, {"age_years", func(f *Facts) { f.AgeYears = nil }, false}, {"height_cm", func(f *Facts) { f.HeightCM = nil }, false}, {"weight_kg", func(f *Facts) { f.WeightKG = nil }, false}, {"activity", func(f *Facts) { f.Activity = nil }, false}, {"pace", func(f *Facts) { f.Pace = nil }, true}, {"diet", func(f *Facts) { f.Diet = nil }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := f
			tc.clear(&cp)
			b := Basis(cp)
			want := []string{tc.name}
			if tc.name == "pace" || tc.name == "diet" {
				want = []string{}
			}
			if b.Complete != tc.complete || !reflect.DeepEqual(b.Missing, want) {
				t.Fatal(b)
			}
		})
	}
}
func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func TestTemplateHandComputed(t *testing.T) {
	for _, tc := range []struct {
		aim, pace, kind string
		energy, protein float64
		n               int
	}{
		{"lose", "slow", "cap", 2410, 1.6, 3}, {"lose", "normal", "cap", 2280, 1.6, 3}, {"lose", "fast", "cap", 2150, 1.6, 3},
		{"gain", "slow", "floor", 2820, 1.6, 3}, {"gain", "normal", "floor", 2950, 1.6, 3}, {"gain", "fast", "floor", 3080, 1.6, 3},
		{"maintain", "normal", "range", 2685, 1.2, 3}, {"health", "normal", "range", 2685, 1.2, 4}, {"performance", "normal", "range", 2685, 1.6, 3},
	} {
		t.Run(tc.aim+tc.pace, func(t *testing.T) {
			f := basisFacts()
			f.Aim = fp(tc.aim)
			f.Pace = fp(tc.pace)
			d := Template(f, Basis(f))
			if issues, _ := Validate(d); len(issues) > 0 {
				t.Fatal(issues)
			}
			if len(d.Targets) != tc.n || *d.Targets[0].Value.Abs != tc.energy || d.Targets[0].Kind != tc.kind || *d.Targets[1].Value.PerKg != tc.protein || *d.Targets[2].Value.Per1000Kcal != 14 {
				t.Fatalf("%+v", d)
			}
			if d.TZ != "Europe/Zurich" || *d.Profile.ReferenceWeightKg != 80 || d.Updated != "" || d.Profile.WeightKg != nil || d.Notes != "" || len(d.Metrics) > 0 {
				t.Fatal(d)
			}
			a, _ := json.Marshal(d)
			b, _ := json.Marshal(Template(f, Basis(f)))
			if string(a) != string(b) {
				t.Fatal("unstable template")
			}
			result := Evaluate(d, Input{Date: "2026-11-25"})
			if *result.States[1].Target != tc.protein*80 || *result.States[2].Target != float64(int(*d.Energy.BaselineKcal*14/1000*10+.5))/10 {
				t.Fatal(result)
			}
			if tc.kind == "range" && (*result.States[0].Low != 2550 || *result.States[0].High != 2820) {
				t.Fatal(result)
			}
			if tc.aim == "health" && *d.Targets[3].Value.EnergyFrac != .1 {
				t.Fatal(d)
			}
		})
	}
}

func TestFactsBoundsAndMerge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		patch Facts
		valid bool
	}{
		{"age low", Facts{AgeYears: fp(18)}, true}, {"age high", Facts{AgeYears: fp(100)}, true}, {"minor", Facts{AgeYears: fp(17)}, false}, {"old", Facts{AgeYears: fp(101)}, false},
		{"height low", Facts{HeightCM: fp(120.0)}, true}, {"height high", Facts{HeightCM: fp(230.0)}, true}, {"short", Facts{HeightCM: fp(119.0)}, false}, {"tall", Facts{HeightCM: fp(231.0)}, false},
		{"weight low", Facts{WeightKG: fp(30.0)}, true}, {"weight high", Facts{WeightKG: fp(300.0)}, true}, {"light", Facts{WeightKG: fp(29.0)}, false}, {"heavy", Facts{WeightKG: fp(301.0)}, false},
		{"aim", Facts{Aim: fp("unknown")}, false}, {"sex", Facts{Sex: fp("other")}, false}, {"decline", Facts{Sex: fp("")}, true}, {"activity", Facts{Activity: fp("unknown")}, false}, {"pace", Facts{Pace: fp("unknown")}, false},
		{"training", Facts{TrainingMinutesWeek: fp(10081)}, false}, {"negative training", Facts{TrainingMinutesWeek: fp(-1)}, false}, {"training bound", Facts{TrainingMinutesWeek: fp(10080)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := basisFacts()
			got, issues := MergeFacts(old, tc.patch)
			if (len(issues) == 0) != tc.valid {
				t.Fatal(issues)
			}
			if !tc.valid && !reflect.DeepEqual(old, got) {
				t.Fatal("partial invalid merge")
			}
		})
	}
	old := Facts{Aim: fp("lose")}
	got, issues := MergeFacts(old, Facts{WeightKG: fp(80.0), AgeYears: fp(40)})
	if len(issues) > 0 || *got.Aim != "lose" || *got.WeightKG != 80 || *got.AgeYears != 40 {
		t.Fatal(got, issues)
	}
}

func TestSummaryTargets(t *testing.T) {
	for _, tc := range []struct {
		target Target
		want   string
	}{
		{Target{Metric: "kcal", Kind: "cap", Value: Value{Abs: fp(2100.0)}}, "Energy: at most 2100 kcal per day."},
		{Target{Metric: "protein_g", Kind: "floor", Value: Value{PerKg: fp(1.6)}, Period: "week"}, "Protein: at least seven times 1.6 g per kg of reference weight per week."},
		{Target{Metric: "fiber_g", Kind: "floor", Value: Value{Per1000Kcal: fp(14.0)}, When: &When{45}}, "Fibre: at least 14 g per 1000 kcal per day when workouts reach 45 minutes."},
		{Target{Metric: "sat_fat_g", Kind: "cap", Value: Value{EnergyFrac: fp(.1)}}, "Saturated fat: at most 10% of energy per day."},
		{Target{Metric: "kcal", Kind: "range", Value: Value{OfEnergy: fp(1.0)}}, "Energy: centred on 100% of energy per day with 10% tolerance."},
	} {
		t.Run(tc.want, func(t *testing.T) {
			got := Summary(Doc{Schema: Schema, Targets: []Target{tc.target}})
			if len(got) != 1 || got[0] != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestTemplateExtremeBounds(t *testing.T) {
	for _, f := range []Facts{
		{Aim: fp("gain"), Sex: fp("male"), AgeYears: fp(18), HeightCM: fp(230.0), WeightKG: fp(300.0), Activity: fp("high"), Pace: fp("fast")},
		{Aim: fp("lose"), Sex: fp("female"), AgeYears: fp(100), HeightCM: fp(120.0), WeightKG: fp(30.0), Activity: fp("sedentary"), Pace: fp("fast")},
	} {
		d := Template(f, Basis(f))
		if issues, _ := Validate(d); len(issues) > 0 {
			t.Fatal(issues)
		}
	}
}

func TestFactTextLimits(t *testing.T) {
	for _, field := range []string{"diet", "constraints", "notes"} {
		for _, n := range []int{0, 500, 501} {
			t.Run(field+fmt.Sprint(n), func(t *testing.T) {
				text := strings.Repeat("ä", n)
				f := Facts{}
				switch field {
				case "diet":
					f.Diet = &text
				case "constraints":
					f.Constraints = &text
				case "notes":
					f.Notes = &text
				}
				if (len(CheckFacts(f)) == 0) != (n <= 500) {
					t.Fatal("wrong character limit")
				}
			})
		}
	}
}
