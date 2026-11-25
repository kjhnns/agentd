package turnproto

import (
	"encoding/json"
	"fmt"
)

// ReplyContext carries evaluated source availability, never model claims.
// Keys use kind:key. Recheck these facts against the commit result at rendering.
type ReplyContext struct {
	Sources                 map[string]ReplySource
	UnavailableSource       bool
	RecommendationRequested bool
}
type ReplySource struct {
	Metrics       []string
	BudgetMetrics []string
}

var templates = map[string]string{
	"values": "Here are the requested values.", "goal_proposal": "Consider these goals.", "budget_status": "{0}", "missing_source": "That source is unavailable.",
	"food_assumption": "{0}", "choose_item": "Which item?", "choose_date": "Which date?", "choose_amount": "What amount?", "supply_photo": "Please provide the photo.", "choose_source": "Which source?", "choose_plan": "Which plan?", "confirm_duplicate": "Was this another serving?",
	"consider": "Consider {0}.", "compare": "Compare {0} with {1}.",
}

// DecodeReply drops invalid optional parts independently and reports only codes.
// Call Decode first: global JSON, duplicate-key and depth faults reject the answer.
func DecodeReply(raw json.RawMessage, n *Normalized, ctx ReplyContext) (Reply, []Issue) {
	out := Reply{Parts: []ReplyPart{}, Widgets: []string{}}
	reports := []Issue{}
	report := func(path, code string) { reports = append(reports, issue(path, code, "")) }
	if len(raw) == 0 {
		return out, reports
	}
	v, err := parse(raw)
	if err != nil {
		report("reply", "reply_json")
		return out, reports
	}
	m, ok := v.(map[string]any)
	if !ok || n == nil || !n.validated {
		report("reply", "reply_container")
		return out, reports
	}
	for k := range m {
		if k != "parts" && k != "widgets" {
			report("reply", "reply_container")
			return out, reports
		}
	}
	if len(m) != 2 {
		report("reply", "reply_container")
		return out, reports
	}
	schema, _ := fullSchema(n.context.Profile, activeIDs(n.context))
	defs := schema["$defs"].(fields)
	if ws, ok := m["widgets"].([]any); ok && len(ws) <= 4 {
		for i, v := range ws {
			w, ok := v.(string)
			if !ok || !contains(widgetIDs, w) || contains(out.Widgets, w) {
				report(fmt.Sprintf("reply.widgets[%d]", i), "widget")
				continue
			}
			out.Widgets = append(out.Widgets, w)
		}
	} else {
		report("reply.widgets", "widgets_container")
	}
	parts, ok := m["parts"].([]any)
	if !ok || len(parts) > 12 {
		report("reply.parts", "parts_container")
		return out, reports
	}
	// Additional clinical detection suppresses all optional prose.
	if n.clinical {
		if len(parts) > 0 {
			report("reply.parts", "clinical")
		}
		return out, reports
	}
	for _, o := range n.operations {
		if a, ok := o.Payload.(Ask); ok && contains([]string{"scope", "identity", "no_food"}, a.Purpose) {
			if len(parts) > 0 {
				report("reply.parts", "code_owned_purpose")
			}
			return out, reports
		}
	}
	result, errs := Simulate(n)
	if len(errs) > 0 {
		report("reply", "normalized")
		return out, reports
	}
	counts := map[string]int{}
	caps := map[string]int{"note": 2, "assumption": 4, "question": 2, "advice": 2, "numbers": 4}
	type pending struct {
		part ReplyPart
		path string
	}
	accepted := []pending{}
	for i, v := range parts {
		path := fmt.Sprintf("reply.parts[%d]", i)
		if err := check(v, defs["reply_part"].(fields), defs, path); err != nil {
			report(path, "part_shape")
			continue
		}
		m := v.(map[string]any)
		kind := m["kind"].(string)
		if counts[kind] >= caps[kind] {
			report(path, "part_limit")
			continue
		}
		b, _ := json.Marshal(canonicalNumbers(v))
		var part ReplyPart
		if kind == "numbers" {
			var p NumbersPart
			if err := json.Unmarshal(b, &p); err != nil {
				report(path, "part_shape")
				continue
			}
			if !validNumberSource(p.Source, n, result, ctx) {
				report(path, "number_source")
				continue
			}
			part = p
		} else {
			var p TextPart
			if err := json.Unmarshal(b, &p); err != nil {
				report(path, "part_shape")
				continue
			}
			if code := validTextPart(p, n, result, ctx); code != "" {
				report(path, code)
				continue
			}
			part = p
		}
		counts[kind]++
		accepted = append(accepted, pending{part, path})
	}
	hasNumbers := len(result.Plans) > 0
	for _, p := range accepted {
		if _, ok := p.part.(NumbersPart); ok {
			hasNumbers = true
		}
	}
	for _, p := range accepted {
		if t, ok := p.part.(TextPart); ok && t.Template == "values" && !hasNumbers {
			report(p.path, "values_source")
			continue
		}
		out.Parts = append(out.Parts, p.part)
	}
	return out, reports
}
func validMetric(id string, c Context) bool {
	if contains(fixedMetricIDs(), id) {
		return true
	}
	_, ok := c.Metrics[id]
	return ok
}
func activeMetric(id string, c Context) bool {
	if contains(fixedMetricIDs(), id) {
		return true
	}
	m, ok := c.Metrics[id]
	return ok && m.Active
}
func refFood(r ClaimRef, n *Normalized, result Result) (Food, bool) {
	if r.Kind == "item" && r.ItemIndex == nil {
		if it, ok := n.context.Items[r.Key]; ok && !it.Hidden && !contains(result.Removed, it.ID) {
			if changed, ok := result.Items[it.ID]; ok {
				return changed.Food, true
			}
			return it.Food, true
		}
		for _, o := range n.operations {
			if o.OpID == r.Key && o.Kind == AddKind {
				return o.Payload.(Add).Item, true
			}
		}
	}
	if r.Kind == "plan" && r.ItemIndex != nil {
		if p, ok := result.Plans[r.Key]; ok && *r.ItemIndex < len(p.Items) {
			return p.Items[*r.ItemIndex].Food, true
		}
		if p, ok := n.context.Plans[r.Key]; ok && *r.ItemIndex < len(p.Items) {
			return p.Items[*r.ItemIndex].Food, true
		}
	}
	return Food{}, false
}
func refExists(r ClaimRef, n *Normalized, result Result, ctx ReplyContext) bool {
	if r.ItemIndex != nil && r.Kind != "plan" {
		return false
	}
	if r.ItemIndex != nil && *r.ItemIndex < 0 {
		return false
	}
	if r.Kind == "item" || r.Kind == "plan" && r.ItemIndex != nil {
		_, ok := refFood(r, n, result)
		return ok
	}
	switch r.Kind {
	case "plan":
		_, a := n.context.Plans[r.Key]
		_, b := result.Plans[r.Key]
		return a || b
	case "proposal":
		_, ok := result.Proposals[r.Key]
		return ok
	case "day":
		_, ok := n.context.Dates[r.Key]
		return ok
	case "week":
		_, ok := ctx.Sources["week:"+r.Key]
		return ok
	}
	return false
}
func validRef(r ClaimRef, n *Normalized, result Result, ctx ReplyContext) bool {
	if !refExists(r, n, result, ctx) {
		return false
	}
	isItem := r.Kind == "item" || r.Kind == "plan" && r.ItemIndex != nil
	switch r.Field {
	case "name":
		return r.Metric == nil && (isItem || r.Kind == "plan" || r.Kind == "proposal")
	case "amount", "assumption":
		return r.Metric == nil && isItem
	case "value":
		return isItem && r.Metric != nil && validMetric(*r.Metric, n.context)
	case "total":
		return !isItem && contains([]string{"day", "week", "plan"}, r.Kind) && r.Metric != nil && validMetric(*r.Metric, n.context)
	case "target", "consumed", "left", "status":
		if isItem || !contains([]string{"day", "week", "plan", "proposal"}, r.Kind) || r.Metric == nil || !activeMetric(*r.Metric, n.context) {
			return false
		}
		src, ok := ctx.Sources[r.Kind+":"+r.Key]
		return ok && contains(src.BudgetMetrics, *r.Metric)
	}
	return false
}
func validNumberSource(s NumberSource, n *Normalized, result Result, ctx ReplyContext) bool {
	if !refExists(ClaimRef{Kind: s.Kind, Key: s.Key}, n, result, ctx) {
		return false
	}
	src, available := ctx.Sources[s.Kind+":"+s.Key]
	if s.Kind == "plan" {
		if _, ok := result.Plans[s.Key]; ok {
			available = true
			src.Metrics = fixedMetricIDs()
			for id := range n.context.Metrics {
				src.Metrics = append(src.Metrics, id)
			}
		}
	}
	if !available {
		return false
	}
	for _, id := range s.Metrics {
		if !validMetric(id, n.context) || !contains(src.Metrics, id) {
			return false
		}
	}
	return true
}
func validTextPart(p TextPart, n *Normalized, result Result, ctx ReplyContext) string {
	literal, ok := templates[p.Template]
	if !ok || (p.Text != nil && *p.Text != literal) {
		return "template"
	}
	max := 120
	if p.Kind == "advice" {
		max = 160
	}
	if p.Text != nil && textLength(*p.Text) > max {
		return "text_length"
	}
	for _, r := range p.Refs {
		if !validRef(r, n, result, ctx) {
			return "reference"
		}
	}
	one := func(field string) bool { return len(p.Refs) == 1 && p.Refs[0].Field == field }
	switch p.Kind {
	case "note":
		switch p.Template {
		case "values":
			if len(p.Refs) == 0 {
				return ""
			}
		case "goal_proposal":
			if one("name") && p.Refs[0].Kind == "proposal" {
				return ""
			}
		case "budget_status":
			if one("status") && contains([]string{"day", "week", "plan"}, p.Refs[0].Kind) {
				return ""
			}
		case "missing_source":
			if len(p.Refs) == 0 && ctx.UnavailableSource {
				return ""
			}
		}
	case "assumption":
		if p.Template == "food_assumption" && one("assumption") {
			f, ok := refFood(p.Refs[0], n, result)
			if ok && f.Assumption != "none" && f.Assumption != "" {
				return ""
			}
		}
	case "question":
		missing := map[string]string{"choose_item": "item", "choose_date": "date", "choose_amount": "amount", "supply_photo": "photo", "choose_source": "source", "choose_plan": "plan", "confirm_duplicate": "duplicate"}
		reason, ok := missing[p.Template]
		if !ok || len(p.Refs) != 0 {
			break
		}
		for _, o := range n.operations {
			if a, ok := o.Payload.(Ask); ok && a.Purpose == "clarify" && (contains(a.Missing, reason) || reason == "item" && len(a.Choices) > 0) {
				return ""
			}
		}
	case "advice":
		count := 1
		if p.Template == "compare" {
			count = 2
		} else if p.Template != "consider" {
			break
		}
		if !ctx.RecommendationRequested || len(p.Refs) != count {
			break
		}
		seen := map[string]bool{}
		for _, r := range p.Refs {
			if r.Field != "name" || (r.Kind != "item" && r.Kind != "plan") {
				return "predicate"
			}
			identity := r
			if r.Kind == "item" {
				if it, ok := n.context.Items[r.Key]; ok {
					identity.Key = it.ID
				}
			}
			b, _ := json.Marshal(identity)
			if seen[string(b)] {
				return "predicate"
			}
			seen[string(b)] = true
			if r.Kind == "plan" && r.ItemIndex == nil {
				if p, ok := result.Plans[r.Key]; ok {
					if p.Plan.Purpose != "comparison" {
						return "predicate"
					}
				} else if p, ok := n.context.Plans[r.Key]; !ok || p.Purpose != "comparison" {
					return "predicate"
				}
			}
		}
		return ""
	}
	return "predicate"
}
