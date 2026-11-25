package goals

import "testing"

func TestEnergyResolverMatchesEvaluation(t *testing.T) {
	for _, tc := range []struct {
		name              string
		value             Value
		logged, reference *float64
		workout           float64
		want              *float64
	}{
		{"absolute", Value{Abs: number(1500)}, nil, nil, 0, number(1500)},
		{"reference", Value{PerKg: number(10)}, nil, number(120), 0, number(1200)},
		{"logged first", Value{PerKg: number(10)}, number(100), number(120), 0, number(1000)},
		{"no reference", Value{PerKg: number(10)}, nil, nil, 0, nil},
		{"workout", Value{OfEnergy: number(1)}, nil, nil, 500, number(2500)},
		{"per thousand", Value{Per1000Kcal: number(100)}, nil, nil, 500, number(250)},
	} {
		for _, period := range []string{"day", "week"} {
			t.Run(tc.name+"/"+period, func(t *testing.T) {
				target := Target{Metric: "kcal", Kind: "cap", Value: tc.value, Period: period}
				doc := Doc{Schema: Schema, Profile: &Profile{ReferenceWeightKg: tc.reference, WeightKg: number(200)}, Energy: &Energy{Mode: "baseline_plus_workouts", BaselineKcal: number(2000)}, Targets: []Target{target}}
				in := Input{WeightKg: tc.logged, WorkoutKcal: tc.workout}
				value, _, reason := ResolveTarget(doc, target, in)
				state := Evaluate(doc, in).States[0]
				if tc.want == nil {
					if value != nil || state.Target != nil || reason != "no_weight" || state.Unresolved != reason {
						t.Fatalf("resolved without mass: %+v", state)
					}
					return
				}
				want := *tc.want
				if period == "week" && target.Value.Abs == nil {
					want *= 7
				}
				if value == nil || *value != want || state.Target == nil || *state.Target != want || reason != "" {
					t.Fatalf("resolver=%v evaluator=%+v want=%g", value, state, want)
				}
			})
		}
	}
}
