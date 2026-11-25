package goals

import (
	"fmt"
	"math"
	"regexp"
	"time"
	"unicode/utf8"
)

var metricID = regexp.MustCompile(`^x_[a-z0-9_]{1,24}$`)
var clockTime = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// Validate checks all rules and returns advisory warnings for valid documents.
func Validate(doc Doc) (errors, warnings []Issue) {
	return validateYear(doc, time.Now().UTC().Year())
}

func validateYear(doc Doc, year int) (errors, warnings []Issue) {
	add := func(path, code, msg string) { errors = append(errors, Issue{path, code, msg}) }
	bound := func(path string, v *float64, low, high float64) {
		if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v < low || *v > high) {
			add(path, "bounds", fmt.Sprintf("Must be between %g and %g.", low, high))
		}
	}
	if doc.Schema != Schema {
		add("schema", "schema", "Schema must be fuel.goals/1.")
	}
	if doc.TZ != "" {
		if _, err := time.LoadLocation(doc.TZ); err != nil || doc.TZ == "Local" {
			add("tz", "timezone", "Use an IANA time zone.")
		}
	}
	if w := doc.EatingWindow; w != nil {
		if !clockTime.MatchString(w.Start) {
			add("eating_window.start", "time", "Use HH:MM.")
		}
		if !clockTime.MatchString(w.End) {
			add("eating_window.end", "time", "Use HH:MM.")
		}
		if w.Start >= w.End {
			add("eating_window", "order", "Start must precede end.")
		}
	}
	if p := doc.Profile; p != nil {
		if p.Sex != "" && p.Sex != "male" && p.Sex != "female" && p.Sex != "other" {
			add("profile.sex", "enum", "Sex must be male, female or other.")
		}
		if p.BirthYear != nil && (*p.BirthYear < 1900 || *p.BirthYear > year) {
			add("profile.birth_year", "bounds", fmt.Sprintf("Birth year must be between 1900 and %d.", year))
		}
		bound("profile.weight_kg", p.WeightKg, 30, 300)
		bound("profile.reference_weight_kg", p.ReferenceWeightKg, 30, 300)
		bound("profile.height_cm", p.HeightCm, 100, 250)
	}
	if e := doc.Energy; e != nil {
		if e.Mode != "fixed" && e.Mode != "baseline_plus_workouts" {
			add("energy.mode", "enum", "Mode must be fixed or baseline_plus_workouts.")
		}
		if e.BaselineKcal == nil {
			add("energy.baseline_kcal", "required", "Baseline energy is required.")
		}
		bound("energy.baseline_kcal", e.BaselineKcal, 800, 6000)
	}
	if len(doc.Metrics) > 8 {
		add("metrics", "limit", "At most 8 custom metrics are allowed.")
	}
	seenMetrics := map[string]bool{}
	for i, m := range doc.Metrics {
		path := fmt.Sprintf("metrics[%d]", i)
		if !metricID.MatchString(m.ID) {
			add(path+".id", "id", "Use x_ followed by 1 to 24 lowercase letters, digits or underscores.")
		}
		if seenMetrics[m.ID] {
			add(path+".id", "duplicate", "Metric IDs must be unique.")
		}
		seenMetrics[m.ID] = true
		if m.Unit != "g" && m.Unit != "mg" && m.Unit != "ml" && m.Unit != "count" && m.Unit != "servings" {
			add(path+".unit", "enum", "Unit must be g, mg, ml, count or servings.")
		}
		if n := utf8.RuneCountInString(m.Label); n < 1 || n > 24 {
			add(path+".label", "length", "Label must have 1 to 24 characters.")
		}
		if n := utf8.RuneCountInString(m.Describe); n < 1 || n > 200 {
			add(path+".describe", "length", "Description must have 1 to 200 characters.")
		}
	}
	if utf8.RuneCountInString(doc.Notes) > 500 {
		add("notes", "length", "Notes must have at most 500 characters.")
	}
	if len(doc.Targets) > 24 {
		add("targets", "limit", "At most 24 targets are allowed.")
	}
	type identity struct {
		metric, period string
		threshold      int
	}
	seenTargets := map[identity]bool{}
	for i, t := range doc.Targets {
		path := fmt.Sprintf("targets[%d]", i)
		m, ok := metricInfo(doc, t.Metric)
		if !ok {
			add(path+".metric", "metric", "Metric must be fixed or defined in this document.")
		}
		if t.Kind != "floor" && t.Kind != "cap" && t.Kind != "range" {
			add(path+".kind", "enum", "Kind must be floor, cap or range.")
		}
		if period(t) != "day" && period(t) != "week" {
			add(path+".period", "enum", "Period must be day or week.")
		}
		if t.Tolerance != nil && t.Kind != "range" {
			add(path+".tolerance", "kind", "Tolerance is only allowed for ranges.")
		}
		bound(path+".tolerance", t.Tolerance, 0, 0.5)
		threshold := 0
		if t.When != nil {
			threshold = t.When.WorkoutMinutesMin
			if threshold < 1 || threshold > 600 {
				add(path+".when.workout_minutes_min", "bounds", "Threshold must be between 1 and 600 minutes.")
			}
			if period(t) != "day" {
				add(path+".when", "period", "Conditions are only allowed for day targets.")
			}
		}
		key := identity{t.Metric, period(t), threshold}
		if seenTargets[key] {
			add(path, "duplicate", "Metric, period and threshold must be unique.")
		}
		seenTargets[key] = true
		count := 0
		for _, v := range []*float64{t.Value.Abs, t.Value.PerKg, t.Value.EnergyFrac, t.Value.Per1000Kcal, t.Value.OfEnergy} {
			if v != nil {
				count++
			}
		}
		if count != 1 {
			add(path+".value", "one_value", "Value must hold exactly one form.")
		}
		max := metricMaximum(m.Unit)
		if period(t) == "week" {
			max *= 7
		}
		bound(path+".value.abs", t.Value.Abs, 0, max)
		bound(path+".value.per_kg", t.Value.PerKg, 0, 10)
		bound(path+".value.energy_frac", t.Value.EnergyFrac, 0, 1)
		bound(path+".value.per_1000kcal", t.Value.Per1000Kcal, 0, 200)
		bound(path+".value.of_energy", t.Value.OfEnergy, 0.3, 2)
		if t.Value.EnergyFrac != nil && m.EnergyFactor == 0 {
			add(path+".value.energy_frac", "metric", "This metric has no energy factor.")
		}
		if t.Value.OfEnergy != nil && t.Metric != "kcal" {
			add(path+".value.of_energy", "metric", "Of energy is only allowed for kcal.")
		}
	}
	if len(errors) == 0 {
		warnings = warn(doc, year)
	}
	return
}

func metricMaximum(unit string) float64 {
	switch unit {
	case "kcal":
		return 8000
	case "ml":
		return 10000
	case "mg":
		return 1500
	default:
		return 1000
	}
}

func warn(doc Doc, year int) []Issue {
	var warnings []Issue
	add := func(path, code, msg string) { warnings = append(warnings, Issue{path, code, msg}) }
	if p := doc.Profile; p != nil {
		if p.BirthYear != nil && year-*p.BirthYear < 18 {
			add("profile.birth_year", "minor", "Profile age is under 18.")
		}
		if p.Sex != "" && p.BirthYear != nil && p.HeightCm != nil && p.WeightKg != nil && doc.Energy != nil {
			offset := -78.0
			if p.Sex == "male" {
				offset = 5
			}
			if p.Sex == "female" {
				offset = -161
			}
			bmr := 10**p.WeightKg + 6.25**p.HeightCm - 5*float64(year-*p.BirthYear) + offset
			if *doc.Energy.BaselineKcal < bmr {
				add("energy.baseline_kcal", "energy_below_bmr", "Baseline energy is below the Mifflin-St Jeor basal rate.")
			}
		}
	}
	mass, energy := massFor(doc, Input{}), energyFor(doc, Input{})
	for i, t := range doc.Targets {
		m, _ := metricInfo(doc, t.Metric)
		v, _, _ := resolve(t, m, mass, energy)
		if v == nil {
			continue
		}
		daily := *v
		if period(t) == "week" {
			daily /= 7
		}
		path := fmt.Sprintf("targets[%d]", i)
		switch t.Metric {
		case "protein_g":
			if mass != nil && daily < 0.6**mass {
				add(path, "protein_low", "Protein target is below 0.6 g per kg per day.")
			}
			if mass != nil && daily > 3**mass {
				add(path, "protein_high", "Protein target is above 3 g per kg per day.")
			}
		case "kcal":
			if energy != nil && daily < 0.75**energy {
				add(path, "deficit_high", "Energy target is below 75 percent of baseline energy.")
			}
		case "fiber_g":
			if t.Kind == "floor" && daily < 10 {
				add(path, "fiber_low", "Fibre floor is below 10 g per day.")
			}
		case "sat_fat_g":
			if t.Kind == "cap" && energy != nil && daily*9 > 0.15**energy {
				add(path, "sat_fat_high", "Saturated fat cap exceeds 15 percent of energy.")
			}
		}
	}
	return warnings
}
