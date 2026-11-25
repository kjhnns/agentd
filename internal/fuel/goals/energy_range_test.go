package goals

import (
	"encoding/json"
	"testing"
)

func TestClampEnergyRange(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		centre, tolerance, want, tol float64
	}{
		{"below floor", 900, .1, 1300, 0},
		{"at floor", 1300, .1, 1300, 0},
		{"lower bound", 1400, .1, 1400, .071},
		{"round inward", 1301, .1, 1301, 0},
		{"upper bound", 7500, .1, 7500, .066},
		{"above ceiling", 9000, .1, 8000, 0},
		{"safe", 2000, .1, 2000, .1},
		{"zero", 2000, 0, 2000, 0},
		{"precision", 2000, .1239, 2000, .123},
	} {
		for _, days := range []float64{1, 7} {
			t.Run(tc.name+"/"+summaryNumber(days), func(t *testing.T) {
				centre, tol := ClampEnergyRange(tc.centre*days, tc.tolerance, 1300*days, 8000*days)
				if centre != tc.want*days || tol != tc.tol || tol > tc.tolerance || tol < 0 || centre*(1-tol) < 1300*days || centre*(1+tol) > 8000*days {
					t.Fatalf("centre=%g tolerance=%g", centre, tol)
				}
			})
		}
	}
}

func TestEvaluateEnergyRangeBounds(t *testing.T) {
	facts := Facts{Sex: fp("female"), AgeYears: fp(25), HeightCM: fp(165.0), WeightKG: fp(55.0), Activity: fp("sedentary")}
	for _, period := range []string{"day", "week"} {
		for _, centre := range []float64{900, 1300, 1400, 2000, 7500, 9000} {
			t.Run(period+"/"+summaryNumber(centre), func(t *testing.T) {
				days := 1.0
				if period == "week" {
					days = 7
				}
				doc := Doc{Schema: Schema, SafetyFacts: &facts, Targets: []Target{{Metric: "kcal", Kind: "range", Period: period, Value: Value{Abs: number(centre * days)}}}}
				before, _ := json.Marshal(doc)
				state := Evaluate(doc, Input{}).States[0]
				if *state.Low < 1300*days || *state.High > 8000*days || state.AdjustedForSafety != (centre != 2000) {
					t.Fatalf("%+v", state)
				}
				after, _ := json.Marshal(doc)
				if string(before) != string(after) {
					t.Fatal("evaluation mutated document")
				}
				doc.SafetyFacts = nil
				if state := Evaluate(doc, Input{}).States[0]; state.AdjustedForSafety || *state.Target != centre*days {
					t.Fatal("evaluation changed without safety facts", state)
				}
			})
		}
	}
}
