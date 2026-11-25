package goals

import "testing"

func hasCode(issues []Issue, code string) bool {
	for _, issue := range issues {
		if issue.Code == code {
			return true
		}
	}
	return false
}

func TestWarnings(t *testing.T) {
	for _, tt := range []struct {
		code         string
		metric, kind string
		quiet, warn  float64
	}{
		{"protein_low", "protein_g", "floor", 48, 47.99},
		{"protein_high", "protein_g", "floor", 240, 240.01},
		{"deficit_high", "kcal", "range", 1500, 1499.99},
		{"fiber_low", "fiber_g", "floor", 10, 9.99},
		{"sat_fat_high", "sat_fat_g", "cap", 2000 * 0.15 / 9, 2000*0.15/9 + 0.01},
	} {
		for _, p := range []string{"day", "week"} {
			for _, conditional := range []bool{false, true} {
				if conditional && p == "week" {
					continue
				}
				t.Run(tt.code+"/"+p, func(t *testing.T) {
					for _, tc := range []struct {
						value float64
						want  bool
					}{{tt.quiet, false}, {tt.warn, true}} {
						v := tc.value
						if p == "week" {
							v *= 7
						}
						d := targetDoc(tt.metric, Value{Abs: number(v)})
						d.Profile = &Profile{WeightKg: number(80)}
						d.Energy = &Energy{Mode: "fixed", BaselineKcal: number(2000)}
						d.Targets[0].Kind = tt.kind
						d.Targets[0].Period = p
						if conditional {
							d.Targets[0].When = &When{45}
						}
						errors, warnings := validateYear(d, 2026)
						if len(errors) > 0 || hasCode(warnings, tt.code) != tc.want {
							t.Fatalf("value=%g errors=%v warnings=%v", v, errors, warnings)
						}
					}
				})
			}
		}
	}
}

func TestBMRAndMinor(t *testing.T) {
	year := 1988
	for _, tc := range []struct {
		sex    string
		offset float64
	}{{"male", 5}, {"female", -161}, {"other", -78}} {
		t.Run(tc.sex, func(t *testing.T) {
			bmr := 10*78 + 6.25*183 - 5*float64(2026-year) + tc.offset
			for _, delta := range []float64{0, -0.01} {
				d := simple()
				d.Profile = &Profile{Sex: tc.sex, BirthYear: &year, WeightKg: number(78), HeightCm: number(183)}
				d.Energy = &Energy{Mode: "fixed", BaselineKcal: number(bmr + delta)}
				errors, warnings := validateYear(d, 2026)
				if len(errors) > 0 || hasCode(warnings, "energy_below_bmr") != (delta < 0) {
					t.Fatalf("%v %v", errors, warnings)
				}
			}
		})
	}
	for _, age := range []int{0, 17, 18, 40} {
		t.Run("age", func(t *testing.T) {
			birth := 2026 - age
			d := simple()
			d.Profile = &Profile{BirthYear: &birth}
			errors, warnings := validateYear(d, 2026)
			if len(errors) > 0 || hasCode(warnings, "minor") != (age < 18) {
				t.Fatalf("age=%d %v %v", age, errors, warnings)
			}
		})
	}
	for _, missing := range []string{"profile", "sex", "birth", "height", "weight", "energy"} {
		t.Run("missing_"+missing, func(t *testing.T) {
			d := Example()
			d.Energy.BaselineKcal = number(800)
			switch missing {
			case "profile":
				d.Profile = nil
			case "sex":
				d.Profile.Sex = ""
			case "birth":
				d.Profile.BirthYear = nil
			case "height":
				d.Profile.HeightCm = nil
			case "weight":
				d.Profile.WeightKg = nil
			case "energy":
				d.Energy = nil
			}
			errors, warnings := validateYear(d, 2026)
			if len(errors) > 0 || hasCode(warnings, "energy_below_bmr") {
				t.Fatalf("%v %v", errors, warnings)
			}
		})
	}
}

func TestWarningResolution(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  Doc
		code string
		want bool
	}{
		{"protein_no_mass", targetDoc("protein_g", Value{Abs: number(1)}), "protein_low", false},
		{"protein_unresolved", targetDoc("protein_g", Value{PerKg: number(0.5)}), "protein_low", false},
		{"deficit_unresolved", targetDoc("kcal", Value{OfEnergy: number(0.5)}), "deficit_high", false},
		{"fiber_unresolved", targetDoc("fiber_g", Value{Per1000Kcal: number(1)}), "fiber_low", false},
		{"sat_unresolved", targetDoc("sat_fat_g", Value{EnergyFrac: number(0.2)}), "sat_fat_high", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errors, warnings := Validate(tc.doc)
			if len(errors) > 0 || hasCode(warnings, tc.code) != tc.want {
				t.Fatalf("%v %v", errors, warnings)
			}
		})
	}
	for _, kind := range []string{"floor", "cap", "range"} {
		t.Run("kind_"+kind, func(t *testing.T) {
			d := targetDoc("fiber_g", Value{Abs: number(1)})
			d.Targets[0].Kind = kind
			_, warnings := Validate(d)
			if hasCode(warnings, "fiber_low") != (kind == "floor") {
				t.Fatal(warnings)
			}
			d = targetDoc("sat_fat_g", Value{EnergyFrac: number(0.2)})
			d.Energy = &Energy{Mode: "fixed", BaselineKcal: number(2000)}
			d.Targets[0].Kind = kind
			_, warnings = Validate(d)
			if hasCode(warnings, "sat_fat_high") != (kind == "cap") {
				t.Fatal(warnings)
			}
		})
	}
	for _, tc := range []struct {
		value Value
		code  string
	}{{Value{PerKg: number(0.5)}, "protein_low"}, {Value{EnergyFrac: number(0.01)}, "protein_low"}, {Value{Per1000Kcal: number(1)}, "protein_low"}} {
		t.Run(tc.code, func(t *testing.T) {
			d := targetDoc("protein_g", tc.value)
			d.Profile = &Profile{ReferenceWeightKg: number(80), WeightKg: number(30)}
			d.Energy = &Energy{Mode: "fixed", BaselineKcal: number(2000)}
			_, warnings := Validate(d)
			if !hasCode(warnings, tc.code) {
				t.Fatal(warnings)
			}
		})
	}
}
