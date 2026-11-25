package goals

import (
	"math"
	"regexp"
	"strings"
	"testing"
)

func TestRound26RangeSummaryLiveReplay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  Target
		energy  *Energy
		profile *Profile
		metrics []Metric
		want    string
	}{
		{"live range", Target{Metric: "kcal", Kind: "range", Value: Value{Abs: fp(2620.0)}, Tolerance: fp(0.04961832061068702)}, nil, nil, nil, "Energy: between 2490 and 2750 kcal per day."},
		{"live count", Target{Metric: "x_drinks", Kind: "cap", Period: "week", Value: Value{Abs: fp(4.0)}}, nil, nil, []Metric{{ID: "x_drinks", Label: "Alcoholic drinks", Unit: "count"}}, "Alcoholic drinks: at most 4 per week."},
		{"relative energy", Target{Metric: "kcal", Kind: "range", Value: Value{OfEnergy: fp(1.0)}}, &Energy{Mode: "fixed", BaselineKcal: fp(2620.0)}, nil, nil, "Energy: within 10% of your energy budget per day."},
		{"weekly relative", Target{Metric: "protein_g", Kind: "range", Period: "week", Value: Value{PerKg: fp(1.2)}, Tolerance: fp(.05)}, nil, &Profile{ReferenceWeightKg: fp(75.0)}, nil, "Protein: seven times 1.1 to 1.3 g per kg of reference weight per week."},
		{"conditional", Target{Metric: "fiber_g", Kind: "range", Value: Value{Abs: fp(30.25)}, Tolerance: fp(.1), When: &When{45}}, nil, nil, nil, "Fibre: between 27.2 and 33.3 g per day when workouts reach 45 minutes."},
		{"decimal cap", Target{Metric: "protein_g", Kind: "cap", Value: Value{Abs: fp(110.1234)}}, nil, nil, nil, "Protein: at most 110.1 g per day."},
		{"decimal ratio", Target{Metric: "protein_g", Kind: "floor", Value: Value{PerKg: fp(1.23456)}}, nil, nil, nil, "Protein: at least 1.2 g per kg of reference weight per day."},
		{"decimal fraction", Target{Metric: "fat_g", Kind: "cap", Value: Value{EnergyFrac: fp(.23456)}}, nil, nil, nil, "Fat: at most 23.5% of energy per day."},
		{"decimal density", Target{Metric: "fiber_g", Kind: "floor", Value: Value{Per1000Kcal: fp(14.12345)}}, nil, nil, nil, "Fibre: at least 14.1 g per 1000 kcal per day."},
		{"unresolved", Target{Metric: "protein_g", Kind: "range", Value: Value{PerKg: fp(1.2)}}, nil, nil, nil, "Protein: 1.1 to 1.3 g per kg of reference weight per day."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := Doc{Schema: Schema, Energy: tc.energy, Profile: tc.profile, Metrics: tc.metrics, Targets: []Target{tc.target}}
			got := Summary(doc)
			if len(got) != 1 || got[0] != tc.want || regexp.MustCompile(`[0-9]+\.[0-9]{2}`).MatchString(got[0]) {
				t.Fatal(got)
			}
		})
	}
}

func TestRound26TemplateTolerance(t *testing.T) {
	for _, aim := range []string{"maintain", "health", "performance"} {
		t.Run(aim, func(t *testing.T) {
			facts := basisFacts()
			facts.Aim, facts.AgeYears, facts.HeightCM, facts.WeightKG = &aim, fp(35), fp(178.0), fp(75.0)
			doc := Template(facts, Basis(facts))
			tol := *doc.Targets[0].Tolerance
			if math.Abs(tol*1000-math.Round(tol*1000)) > 1e-9 || Summary(doc)[0] != "Energy: between 2490 and 2750 kcal per day." {
				t.Fatal(tol, Summary(doc))
			}
			if strings.Contains(strings.Join(Summary(doc), " "), "tolerance") {
				t.Fatal(Summary(doc))
			}
		})
	}
}

// Live run 2026-11-25: a pasted "2000 kcal" came as a range with tolerance 0
// and read "between 2000 and 2000 kcal per day".
func TestRound26RangeWithoutToleranceIsOneNumber(t *testing.T) {
	zero := 0.0
	doc := Doc{Schema: Schema, Targets: []Target{{Metric: "kcal", Kind: "range", Value: Value{Abs: number(2000)}, Period: "day", Tolerance: &zero}}}
	got := Summary(doc)
	if len(got) != 1 || got[0] != "Energy: 2000 kcal per day." {
		t.Fatalf("summary: %q", got)
	}
}
