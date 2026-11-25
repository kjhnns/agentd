package goals

import (
	"regexp"
	"testing"
)

func TestRound28RelativeRangeSummaries(t *testing.T) {
	for _, tc := range []struct {
		name, metric, period, want string
		value                      Value
		tolerance                  float64
	}{
		{"energy budget", "kcal", "", "Energy: within 10% of your energy budget per day.", Value{OfEnergy: fp(1.0)}, .1},
		{"weight", "protein_g", "", "Protein: 1.4 to 1.8 g per kg of reference weight per day.", Value{PerKg: fp(1.6)}, .125},
		{"energy fraction", "fat_g", "", "Fat: 18 to 22% of energy per day.", Value{EnergyFrac: fp(.2)}, .1},
		{"energy density", "fiber_g", "", "Fibre: 12.6 to 15.4 g per 1000 kcal per day.", Value{Per1000Kcal: fp(14.0)}, .1},
		{"zero tolerance", "protein_g", "", "Protein: 1.6 g per kg of reference weight per day.", Value{PerKg: fp(1.6)}, 0},
		{"zero energy tolerance", "kcal", "", "Energy: 100% of your energy budget per day.", Value{OfEnergy: fp(1.0)}, 0},
		{"weekly", "protein_g", "week", "Protein: seven times 1.4 to 1.8 g per kg of reference weight per week.", Value{PerKg: fp(1.6)}, .125},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, baseline := range []float64{2000, 3000} {
				doc := Doc{Schema: Schema, Energy: &Energy{Mode: "baseline_plus_workouts", BaselineKcal: &baseline}, Profile: &Profile{ReferenceWeightKg: fp(80.0)}, Targets: []Target{{Metric: tc.metric, Kind: "range", Value: tc.value, Tolerance: &tc.tolerance, Period: tc.period}}}
				got := Summary(doc)
				if len(got) != 1 || got[0] != tc.want || regexp.MustCompile(`[0-9]+\.[0-9]{2}`).MatchString(got[0]) {
					t.Fatal(got)
				}
			}
		})
	}
}
