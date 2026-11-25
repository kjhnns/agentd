package turnproto

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// Validate returns no list when any syntax, selection or simulation rule fails.
// Context facts are copied so later caller mutations cannot alter the result.
func Validate(a Answer, c Context) (*Normalized, []Issue) {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, []Issue{issue("$", "json", "answer cannot be encoded")}
	}
	a, err = Decode(raw, c.Profile, activeIDs(c))
	if err != nil {
		return nil, []Issue{asIssue(err)}
	}
	if a.ContextID != c.ID {
		return nil, []Issue{issue("context_id", "context", "context revision does not match")}
	}
	if !contains([]string{"auto", "log", "question", "later"}, c.Mode) || !validDate(c.Today) {
		return nil, []Issue{issue("context", "context", "invalid mode or today")}
	}
	if _, err = json.Marshal(c); err != nil {
		return nil, []Issue{issue("context", "context", "nonfinite context data")}
	}
	for id, m := range c.Metrics {
		if !metricID.MatchString(id) || customMax[m.Unit] == 0 {
			return nil, []Issue{issue("context.metrics", "context", "invalid retained metric definition")}
		}
	}
	limits, err := effectiveLimits(c.Limits)
	if err != nil {
		return nil, []Issue{asIssue(err)}
	}
	c.Limits = limits
	if len(a.Operations) > limits.Operations {
		return nil, []Issue{issue("operations", "limit", "too many operations")}
	}
	canonicalItems := map[string]Item{}
	for _, key := range sortedKeysOf(c.Items) {
		it := c.Items[key]
		if prior, ok := canonicalItems[it.ID]; ok && !reflect.DeepEqual(prior, it) {
			return nil, []Issue{issue("context.items", "alias", "aliases disagree about the same item")}
		}
		canonicalItems[it.ID] = it
	}
	c = clone(c)
	n := &Normalized{validated: true, operations: a.Operations, context: c, clinical: a.ClinicalTopic}
	if errs := validateSequence(n); len(errs) > 0 {
		return nil, errs
	}
	if _, errs := run(n, true); len(errs) > 0 {
		return nil, errs
	}
	return n, nil
}
func asIssue(err error) Issue {
	if e, ok := err.(Issue); ok {
		return e
	}
	return issue("$", "invalid", err.Error())
}
func effectiveLimits(l Limits) (Limits, error) {
	values := []*int{&l.Operations, &l.NewItems, &l.MutationTargets, &l.Dishes}
	max := []int{32, 12, 12, 20}
	for i, p := range values {
		if *p < 0 || *p > max[i] {
			return l, issue("context.limits", "limit", "limits can only tighten protocol maxima")
		}
		if *p == 0 {
			*p = max[i]
		}
	}
	return l, nil
}
func validDate(s string) bool { t, e := time.Parse("2006-01-02", s); return e == nil && t.Year() > 0 }
func validateWhen(w When, c Context) error {
	if !validDate(w.Date) || w.Date > c.Today {
		return issue("when.date", "date", "write date must be real and nonfuture")
	}
	if _, ok := c.Dates[w.Date]; !ok {
		return issue("when.date", "date", "date was not supplied in context")
	}
	return nil
}
func canonical(id string, c Context) (string, bool) {
	it, ok := c.Items[id]
	return it.ID, ok && it.ID != "" && !it.Hidden
}
func selected(r ItemRef, c Context, group bool) (Item, error) {
	it, ok := c.Items[r.ItemID]
	if !ok || it.Hidden || it.ID == "" {
		return Item{}, issue("target", "target", "missing or hidden item")
	}
	if it.Version != r.Version {
		return Item{}, issue("target.version", "stale", "item version changed")
	}
	s, ok := c.Selectors[r.SelectorID]
	if !ok || !s.Complete {
		return Item{}, issue("target.selector_id", "selector", "missing or incomplete selector")
	}
	candidates, err := canonicalSet(s.Candidates, c)
	if err != nil {
		return Item{}, err
	}
	resolved, err := canonicalSet(s.Resolved, c)
	if err != nil {
		return Item{}, err
	}
	if !contains(candidates, it.ID) || !contains(resolved, it.ID) || len(resolved) == 0 || (!group || !s.Group) && len(resolved) != 1 {
		return Item{}, issue("target.selector_id", "selector", "selector does not resolve the target uniquely")
	}
	for _, id := range resolved {
		if !contains(candidates, id) {
			return Item{}, issue("target.selector_id", "selector", "resolved item is not a candidate")
		}
	}
	return it, nil
}
func canonicalSet(ids []string, c Context) ([]string, error) {
	out := []string{}
	for _, id := range ids {
		key, ok := canonical(id, c)
		if !ok || contains(out, key) {
			return nil, issue("selector", "selector", "invalid or aliased candidate set")
		}
		out = append(out, key)
	}
	return out, nil
}
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]bool{}
	for _, s := range a {
		if seen[s] {
			return false
		}
		seen[s] = true
	}
	for _, s := range b {
		if !seen[s] {
			return false
		}
		delete(seen, s)
	}
	return len(seen) == 0
}

func validateSequence(n *Normalized) []Issue {
	c := n.context
	seen := map[string]bool{}
	stages := map[string]int{}
	groups := map[string][]string{}
	groupWant := map[string][]string{}
	saves := 0
	answeringAsks := 0
	fail := func(op string, e error) []Issue { return []Issue{pathError(op, e)} }
	for _, o := range n.operations {
		if seen[o.OpID] {
			return fail(o.OpID, issue("op_id", "duplicate", "duplicate operation ID"))
		}
		seen[o.OpID] = true
		// Local operation IDs cannot masquerade as snapshot references.
		if _, ok := c.Items[o.OpID]; ok {
			return fail(o.OpID, issue("op_id", "collision", "operation ID collides with item reference"))
		}
		if _, ok := c.Plans[o.OpID]; ok {
			return fail(o.OpID, issue("op_id", "collision", "operation ID collides with plan reference"))
		}
		if c.Mode == "question" && o.Kind != AskKind && o.Kind != PlanKind {
			return fail(o.OpID, issue("kind", "mode", "question allows ask and plan only"))
		}
		if c.Mode == "later" && o.Kind != AskKind && o.Kind != SaveDishesKind {
			return fail(o.OpID, issue("kind", "mode", "later allows save_dishes and ask only"))
		}
		refs := []ItemRef{}
		stage := 0
		switch p := o.Payload.(type) {
		case Ask:
			if p.Purpose == "clarify" && len(c.PhotoIDs) > 0 && len(p.Choices) == 0 && len(c.Selectors) == 0 {
				for _, missing := range p.Missing {
					if missing == "photo" || missing == "source" || missing == "item" {
						return fail(o.OpID, issue("missing", "photo", "current photos already supply the food or source"))
					}
				}
			}
			if p.Purpose == "answer" {
				answeringAsks++
				if c.Mode == "later" && answeringAsks > 1 {
					return fail(o.OpID, issue("purpose", "mode", "later permits at most one answering ask"))
				}
			}
			if p.Purpose != "answer" && len(n.operations) != 1 {
				return fail(o.OpID, issue("purpose", "exclusive", "non-answer ask must be the only operation"))
			}
			if c.Mode == "later" && p.Purpose != "answer" && p.Purpose != "clarify" && p.Purpose != "no_food" {
				return fail(o.OpID, issue("purpose", "mode", "ask purpose is forbidden in later mode"))
			}
			if p.Purpose == "clarify" && len(p.Missing) == 0 && len(p.Choices) == 0 {
				return fail(o.OpID, issue("missing", "clarify", "clarification needs a missing reason or choices"))
			}
			if p.Purpose != "clarify" && (len(p.Missing) > 0 || len(p.Choices) > 0) {
				return fail(o.OpID, issue("choices", "ask", "only clarification can carry choices or missing reasons"))
			}
			choiceIDs := []string{}
			for _, ch := range p.Choices {
				s, ok := c.Selectors[ch.SelectorID]
				id, exists := canonical(ch.ItemID, c)
				if !ok || !s.Complete || !exists || !contains(s.Candidates, ch.ItemID) || contains(choiceIDs, id) {
					return fail(o.OpID, issue("choices", "selector", "invalid or duplicate choice"))
				}
				choiceIDs = append(choiceIDs, id)
			}
		case Add:
			if err := validateWhen(p.When, c); err != nil {
				return fail(o.OpID, err)
			}
			if c.PhotoLog && c.Mode != "question" && saves != 1 && !(p.Dish == nil && contains(c.TextFoods, p.Item.Item)) {
				return fail(o.OpID, issue("dish", "photo", "photo addition requires preceding save_dishes"))
			}
			if c.PhotoLog && p.Dish == nil {
				for _, candidate := range n.operations {
					if spread, ok := candidate.Payload.(SaveDishes); ok {
						for _, dish := range spread.Dishes {
							if NameKey(dish.Name) == NameKey(p.Item.Item) {
								return fail(o.OpID, issue("dish", "photo", "food covered by a template requires a binding"))
							}
						}
					}
				}
			}
			if p.Dish != nil && (!seen[p.Dish.SaveOpID] || p.Dish.SaveOpID == o.OpID) {
				return fail(o.OpID, issue("dish", "reference", "dish reference must point backwards"))
			}
		case Fix:
			refs = []ItemRef{p.Target}
			stage = 1
			if err := validateChange(p.Change); err != nil {
				return fail(o.OpID, err)
			}
			if p.Evidence.UserSpan != nil && !strings.Contains(c.Message, *p.Evidence.UserSpan) {
				return fail(o.OpID, issue("evidence", "evidence", "evidence span is not in current message"))
			}
			if p.Evidence.Basis == "user_description" && p.Evidence.UserSpan == nil {
				return fail(o.OpID, issue("evidence", "evidence", "user description needs a literal span"))
			}
			if p.Evidence.Basis == "photo" && len(p.Evidence.PhotoIDs) == 0 {
				return fail(o.OpID, issue("evidence", "evidence", "photo evidence needs a supplied photo"))
			}
			if p.Evidence.Basis == "label" && len(p.Evidence.PhotoIDs) == 0 && p.Evidence.UserSpan == nil {
				return fail(o.OpID, issue("evidence", "evidence", "label evidence needs a photo or literal span"))
			}
			for _, id := range p.Evidence.PhotoIDs {
				if !contains(c.PhotoIDs, id) && !contains(c.EvidencePhotoIDs, id) {
					return fail(o.OpID, issue("evidence", "evidence", "photo is unavailable"))
				}
			}
		case Move:
			refs = p.Targets
			stage = 2
			if err := validateWhen(p.When, c); err != nil {
				return fail(o.OpID, err)
			}
		case Remove:
			refs = []ItemRef{p.Target}
			stage = 3
		case Relog:
			if err := validateWhen(p.When, c); err != nil {
				return fail(o.OpID, err)
			}
		case SaveDishes:
			saves++
			if saves > 1 || len(c.PhotoIDs) == 0 {
				return fail(o.OpID, issue("dishes", "photo", "one spread requires current photos"))
			}
			if len(p.Dishes) > c.Limits.Dishes {
				return fail(o.OpID, issue("dishes", "limit", "too many dishes"))
			}
			for _, i := range p.PhotoIndexes {
				if i >= len(c.PhotoIDs) {
					return fail(o.OpID, issue("photo_indexes", "photo", "photo index out of range"))
				}
			}
			for _, d := range p.Dishes {
				if d.PhotoIndex >= len(p.PhotoIndexes) || (d.Unit.G == nil) == (d.Unit.ML == nil) {
					return fail(o.OpID, issue("dishes", "dish", "invalid dish photo or unit"))
				}
			}
		case Plan:
			d, ok := c.Dates[p.Date]
			if !ok || (p.Date > c.Today && !d.Projected) {
				return fail(o.OpID, issue("date", "preview", "preview needs a supplied date and explicit future projections"))
			}
		case ProposeGoals:
			if p.BaseRevision != c.GoalsRevision {
				return fail(o.OpID, issue("base_revision", "stale", "goals revision changed"))
			}
			if err := validateGoals(p.Document, c); err != nil {
				return fail(o.OpID, err)
			}
		}
		for _, r := range refs {
			it, err := selected(r, c, true)
			if err != nil {
				return fail(o.OpID, err)
			}
			if stages[it.ID] >= stage {
				return fail(o.OpID, issue("target", "sequence", "only one fix, move and remove, in that order"))
			}
			stages[it.ID] = stage
			s := c.Selectors[r.SelectorID]
			if s.Group {
				key := string(o.Kind) + ":" + r.SelectorID
				groups[key] = append(groups[key], it.ID)
				want, _ := canonicalSet(s.Resolved, c)
				groupWant[key] = want
			}
		}
	}
	if len(stages) > c.Limits.MutationTargets {
		return []Issue{issue("operations", "limit", "too many distinct mutation targets")}
	}
	for _, key := range sortedKeysOf(groups) {
		if !sameSet(groups[key], groupWant[key]) {
			return []Issue{issue("operations", "group", "target list does not equal the complete selected group")}
		}
	}
	if c.Mode == "later" && saves == 0 {
		if len(n.operations) != 1 {
			return []Issue{issue("operations", "mode", "later requires a spread or one clarification/no-food ask")}
		}
		p, ok := n.operations[0].Payload.(Ask)
		if !ok || (p.Purpose != "clarify" && p.Purpose != "no_food") {
			return []Issue{issue("operations", "mode", "later requires a spread or one clarification/no-food ask")}
		}
	}
	return nil
}
func sortedKeysOf[T any](m map[string]T) []string {
	a := make([]string, 0, len(m))
	for k := range m {
		a = append(a, k)
	}
	sort.Strings(a)
	return a
}
func validateChange(ch Change) error {
	if ch.Form == "revised" {
		if ch.Value != nil || ch.Revised == nil {
			return issue("change", "form", "revised needs a full Food and null value")
		}
		return nil
	}
	if ch.Value == nil || ch.Revised != nil {
		return issue("change", "form", "numeric fix needs value and null revised")
	}
	v := *ch.Value
	switch ch.Form {
	case "portion_g", "volume_ml":
		if v <= 0 || v > 5000 {
			return issue("change", "bounds", "absolute amount out of bounds")
		}
	case "share":
		if v <= 0 || v > 4 {
			return issue("change", "bounds", "share out of bounds")
		}
	case "portion_g_delta", "volume_ml_delta":
		if v == 0 || v < -5000 || v > 5000 {
			return issue("change", "bounds", "amount delta out of bounds")
		}
	case "count_delta":
		if v == 0 || v < -4 || v > 10 {
			return issue("change", "bounds", "count delta out of bounds")
		}
	default:
		return issue("change", "form", fmt.Sprintf("unknown form %q", ch.Form))
	}
	return nil
}
