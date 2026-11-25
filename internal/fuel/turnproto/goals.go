package turnproto

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Provider goals use required nullable keys for C2's optional fields.
// A proposal is normalized to the ordinary sparse C2 document after validation.
func goalsSchema() fields {
	optionalText := func(n int) fields { s := str(n); s["minLength"] = 0; return nullable(s) }
	metric := obj(fields{"id": fields{"type": "string", "pattern": `^x_[a-z0-9_]{1,24}$`}, "label": str(24), "unit": enum("g", "mg", "ml", "count", "servings"), "describe": str(200)})
	value := obj(fields{"abs": nullable(number(0, 7000000)), "per_kg": nullable(number(0, 10)), "energy_frac": nullable(number(0, 1)), "per_1000kcal": nullable(number(0, 200)), "of_energy": nullable(number(.3, 2))})
	target := obj(fields{"metric": str(128), "kind": enum("floor", "cap", "range"), "value": value, "tolerance": nullable(number(0, .5)), "period": nullable(enum("day", "week")), "when": nullable(obj(fields{"workout_minutes_min": integer(1, 600)}))})
	return obj(fields{
		"schema": enum("fuel.goals/1"), "updated": nullable(dateSchema()), "tz": nullable(str(128)),
		"eating_window": nullable(obj(fields{"start": fields{"type": "string", "pattern": `^([01][0-9]|2[0-3]):[0-5][0-9]$`}, "end": fields{"type": "string", "pattern": `^([01][0-9]|2[0-3]):[0-5][0-9]$`}})),
		"profile":       nullable(obj(fields{"sex": nullable(enum("male", "female", "other")), "birth_year": nullable(integer(1900, 9999)), "height_cm": nullable(number(100, 250)), "weight_kg": nullable(number(30, 300)), "reference_weight_kg": nullable(number(30, 300))})),
		"energy":        nullable(obj(fields{"mode": enum("fixed", "baseline_plus_workouts"), "baseline_kcal": number(800, 6000), "basis": optionalText(500)})),
		"metrics":       nullable(array(metric, 0, 8)), "targets": nullable(array(target, 0, 24)), "notes": optionalText(500),
	})
}
func validateGoals(raw json.RawMessage, c Context) error {
	if len(raw) > 64*1024 {
		return issue("document", "size", "goals document exceeds 64 KiB")
	}
	var doc map[string]any
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if err := d.Decode(&doc); err != nil {
		return issue("document", "goals", "invalid goals document")
	}
	if z, ok := doc["tz"].(string); ok && (z == "Local" || z != "UTC" && !c.TimeZones[z]) {
		return issue("document.tz", "timezone", "timezone was not validated by caller")
	}
	if w, ok := doc["eating_window"].(map[string]any); ok && w["start"].(string) >= w["end"].(string) {
		return issue("document.eating_window", "window", "start must precede end")
	}
	if p, ok := doc["profile"].(map[string]any); ok {
		if y, ok := p["birth_year"].(json.Number); ok {
			year, _ := y.Float64()
			today, _ := time.Parse("2006-01-02", c.Today)
			if year > float64(today.Year()) {
				return issue("document.profile.birth_year", "bounds", "birth year is in the future")
			}
		}
	}
	definitions := map[string]string{}
	if ms, ok := doc["metrics"].([]any); ok {
		for _, v := range ms {
			m := v.(map[string]any)
			id := m["id"].(string)
			if _, ok := definitions[id]; ok {
				return issue("document.metrics", "duplicate", "duplicate metric")
			}
			definitions[id] = m["unit"].(string)
			if old, ok := c.Metrics[id]; ok && (old.Unit != m["unit"] || old.Describe == "" || old.Describe != m["describe"]) {
				return issue("document.metrics", "meaning", "retained metric meaning cannot change or lack metadata")
			}
		}
	}
	seen := map[string]bool{}
	if ts, ok := doc["targets"].([]any); ok {
		for _, v := range ts {
			t := v.(map[string]any)
			metric := t["metric"].(string)
			unit, custom := definitions[metric]
			if !custom && !contains(fixedMetricIDs(), metric) {
				return issue("document.targets", "metric", "undefined target metric")
			}
			kind := t["kind"].(string)
			if t["tolerance"] != nil && kind != "range" {
				return issue("document.targets", "tolerance", "tolerance only applies to a range")
			}
			period := "day"
			if p, ok := t["period"].(string); ok {
				period = p
			}
			threshold := "none"
			if w, ok := t["when"].(map[string]any); ok {
				if period != "day" {
					return issue("document.targets", "when", "conditional target must be daily")
				}
				thresholdValue, _ := w["workout_minutes_min"].(json.Number).Float64()
				threshold = strconv.FormatFloat(thresholdValue, 'f', -1, 64)
			}
			key := metric + ":" + period + ":" + threshold
			if seen[key] {
				return issue("document.targets", "duplicate", "duplicate target threshold")
			}
			seen[key] = true
			value := t["value"].(map[string]any)
			form := ""
			number := float64(0)
			for k, v := range value {
				if v != nil {
					if form != "" {
						return issue("document.targets.value", "form", "exactly one target value form is required")
					}
					form = k
					number, _ = v.(json.Number).Float64()
				}
			}
			if form == "" {
				return issue("document.targets.value", "form", "target has no value")
			}
			if form == "of_energy" && metric != "kcal" {
				return issue("document.targets.value", "form", "of_energy requires kcal")
			}
			if form == "energy_frac" && !contains([]string{"protein_g", "carbs_g", "net_carbs_g", "sugar_g", "fat_g", "sat_fat_g", "alcohol_g"}, metric) {
				return issue("document.targets.value", "form", "metric has no energy conversion")
			}
			if form == "abs" {
				max := float64(1000)
				switch metric {
				case "kcal":
					max = 8000
				case "water_ml":
					max = 10000
				case "caffeine_mg":
					max = 1500
				}
				if custom {
					switch unit {
					case "ml":
						max = 10000
					case "mg":
						max = 1500
					case "g", "count", "servings":
						max = 1000
					}
				}
				if period == "week" {
					max *= 7
				}
				if number > max {
					return issue("document.targets.value", "bounds", "absolute target exceeds its metric maximum")
				}
			}
		}
	}
	return nil
}
func sparseGoals(raw json.RawMessage) json.RawMessage {
	var v any
	_ = json.Unmarshal(raw, &v)
	var clean func(any) any
	clean = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, v := range x {
				if v == nil {
					delete(x, k)
				} else {
					x[k] = clean(v)
				}
			}
			return x
		case []any:
			for i, v := range x {
				x[i] = clean(v)
			}
			return x
		}
		return v
	}
	b, _ := json.Marshal(clean(v))
	return b
}

func textLength(s string) int { return utf8.RuneCountInString(s) }
