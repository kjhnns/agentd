package goals

import (
	"fmt"
	"math"
	"testing"
)

func TestRound21EnergyFloor(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    GoalBasis
		want float64
	}{
		{"missing", GoalBasis{}, 0},
		{"minimum", GoalBasis{Complete: true, BMRKcal: 655, TDEEKcal: 786}, 1200},
		{"sedentary", GoalBasis{Complete: true, BMRKcal: 1730, TDEEKcal: 2076}, 1730},
		{"moderate", GoalBasis{Complete: true, BMRKcal: 1730, TDEEKcal: 2681.5}, 2020},
		{"high", GoalBasis{Complete: true, BMRKcal: 1730, TDEEKcal: 2984.25}, 2240},
		{"fractional basal", GoalBasis{Complete: true, BMRKcal: 1730.6, TDEEKcal: 2076.72}, 1740},
		{"exact ten", GoalBasis{Complete: true, BMRKcal: 1500, TDEEKcal: 2400}, 1800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := EnergyFloor(tc.b); got != tc.want {
				t.Fatalf("got %g want %g", got, tc.want)
			}
		})
	}
}

func TestRound21Evaluation(t *testing.T) {
	facts := Facts{Sex: fp("male"), AgeYears: fp(40), HeightCM: fp(180.0), WeightKG: fp(80.0), Activity: fp("moderate")}
	for _, period := range []string{"day", "week"} {
		for _, kind := range []string{"cap", "range", "floor"} {
			for _, weight := range []float64{20, 29.9, 30, 80, 300, 301, 400, math.NaN(), math.Inf(1)} {
				for _, minor := range []bool{false, true} {
					t.Run(period+"/"+kind+"/"+fmt.Sprint(weight)+"/minor="+fmt.Sprint(minor), func(t *testing.T) {
						doc := Doc{Schema: Schema, SafetyFacts: &facts, Ineligible: minor, Energy: &Energy{Mode: "baseline_plus_workouts", BaselineKcal: number(2200)}, Targets: []Target{
							{Metric: "kcal", Kind: kind, Period: period, Value: Value{OfEnergy: number(.6)}},
							{Metric: "protein_g", Kind: "floor", Value: Value{Per1000Kcal: number(50)}},
						}}
						result := Evaluate(doc, Input{WeightKg: &weight, Intake: map[string]float64{"kcal": 5000, "protein_g": 200}})
						st := result.States[0]
						if minor {
							if !st.Suspended || st.Target != nil || st.Low != nil || st.High != nil || st.Status != "" || st.SuspensionReason != EnergySuspendedSentence || result.EnergyKcal != nil {
								t.Fatalf("suspension: %+v %+v", result, st)
							}
						} else {
							want := 2020.0
							if period == "week" {
								want *= 7
							}
							if st.Target == nil || *st.Target != want || !st.AdjustedForSafety {
								t.Fatalf("floor: %+v want %g", st, want)
							}
							if kind == "range" && (*st.Low != math.Round(want*.9) || *st.High != math.Round(want*1.1)) {
								t.Fatal(st)
							}
						}
						protein := result.States[1]
						if protein.Suspended || protein.Target == nil || *protein.Target != 110 || protein.Status != "ok" {
							t.Fatal(protein)
						}
					})
				}
			}
		}
	}
}
