package turnproto

import (
	"regexp"
	"strconv"
	"strings"
	"time"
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
	if d == nil {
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
		if !found {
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
		if !found {
			return fail()
		}
		for _, x := range twins {
			if x.When.Time != nil && *x.When.Time == d.Value {
				matches = append(matches, x.ID)
			}
		}
	case "order":
		if d.UserSpan == "" || !strings.Contains(c.Message, d.UserSpan) || (d.Value != "first" && d.Value != "last") {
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
	kinds := map[string]Kind{}
	destinations := map[string]When{}
	entries := map[string][]string{}
	for _, it := range c.Items {
		if !it.Hidden && it.EntryID != "" && !contains(entries[it.EntryID], it.ID) {
			entries[it.EntryID] = append(entries[it.EntryID], it.ID)
		}
	}
	for _, op := range ops {
		refs := []ItemRef{}
		switch p := op.Payload.(type) {
		case Fix:
			refs = []ItemRef{p.Target}
		case Move:
			refs = p.Targets
			for _, ref := range refs {
				destinations[c.Items[ref.ItemID].ID] = p.When
			}
		case Remove:
			refs = []ItemRef{p.Target}
		}
		for _, r := range refs {
			id := c.Items[r.ItemID].ID
			if old, ok := kinds[id]; ok && old != op.Kind {
				kinds[id] = FixKind
			} else {
				kinds[id] = op.Kind
			}
		}
	}
	count := len(kinds)
	for _, ids := range entries {
		kind := kinds[ids[0]]
		if kind != MoveKind && kind != RemoveKind {
			continue
		}
		all := true
		for _, id := range ids {
			all = all && kinds[id] == kind
			if kind == MoveKind {
				a, b := destinations[id], destinations[ids[0]]
				all = all && a.Date == b.Date && ((a.Time == nil && b.Time == nil) || (a.Time != nil && b.Time != nil && *a.Time == *b.Time))
			}
		}
		if all {
			count -= len(ids) - 1
		}
	}
	return count
}
