package turnproto

import (
	"fmt"
	"math"
	"strings"
	"time"
)

type NewItem struct {
	OpID  string
	Index int
	Item  Item
}
type Step struct {
	OpID   string
	Kind   Kind
	ItemID string
	Before *Item
	After  *Item
}
type Preview struct {
	Plan   Plan
	Items  []Item
	Totals Totals
}
type DayChange struct {
	Before Totals
	After  Totals
}
type Result struct {
	NewItems      []NewItem
	Items         map[string]Item // Touched existing items, indexed by canonical identity.
	Removed       []string
	Steps         []Step
	Spreads       map[string]SaveDishes // Local operation IDs, awaiting caller allocation.
	Plans         map[string]Preview
	Proposals     map[string]ProposeGoals
	ConsumedPlans []string
	Days          map[string]DayChange // Only contributions of touched and new items.
	Checks        []Issue
	intents       []WriteIntent
}

// Simulate returns values, never persistence IDs. Daily changes are contributions
// of touched items, not complete account totals. The caller applies their deltas.
func Simulate(n *Normalized) (Result, []Issue) {
	if n == nil || !n.validated {
		return Result{}, []Issue{issue("$", "normalized", "validated list is required")}
	}
	return run(n, false)
}
func run(n *Normalized, normalize bool) (Result, []Issue) {
	c := n.context
	r := Result{Items: map[string]Item{}, Spreads: map[string]SaveDishes{}, Plans: map[string]Preview{}, Proposals: map[string]ProposeGoals{}, Days: map[string]DayChange{}}
	state := map[string]Item{}
	original := map[string]Item{}
	newNames := map[string]bool{}
	written := map[string]string{}
	bound := map[string]bool{}
	rawSpreads := map[string]SaveDishes{}
	fail := func(op string, e error) (Result, []Issue) { return Result{}, []Issue{pathError(op, e)} }
	get := func(ref ItemRef) (Item, error) {
		it, err := selected(ref, c, true)
		if err != nil {
			return Item{}, err
		}
		if contains(r.Removed, it.ID) {
			return Item{}, issue("target", "removed", "item was already removed")
		}
		if cur, ok := state[it.ID]; ok {
			return cur, nil
		}
		it = clone(it)
		if it.Share <= 0 || !finite(it.Share) {
			return Item{}, issue("target", "context", "missing revision-base share")
		}
		state[it.ID] = it
		return it, nil
	}
	addItems := func(op string, items []Item, when When, dup DuplicateEvidence, planConfirmed bool) error {
		for _, it := range items {
			name := NameKey(it.Food.Item)
			if newNames[name] {
				return issue("item", "duplicate_name", "duplicate name among new items")
			}
			newNames[name] = true
		}
		if err := checkDuplicates(items, when, dup, c, written, planConfirmed); err != nil {
			return err
		}
		for i, it := range items {
			it = clone(it)
			it.ID = ""
			it.Version = ""
			it.When = clone(when)
			it.FuelOwned = true
			it.Hidden = false
			it.Base = clone(it.Food)
			it.Share = 1
			fillActive(&it.Food, c)
			fillActive(&it.Base, c)
			if err := foodBounds(it.Food, c, false); err != nil {
				return err
			}
			if why := hardPlausibility(it.Food); why != "" {
				return issue("item", "implausible", why)
			}
			r.NewItems = append(r.NewItems, NewItem{op, i, it})
			if len(r.NewItems) > c.Limits.NewItems {
				return issue("items", "limit", "expanded new items exceed limit")
			}
		}
		return nil
	}
	for oi, o := range n.operations {
		switch p := o.Payload.(type) {
		case Add:
			if p.Template != nil {
				if p.Dish == nil {
					return fail(o.OpID, issue("dish", "dish", "compact item requires a dish"))
				}
				spread, ok := rawSpreads[p.Dish.SaveOpID]
				if !normalize {
					spread, ok = r.Spreads[p.Dish.SaveOpID]
				}
				if !ok || p.Dish.DishIndex < 0 || p.Dish.DishIndex >= len(spread.Dishes) {
					return fail(o.OpID, issue("dish", "dish", "missing preceding dish"))
				}
				d := spread.Dishes[p.Dish.DishIndex]
				f := Food{Item: d.Name, Kind: d.Kind, PortionG: d.Unit.G, VolumeML: d.Unit.ML, Nutrients: d.PerUnit.nutrients(), Levers: d.Levers, PortionBasis: "photo_estimate", FoodClass: "other", Assumption: "portion_estimate"}
				// Scale raw template values before the single write-time rounding.
				count := p.Dish.UnitCount
				f.Kcal *= count
				f.ProteinG *= count
				f.CarbsG *= count
				f.FatG *= count
				f.SatFatG *= count
				for _, value := range append(nutrientPointers(&f.Nutrients), &f.PortionG, &f.VolumeML) {
					if *value != nil {
						*value = ptr(**value * count)
					}
				}
				f.Levers = clone(f.Levers)
				for _, value := range leverPointers(f.Levers) {
					if *value != nil {
						*value = ptr(**value * count)
					}
				}
				f.SugarG, f.Custom = p.Template.SugarG, p.Template.Custom
				if d := p.Template.Details; d != nil {
					f.PortionBasis, f.ScaleG, f.FoodClass, f.Assumption = d.PortionBasis, d.ScaleG, d.FoodClass, d.Assumption
				}
				p.Item, p.Template = f, nil
			}
			rawFood := p.Item
			f := p.Item
			var err error
			if normalize {
				f, err = normalizedFood(f, c)
				if err != nil {
					return fail(o.OpID, err)
				}
				p.Item = f
				for _, grant := range c.ServingEvidence {
					if NameKey(grant.Name) == NameKey(f.Item) && grant.Date == p.When.Date && grant.Span != "" && strings.Contains(c.Message, grant.Span) && sameSet(grant.CandidateIDs, p.Duplicate.CandidateIDs) {
						p.Duplicate.Choice, p.Duplicate.UserSpan = "additional_serving", ptrString(grant.Span)
						break
					}
				}
				if noDuplicateCandidates(f, p.When, c, written) {
					if len(p.Duplicate.CandidateIDs) != 0 {
						return fail(o.OpID, issue("duplicate", "duplicate", "claimed duplicate candidate does not exist"))
					}
					p.Duplicate = DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}
				}
				n.operations[oi].Payload = p
			}
			if why := hardPlausibility(f); why != "" {
				return fail(o.OpID, issue("item", "implausible", why))
			}
			if why := plausibility(f); why != "" {
				r.Checks = append(r.Checks, issue(o.OpID, "check", why))
			}
			it := Item{Food: f, PhotoIDs: append([]string(nil), c.PhotoIDs...)}
			if p.Dish != nil {
				spread, ok := r.Spreads[p.Dish.SaveOpID]
				if !ok || p.Dish.DishIndex >= len(spread.Dishes) {
					return fail(o.OpID, issue("dish", "dish", "missing preceding dish"))
				}
				dish := spread.Dishes[p.Dish.DishIndex]
				if f.StapleKey != nil || f.Kind != dish.Kind {
					return fail(o.OpID, issue("dish", "dish", "bound item has a staple key or different kind"))
				}
				unitForCheck := dish.Unit
				if normalize {
					unitForCheck = rawSpreads[p.Dish.SaveOpID].Dishes[p.Dish.DishIndex].Unit
				}
				amount, unit := rawFood.PortionG, unitForCheck.G
				if unit == nil {
					amount, unit = rawFood.VolumeML, unitForCheck.ML
				}
				want := val(unit) * p.Dish.UnitCount
				if normalize && (amount == nil || want <= 0 || math.Abs(*amount-want) > want*.01+1e-9) {
					return fail(o.OpID, issue("dish", "dish", "eaten amount does not match unit times count"))
				}
				it.Dish = &Association{SaveOpID: p.Dish.SaveOpID, DishID: fmt.Sprintf("d%d", p.Dish.DishIndex+1), Unit: clone(dish.Unit), Count: p.Dish.UnitCount}
				if err := recount(&it); err != nil {
					return fail(o.OpID, err)
				}
				bound[NameKey(f.Item)] = true
			}
			if err = addItems(o.OpID, []Item{it}, p.When, p.Duplicate, false); err != nil {
				return fail(o.OpID, err)
			}
		case SaveDishes:
			if normalize {
				rawSpreads[o.OpID] = clone(p)
			}
			for i, d := range p.Dishes {
				portion, volume := d.Unit.G, d.Unit.ML
				f := Food{Item: d.Name, Kind: d.Kind, PortionG: portion, VolumeML: volume, PortionBasis: "photo_estimate", FoodClass: "other", Nutrients: d.PerUnit.nutrients(), Levers: d.Levers, Assumption: "portion_estimate"}
				if normalize {
					fillActive(&f, c)
					nf, err := normalizedFood(f, c)
					if err != nil {
						return fail(o.OpID, err)
					}
					f = nf
					p.Dishes[i].Unit.G = f.PortionG
					p.Dishes[i].Unit.ML = f.VolumeML
					p.Dishes[i].PerUnit = f.Nutrients.DishValues()
					p.Dishes[i].Levers = f.Levers
				}
				if val(f.PortionG)+val(f.VolumeML) <= 0 {
					return fail(o.OpID, issue("dishes", "rounding", "dish unit rounds to zero"))
				}
				if why := hardPlausibility(f); why != "" {
					return fail(o.OpID, issue("dishes", "implausible", why))
				}
				if why := plausibility(f); why != "" {
					r.Checks = append(r.Checks, issue(o.OpID, "check", why))
				}
			}
			r.Spreads[o.OpID] = clone(p)
			if normalize {
				n.operations[oi].Payload = p
			}
		case Fix:
			it, err := get(p.Target)
			if err != nil {
				return fail(o.OpID, err)
			}
			before := clone(it)
			if !it.FuelOwned && (p.Change.Form == "revised" || !contains(it.AllowedForms, p.Change.Form)) {
				return fail(o.OpID, issue("change", "ownership", "imported item does not support this fix"))
			}
			if c.MoreTargets[it.ID] && (p.Change.Value == nil || *p.Change.Value <= 0 || !strings.HasSuffix(p.Change.Form, "_delta")) {
				return fail(o.OpID, issue("change", "more", "more requires a positive delta"))
			}
			if p.Change.Form == "revised" {
				f := *p.Change.Revised
				if f.Kind != it.Food.Kind {
					return fail(o.OpID, issue("change", "kind", "revision cannot change item kind"))
				}
				if it.Food.Kind == "drink" {
					for _, pair := range [][2]*float64{{it.Food.VolumeML, f.VolumeML}, {it.Food.CaffeineMG, f.CaffeineMG}, {it.Food.AlcoholG, f.AlcoholG}} {
						if pair[0] != nil && pair[1] == nil {
							return fail(o.OpID, issue("change", "intake", "revision discards known drink intake"))
						}
					}
				}
				if it.Dish != nil && f.StapleKey != nil {
					return fail(o.OpID, issue("change", "dish", "bound revision cannot set a staple key"))
				}
				// An explicit later measurement may replace the previous reading.
				if normalize && it.Food.ScaleG != nil {
					reading, fresh := c.NewMeasurements[it.ID]
					fresh = fresh && f.ScaleG != nil && *f.ScaleG == reading
					if !fresh && (f.ScaleG == nil || *f.ScaleG != *it.Food.ScaleG) {
						f.ScaleG = it.Food.ScaleG
					}
				}
				if normalize {
					f, err = normalizedFood(f, c)
					if err != nil {
						return fail(o.OpID, err)
					}
					p.Change.Revised = &f
					n.operations[oi].Payload = p
				}
				if why := plausibility(f); why != "" {
					return fail(o.OpID, issue("change", "implausible", why))
				}
				it.Food = clone(f)
				it.Base = clone(f)
				it.Share = 1
			} else {
				it, err = applyFix(it, p.Change)
				if err != nil {
					return fail(o.OpID, err)
				}
			}
			if it.Dish != nil {
				if err = recount(&it); err != nil {
					return fail(o.OpID, err)
				}
			}
			if err = foodBounds(it.Food, c, false); err != nil {
				return fail(o.OpID, err)
			}
			if c.MoreTargets[it.ID] && reduces(before.Food, it.Food) {
				return fail(o.OpID, issue("change", "more", "more cannot reduce known intake"))
			}
			if _, ok := original[it.ID]; !ok {
				original[it.ID] = before
			}
			state[it.ID] = it
			r.Items[it.ID] = clone(it)
			written[it.ID] = NameKey(it.Food.Item) + "\x00" + it.When.Date
			r.Steps = append(r.Steps, Step{o.OpID, o.Kind, it.ID, &before, itemPtr(it)})
		case Move:
			for _, target := range p.Targets {
				it, err := get(target)
				if err != nil {
					return fail(o.OpID, err)
				}
				if !it.FuelOwned && !it.CanMove {
					return fail(o.OpID, issue("target", "ownership", "imported item cannot move"))
				}
				before := clone(it)
				if _, ok := original[it.ID]; !ok {
					original[it.ID] = before
				}
				it.When = p.When
				if it.When.Time == nil {
					it.When.Time = before.When.Time
				}
				state[it.ID] = it
				r.Items[it.ID] = clone(it)
				written[it.ID] = NameKey(it.Food.Item) + "\x00" + it.When.Date
				r.Steps = append(r.Steps, Step{o.OpID, o.Kind, it.ID, &before, itemPtr(it)})
			}
		case Remove:
			it, err := get(p.Target)
			if err != nil {
				return fail(o.OpID, err)
			}
			if !it.FuelOwned && !it.CanRemove {
				return fail(o.OpID, issue("target", "ownership", "imported item cannot be removed"))
			}
			before := clone(it)
			if _, ok := original[it.ID]; !ok {
				original[it.ID] = before
			}
			r.Removed = append(r.Removed, it.ID)
			delete(r.Items, it.ID)
			delete(written, it.ID)
			r.Steps = append(r.Steps, Step{o.OpID, o.Kind, it.ID, &before, nil})
		case Relog:
			if c.PhotoLog && len(r.Spreads) != 1 {
				return fail(o.OpID, issue("source", "photo", "photo relog requires preceding save_dishes"))
			}
			items := []Item{}
			confirmed := false
			switch p.Source.Kind {
			case "item":
				it, ok := c.Items[p.Source.Key]
				today, _ := time.Parse("2006-01-02", c.Today)
				yesterday := today.AddDate(0, 0, -1).Format("2006-01-02")
				if !ok || it.ID == "" || it.Hidden || it.Version != p.Source.Version || (it.When.Date != c.Today && it.When.Date != yesterday) {
					return fail(o.OpID, issue("source", "source", "item source is missing, stale or outside today and yesterday"))
				}
				if contains(r.Removed, it.ID) {
					return fail(o.OpID, issue("source", "removed", "item was already removed"))
				}
				if cur, ok := state[it.ID]; ok {
					it = cur
				}
				items = append(items, it)
			case "recent":
				src, ok := c.Recent[p.Source.Key]
				if !ok || src.Version != p.Source.Version || p.Source.SelectorID != nil || src.Item.Hidden {
					return fail(o.OpID, issue("source", "source", "recent source is missing or its version changed"))
				}
				items = append(items, src.Item)
			case "plan":
				src, ok := c.Plans[p.Source.Key]
				if !ok || !src.Selected || src.Consumed || contains(r.ConsumedPlans, p.Source.Key) || src.Version != p.Source.Version || src.Purpose != "meal" || p.Scale != 1 || p.Source.SelectorID != nil || len(src.Items) == 0 || len(src.Items) > 12 {
					return fail(o.OpID, issue("source", "plan", "plan is not consumable"))
				}
				items = clone(src.Items)
				confirmed = src.ConfirmedMeal
				r.ConsumedPlans = append(r.ConsumedPlans, p.Source.Key)
			}
			if p.Source.Kind != "plan" && p.Scale != .5 && p.Scale != 1 && p.Scale != 1.5 && p.Scale != 2 {
				return fail(o.OpID, issue("scale", "scale", "invalid relog scale"))
			}
			items = clone(items)
			for i := range items {
				for id := range items[i].Food.Custom {
					if m, ok := c.Metrics[id]; !ok || m.Describe == "" {
						return fail(o.OpID, issue("source.custom", "integrity", "retained metric definition is missing"))
					}
				}
				if err := foodBounds(items[i].Food, c, false); err != nil {
					return fail(o.OpID, err)
				}
				if p.Scale != 1 {
					items[i].Food = scaleFood(items[i].Food, p.Scale)
					if items[i].Dish != nil {
						items[i].Dish.Count = round(items[i].Dish.Count * p.Scale)
					}
				}
			}
			if normalize && len(items) == 1 {
				for _, grant := range c.ServingEvidence {
					if NameKey(grant.Name) == NameKey(items[0].Food.Item) && grant.Date == p.When.Date && grant.Span != "" && strings.Contains(c.Message, grant.Span) && sameSet(grant.CandidateIDs, p.Duplicate.CandidateIDs) {
						p.Duplicate.Choice, p.Duplicate.UserSpan = "additional_serving", ptrString(grant.Span)
						break
					}
				}
				n.operations[oi].Payload = p
			}
			if err := addItems(o.OpID, items, p.When, p.Duplicate, confirmed); err != nil {
				return fail(o.OpID, err)
			}
		case Plan:
			items := []Item{}
			names := map[string]bool{}
			for i, f := range p.Items {
				if p.Purpose == "meal" && names[NameKey(f.Item)] {
					return fail(o.OpID, issue("items", "duplicate_name", "duplicate name in plan"))
				}
				names[NameKey(f.Item)] = true
				if normalize {
					var err error
					f, err = normalizedFood(f, c)
					if err != nil {
						return fail(o.OpID, err)
					}
					p.Items[i] = f
				}
				if why := hardPlausibility(f); why != "" {
					return fail(o.OpID, issue("items", "implausible", why))
				}
				if why := plausibility(f); why != "" {
					r.Checks = append(r.Checks, issue(o.OpID, "check", why))
				}
				items = append(items, Item{Food: clone(f), Base: clone(f), Share: 1, When: When{Date: p.Date}, FuelOwned: true})
			}
			r.Plans[o.OpID] = Preview{clone(p), items, totals(items, c)}
			if normalize {
				n.operations[oi].Payload = p
			}
		case ProposeGoals:
			p.Document = sparseGoals(p.Document)
			r.Proposals[o.OpID] = clone(p)
		}
	}
	if c.PhotoLog && len(r.NewItems) > 0 {
		for _, name := range c.RequiredDishNames {
			if !bound[NameKey(name)] {
				return fail("", issue("dish", "photo", "visible countable or spoonable food is missing a binding"))
			}
		}
	}
	before, after := map[string][]Item{}, map[string][]Item{}
	for _, id := range sortedKeysOf(original) {
		it := original[id]
		before[it.When.Date] = append(before[it.When.Date], it)
		if !contains(r.Removed, id) {
			cur := state[id]
			after[cur.When.Date] = append(after[cur.When.Date], cur)
		}
	}
	for _, it := range r.NewItems {
		after[it.Item.When.Date] = append(after[it.Item.When.Date], it.Item)
	}
	for day := range before {
		r.Days[day] = DayChange{totals(before[day], c), totals(after[day], c)}
	}
	for day := range after {
		if _, ok := r.Days[day]; !ok {
			r.Days[day] = DayChange{totals(nil, c), totals(after[day], c)}
		}
	}
	r.intents = buildWriteIntents(n, r)
	return r, nil
}
func itemPtr(it Item) *Item { out := clone(it); return &out }
func applyFix(it Item, ch Change) (Item, error) {
	v := *ch.Value
	share := it.Share
	switch ch.Form {
	case "share":
		share = v
	case "count_delta":
		share = math.Round((it.Share+v)*1000) / 1000
	case "portion_g", "portion_g_delta":
		if it.Base.PortionG == nil || *it.Base.PortionG <= 0 || it.Food.PortionG == nil {
			return Item{}, issue("change", "unit", "item has no stored weight")
		}
		if ch.Form == "portion_g_delta" {
			v = round(*it.Food.PortionG + v)
		}
		share = v / *it.Base.PortionG
	case "volume_ml", "volume_ml_delta":
		if it.Base.VolumeML == nil || *it.Base.VolumeML <= 0 || it.Food.VolumeML == nil {
			return Item{}, issue("change", "unit", "item has no stored volume")
		}
		if ch.Form == "volume_ml_delta" {
			v = round(*it.Food.VolumeML + v)
		}
		share = v / *it.Base.VolumeML
	}
	if !finite(share) || share <= 0 || share > 4 {
		return Item{}, issue("change", "share", "resulting base share must be above zero and at most four")
	}
	it = clone(it)
	it.Food = scaleFood(it.Base, share)
	it.Share = share
	if it.Food.PortionG != nil && *it.Food.PortionG <= 0 || it.Food.VolumeML != nil && *it.Food.VolumeML <= 0 && val(it.Base.VolumeML) > 0 {
		return Item{}, issue("change", "amount", "fix leaves a nonpositive amount")
	}
	return it, nil
}
func recount(it *Item) error {
	unit, amount := it.Dish.Unit.G, it.Food.PortionG
	if unit == nil {
		unit, amount = it.Dish.Unit.ML, it.Food.VolumeML
	}
	if unit == nil || *unit <= 0 || amount == nil || *amount <= 0 {
		return issue("dish", "dish", "revision lost its immutable dish unit")
	}
	it.Dish.Count = round(*amount / *unit)
	if it.Dish.Count <= 0 {
		return issue("dish", "rounding", "dish count rounds to zero")
	}
	return nil
}
func reduces(a, b Food) bool {
	if b.Kcal < a.Kcal || b.ProteinG < a.ProteinG || b.CarbsG < a.CarbsG || b.FatG < a.FatG || b.SatFatG < a.SatFatG {
		return true
	}
	for _, pair := range [][2]*float64{{a.PortionG, b.PortionG}, {a.VolumeML, b.VolumeML}} {
		if pair[0] != nil && (pair[1] == nil || *pair[1] < *pair[0]) {
			return true
		}
	}
	if a.Levers != nil {
		if b.Levers == nil {
			for _, p := range leverPointers(a.Levers) {
				if *p != nil {
					return true
				}
			}
		} else {
			x, y := leverPointers(a.Levers), leverPointers(b.Levers)
			for i, p := range x {
				if *p != nil && (*y[i] == nil || **y[i] < **p) {
					return true
				}
			}
		}
	}
	x, y := nutrientPointers(&a.Nutrients), nutrientPointers(&b.Nutrients)
	for i, p := range x {
		if *p != nil && (*y[i] == nil || **y[i] < **p) {
			return true
		}
	}
	for k, v := range a.Custom {
		if v != nil && (b.Custom[k] == nil || *b.Custom[k] < *v) {
			return true
		}
	}
	return false
}
func checkDuplicates(items []Item, w When, e DuplicateEvidence, c Context, written map[string]string, confirmedPlan bool) error {
	candidates := []string{}
	perName := map[string][]string{}
	for _, it := range items {
		name := NameKey(it.Food.Item)
		for _, set := range c.DuplicateSets {
			if (set.Name == "" || NameKey(set.Name) == name) && (set.Date == "" || set.Date == w.Date) {
				if !set.Complete || set.Unresolved {
					return issue("duplicate", "duplicate", "duplicate candidates are incomplete or unresolved")
				}
				for _, id := range set.CandidateIDs {
					if !contains(perName[name], id) {
						perName[name] = append(perName[name], id)
					}
				}
			}
		}
		for id, key := range written {
			if key == name+"\x00"+w.Date && !contains(perName[name], id) {
				perName[name] = append(perName[name], id)
			}
		}
		for _, id := range perName[name] {
			if !contains(candidates, id) {
				candidates = append(candidates, id)
			}
		}
	}
	if !sameSet(candidates, e.CandidateIDs) {
		return issue("duplicate", "duplicate", "candidate IDs do not equal the code candidate set")
	}
	if len(candidates) == 0 {
		if e.Choice != "no_candidate" || e.UserSpan != nil {
			return issue("duplicate", "duplicate", "no candidates requires no_candidate and null span")
		}
		return nil
	}
	if confirmedPlan && e.Choice == "confirmed_second_serving" && (e.UserSpan == nil || strings.Contains(c.Message, *e.UserSpan)) {
		return nil
	}
	if e.Choice == "no_candidate" {
		return issue("duplicate", "duplicate", "duplicate needs serving evidence")
	}
	for name, ids := range perName {
		if len(ids) == 0 {
			continue
		}
		authorized := false
		for _, grant := range c.ServingEvidence {
			if NameKey(grant.Name) != name || grant.Date != w.Date || !sameSet(ids, grant.CandidateIDs) {
				continue
			}
			switch e.Choice {
			case "additional_serving":
				authorized = e.UserSpan != nil && *e.UserSpan == grant.Span && grant.Span != "" && strings.Contains(c.Message, grant.Span)
			case "confirmed_second_serving":
				authorized = grant.Confirmed && (e.UserSpan == nil || strings.Contains(c.Message, *e.UserSpan))
			}
			if authorized {
				break
			}
		}
		if !authorized {
			return issue("duplicate", "duplicate", "no food-specific serving evidence")
		}
	}
	return nil
}

// Empty complete sets make the model's choice and span redundant.
func noDuplicateCandidates(f Food, w When, c Context, written map[string]string) bool {
	name := NameKey(f.Item)
	for _, set := range c.DuplicateSets {
		if (set.Name == "" || NameKey(set.Name) == name) && (set.Date == "" || set.Date == w.Date) {
			if !set.Complete || set.Unresolved || len(set.CandidateIDs) > 0 {
				return false
			}
		}
	}
	for _, key := range written {
		if key == name+"\x00"+w.Date {
			return false
		}
	}
	return true
}

func ptrString(s string) *string { return &s }
