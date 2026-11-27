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
	c.ProposedOperations = a.Operations
	n := &Normalized{validated: true, operations: a.Operations, context: c, clinical: a.ClinicalTopic}
	if errs := validateSequence(n, a.Reply); len(errs) > 0 {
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
		return Item{}, issue("target", "target_guard", "missing or hidden item")
	}
	if c.IncompleteDates[it.When.Date] {
		return Item{}, issue("target", "target_guard", "target date has omitted items")
	}
	if it.Version != r.Version {
		return Item{}, issue("target.version", "stale", "item version changed")
	}
	if strings.TrimSpace(c.Message) == "" && len(c.PhotoIDs) == 0 {
		return Item{}, issue("target", "target_guard", "stored items need user text")
	}
	if err := checkTwin(it, r.Disambiguator, c); err != nil && c.ConfirmationTargets[it.ID] != it.Version && c.dayMoveTargets[it.ID] != it.Version {
		return Item{}, err
	}
	return it, nil
}
func validateSequence(n *Normalized, reply json.RawMessage) []Issue {
	c := n.context
	seen := map[string]bool{}
	stages := map[string]int{}
	ordinaryTargets := map[string]bool{}
	saves := 0
	answeringAsks := 0
	fail := func(op string, e error) []Issue { return []Issue{pathError(op, e)} }
	for _, o := range n.operations {
		if o.Kind == UndoLastKind {
			if len(c.PhotoIDs) > 0 {
				return fail(o.OpID, issue("photo", "undo_photo", "Send undo_last as text without a photo."))
			}
			for _, other := range n.operations {
				if other.OpID != o.OpID && other.Kind != AskKind {
					return fail(o.OpID, issue("kind", "undo_exclusive", "undo_last cannot accompany another write operation."))
				}
			}
		}
	}
	for _, o := range n.operations {
		c.CurrentOperationID = o.OpID
		c.dayMoveTargets = nil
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
		if len(c.PhotoIDs) > 0 && (o.Kind == RemoveKind || o.Kind == MoveKind || o.Kind == MoveDayKind) {
			return fail(o.OpID, issue("photo", "photo_mutation", "Please send the removal or move request as text without a photo."))
		}
		refs := []ItemRef{}
		stage := 0
		switch p := o.Payload.(type) {
		case Ask:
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
				id, exists := canonical(ch.ItemID, c)
				if !exists || c.Items[ch.ItemID].Version != ch.Version || contains(choiceIDs, id) {
					return fail(o.OpID, issue("choices", "target_guard", "invalid, stale or duplicate choice"))
				}
				choiceIDs = append(choiceIDs, id)
			}
		case Add:
			if err := validateWhen(p.When, c); err != nil {
				return fail(o.OpID, err)
			}
			if p.Dish != nil && (!seen[p.Dish.SaveOpID] || p.Dish.SaveOpID == o.OpID) {
				return fail(o.OpID, issue("dish", "reference", "dish reference must point backwards"))
			}
		case Pending:
			return fail(o.OpID, issue("pending_id", "confirmation", "confirmation must be resolved by code"))
		case Fix:
			if len(c.PhotoIDs) > 0 {
				current := false
				for _, id := range p.Evidence.PhotoIDs {
					current = current || contains(c.PhotoIDs, id)
				}
				if !current && c.ConfirmationTargets[p.Target.ItemID] != p.Target.Version {
					return fail(o.OpID, issue("evidence", "target_guard", "correction needs the current photo as evidence"))
				}
			}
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
			if err := validateMoveWhen(p.When, c); err != nil {
				return fail(o.OpID, err)
			}
		case MoveDay:
			var err error
			refs, err = MoveDayRefs(p, c)
			if err != nil {
				return fail(o.OpID, err)
			}
			c = dayMoveContext(c, refs)
			stage = 2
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
			if o.Kind != MoveDayKind {
				ordinaryTargets[it.ID] = true
			}

		}
	}
	if mutationCount(n.operations, c) > 12 || len(ordinaryTargets) > c.Limits.MutationTargets {
		return []Issue{issue("operations", "target_guard", "at most twelve stored items may change; do this in steps")}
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
