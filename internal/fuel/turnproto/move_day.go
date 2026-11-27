package turnproto

import "time"

// MoveDayRefs expands only the visible candidates pinned in this context.
func MoveDayRefs(p MoveDay, c Context) ([]ItemRef, error) {
	today, _ := time.Parse("2006-01-02", c.Today)
	yesterday := today.AddDate(0, 0, -1).Format("2006-01-02")
	if _, ok := c.Dates[p.From]; !ok || p.From != c.Today && p.From != yesterday {
		return nil, issue("from", "target_guard", "source day must be today or yesterday in context")
	}
	if p.From == p.When.Date {
		return nil, issue("when.date", "target_guard", "choose a different destination day")
	}
	if err := validateMoveWhen(p.When, c); err != nil {
		return nil, err
	}
	if p.When.Time != nil {
		return nil, issue("when.time", "target_guard", "move_day preserves stored clock times; use null time")
	}
	if c.IncompleteDates[p.From] {
		return nil, issue("from", "target_guard", "source day has omitted items")
	}
	excluded := map[string]bool{}
	for _, ref := range p.Except {
		it, err := selected(ref, c, true)
		if err != nil {
			return nil, err
		}
		if it.When.Date != p.From || excluded[it.ID] {
			return nil, issue("except", "target_guard", "exceptions must be distinct items of the source day")
		}
		excluded[it.ID] = true
	}
	refs := []ItemRef{}
	seen := map[string]bool{}
	for _, key := range sortedKeysOf(c.Items) {
		it := c.Items[key]
		if it.Hidden || it.ID == "" || it.When.Date != p.From || excluded[it.ID] || seen[it.ID] {
			continue
		}
		seen[it.ID] = true
		refs = append(refs, ItemRef{ItemID: key, Version: it.Version})
	}
	return refs, nil
}

// MutationRefsInContext includes the code-expanded day selection.
func MutationRefsInContext(op Operation, c Context) []ItemRef {
	if p, ok := op.Payload.(MoveDay); ok {
		refs, _ := MoveDayRefs(p, c)
		return refs
	}
	return MutationRefs(op)
}

func dayMoveContext(c Context, refs []ItemRef) Context {
	c.dayMoveTargets = map[string]string{}
	for _, ref := range refs {
		it := c.Items[ref.ItemID]
		c.dayMoveTargets[it.ID] = ref.Version
	}
	return c
}
