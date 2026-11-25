package goals

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Facts contains structured interview answers. Empty sex means declined.
// TZ comes from the account, never from a goal_facts operation.
type Facts struct {
	Aim                 *string  `json:"aim,omitempty"`
	Sex                 *string  `json:"sex,omitempty"`
	AgeYears            *int     `json:"age_years,omitempty"`
	HeightCM            *float64 `json:"height_cm,omitempty"`
	WeightKG            *float64 `json:"weight_kg,omitempty"`
	Activity            *string  `json:"activity,omitempty"`
	TrainingMinutesWeek *int     `json:"training_minutes_week,omitempty"`
	Pace                *string  `json:"pace,omitempty"`
	Diet                *string  `json:"diet,omitempty"`
	Constraints         *string  `json:"constraints,omitempty"`
	Notes               *string  `json:"notes,omitempty"`
	TZ                  string   `json:"-"`

	// WeightDate and Weights are read-time provenance, never interview statements.
	WeightDate string              `json:"-"`
	Weights    []WeightObservation `json:"-"`
}

type GoalBasis struct {
	Complete       bool     `json:"complete"`
	Missing        []string `json:"missing"`
	BMRKcal        float64  `json:"bmr_kcal,omitempty"`
	TDEEKcal       float64  `json:"tdee_kcal,omitempty"`
	Method         string   `json:"method"`
	ActivityFactor float64  `json:"activity_factor,omitempty"`
}

// CheckFacts checks structured values without reading message text.
func CheckFacts(f Facts) []Issue {
	var out []Issue
	bad := func(key string) { out = append(out, Issue{Path: key, Code: "bounds", Message: "invalid goal fact"}) }
	enum := func(key string, p *string, values ...string) {
		if p == nil {
			return
		}
		for _, v := range values {
			if *p == v {
				return
			}
		}
		bad(key)
	}
	enum("aim", f.Aim, "lose", "maintain", "gain", "performance", "health")
	enum("sex", f.Sex, "", "male", "female")
	enum("activity", f.Activity, "sedentary", "light", "moderate", "high")
	enum("pace", f.Pace, "slow", "normal", "fast")
	if f.AgeYears != nil && (*f.AgeYears < 18 || *f.AgeYears > 100) {
		bad("age_years")
	}
	for _, x := range []struct {
		key       string
		p         *float64
		low, high float64
	}{{"height_cm", f.HeightCM, 120, 230}, {"weight_kg", f.WeightKG, 30, 300}} {
		if x.p != nil && (math.IsNaN(*x.p) || math.IsInf(*x.p, 0) || *x.p < x.low || *x.p > x.high) {
			bad(x.key)
		}
	}
	if f.TrainingMinutesWeek != nil && (*f.TrainingMinutesWeek < 0 || *f.TrainingMinutesWeek > 10080) {
		bad("training_minutes_week")
	}
	for _, x := range []struct {
		key string
		p   *string
	}{{"diet", f.Diet}, {"constraints", f.Constraints}, {"notes", f.Notes}} {
		if x.p != nil && utf8.RuneCountInString(*x.p) > 500 {
			bad(x.key)
		}
	}
	return out
}

// MergeFacts replaces only supplied fields and rejects an invalid patch as a whole.
func MergeFacts(old, patch Facts) (Facts, []Issue) {
	if issues := CheckFacts(patch); len(issues) != 0 {
		return old, issues
	}
	if patch.Aim != nil {
		old.Aim = patch.Aim
	}
	if patch.Sex != nil {
		old.Sex = patch.Sex
	}
	if patch.AgeYears != nil {
		old.AgeYears = patch.AgeYears
	}
	if patch.HeightCM != nil {
		old.HeightCM = patch.HeightCM
	}
	if patch.WeightKG != nil {
		old.WeightKG = patch.WeightKG
	}
	if patch.Activity != nil {
		old.Activity = patch.Activity
	}
	if patch.TrainingMinutesWeek != nil {
		old.TrainingMinutesWeek = patch.TrainingMinutesWeek
	}
	if patch.Pace != nil {
		old.Pace = patch.Pace
	}
	if patch.Diet != nil {
		old.Diet = patch.Diet
	}
	if patch.Constraints != nil {
		old.Constraints = patch.Constraints
	}
	if patch.Notes != nil {
		old.Notes = patch.Notes
	}
	return old, nil
}

// Basis computes energy independently of the remaining interview questions.
func Basis(f Facts) GoalBasis {
	b := GoalBasis{Missing: []string{}, Method: "mifflin_st_jeor"}
	groups := [][]struct {
		key    string
		absent bool
	}{
		{{"aim", f.Aim == nil}},
		{{"sex", f.Sex == nil}, {"age_years", f.AgeYears == nil}, {"height_cm", f.HeightCM == nil}, {"weight_kg", f.WeightKG == nil}},
		{{"activity", f.Activity == nil}, {"pace", f.Pace == nil && f.Aim != nil && (*f.Aim == "lose" || *f.Aim == "gain")}},
	}
	for _, group := range groups {
		for _, x := range group {
			if x.absent {
				b.Missing = append(b.Missing, x.key)
			}
		}
		if len(b.Missing) > 0 {
			break
		}
	}
	if len(CheckFacts(f)) != 0 || f.Sex == nil || f.AgeYears == nil || f.HeightCM == nil || f.WeightKG == nil || f.Activity == nil {
		return b
	}
	b.ActivityFactor = map[string]float64{"sedentary": 1.2, "light": 1.375, "moderate": 1.55, "high": 1.725}[*f.Activity]
	offset := -78.0
	if f.Sex != nil && *f.Sex == "male" {
		offset = 5
	}
	if f.Sex != nil && *f.Sex == "female" {
		offset = -161
	}
	b.BMRKcal = 10**f.WeightKG + 6.25**f.HeightCM - 5*float64(*f.AgeYears) + offset
	b.TDEEKcal = b.BMRKcal * b.ActivityFactor
	b.Complete = true
	return b
}

// EnergyFloor rounds upward to 10 kcal so rounding never weakens the bound.
// Zero means the account has no complete valid basis.
func EnergyFloor(basis GoalBasis) float64 {
	if !basis.Complete {
		return 0
	}
	return math.Ceil(math.Max(1200, math.Max(basis.BMRKcal, .75*basis.TDEEKcal))/10) * 10
}

// Template returns the same minimal document for the same facts and basis.
func Template(f Facts, b GoalBasis) Doc {
	d := Doc{Schema: Schema, TZ: f.TZ}
	if !b.Complete {
		return d
	}
	d.Profile = &Profile{ReferenceWeightKg: f.WeightKG}
	aim, pace := "maintain", "normal"
	if f.Aim != nil {
		aim = *f.Aim
	}
	if f.Pace != nil {
		pace = *f.Pace
	}
	energy, kind := b.TDEEKcal, "range"
	if aim == "lose" {
		kind = "cap"
		energy *= 1 - map[string]float64{"slow": .1, "normal": .15, "fast": .2}[pace]
	}
	if aim == "gain" {
		kind = "floor"
		energy *= 1 + map[string]float64{"slow": .05, "normal": .1, "fast": .15}[pace]
	}
	energy = math.Min(8000, math.Round(energy/10)*10)
	// C2 bounds the baseline even when a valid formula exceeds it.
	baseline := math.Max(800, math.Min(6000, energy))
	d.Energy = &Energy{Mode: "fixed", BaselineKcal: number(baseline)}
	target := Target{Metric: "kcal", Kind: kind, Value: Value{Abs: number(energy)}, Period: "day"}
	if kind == "range" {
		low := math.Round(b.TDEEKcal*.95/10) * 10
		high := math.Round(b.TDEEKcal*1.05/10) * 10
		centre := (low + high) / 2
		target.Value.Abs = number(centre)
		target.Tolerance = number(math.Round((high-low)/(2*centre)*1000) / 1000)
	}
	protein := 1.2
	if aim == "lose" || aim == "gain" || aim == "performance" {
		protein = 1.6
	}
	d.Targets = []Target{target, {Metric: "protein_g", Kind: "floor", Value: Value{PerKg: number(protein)}, Period: "day"}, {Metric: "fiber_g", Kind: "floor", Value: Value{Per1000Kcal: number(14)}, Period: "day"}}
	if aim == "health" {
		d.Targets = append(d.Targets, Target{Metric: "sat_fat_g", Kind: "cap", Value: Value{EnergyFrac: number(.1)}, Period: "day"})
	}
	return d
}

// Summary renders every target from its document values, including conditions.
func Summary(d Doc) []string {
	out := []string{}
	for _, t := range d.Targets {
		m, _ := metricInfo(d, t.Metric)
		unit := m.Unit
		if unit == "count" {
			unit = ""
		}
		v := ""
		switch {
		case t.Value.Abs != nil:
			v = strings.TrimSpace(summaryNumber(*t.Value.Abs) + " " + unit)
		case t.Value.PerKg != nil:
			v = strings.TrimSpace(summaryNumber(*t.Value.PerKg)+" "+unit) + " per kg of reference weight"
		case t.Value.Per1000Kcal != nil:
			v = strings.TrimSpace(summaryNumber(*t.Value.Per1000Kcal)+" "+unit) + " per 1000 kcal"
		case t.Value.EnergyFrac != nil:
			v = summaryNumber(*t.Value.EnergyFrac*100) + "% of energy"
		case t.Value.OfEnergy != nil:
			v = summaryNumber(*t.Value.OfEnergy*100) + "% of energy"
		}
		if period(t) == "week" && t.Value.Abs == nil {
			v = "seven times " + v
		}
		lead := map[string]string{"floor": "at least", "cap": "at most", "range": "centred on"}[t.Kind]
		line := fmt.Sprintf("%s: %s %s per %s", m.Label, lead, v, period(t))
		if t.Kind == "range" {
			tol := .1
			if t.Tolerance != nil {
				tol = *t.Tolerance
			}
			if t.Value.Abs != nil {
				low, high := *t.Value.Abs*(1-tol), *t.Value.Abs*(1+tol)
				if t.Metric == "kcal" {
					low, high = math.Round(low/10)*10, math.Round(high/10)*10
				}
				bounds := strings.TrimSpace(summaryNumber(low) + " and " + summaryNumber(high) + " " + unit)
				line = fmt.Sprintf("%s: between %s per %s", m.Label, bounds, period(t))
				// A range with no tolerance is one number.
				if summaryNumber(low) == summaryNumber(high) {
					line = fmt.Sprintf("%s: %s per %s", m.Label, strings.TrimSpace(summaryNumber(low)+" "+unit), period(t))
				}
			} else {
				coefficient, suffix := 0.0, ""
				switch {
				case t.Value.PerKg != nil:
					coefficient, suffix = *t.Value.PerKg, unit+" per kg of reference weight"
				case t.Value.Per1000Kcal != nil:
					coefficient, suffix = *t.Value.Per1000Kcal, unit+" per 1000 kcal"
				case t.Value.EnergyFrac != nil:
					coefficient, suffix = *t.Value.EnergyFrac*100, "% of energy"
				case t.Value.OfEnergy != nil:
					coefficient, suffix = *t.Value.OfEnergy*100, "% of your energy budget"
				}
				bounds := summaryNumber(coefficient*(1-tol)) + " to " + summaryNumber(coefficient*(1+tol)) + " " + strings.TrimSpace(suffix)
				if tol == 0 {
					bounds = summaryNumber(coefficient) + " " + strings.TrimSpace(suffix)
				}
				bounds = strings.ReplaceAll(bounds, " %", "%")
				if t.Value.OfEnergy != nil && *t.Value.OfEnergy == 1 && tol > 0 {
					bounds = "within " + summaryNumber(tol*100) + "% of your energy budget"
				}
				if period(t) == "week" {
					bounds = "seven times " + bounds
				}
				line = fmt.Sprintf("%s: %s per %s", m.Label, bounds, period(t))
			}
		}
		if t.When != nil {
			line += fmt.Sprintf(" when workouts reach %d minutes", t.When.WorkoutMinutesMin)
		}
		out = append(out, line+".")
	}
	return out
}

func summaryNumber(value float64) string {
	return strconv.FormatFloat(math.Round(value*10)/10, 'f', -1, 64)
}
