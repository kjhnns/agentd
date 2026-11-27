package fuel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// ProtocolReplySnapshot is one account-scoped view captured after commit.
// Items holds current legacy cards, including associations and correction state.
// Reverted reports whether a later receipt reverted this turn.
// Foods and Plans supply optional references absent from the receipt.
// Weeks uses context week keys. Metrics includes retained custom definitions.
// The caller supplies request predicates and prior advice from trusted context.
// Zero predicates suppress claims whose evidence is unavailable.
type ProtocolReplySnapshot struct {
	Snapshot                Snapshot
	Items                   []ItemState
	Reverted                bool
	Foods                   map[string]turnproto.Food
	Plans                   []ProtocolPlanReceipt
	Weeks                   map[string]ProtocolDayTotals
	Metrics                 []goals.Metric
	UnavailableSource       bool
	RecommendationRequested bool
	AdviceHistory           []string
}

type protocolReplyRenderer struct {
	receipt ProtocolReceipt
	current ProtocolReplySnapshot
	dropped []turnproto.Issue
	advice  []string
}

func (r *protocolReplyRenderer) drop(path, code string) {
	r.dropped = append(r.dropped, turnproto.Issue{Path: path, Code: code})
}

// Reject duplicate keys and excessive nesting before decoding optional fields.
func protocolReplyJSON(raw []byte) bool {
	if len(raw) > 64<<10 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 16 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return true
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return false
				}
				key, ok := k.(string)
				if !ok || seen[key] {
					return false
				}
				seen[key] = true
				if !value(depth + 1) {
					return false
				}
			}
			tok, err = d.Token()
			return err == nil && tok == json.Delim('}')
		case '[':
			for d.More() {
				if !value(depth + 1) {
					return false
				}
			}
			tok, err = d.Token()
			return err == nil && tok == json.Delim(']')
		}
		return false
	}
	if !value(0) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

func protocolReplyObject(raw json.RawMessage, required, optional []string, out any) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return false
	}
	for _, key := range required {
		if _, ok := obj[key]; !ok {
			return false
		}
	}
	for key := range obj {
		found := false
		for _, k := range append(append([]string{}, required...), optional...) {
			found = found || key == k
		}
		if !found {
			return false
		}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil
}

func (r *protocolReplyRenderer) plan(key string) (ProtocolPlanReceipt, bool) {
	for _, list := range [][]ProtocolPlanReceipt{r.receipt.Plans, r.current.Plans} {
		for _, p := range list {
			if p.ID == key || p.OpID != "" && p.OpID == key {
				return p, true
			}
		}
	}
	return ProtocolPlanReceipt{}, false
}

func (r *protocolReplyRenderer) food(ref turnproto.ClaimRef) (turnproto.Food, string, bool) {
	if ref.Kind == "plan" && ref.ItemIndex != nil {
		p, ok := r.plan(ref.Key)
		if ok && *ref.ItemIndex >= 0 && *ref.ItemIndex < len(p.Items) {
			return p.Items[*ref.ItemIndex], fmt.Sprintf("plan:%s:%d", p.ID, *ref.ItemIndex), true
		}
	}
	if ref.Kind != "item" || ref.ItemIndex != nil {
		return turnproto.Food{}, "", false
	}
	key := ref.Key
	for _, c := range r.receipt.Changes {
		if c.Kind == turnproto.AddKind && c.OpID == key {
			key = c.ItemID
			break
		}
	}
	// Follow replacement identities and resolve the final value of ordered writes.
	for _, c := range r.receipt.Changes {
		if c.PreviousItemID == key && c.ItemID != "" {
			key = c.ItemID
		}
	}
	var found *turnproto.Food
	for _, c := range r.receipt.Changes {
		if c.ItemID == key {
			found = c.After
		}
	}
	if found != nil {
		return *found, "item:" + key, true
	}
	for _, c := range r.receipt.Changes {
		if c.ItemID == key && c.After == nil {
			return turnproto.Food{}, "", false
		}
	}
	f, ok := r.current.Foods[key]
	return f, "item:" + key, ok
}

func (r *protocolReplyRenderer) source(kind, key string) (ProtocolTotals, *goals.Result, bool) {
	switch kind {
	case "day":
		d, ok := r.receipt.Days[key]
		return d.After, d.Goals, ok
	case "week":
		d, ok := r.receipt.Weeks[key]
		if !ok {
			d, ok = r.current.Weeks[key]
		}
		return d.After, d.Goals, ok
	case "plan":
		p, ok := r.plan(key)
		if p.Goals == nil {
			return p.Totals, nil, ok
		}
		evaluated := *p.Goals
		evaluated.States = append([]goals.State{}, p.Goals.States...)
		for i, state := range evaluated.States {
			evaluated.States[i] = r.planBudgetState(p.Date, state)
		}
		return p.Totals, &evaluated, ok
	}
	// The executor's minimum profile cannot commit proposals.
	return ProtocolTotals{}, nil, false
}

func (r *protocolReplyRenderer) metric(key string) (string, string, bool) {
	for _, m := range goals.FixedMetrics() {
		if m.ID == key {
			return m.Label, m.Unit, true
		}
	}
	for _, m := range r.current.Metrics {
		if m.ID == key {
			return m.Label, m.Unit, true
		}
	}
	return "", "", false
}

func (r *protocolReplyRenderer) budget(ref turnproto.ClaimRef) string {
	if ref.Field != "status" || ref.Metric == nil || ref.ItemIndex != nil {
		return ""
	}
	if _, _, ok := r.metric(*ref.Metric); !ok {
		return ""
	}
	_, evaluated, ok := r.source(ref.Kind, ref.Key)
	if !ok || evaluated == nil {
		return ""
	}
	for _, s := range evaluated.States {
		if s.Metric != *ref.Metric || ref.Kind == "day" && s.Period == "week" || ref.Kind == "week" && s.Period != "week" {
			continue
		}
		return protocolBudgetText(s)
	}
	return ""
}

func (r *protocolReplyRenderer) numbers(s turnproto.NumberSource) string {
	if len(s.Metrics) < 1 || len(s.Metrics) > 11 {
		return ""
	}
	totals, evaluated, ok := r.source(s.Kind, s.Key)
	if !ok {
		return ""
	}
	seen := map[string]bool{}
	lines := []string{}
	for _, key := range s.Metrics {
		label, unit, valid := r.metric(key)
		if !valid || seen[key] {
			return ""
		}
		seen[key] = true
		value, known := totals.Values[key]
		unknown, counted := totals.Unknown[key]
		if !known && !counted {
			return ""
		}
		line := protocolReplyLabel(label) + ": "
		if known {
			line += protocolReplyNumber(value) + " " + unit
		} else {
			line += "unknown"
		}
		if unknown > 0 {
			line += fmt.Sprintf("; %d items unknown", unknown)
		}
		line += "."
		hasTarget := false
		if evaluated != nil {
			for _, state := range evaluated.States {
				if state.Metric == key && state.Target != nil && (s.Kind != "day" || state.Period != "week") && (s.Kind != "week" || state.Period == "week") {
					hasTarget = true
				}
			}
		}
		if !hasTarget && known && (s.Kind == "day" || s.Kind == "week") {
			period := "today"
			if s.Kind == "week" {
				period = "this week"
			} else if s.Key != r.receipt.Turn.Date {
				// A day in words, never an ISO date.
				period = protocolDayWords(s.Key, r.receipt.Turn.Date)
				if period != "yesterday" && period != "tomorrow" {
					period = "on " + period
				}
			}
			line = "You have had " + protocolReplyNumber(value) + " " + unit + " of " + strings.ToLower(label) + " " + period + "."
			if unknown > 0 {
				line += fmt.Sprintf(" Values for %d items are unknown.", unknown)
			}
		}
		if evaluated != nil {
			for _, state := range evaluated.States {
				if state.Metric == key && (s.Kind != "day" || state.Period != "week") && (s.Kind != "week" || state.Period == "week") {
					if status := protocolBudgetText(state); status != "" {
						line += " " + status
					}
				}
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, " ")
}

func (r *protocolReplyRenderer) question(template string) string {
	reason, ok := protocolQuestionReasons[template]
	if !ok {
		return ""
	}
	for _, ask := range r.receipt.Ask {
		if ask.Purpose != "clarify" {
			continue
		}
		matches := reason == "item" && len(ask.Choices) > 0
		for _, missing := range ask.Missing {
			matches = matches || missing == reason
		}
		if !matches {
			continue
		}
		line := protocolReplyTemplates[template].literal
		if reason == "item" {
			labels := []string{}
			for _, choice := range ask.Choices {
				if label := r.receipt.ChoiceLabels[choice.ItemID]; label != "" {
					labels = append(labels, label)
					continue
				}
				// Never render the model's choice label as a factual candidate.
				f, _, ok := r.food(turnproto.ClaimRef{Kind: "item", Key: choice.ItemID})
				if !ok {
					continue
				}
				label := protocolReplyLabel(f.Item)
				if amount := protocolFoodAmount(f); amount != "" {
					label += " (" + amount + ")"
				}
				labels = append(labels, label)
			}
			if len(labels) < 2 {
				return "Please identify the item and the change you want."
			}
			if len(labels) > 0 {
				line += " " + strings.Join(labels, "; ") + "."
			}
		}
		return line
	}
	return ""
}

func (r *protocolReplyRenderer) text(p turnproto.TextPart) (string, string) {
	t, ok := protocolReplyTemplates[p.Template]
	if !ok || p.Kind != t.kind || p.Text != nil && *p.Text != t.literal || len(p.Refs) > 4 {
		return "", ""
	}
	one := len(p.Refs) == 1
	switch p.Template {
	case "values":
		if len(p.Refs) == 0 {
			return t.literal, ""
		}
	case "missing_source":
		if len(p.Refs) == 0 && r.current.UnavailableSource {
			return t.literal, ""
		}
	case "budget_status":
		if one {
			return r.budget(p.Refs[0]), ""
		}
	case "food_assumption":
		if one && p.Refs[0].Field == "assumption" && p.Refs[0].Metric == nil {
			if f, _, ok := r.food(p.Refs[0]); ok {
				return protocolAssumption(f), ""
			}
		}
	case "consider", "compare":
		count := 1
		if p.Template == "compare" {
			count = 2
		}
		if !r.current.RecommendationRequested || len(p.Refs) != count {
			return "", ""
		}
		names, values, ids := []string{}, []string{}, []string{}
		for _, ref := range p.Refs {
			if ref.Field != "name" || ref.Metric != nil {
				return "", ""
			}
			f, id, ok := r.food(ref)
			if ok {
				names = append(names, protocolReplyLabel(f.Item))
				values = append(values, protocolFoodValues(f))
			} else {
				if ref.Kind != "plan" || ref.ItemIndex != nil {
					return "", ""
				}
				plan, ok := r.plan(ref.Key)
				if !ok || plan.Consumable {
					return "", ""
				}
				id = "plan:" + plan.ID
				names = append(names, protocolReplyLabel(plan.Label))
				for _, food := range plan.Items {
					values = append(values, protocolFoodValues(food))
				}
			}
			for _, prev := range ids {
				if prev == id {
					return "", ""
				}
			}
			ids = append(ids, id)
		}
		sort.Strings(ids)
		encoded, _ := json.Marshal(struct {
			Template string
			IDs      []string
		}{p.Template, ids})
		key := string(encoded)
		for _, prev := range append(append([]string{}, r.current.AdviceHistory...), r.advice...) {
			if prev == key {
				return "", ""
			}
		}
		// Replace only the trusted literal. Inserted labels stay data.
		pairs := make([]string, 0, 2*len(names))
		for i, name := range names {
			pairs = append(pairs, fmt.Sprintf("{%d}", i), name)
		}
		line := strings.NewReplacer(pairs...).Replace(t.literal)
		return line + " " + strings.Join(values, " "), key
	default:
		if p.Kind == "question" && len(p.Refs) == 0 {
			return r.question(p.Template), ""
		}
	}
	return "", ""
}

func (r *protocolReplyRenderer) optional() ([]string, []string) {
	raw := r.receipt.Reply
	if len(raw) == 0 {
		return nil, nil
	}
	if !protocolReplyJSON(raw) {
		r.drop("reply", "reply_json")
		return nil, nil
	}
	var container struct {
		Parts   json.RawMessage `json:"parts"`
		Widgets json.RawMessage `json:"widgets"`
	}
	if !protocolReplyObject(raw, []string{"parts", "widgets"}, nil, &container) {
		r.drop("reply", "reply_container")
		return nil, nil
	}
	widgets := []string{}
	var ws []json.RawMessage
	if json.Unmarshal(container.Widgets, &ws) == nil && ws != nil && len(ws) <= 4 {
		seen := map[string]bool{}
		for _, raw := range ws {
			var w string
			if json.Unmarshal(raw, &w) != nil || !protocolReplyWidget(w) || seen[w] {
				r.drop("reply.widgets", "widget")
				continue
			}
			seen[w] = true
			widgets = append(widgets, w)
		}
	} else {
		r.drop("reply.widgets", "widgets_container")
	}
	var parts []json.RawMessage
	if json.Unmarshal(container.Parts, &parts) != nil || parts == nil || len(parts) > 12 {
		r.drop("reply.parts", "parts_container")
		return nil, widgets
	}
	suppress := r.receipt.Clinical
	for _, a := range r.receipt.Ask {
		suppress = suppress || a.Purpose == "scope" || a.Purpose == "identity" || a.Purpose == "no_food"
	}
	if suppress {
		if len(parts) > 0 {
			r.drop("reply.parts", "code_owned_purpose")
		}
		return nil, widgets
	}
	type candidate struct{ line, template, kind, advice string }
	accepted := []candidate{}
	caps := map[string]int{"note": 2, "assumption": 4, "question": 2, "advice": 2, "numbers": 4}
	counts := map[string]int{}
	hasNumbers := len(r.receipt.Plans) > 0
	for i, raw := range parts {
		path := fmt.Sprintf("reply.parts[%d]", i)
		var tag struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(raw, &tag) != nil || caps[tag.Kind] == 0 {
			r.drop(path, "part_shape")
			continue
		}
		if counts[tag.Kind] >= caps[tag.Kind] {
			r.drop(path, "part_limit")
			continue
		}
		var line, template, advice string
		if tag.Kind == "numbers" {
			var p turnproto.NumbersPart
			if !protocolReplyObject(raw, []string{"kind", "source"}, nil, &p) {
				r.drop(path, "part_shape")
				continue
			}
			line = r.numbers(p.Source)
		} else {
			var p turnproto.TextPart
			if !protocolReplyObject(raw, []string{"kind", "template", "refs"}, []string{"text"}, &p) || p.Refs == nil {
				r.drop(path, "part_shape")
				continue
			}
			template = p.Template
			valid := true
			for _, ref := range p.Refs {
				valid = valid && ref.Key != "" && utf8.RuneCountInString(ref.Key) <= 128 && (ref.ItemIndex == nil || *ref.ItemIndex >= 0)
			}
			if valid {
				line, advice = r.text(p)
			}
		}
		if line == "" {
			r.drop(path, "predicate")
			continue
		}
		counts[tag.Kind]++
		if tag.Kind == "numbers" {
			hasNumbers = true
		}
		accepted = append(accepted, candidate{line, template, tag.Kind, advice})
	}
	lines := []string{}
	// Mandatory changes and previews never compete with optional text for space.
	limit := 8
	if protocolHasIntakeChanges(r.receipt) {
		limit = 1
	}
	seen := map[string]bool{}
	seenAdvice := map[string]bool{}
	renderedNumbers := len(r.receipt.Plans) > 0
	for _, p := range accepted {
		if p.template == "values" && !hasNumbers {
			r.drop("reply.parts", "values_source")
			continue
		}
		if p.template == "values" && len(r.receipt.Plans) == 0 && limit-len(lines) < 2 {
			r.drop("reply.parts", "line_limit")
			continue
		}
		max := 120
		if p.kind == "advice" {
			max = 160
		}
		if p.kind != "numbers" && utf8.RuneCountInString(p.line) > max {
			r.drop("reply.parts", "text_length")
			continue
		}
		if len(lines) >= limit {
			r.drop("reply.parts", "line_limit")
			continue
		}
		if seen[p.line] || p.advice != "" && seenAdvice[p.advice] {
			r.drop("reply.parts", "duplicate")
			continue
		}
		seen[p.line] = true
		lines = append(lines, p.line)
		renderedNumbers = renderedNumbers || p.kind == "numbers"
		if p.advice != "" {
			seenAdvice[p.advice] = true
			r.advice = append(r.advice, p.advice)
		}
	}
	if !renderedNumbers {
		kept := lines[:0]
		for _, line := range lines {
			if line == protocolReplyTemplates["values"].literal {
				r.drop("reply.parts", "values_source")
			} else {
				kept = append(kept, line)
			}
		}
		lines = kept
	}
	return lines, widgets
}

func protocolReplyWidget(w string) bool {
	switch w {
	case "macros_today", "week", "fluids", "weight_trend", "body_fat_trend", "streaks":
		return true
	}
	return false
}
