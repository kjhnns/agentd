package goals

import (
	"encoding/json"
	"fmt"
	"sort"
)

// FromTargetsV2 converts known settings and reports every unrepresented key.
// Notes identify an entire discarded subtree at its first unrepresented key.
// Split absolute targets use rest. Training has no equivalent threshold.
// Null carbohydrate classes cannot suppress lower thresholds in this schema.
func FromTargetsV2(raw []byte) (Doc, []string, error) {
	if len(raw) > MaxDocumentBytes {
		return Doc{}, nil, ErrDocumentTooLarge
	}
	c := &conversion{}
	root := c.object(raw, "")
	var schema int
	c.take(root, "schema", "schema", &schema)
	if schema != 2 {
		return Doc{}, c.notes, fmt.Errorf("targets: schema must be 2")
	}
	doc := Doc{Schema: Schema}
	c.take(root, "tz", "tz", &doc.TZ)
	var mass *float64
	c.take(root, "reference_mass_kg", "reference_mass_kg", &mass)
	if mass != nil {
		doc.Profile = &Profile{ReferenceWeightKg: mass}
	}
	for _, item := range []struct{ key, metric, kind, period string }{
		{"protein_g", "protein_g", "floor", ""}, {"fiber_g", "fiber_g", "floor", ""},
		{"water_ml", "water_ml", "floor", ""}, {"caffeine_mg", "caffeine_mg", "cap", ""},
		{"alcohol_g_week", "alcohol_g", "cap", "week"},
	} {
		m := c.child(root, item.key, item.key)
		v := c.absolute(m, item.key, item.kind)
		if v != nil {
			doc.Targets = append(doc.Targets, Target{Metric: item.metric, Kind: item.kind, Period: item.period, Value: Value{Abs: v}})
		}
		c.remaining(m, item.key)
	}
	sat := c.child(root, "sat_fat_g", "sat_fat_g")
	var frac *float64
	c.take(sat, "energy_frac", "sat_fat_g.energy_frac", &frac)
	if frac != nil {
		c.kind(sat, "sat_fat_g", "budget")
		doc.Targets = append(doc.Targets, Target{Metric: "sat_fat_g", Kind: "cap", Value: Value{EnergyFrac: frac}})
	} else if v := c.absolute(sat, "sat_fat_g", "cap"); v != nil {
		doc.Targets = append(doc.Targets, Target{Metric: "sat_fat_g", Kind: "cap", Value: Value{Abs: v}})
	}
	c.remaining(sat, "sat_fat_g")
	kcal := c.child(root, "kcal", "kcal")
	if v := c.absolute(kcal, "kcal", "pace"); v != nil {
		doc.Energy = &Energy{Mode: "baseline_plus_workouts", BaselineKcal: v}
		doc.Targets = append(doc.Targets, Target{Metric: "kcal", Kind: "range", Value: Value{OfEnergy: number(1)}})
	}
	c.remaining(kcal, "kcal")
	carbs := c.child(root, "carbs_g", "carbs_g")
	c.kind(carbs, "carbs_g", "floor")
	var unit string
	if c.take(carbs, "unit", "carbs_g.unit", &unit) && unit != "total" {
		c.note("carbs_g.unit", "converted to total carbohydrate")
	}
	rates := c.child(carbs, "g_per_kg", "carbs_g.g_per_kg")
	minutes := c.child(carbs, "class_minutes", "carbs_g.class_minutes")
	for _, class := range []string{"low", "moderate", "long"} {
		var rate *float64
		c.take(rates, class, "carbs_g.g_per_kg."+class, &rate)
		var threshold *int
		if class != "low" {
			c.take(minutes, class, "carbs_g.class_minutes."+class, &threshold)
		}
		if rate == nil {
			if threshold != nil {
				c.note("carbs_g.g_per_kg."+class, "null class cannot suppress a lower target; lower thresholds may apply")
			}
			continue
		}
		t := Target{Metric: "carbs_g", Kind: "floor", Value: Value{PerKg: rate}}
		if class != "low" {
			if threshold == nil {
				c.note("carbs_g.g_per_kg."+class, "omitted because class minutes are absent")
				continue
			}
			t.When = &When{WorkoutMinutesMin: *threshold}
		}
		doc.Targets = append(doc.Targets, t)
	}
	c.remaining(rates, "carbs_g.g_per_kg")
	c.remaining(minutes, "carbs_g.class_minutes")
	c.remaining(carbs, "carbs_g")
	levers := c.child(root, "levers", "levers")
	refs := c.child(levers, "reference", "levers.reference")
	for _, lever := range []struct{ key, label, describe string }{
		{"psyllium_g", "Psyllium", "Grams of psyllium husk product in the logged item."},
		{"beta_glucan_g", "Beta-glucan", "Grams of oat or barley beta-glucan in the logged item. Prefer label or stated amounts; otherwise use supplied estimator factors, or leave unknown without them."},
		{"nuts_g", "Nuts", "Grams of tree nuts (almond, walnut, hazelnut, cashew, pistachio, pecan, macadamia, Brazil nut), whole, chopped or as 100% nut butter, in the item. Exclude peanuts and seeds (0)."},
		{"pulses_g", "Pulses", "Cooked-equivalent grams of beans, lentils, chickpeas and dried peas in the logged item. Exclude soy foods (0); count their protein as plant protein. Convert dry weights only with a supplied factor."},
		{"plant_protein_g", "Plant protein", "Grams of the item's protein from plants (pulses, soy, nuts, seeds, grains, plant protein powder). Equals protein_g when no protein comes from animals."},
	} {
		var v *float64
		c.take(refs, lever.key, "levers.reference."+lever.key, &v)
		if v == nil {
			continue
		}
		id := "x_" + lever.key
		doc.Metrics = append(doc.Metrics, Metric{ID: id, Label: lever.label, Unit: "g", Describe: lever.describe})
		doc.Targets = append(doc.Targets, Target{Metric: id, Kind: "floor", Value: Value{Abs: v}})
	}
	c.remaining(refs, "levers.reference")
	c.remaining(levers, "levers")
	// Energy settings have no equivalent in the baseline-plus-workouts model.
	energy := c.child(root, "energy", "energy")
	c.remaining(energy, "energy")
	c.remaining(root, "")
	sort.Strings(c.notes)
	if c.err != nil {
		return doc, c.notes, c.err
	}
	if issues, _ := Validate(doc); len(issues) != 0 {
		return doc, c.notes, fmt.Errorf("converted targets: %s: %s", issues[0].Path, issues[0].Message)
	}
	return doc, c.notes, nil
}

type conversion struct {
	notes []string
	err   error
}

func (c *conversion) note(path, reason string) { c.notes = append(c.notes, path+": "+reason) }

func (c *conversion) object(raw []byte, path string) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		if c.err == nil {
			c.err = fmt.Errorf("targets %s: %w", path, err)
		}
	}
	return m
}

func (c *conversion) child(m map[string]json.RawMessage, key, path string) map[string]json.RawMessage {
	raw, ok := m[key]
	if !ok {
		return nil
	}
	delete(m, key)
	return c.object(raw, path)
}

func (c *conversion) take(m map[string]json.RawMessage, key, path string, out any) bool {
	raw, ok := m[key]
	if !ok {
		return false
	}
	delete(m, key)
	if err := json.Unmarshal(raw, out); err != nil && c.err == nil {
		c.err = fmt.Errorf("targets %s: %w", path, err)
	}
	return true
}

func (c *conversion) kind(m map[string]json.RawMessage, path, expected string) {
	var kind string
	if c.take(m, "kind", path+".kind", &kind) && kind != expected {
		c.note(path+".kind", "converted to "+expected)
	}
}

func (c *conversion) absolute(m map[string]json.RawMessage, path, kind string) *float64 {
	c.kind(m, path, kind)
	var value *float64
	if c.take(m, "value", path+".value", &value) {
		return value
	}
	c.take(m, "rest", path+".rest", &value)
	return value
}

func (c *conversion) remaining(m map[string]json.RawMessage, prefix string) {
	for key := range m {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		c.note(path, "not represented in goals")
	}
}
