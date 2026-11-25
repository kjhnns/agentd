package turnproto

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var amountRE = regexp.MustCompile(`(?i)(?:^|[^\pL\pN.,+-])([0-9]+(?:[.,][0-9]+)?)\s*(kg|ml|g|l)\b`)
var clockRE = regexp.MustCompile(`\b(?:[01][0-9]|2[0-3]):[0-5][0-9]\b`)

type targetAmount struct {
	value  float64
	volume bool
}

func amounts(text string) []targetAmount {
	out := []targetAmount{}
	for _, m := range amountRE.FindAllStringSubmatch(text, -1) {
		raw := m[1]
		if i := strings.IndexAny(raw, ".,"); i >= 0 && len(raw)-i-1 == 3 {
			continue
		}
		v, err := strconv.ParseFloat(strings.ReplaceAll(raw, ",", "."), 64)
		if err != nil {
			continue
		}
		unit := strings.ToLower(m[2])
		if unit == "kg" || unit == "l" {
			v *= 1000
		}
		out = append(out, targetAmount{v, unit == "ml" || unit == "l"})
	}
	return out
}
func checkTwin(it Item, d *Disambiguator, c Context) error {
	if d != nil && (strings.TrimSpace(d.UserSpan) == "" || !strings.Contains(c.Message, d.UserSpan)) {
		return issue("target.disambiguator", "target_guard", "a nonempty quoted span is required")
	}
	if d != nil && d.Kind == "order" && !boundedOrderSpan(c.Message, d.UserSpan) {
		return issue("target.disambiguator", "target_guard", "choose an order span of at least three bounded characters")
	}
	twins := []Item{}
	seen := map[string]bool{}
	for _, x := range c.Items {
		if !x.Hidden && !seen[x.ID] && NameKey(x.Food.Item) == NameKey(it.Food.Item) && x.When.Date == it.When.Date {
			twins = append(twins, x)
			seen[x.ID] = true
		}
	}
	if len(twins) < 2 {
		return nil
	}
	fail := func() error { return issue("target.disambiguator", "target_guard", "choose one of the active twins") }
	if d == nil || strings.TrimSpace(d.UserSpan) == "" || !strings.Contains(c.Message, d.UserSpan) {
		return fail()
	}
	matches := []string{}
	switch d.Kind {
	case "amount":
		want := amounts(d.Value)
		if len(want) != 1 {
			return fail()
		}
		found := false
		for _, a := range amounts(c.Message) {
			if a == want[0] {
				found = true
			}
		}
		if !found || targetValueSet(d, c) {
			return fail()
		}
		for _, x := range twins {
			v := x.Food.PortionG
			if want[0].volume {
				v = x.Food.VolumeML
			}
			if v != nil && *v == want[0].value {
				matches = append(matches, x.ID)
			}
		}
	case "time":
		found := false
		for _, v := range clockRE.FindAllString(c.Message, -1) {
			if v == d.Value {
				found = true
			}
		}
		if !found || targetValueSet(d, c) {
			return fail()
		}
		for _, x := range twins {
			if x.When.Time != nil && *x.When.Time == d.Value {
				matches = append(matches, x.ID)
			}
		}
	case "order":
		if !boundedOrderSpan(c.Message, d.UserSpan) || (d.Value != "first" && d.Value != "last") {
			return fail()
		}
		best := twins[0].EatenAt
		for _, x := range twins {
			if x.EatenAt.IsZero() {
				return fail()
			}
			if d.Value == "first" && x.EatenAt.Before(best) || d.Value == "last" && x.EatenAt.After(best) {
				best = x.EatenAt
			}
		}
		for _, x := range twins {
			if x.EatenAt.Equal(best) {
				matches = append(matches, x.ID)
			}
		}
	default:
		return fail()
	}
	if len(matches) != 1 || matches[0] != it.ID {
		return fail()
	}
	return nil
}
func validateMoveWhen(w When, c Context) error {
	today, _ := time.Parse("2006-01-02", c.Today)
	if !validDate(w.Date) || w.Date < today.AddDate(0, 0, -7).Format("2006-01-02") || w.Date > today.AddDate(0, 0, 1).Format("2006-01-02") {
		return issue("when.date", "target_guard", "move date must be within seven days back and tomorrow")
	}
	return nil
}
func mutationCount(ops []Operation, c Context) int {
	ids := map[string]bool{}
	for _, op := range ops {
		for _, r := range MutationRefs(op) {
			ids[c.Items[r.ItemID].ID] = true
		}
	}
	return len(ids)
}

// MutationRefs returns only existing items that an operation changes.
func MutationRefs(op Operation) []ItemRef {
	switch p := op.Payload.(type) {
	case Fix:
		return []ItemRef{p.Target}
	case Remove:
		return []ItemRef{p.Target}
	case Move:
		return p.Targets
	}
	return nil
}
func boundedOrderSpan(message, span string) bool {
	if utf8.RuneCountInString(strings.TrimSpace(span)) < 3 {
		return false
	}
	for start := 0; start <= len(message)-len(span); {
		i := strings.Index(message[start:], span)
		if i < 0 {
			break
		}
		i += start
		left, right := rune(' '), rune(' ')
		if i > 0 {
			left, _ = utf8.DecodeLastRuneInString(message[:i])
		}
		if i+len(span) < len(message) {
			right, _ = utf8.DecodeRuneInString(message[i+len(span):])
		}
		if !unicode.IsLetter(left) && !unicode.IsLetter(right) {
			return true
		}
		start = i + 1
	}
	return false
}
func targetValueSet(d *Disambiguator, c Context) bool {
	ops := c.ProposedOperations
	amount := amounts(d.Value)
	for _, op := range ops {
		if op.OpID == c.CurrentOperationID {
			continue
		}
		var food *Food
		var when *When
		switch p := op.Payload.(type) {
		case Add:
			food, when = &p.Item, &p.When
			if p.Template != nil && p.Dish != nil {
				for _, save := range ops {
					if save.OpID == p.Dish.SaveOpID {
						if dishes, ok := save.Payload.(SaveDishes); ok && p.Dish.DishIndex >= 0 && p.Dish.DishIndex < len(dishes.Dishes) {
							unit := dishes.Dishes[p.Dish.DishIndex].Unit
							f := Food{}
							if unit.G != nil {
								v := *unit.G * p.Dish.UnitCount
								f.PortionG = &v
							}
							if unit.ML != nil {
								v := *unit.ML * p.Dish.UnitCount
								f.VolumeML = &v
							}
							food = &f
						}
					}
				}
			}
		case Fix:
			food = p.Change.Revised
			if p.Change.Form != "revised" && p.Change.Value != nil {
				if it, ok := c.Items[p.Target.ItemID]; ok {
					if revised, err := applyFix(it, p.Change); err == nil {
						food = &revised.Food
					}
				}
			}
			if d.Kind == "amount" && len(amount) == 1 && p.Change.Value != nil {
				if (p.Change.Form == "portion_g" && !amount[0].volume || p.Change.Form == "volume_ml" && amount[0].volume) && *p.Change.Value == amount[0].value {
					return true
				}
			}
		}
		if d.Kind == "time" && when != nil && when.Time != nil && *when.Time == d.Value {
			return true
		}
		if d.Kind == "amount" && len(amount) == 1 && food != nil {
			v := food.PortionG
			if amount[0].volume {
				v = food.VolumeML
			}
			if v != nil && *v == amount[0].value {
				return true
			}
		}
	}
	return false
}

// VerifiedTwinPick checks only structural evidence against every candidate.
func VerifiedTwinPick(it Item, d *Disambiguator, c Context) bool {
	if d == nil || d.Kind == "order" {
		return false
	}
	for _, candidate := range c.Items {
		if !candidate.Hidden && candidate.When.Date == it.When.Date && NameKey(candidate.Food.Item) == NameKey(it.Food.Item) && checkTwin(candidate, d, c) == nil {
			return true
		}
	}
	return false
}
