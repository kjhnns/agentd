package turnproto

import (
	"encoding/json"
	"strings"
	"testing"
)

func textPart(kind, template string, refs ...ClaimRef) TextPart {
	if refs == nil {
		refs = []ClaimRef{}
	}
	return TextPart{Kind: kind, Template: template, Refs: refs}
}
func replyRaw(t *testing.T, parts ...any) json.RawMessage {
	return mustJSON(t, map[string]any{"parts": parts, "widgets": []string{}})
}
func TestReplyClosedCatalogue(t *testing.T) {
	c := testContext()
	c.Metrics["x_old"] = Metric{Unit: "g", Active: false}
	it := c.Items["i1"]
	it.Food.Assumption = "portion_estimate"
	c.Items["i1"] = it
	p := plan("p").Payload.(Plan)
	p.Purpose = "comparison"
	p.Items[0].Assumption = "portion_estimate"
	n := mustValidate(t, c, op("p", PlanKind, p), ask("q", "answer"))
	ctx := ReplyContext{Sources: map[string]ReplySource{"day:2026-11-25": {Metrics: []string{"kcal", "protein_g", "x_old"}, BudgetMetrics: []string{"kcal"}}, "week:week1": {Metrics: []string{"kcal"}, BudgetMetrics: []string{"kcal"}}, "plan:p": {BudgetMetrics: []string{"kcal"}}}, UnavailableSource: true, RecommendationRequested: true}
	item := ClaimRef{Kind: "item", Key: "i1", Field: "name"}
	planRef := ClaimRef{Kind: "plan", Key: "p", Field: "name"}
	cases := []struct {
		name string
		part any
		ok   bool
	}{
		{"values", textPart("note", "values"), true},
		{"missing source", textPart("note", "missing_source"), true},
		{"budget status", textPart("note", "budget_status", ClaimRef{Kind: "day", Key: c.Today, Metric: sp("kcal"), Field: "status"}), true},
		{"week status", textPart("note", "budget_status", ClaimRef{Kind: "week", Key: "week1", Metric: sp("kcal"), Field: "status"}), true},
		{"plan status", textPart("note", "budget_status", ClaimRef{Kind: "plan", Key: "p", Metric: sp("kcal"), Field: "status"}), true},
		{"assumption", textPart("assumption", "food_assumption", ClaimRef{Kind: "item", Key: "i1", Field: "assumption"}), true},
		{"plan assumption", textPart("assumption", "food_assumption", ClaimRef{Kind: "plan", Key: "p", ItemIndex: ip(0), Field: "assumption"}), true},
		{"consider", textPart("advice", "consider", item), true},
		{"compare", textPart("advice", "compare", item, planRef), true},
		{"numbers", NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: c.Today, Metrics: []string{"kcal", "protein_g"}}}, true},
		{"historical metric", NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: c.Today, Metrics: []string{"x_old"}}}, true},
		{"plan numbers", NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "plan", Key: "p", Metrics: []string{"kcal"}}}, true},
		{"wrong kind", textPart("advice", "values"), false},
		{"unknown template", textPart("note", "made_up"), false},
		{"free assertion", TextPart{Kind: "note", Template: "values", Text: sp("Your allowance is exhausted."), Refs: []ClaimRef{}}, false},
		{"literal exact", TextPart{Kind: "note", Template: "values", Text: sp("Here are the requested values."), Refs: []ClaimRef{}}, true},
		{"filled placeholder", TextPart{Kind: "advice", Template: "consider", Text: sp("Consider rice."), Refs: []ClaimRef{item}}, false},
		{"extra ref", textPart("note", "values", item), false},
		{"path ref", textPart("advice", "consider", ClaimRef{Kind: "item", Key: "/tmp/item", Field: "name"}), false},
		{"history only ref", textPart("advice", "consider", ClaimRef{Kind: "item", Key: "history-id", Field: "name"}), false},
		{"item index", textPart("advice", "consider", ClaimRef{Kind: "item", Key: "i1", ItemIndex: ip(0), Field: "name"}), false},
		{"plan bad index", textPart("advice", "consider", ClaimRef{Kind: "plan", Key: "p", ItemIndex: ip(1), Field: "name"}), false},
		{"metric on name", textPart("advice", "consider", ClaimRef{Kind: "item", Key: "i1", Field: "name", Metric: sp("kcal")}), false},
		{"status no metric", textPart("note", "budget_status", ClaimRef{Kind: "day", Key: c.Today, Field: "status"}), false},
		{"inactive target", textPart("note", "budget_status", ClaimRef{Kind: "day", Key: c.Today, Field: "status", Metric: sp("x_old")}), false},
		{"unavailable target", textPart("note", "budget_status", ClaimRef{Kind: "day", Key: c.Today, Field: "status", Metric: sp("fiber_g")}), false},
		{"same comparison", textPart("advice", "compare", item, item), false},
		{"unsupported claim", textPart("note", "budget_status", ClaimRef{Kind: "day", Key: c.Today, Field: "total", Metric: sp("kcal")}), false},
		{"duplicate number metrics", NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: c.Today, Metrics: []string{"kcal", "kcal"}}}, false},
		{"unknown number metric", NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: c.Today, Metrics: []string{"madeup"}}}, false},
		{"unknown number source", NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: "2020-01-01", Metrics: []string{"kcal"}}}, false},
		{"empty metrics", NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: c.Today, Metrics: []string{}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, issues := DecodeReply(replyRaw(t, tc.part), n, ctx)
			if (len(r.Parts) == 1) != tc.ok || (len(issues) == 0) != tc.ok {
				t.Fatalf("parts=%v issues=%v", r.Parts, issues)
			}
			for _, e := range issues {
				if e.Message != "" {
					t.Fatal("reply diagnostics must not log model text")
				}
			}
		})
	}
}
func TestReplyQuestionPredicates(t *testing.T) {
	for template, reason := range map[string]string{"choose_item": "item", "choose_date": "date", "choose_amount": "amount", "supply_photo": "photo", "choose_source": "source", "choose_plan": "plan", "confirm_duplicate": "duplicate"} {
		t.Run(template, func(t *testing.T) {
			a := ask("q", "clarify").Payload.(Ask)
			a.Missing = []string{reason}
			n := mustValidate(t, testContext(), op("q", AskKind, a))
			r, e := DecodeReply(replyRaw(t, textPart("question", template)), n, ReplyContext{})
			if len(r.Parts) != 1 || len(e) != 0 {
				t.Fatal(e)
			}
			n = mustValidate(t, testContext(), ask("q", "answer"))
			r, e = DecodeReply(replyRaw(t, textPart("question", template)), n, ReplyContext{})
			if len(r.Parts) != 0 || len(e) != 1 {
				t.Fatal("unmatched question accepted")
			}
		})
	}
}
func TestReplyContainersAndIndependentDrops(t *testing.T) {
	n := mustValidate(t, testContext(), add("a", "beans"))
	ctx := ReplyContext{UnavailableSource: true}
	for _, tc := range []struct {
		name, raw      string
		parts, widgets int
	}{
		{"missing", "", 0, 0}, {"null", "null", 0, 0}, {"array", "[]", 0, 0}, {"string", `"reply"`, 0, 0}, {"unknown key", `{"parts":[],"widgets":[],"other":true}`, 0, 0}, {"missing widgets", `{"parts":[]}`, 0, 0},
		{"bad parts good widget", `{"parts":{},"widgets":["week"]}`, 0, 1},
		{"bad widget good part", `{"parts":[{"kind":"note","template":"missing_source","text":null,"refs":[]}],"widgets":["invented","week",4,"week"]}`, 1, 1},
		{"bad part good part", `{"parts":[{"kind":"note","template":"missing_source","text":null,"refs":[],"extra":1},{"kind":"note","template":"missing_source","text":null,"refs":[]}],"widgets":[]}`, 1, 0},
		{"bad text type", `{"parts":[{"kind":"note","template":"missing_source","text":3,"refs":[]}],"widgets":[]}`, 0, 0},
		{"too many parts", `{"parts":[` + strings.Repeat(`{},`, 12) + `{}],"widgets":["week"]}`, 0, 1},
		{"too many widgets", `{"parts":[],"widgets":["week","fluids","streaks","macros_today","weight_trend"]}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := DecodeReply(json.RawMessage(tc.raw), n, ctx)
			if len(r.Parts) != tc.parts || len(r.Widgets) != tc.widgets {
				t.Fatalf("%+v", r)
			}
			if len(mustSimulate(t, n).NewItems) != 1 {
				t.Fatal("reply changed operations")
			}
		})
	}
	for _, tc := range []struct {
		kind, template string
		cap            int
	}{{"note", "missing_source", 2}, {"assumption", "food_assumption", 4}, {"question", "choose_date", 2}, {"advice", "consider", 2}, {"numbers", "", 4}} {
		t.Run("cap/"+tc.kind, func(t *testing.T) {
			c := testContext()
			it := c.Items["i1"]
			it.Food.Assumption = "portion_estimate"
			c.Items["i1"] = it
			a := ask("q", "clarify").Payload.(Ask)
			a.Missing = []string{"date"}
			n := mustValidate(t, c, op("q", AskKind, a))
			ctx := ReplyContext{UnavailableSource: true, RecommendationRequested: true, Sources: map[string]ReplySource{"day:" + c.Today: {Metrics: []string{"kcal"}}}}
			var part any = textPart(tc.kind, tc.template)
			switch tc.kind {
			case "assumption":
				part = textPart(tc.kind, tc.template, ClaimRef{Kind: "item", Key: "i1", Field: "assumption"})
			case "advice":
				part = textPart(tc.kind, tc.template, ClaimRef{Kind: "item", Key: "i1", Field: "name"})
			case "numbers":
				part = NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: c.Today, Metrics: []string{"kcal"}}}
			}
			parts := []any{}
			for i := 0; i < tc.cap+1; i++ {
				parts = append(parts, part)
			}
			r, e := DecodeReply(replyRaw(t, parts...), n, ctx)
			if len(r.Parts) != tc.cap || len(e) != 1 || e[0].Code != "part_limit" {
				t.Fatalf("parts=%d errors=%v", len(r.Parts), e)
			}
		})
	}
}
func TestReplyDependenciesAndPredicates(t *testing.T) {
	n := mustValidate(t, testContext(), ask("q", "answer"))
	r, e := DecodeReply(replyRaw(t, textPart("note", "values")), n, ReplyContext{})
	if len(r.Parts) != 0 || len(e) != 1 {
		t.Fatal("values without numbers survived")
	}
	numbers := NumbersPart{Kind: "numbers", Source: NumberSource{Kind: "day", Key: "2026-11-25", Metrics: []string{"kcal"}}}
	ctx := ReplyContext{Sources: map[string]ReplySource{"day:2026-11-25": {Metrics: []string{"kcal"}}}}
	r, e = DecodeReply(replyRaw(t, textPart("note", "values"), numbers), n, ctx)
	if len(r.Parts) != 2 || len(e) != 0 {
		t.Fatal("wire-order number dependency failed")
	}
	for _, part := range []TextPart{textPart("note", "missing_source"), textPart("advice", "consider", ClaimRef{Kind: "item", Key: "i1", Field: "name"}), textPart("assumption", "food_assumption", ClaimRef{Kind: "item", Key: "i1", Field: "assumption"})} {
		r, e := DecodeReply(replyRaw(t, part), n, ReplyContext{})
		if len(r.Parts) != 0 || len(e) != 1 {
			t.Fatal("unsatisfied predicate survived")
		}
	}
	a := testAnswer(add("a", "beans"))
	a.ClinicalTopic = true
	n, errs := Validate(a, testContext())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	r, e = DecodeReply(replyRaw(t, textPart("note", "missing_source")), n, ReplyContext{UnavailableSource: true})
	if len(r.Parts) != 0 || len(e) != 1 || len(mustSimulate(t, n).NewItems) != 1 {
		t.Fatal("clinical suppression affected food")
	}
}
