package turnproto

import (
	"fmt"
	"math"
	"strings"
)

func fixedMetricIDs() []string {
	return []string{"kcal", "protein_g", "carbs_g", "net_carbs_g", "fat_g", "sat_fat_g", "fiber_g", "sugar_g", "water_ml", "caffeine_mg", "alcohol_g"}
}

var customMax = map[string]float64{"g": 5000, "mg": 1000000, "ml": 5000, "count": 10000, "servings": 1000}
var densityBounds = map[string][2]float64{"leafy_vegetable": {0, .4}, "vegetable": {0, 1.2}, "fruit": {0, 1.8}, "meat_fish": {.5, 5}, "dairy": {.2, 5}, "grain_starch": {.5, 5.5}, "nuts_seeds": {4, 7.5}, "oil_fat": {2.5, 9.2}}

func ptr(v float64) *float64 { return &v }
func val(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// round matches the stored tenth format at binary floating-point ties.
func round(v float64) float64 {
	return math.Copysign(math.Floor(math.Abs(v)*10+0.5+1e-9)/10, v)
}
func finite(v float64) bool   { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func NameKey(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }
func activeIDs(c Context) []string {
	ids := []string{}
	for id, m := range c.Metrics {
		if m.Active {
			ids = append(ids, id)
		}
	}
	return ids
}
func nutrientPointers(n *Nutrients) []**float64 {
	return []**float64{&n.NetCarbsG, &n.FiberG, &n.SugarG, &n.CaffeineMG, &n.AlcoholG}
}
func leverPointers(l *LegacyLevers) []**float64 {
	if l == nil {
		return nil
	}
	return []**float64{&l.PsylliumG, &l.BetaGlucanG, &l.NutsG, &l.PulsesG, &l.PlantProteinG}
}
func scaleNutrients(n *Nutrients, f float64) {
	n.Kcal = round(n.Kcal * f)
	n.ProteinG = round(n.ProteinG * f)
	n.CarbsG = round(n.CarbsG * f)
	n.FatG = round(n.FatG * f)
	n.SatFatG = round(n.SatFatG * f)
	for _, p := range nutrientPointers(n) {
		if *p != nil {
			*p = ptr(round(**p * f))
		}
	}
}
func scaleFood(in Food, f float64) Food {
	out := clone(in)
	scaleNutrients(&out.Nutrients, f)
	for _, p := range []**float64{&out.PortionG, &out.VolumeML} {
		if *p != nil {
			*p = ptr(round(**p * f))
		}
	}
	for k, v := range out.Custom {
		if v != nil {
			out.Custom[k] = ptr(*v * f)
		}
	}
	for _, p := range leverPointers(out.Levers) {
		if *p != nil {
			*p = ptr(round(**p * f))
		}
	}
	return out
}
func normalizedFood(in Food, c Context) (Food, error) {
	f := clone(in)
	f.Item, f.Assumption = cleanName(f.Item, f.Assumption)
	if f.StapleKey != nil {
		staple, ok := c.Staples[*f.StapleKey]
		if !ok {
			return Food{}, issue("staple_key", "staple", "unknown staple")
		}
		if f.PortionG == nil {
			return Food{}, issue("portion_g", "staple", "staple needs a weight")
		}
		label := clone(staple.Per100G)
		factor := *f.PortionG / 100
		if staple.CarbsBasis != "" && staple.CarbsBasis != "total" && staple.CarbsBasis != "available" {
			return Food{}, issue("staple_key", "context", "invalid staple carb basis")
		}
		if staple.CarbsBasis == "available" {
			label.NetCarbsG = ptr(label.CarbsG)
			label.CarbsG += val(label.FiberG)
		} else {
			label.NetCarbsG = ptr(math.Max(0, label.CarbsG-val(label.FiberG)))
		}
		if err := foodBounds(label, c, false); err != nil {
			return Food{}, err
		}
		label = scaleFood(label, factor)
		f.Nutrients = label.Nutrients
		f.Kind = label.Kind
		for id := range f.Custom {
			if value, ok := label.Custom[id]; ok && value != nil {
				f.Custom[id] = value
			}
		}
		if label.Levers != nil {
			if f.Levers == nil {
				f.Levers = &LegacyLevers{}
			}
			dst, src := leverPointers(f.Levers), leverPointers(label.Levers)
			for i, p := range src {
				if *p != nil {
					*dst[i] = *p
				}
			}
			if label.Levers.BrewMethod != nil {
				f.Levers.BrewMethod = label.Levers.BrewMethod
			}
		}
	}
	if f.NetCarbsG == nil {
		f.NetCarbsG = ptr(math.Max(0, f.CarbsG-val(f.FiberG)))
	}
	if err := foodBounds(f, c, true); err != nil {
		return Food{}, err
	}
	// A scale reading constrains estimates. Exact copies keep source provenance.
	if f.ScaleG != nil && (f.PortionG == nil || *f.PortionG > *f.ScaleG) {
		return Food{}, issue("scale_g", "scale", "edible portion exceeds or omits the scale reading")
	}
	normalizeLevers(&f, c)
	f = scaleFood(f, 1)
	if f.ScaleG != nil {
		f.ScaleG = ptr(round(*f.ScaleG))
	}
	if f.VolumeML != nil && *f.VolumeML <= 0 {
		return Food{}, issue("volume_ml", "rounding", "known volume must round to a positive amount; use null for absent volume")
	}
	if f.PortionG != nil && *f.PortionG <= 0 {
		return Food{}, issue("portion_g", "rounding", "portion rounds to zero")
	}
	return f, nil
}
func foodBounds(f Food, c Context, activeOnly bool) error {
	if strings.TrimSpace(f.Item) != f.Item || f.Item == "" || textLength(f.Item) > 200 || !contains([]string{"food", "drink", "supplement"}, f.Kind) {
		return issue("item", "food", "food name or kind is invalid")
	}
	bound := func(v float64, lo, hi float64) bool { return finite(v) && v >= lo && v <= hi }
	if !bound(f.Kcal, 0, 3000) {
		return issue("kcal", "bounds", "kcal out of bounds")
	}
	for _, v := range []float64{f.ProteinG, f.CarbsG, f.FatG, f.SatFatG} {
		if !bound(v, 0, 300) {
			return issue("nutrients", "bounds", "nutrient grams out of bounds")
		}
	}
	if f.SugarG != nil && *f.SugarG > f.CarbsG {
		return issue("sugar_g", "bounds", "sugar cannot exceed total carbohydrate")
	}
	for _, v := range []*float64{f.NetCarbsG, f.FiberG, f.SugarG, f.AlcoholG} {
		if v != nil && !bound(*v, 0, 300) {
			return issue("nutrients", "bounds", "nullable grams out of bounds")
		}
	}
	for _, p := range []struct {
		v        *float64
		max      float64
		positive bool
	}{{f.PortionG, 5000, true}, {f.VolumeML, 5000, false}, {f.CaffeineMG, 1000, false}, {f.ScaleG, 5000, true}} {
		if p.v != nil && (!bound(*p.v, 0, p.max) || (p.positive && *p.v <= 0)) {
			return issue("amount", "bounds", "amount out of bounds")
		}
	}
	for _, p := range leverPointers(f.Levers) {
		if *p != nil && !bound(**p, 0, 5000) {
			return issue("levers", "bounds", "lever out of bounds")
		}
	}
	if f.Levers != nil && f.Levers.BrewMethod != nil && !contains([]string{"filtered", "unfiltered", "espresso", "instant", "unknown"}, *f.Levers.BrewMethod) {
		return issue("levers", "enum", "invalid brew method")
	}
	if activeOnly {
		for id, m := range c.Metrics {
			if m.Active {
				if _, ok := f.Custom[id]; !ok {
					return issue("custom", "custom", "missing active metric")
				}
			}
		}
	}
	for id, v := range f.Custom {
		m, ok := c.Metrics[id]
		max, unitOK := customMax[m.Unit]
		if !ok || !unitOK || (activeOnly && !m.Active) {
			return issue("custom", "custom", "unknown or inactive metric")
		}
		if v != nil && !bound(*v, 0, max) {
			return issue("custom."+id, "bounds", "custom value out of bounds")
		}
	}
	return nil
}
func plausibility(f Food) string {
	calc := 4*f.ProteinG + 4*f.CarbsG + 9*f.FatG + 7*val(f.AlcoholG)
	if d := math.Abs(f.Kcal - calc); d > 40 && d > .25*math.Max(f.Kcal, calc) {
		return "energy does not match macros"
	}
	if f.SatFatG > f.FatG+.5 {
		return "saturated fat exceeds fat"
	}
	if f.PortionG == nil || *f.PortionG <= 0 {
		return ""
	}
	g := *f.PortionG
	if f.ProteinG+f.CarbsG+f.FatG > g*1.05+1 {
		return "macros exceed portion mass"
	}
	density := f.Kcal / g
	if density > 9.2 {
		return "energy density exceeds pure fat"
	}
	if b, ok := densityBounds[f.FoodClass]; ok && f.Kcal > 15 && f.Kind != "drink" && f.Kind != "supplement" {
		if density < b[0] || density > b[1] {
			return "energy density outside food class"
		}
	}
	return ""
}
func hardPlausibility(f Food) string {
	if f.SatFatG > f.FatG+.5 {
		return "saturated fat exceeds fat"
	}
	if f.PortionG != nil && *f.PortionG > 0 {
		if f.ProteinG+f.CarbsG+f.FatG > *f.PortionG*1.05+1 {
			return "macros exceed portion mass"
		}
		if f.Kcal / *f.PortionG > 9.2 {
			return "energy density exceeds pure fat"
		}
	}
	return ""
}
func fillActive(f *Food, c Context) {
	if f.Custom == nil {
		f.Custom = map[string]*float64{}
	}
	for id, m := range c.Metrics {
		if m.Active {
			if _, ok := f.Custom[id]; !ok {
				f.Custom[id] = nil
			}
		}
	}
}

// Totals retains unknown counts independently of sums of known values.
type Totals struct {
	Values  map[string]float64
	Unknown map[string]int
}

func totals(items []Item, c Context) Totals {
	t := Totals{map[string]float64{}, map[string]int{}}
	ids := fixedMetricIDs()
	for id, m := range c.Metrics {
		if m.Active {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		t.Values[id] = 0
		t.Unknown[id] = 0
	}
	for _, it := range items {
		f := it.Food
		values := map[string]*float64{"kcal": ptr(f.Kcal), "protein_g": ptr(f.ProteinG), "carbs_g": ptr(f.CarbsG), "fat_g": ptr(f.FatG), "sat_fat_g": ptr(f.SatFatG), "net_carbs_g": f.NetCarbsG, "fiber_g": f.FiberG, "sugar_g": f.SugarG, "caffeine_mg": f.CaffeineMG, "alcohol_g": f.AlcoholG, "water_ml": ptr(0)}
		if f.Kind == "drink" {
			values["water_ml"] = f.VolumeML
		}
		for id, m := range c.Metrics {
			if m.Active {
				values[id] = f.Custom[id]
			}
		}
		for _, id := range ids {
			if v := values[id]; v == nil {
				t.Unknown[id]++
			} else {
				t.Values[id] += *v
			}
		}
	}
	for _, id := range fixedMetricIDs() {
		t.Values[id] = round(t.Values[id])
	}
	return t
}
func pathError(op string, err error) Issue {
	if e, ok := err.(Issue); ok {
		e.Path = "operations." + op + "." + e.Path
		return e
	}
	return issue("operations."+op, "invalid", fmt.Sprint(err))
}

// cleanName moves bracketed details out of the display name.
func cleanName(name, assumption string) (string, string) {
	out, detail := []rune{}, []rune{}
	depth := 0
	for _, r := range name {
		switch r {
		case '(', '[', '{':
			depth++
			if depth > 1 {
				detail = append(detail, r)
			}
		case ')', ']', '}':
			if depth > 0 {
				depth--
				if depth > 0 {
					detail = append(detail, r)
				} else {
					detail = append(detail, ' ')
				}
			}
		default:
			if depth > 0 {
				detail = append(detail, r)
			} else {
				out = append(out, r)
			}
		}
	}
	name = strings.Join(strings.Fields(string(out)), " ")
	if len([]rune(name)) > 48 {
		if i := strings.IndexByte(name, ','); i >= 0 {
			detail = append(detail, []rune(name[i+1:])...)
			name = strings.TrimSpace(name[:i])
		}
	}
	if (assumption == "" || assumption == "none") && strings.TrimSpace(string(detail)) != "" {
		assumption = strings.TrimSpace(string(detail))
	}
	return name, assumption
}

// Apply legacy lever checks before storage without inspecting the item name.
func normalizeLevers(f *Food, c Context) {
	l := f.Levers
	if l == nil {
		return
	}
	if f.PortionG != nil {
		for _, p := range []**float64{&l.PsylliumG, &l.NutsG} {
			if *p != nil && **p > *f.PortionG*1.05 {
				*p = nil
			}
		}
		if l.PulsesG != nil && *l.PulsesG > *f.PortionG*math.Max(1.05, c.PulsesDryToCooked*1.1) {
			l.PulsesG = nil
		}
	}
	if l.BetaGlucanG != nil && f.FiberG != nil && *l.BetaGlucanG > *f.FiberG+.5 {
		l.BetaGlucanG = nil
	}
	if l.PlantProteinG != nil && *l.PlantProteinG > f.ProteinG+.5 {
		l.PlantProteinG = nil
	}
	if f.Kind != "drink" {
		l.BrewMethod = nil
	} else if l.BrewMethod != nil && *l.BrewMethod == "unknown" && c.CoffeeDefaultBrew != "" {
		method := c.CoffeeDefaultBrew
		l.BrewMethod = &method
	}
}
