package goals

// Example returns an independent copy of the C2.1 example document.
func Example() Doc {
	year := 1988
	return Doc{
		Schema: Schema, Updated: "2026-11-25", TZ: "Europe/Zurich",
		EatingWindow: &EatingWindow{Start: "07:00", End: "20:30"},
		Profile:      &Profile{Sex: "male", BirthYear: &year, HeightCm: number(183), WeightKg: number(78), ReferenceWeightKg: number(80)},
		Energy:       &Energy{Mode: "baseline_plus_workouts", BaselineKcal: number(2600), Basis: "text"},
		Metrics:      []Metric{{ID: "x_nuts_g", Label: "Nuts", Unit: "g", Describe: "Grams of tree nuts and peanuts in the item."}},
		Targets: []Target{
			{Metric: "kcal", Kind: "range", Value: Value{OfEnergy: number(1)}, Tolerance: number(0.1)},
			{Metric: "protein_g", Kind: "floor", Value: Value{PerKg: number(2)}},
			{Metric: "sat_fat_g", Kind: "cap", Value: Value{EnergyFrac: number(0.07)}},
			{Metric: "fiber_g", Kind: "floor", Value: Value{Per1000Kcal: number(14)}},
			{Metric: "carbs_g", Kind: "floor", Value: Value{PerKg: number(5)}, When: &When{WorkoutMinutesMin: 45}},
			{Metric: "alcohol_g", Kind: "cap", Value: Value{Abs: number(30)}, Period: "week"},
			{Metric: "x_nuts_g", Kind: "floor", Value: Value{Abs: number(210)}, Period: "week"},
		},
		Notes: "free text for the model, at most 500 characters",
	}
}
