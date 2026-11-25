package goals

import (
	"fmt"
	"math"
)

func massFor(doc Doc, in Input) *float64 {
	if doc.Profile != nil && doc.Profile.ReferenceWeightKg != nil {
		return doc.Profile.ReferenceWeightKg
	}
	if in.WeightKg != nil {
		return in.WeightKg
	}
	if doc.Profile != nil {
		return doc.Profile.WeightKg
	}
	return nil
}

func energyFor(doc Doc, in Input) *float64 {
	if doc.Energy == nil || doc.Energy.BaselineKcal == nil {
		return nil
	}
	e := *doc.Energy.BaselineKcal
	if doc.Energy.Mode == "baseline_plus_workouts" {
		e += in.WorkoutKcal
	}
	return number(e)
}

// ResolveTarget uses the evaluator's inputs for validation and evaluation.
func ResolveTarget(doc Doc, t Target, in Input) (*float64, string, string) {
	m, _ := metricInfo(doc, t.Metric)
	mass := massFor(doc, in)
	if t.Metric == "kcal" {
		mass = in.WeightKg
		if mass == nil && doc.Profile != nil {
			mass = doc.Profile.ReferenceWeightKg
		}
	}
	return resolve(t, m, mass, energyFor(doc, in))
}

// Evaluate resolves applicable targets. Input sums already belong to Date.
func Evaluate(doc Doc, in Input) Result {
	result := Result{EnergyKcal: energyFor(doc, in), States: []State{}}
	type key struct{ metric, period string }
	chosen := map[key]int{}
	for i, t := range doc.Targets {
		if t.When != nil && in.WorkoutMinutes < float64(t.When.WorkoutMinutesMin) {
			continue
		}
		k := key{t.Metric, period(t)}
		prev, ok := chosen[k]
		if !ok || (t.When != nil && (doc.Targets[prev].When == nil || t.When.WorkoutMinutesMin > doc.Targets[prev].When.WorkoutMinutesMin)) {
			chosen[k] = i
		}
	}
	for i, t := range doc.Targets {
		if selected, ok := chosen[key{t.Metric, period(t)}]; !ok || selected != i {
			continue
		}
		m, _ := metricInfo(doc, t.Metric)
		s := State{Metric: t.Metric, Label: m.Label, Unit: m.Unit, Kind: t.Kind, Period: period(t), Consumed: in.Intake[t.Metric], UnknownItems: in.Unknown[t.Metric]}
		if s.Period == "week" {
			s.Consumed = in.WeekIntake[t.Metric]
		}
		v, basis, reason := ResolveTarget(doc, t, in)
		s.Basis, s.Unresolved = basis, reason
		if v != nil {
			tolerance := .1
			if t.Tolerance != nil {
				tolerance = *t.Tolerance
			}
			if floor, ok := safetyFloor(doc, in); ok && t.Metric == "kcal" && (t.Kind == "cap" || t.Kind == "range") {
				if period(t) == "week" {
					floor *= 7
				}
				top := *v
				if t.Kind == "range" {
					top *= 1 + tolerance
				}
				if top < floor || math.Round(top) < floor {
					top = math.Ceil(floor)
					adjusted := top
					if t.Kind == "range" {
						adjusted /= 1 + tolerance
					}
					v = number(adjusted)
					s.AdjustedForSafety = true
					s.Basis += ". Energy target adjusted for safety."
				}
			}
			s.Target = number(roundMetric(*v, m.Unit))
			s.Status = "ok"
			switch t.Kind {
			case "floor":
				if s.Consumed < *s.Target {
					s.Status = "under"
				}
			case "cap":
				if s.Consumed > *s.Target {
					s.Status = "over"
				}
			case "range":
				tolerance := 0.1
				if t.Tolerance != nil {
					tolerance = *t.Tolerance
				}
				s.Low, s.High = number(roundMetric(*v*(1-tolerance), m.Unit)), number(roundMetric(*v*(1+tolerance), m.Unit))
				if s.Consumed < *s.Low {
					s.Status = "under"
				} else if s.Consumed > *s.High {
					s.Status = "over"
				}
			}
			if s.Status == "ok" && s.UnknownItems > 0 && (s.Kind == "cap" || s.Kind == "range") {
				s.Status = "ok_incomplete"
			}
		}
		result.States = append(result.States, s)
	}
	return result
}

func resolve(t Target, m FixedMetric, mass, energy *float64) (*float64, string, string) {
	var value float64
	var basis string
	v := t.Value
	switch {
	case v.Abs != nil:
		value = *v.Abs
		basis = fmt.Sprintf("%g %s", value, m.Unit)
	case v.PerKg != nil:
		if mass == nil {
			return nil, "", "no_weight"
		}
		value = *v.PerKg * *mass
		basis = fmt.Sprintf("%g %s per kg x %g kg", *v.PerKg, m.Unit, *mass)
	case v.EnergyFrac != nil:
		if energy == nil {
			return nil, "", "no_energy"
		}
		value = *v.EnergyFrac * *energy / m.EnergyFactor
		basis = fmt.Sprintf("%g x %g kcal / %g kcal per g", *v.EnergyFrac, *energy, m.EnergyFactor)
	case v.Per1000Kcal != nil:
		if energy == nil {
			return nil, "", "no_energy"
		}
		value = *v.Per1000Kcal * *energy / 1000
		basis = fmt.Sprintf("%g %s per 1000 kcal x %g kcal", *v.Per1000Kcal, m.Unit, *energy)
	case v.OfEnergy != nil:
		if energy == nil {
			return nil, "", "no_energy"
		}
		value = *v.OfEnergy * *energy
		basis = fmt.Sprintf("%g x %g kcal", *v.OfEnergy, *energy)
	default:
		return nil, "", "invalid_value"
	}
	if period(t) == "week" && v.Abs == nil {
		value *= 7
		basis += " x 7 days"
	}
	return number(value), basis, ""
}

func roundMetric(v float64, unit string) float64 {
	switch unit {
	case "g":
		return math.Round(v*10) / 10
	case "kcal", "ml", "mg":
		return math.Round(v)
	default:
		return v
	}
}

// Current logged weight takes precedence over the interview weight for safety.
func safetyFloor(doc Doc, in Input) (float64, bool) {
	if doc.SafetyFacts == nil {
		return 0, false
	}
	f := *doc.SafetyFacts
	if f.Sex == nil {
		return 0, false
	}
	if in.WeightKg != nil {
		f.WeightKG = in.WeightKg
	}
	b := Basis(f)
	if !b.Complete {
		return 0, false
	}
	return math.Max(b.BMRKcal, 1200), true
}
