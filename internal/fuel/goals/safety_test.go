package goals

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestSafetyFloor(t *testing.T) {
	sex, activity, age, height, weight := "male", "sedentary", 40, 180.0, 80.0
	facts := Facts{Sex: &sex, Activity: &activity, AgeYears: &age, HeightCM: &height, WeightKG: &weight}
	for _, period := range []string{"day", "week"} {
		for _, kind := range []string{"cap", "range", "floor"} {
			for _, form := range []string{"abs", "per_kg", "per_1000kcal", "of_energy"} {
				t.Run(period+"/"+kind+"/"+form, func(t *testing.T) {
					value := Value{}
					switch form {
					case "abs":
						value.Abs = number(1000)
						if period == "week" {
							value.Abs = number(7000)
						}
					case "per_kg":
						value.PerKg = number(10)
					case "per_1000kcal":
						value.Per1000Kcal = number(200)
					case "of_energy":
						value.OfEnergy = number(.6)
					}
					doc := Doc{Schema: Schema, SafetyFacts: &facts, Energy: &Energy{Mode: "baseline_plus_workouts", BaselineKcal: number(2000)}, Targets: []Target{{Metric: "kcal", Kind: kind, Period: period, Value: value}}}
					for _, mass := range []float64{80, 60, 30} {
						in := Input{Date: "2026-11-25", WeightKg: &mass, Intake: map[string]float64{"kcal": 1700}, WeekIntake: map[string]float64{"kcal": 11900}}
						got := Evaluate(doc, in).States[0]
						floor := math.Max(10*mass+6.25*height-5*float64(age)+5, 1200)
						if period == "week" {
							floor *= 7
						}
						if kind == "floor" {
							if got.AdjustedForSafety {
								t.Fatal("changed a floor")
							}
							continue
						}
						top := got.Target
						if kind == "range" {
							top = got.High
						}
						original, _, _ := ResolveTarget(doc, doc.Targets[0], in)
						origTop := *original
						if kind == "range" {
							origTop *= 1.1
						}
						adjusted := origTop < floor || math.Round(origTop) < floor
						if top == nil || *top < floor || got.AdjustedForSafety != adjusted || strings.Contains(got.Basis, "adjusted for safety") != adjusted {
							t.Fatalf("mass=%g: %+v floor=%g", mass, got, floor)
						}
						raw, _ := json.Marshal(got)
						if strings.Contains(string(raw), `"adjusted_for_safety":true`) != adjusted {
							t.Fatal(string(raw))
						}
						doc.SafetyFacts = nil
						unchanged := Evaluate(doc, in).States[0]
						if unchanged.AdjustedForSafety {
							t.Fatal("invented basis")
						}
						doc.SafetyFacts = &facts
					}
				})
			}
		}
	}
}

func TestSafetyWorkoutReplay(t *testing.T) {
	for _, sex := range []string{"male", "female", ""} {
		t.Run(sex, func(t *testing.T) {
			age, height, weight, activity := 40, 180.0, 80.0, "sedentary"
			facts := Facts{Sex: &sex, AgeYears: &age, HeightCM: &height, WeightKG: &weight, Activity: &activity}
			doc := Doc{Schema: Schema, SafetyFacts: &facts, Energy: &Energy{Mode: "baseline_plus_workouts", BaselineKcal: number(2000)}, Targets: []Target{{Metric: "kcal", Kind: "cap", Value: Value{OfEnergy: number(.6)}}}}
			before := Evaluate(doc, Input{WorkoutKcal: 1000}).States[0]
			after := Evaluate(doc, Input{}).States[0]
			if *before.Target != 1800 || before.AdjustedForSafety || !after.AdjustedForSafety || *after.Target < math.Max(Basis(facts).BMRKcal, 1200) {
				t.Fatalf("before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestSafetyFactsStayOutsideDocument(t *testing.T) {
	for _, raw := range []string{`{"schema":"fuel.goals/1","-":{}}`, `{"schema":"fuel.goals/1","SafetyFacts":{}}`, `{"schema":"fuel.goals/1","safety_facts":{}}`} {
		if _, err := Decode([]byte(raw)); err == nil {
			t.Fatal("accepted internal field", raw)
		}
	}
	raw, _ := json.Marshal(Doc{Schema: Schema, SafetyFacts: &Facts{AgeYears: new(int)}})
	if string(raw) != `{"schema":"fuel.goals/1"}` {
		t.Fatal(string(raw))
	}
}

func TestSafetyFloorRoundingAndMinimum(t *testing.T) {
	for _, tc := range []struct {
		name           string
		weight, height float64
		age            int
		want           float64
	}{{"minimum", 30, 120, 80, 1200}, {"round upward", 80.06, 180, 40, 1731}} {
		for _, period := range []string{"day", "week"} {
			t.Run(tc.name+"/"+period, func(t *testing.T) {
				facts := Facts{Sex: fp("male"), Activity: fp("sedentary"), AgeYears: &tc.age, HeightCM: &tc.height, WeightKG: &tc.weight}
				doc := Doc{Schema: Schema, SafetyFacts: &facts, Targets: []Target{{Metric: "kcal", Kind: "cap", Period: period, Value: Value{Abs: number(100)}}}}
				got := Evaluate(doc, Input{}).States[0]
				want := tc.want
				if period == "week" {
					want = math.Ceil(math.Max(Basis(facts).BMRKcal, 1200) * 7)
				}
				if !got.AdjustedForSafety || *got.Target != want {
					t.Fatalf("%+v want=%g", got, want)
				}
			})
		}
	}
}
