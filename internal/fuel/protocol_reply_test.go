package fuel

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func replyFixture(t *testing.T) (ProtocolReceipt, ProtocolReplySnapshot) {
	t.Helper()
	h := newLocalHarness(t)
	date := h.svc.today()
	r := ProtocolReceipt{Schema: "fuel.turn.receipt/1", TurnID: "en_reply", Turn: ProtocolTurn{Date: date, Provider: "fake", Model: "model"}, Entry: Entry{ID: "en_reply", Date: date, Intent: "question"}, Days: map[string]ProtocolDayTotals{date: {After: ProtocolTotals{Values: map[string]float64{"kcal": 100, "protein_g": 10, "x_old": 5}, Unknown: map[string]int{"fiber_g": 2}}, Goals: &goals.Result{States: []goals.State{{Metric: "kcal", Label: "Energy", Unit: "kcal", Kind: "range", Period: "day", Target: protocolFloat(200), Consumed: 100, Status: "under"}}}}}}
	s := ProtocolReplySnapshot{Snapshot: h.snap(t, ""), Foods: map[string]turnproto.Food{}, UnavailableSource: true, RecommendationRequested: true, Metrics: []goals.Metric{{ID: "x_old", Label: "Old metric", Unit: "g"}}}
	f := executorFood("Rice")
	f.Assumption = "portion_estimate"
	s.Foods["rice"] = f
	f = executorFood("Beans")
	f.Assumption = "all_eaten"
	s.Foods["beans"] = f
	p := ProtocolPlanReceipt{ID: "pl_a", OpID: "plan", Label: "Lunch", Date: date, Items: []turnproto.Food{s.Foods["rice"]}, Totals: ProtocolTotals{Values: map[string]float64{"kcal": 100, "protein_g": 10}}, Goals: r.Days[date].Goals}
	s.Plans = []ProtocolPlanReceipt{p}
	week := r.Days[date]
	week.Goals = &goals.Result{States: []goals.State{{Metric: "kcal", Label: "Energy", Unit: "kcal", Kind: "cap", Period: "week", Target: protocolFloat(200), Consumed: 100, Status: "ok"}}}
	s.Weeks = map[string]ProtocolDayTotals{"week": week}
	return r, s
}

func replyTextPart(kind, template string, refs ...turnproto.ClaimRef) turnproto.TextPart {
	if refs == nil {
		refs = []turnproto.ClaimRef{}
	}
	return turnproto.TextPart{Kind: kind, Template: template, Refs: refs}
}
func replyRawParts(t *testing.T, parts ...any) json.RawMessage {
	t.Helper()
	if parts == nil {
		parts = []any{}
	}
	raw, err := json.Marshal(map[string]any{"parts": parts, "widgets": []string{}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func replyPtr(s string) *string { return &s }

func TestProtocolReplyCatalogue(t *testing.T) {
	item := turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "name"}
	beans := turnproto.ClaimRef{Kind: "item", Key: "beans", Field: "name"}
	plan := turnproto.ClaimRef{Kind: "plan", Key: "plan", Field: "name"}
	idx := 0
	for _, tc := range []struct {
		name string
		part any
		ok   bool
	}{
		{"values", replyTextPart("note", "values"), true},
		{"missing_source", replyTextPart("note", "missing_source"), true},
		{"goal_proposal_outside_executor_profile", replyTextPart("note", "goal_proposal", turnproto.ClaimRef{Kind: "proposal", Key: "p", Field: "name"}), false},
		{"day_status", replyTextPart("note", "budget_status", turnproto.ClaimRef{Kind: "day", Key: "2026-10-01", Field: "status", Metric: replyPtr("kcal")}), true},
		{"week_status", replyTextPart("note", "budget_status", turnproto.ClaimRef{Kind: "week", Key: "week", Field: "status", Metric: replyPtr("kcal")}), true},
		{"plan_status", replyTextPart("note", "budget_status", turnproto.ClaimRef{Kind: "plan", Key: "plan", Field: "status", Metric: replyPtr("kcal")}), true},
		{"assumption", replyTextPart("assumption", "food_assumption", turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "assumption"}), true},
		{"plan_assumption", replyTextPart("assumption", "food_assumption", turnproto.ClaimRef{Kind: "plan", Key: "plan", ItemIndex: &idx, Field: "assumption"}), true},
		{"consider", replyTextPart("advice", "consider", item), true},
		{"compare", replyTextPart("advice", "compare", item, beans), true},
		{"consider_plan", replyTextPart("advice", "consider", plan), true},
		{"numbers", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: "2026-10-01", Metrics: []string{"kcal", "protein_g"}}}, true},
		{"week_numbers", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "week", Key: "week", Metrics: []string{"kcal"}}}, true},
		{"plan_numbers", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "plan", Key: "plan", Metrics: []string{"kcal"}}}, true},
		{"retained_metric", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: "2026-10-01", Metrics: []string{"x_old"}}}, true},
		{"unknown_values", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: "2026-10-01", Metrics: []string{"fiber_g"}}}, true},
		{"wrong_kind", replyTextPart("advice", "values"), false},
		{"unknown_template", replyTextPart("note", "invented"), false},
		{"free_prose", turnproto.TextPart{Kind: "note", Template: "values", Text: replyPtr("Your allowance is exhausted."), Refs: []turnproto.ClaimRef{}}, false},
		{"exact_text", turnproto.TextPart{Kind: "note", Template: "values", Text: replyPtr("Here are the requested values."), Refs: []turnproto.ClaimRef{}}, true},
		{"filled_placeholder", turnproto.TextPart{Kind: "advice", Template: "consider", Text: replyPtr("Consider Rice."), Refs: []turnproto.ClaimRef{item}}, false},
		{"extra_ref", replyTextPart("note", "values", item), false},
		{"path", replyTextPart("advice", "consider", turnproto.ClaimRef{Kind: "item", Key: "/tmp/rice", Field: "name"}), false},
		{"url", replyTextPart("advice", "consider", turnproto.ClaimRef{Kind: "item", Key: "https://rice", Field: "name"}), false},
		{"history_only", replyTextPart("advice", "consider", turnproto.ClaimRef{Kind: "item", Key: "old_history", Field: "name"}), false},
		{"item_index", replyTextPart("advice", "consider", turnproto.ClaimRef{Kind: "item", Key: "rice", ItemIndex: &idx, Field: "name"}), false},
		{"metric_on_name", replyTextPart("advice", "consider", turnproto.ClaimRef{Kind: "item", Key: "rice", Metric: replyPtr("kcal"), Field: "name"}), false},
		{"same_food", replyTextPart("advice", "compare", item, item), false},
		{"no_status_metric", replyTextPart("note", "budget_status", turnproto.ClaimRef{Kind: "day", Key: "2026-10-01", Field: "status"}), false},
		{"inactive_target", replyTextPart("note", "budget_status", turnproto.ClaimRef{Kind: "day", Key: "2026-10-01", Field: "status", Metric: replyPtr("x_old")}), false},
		{"unsupported_status_field", replyTextPart("note", "budget_status", turnproto.ClaimRef{Kind: "day", Key: "2026-10-01", Field: "total", Metric: replyPtr("kcal")}), false},
		{"duplicate_metrics", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: "2026-10-01", Metrics: []string{"kcal", "kcal"}}}, false},
		{"unknown_metric", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: "2026-10-01", Metrics: []string{"not_metric"}}}, false},
		{"unknown_source", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: "2020-01-01", Metrics: []string{"kcal"}}}, false},
		{"empty_metrics", turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: "2026-10-01", Metrics: []string{}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s := replyFixture(t)
			r.Plans = s.Plans // A mandatory preview authorizes the values note.
			r.Reply = replyRawParts(t, tc.part)
			out := replyRender(t, r, s)
			if (len(out.Dropped) == 0) != tc.ok {
				t.Fatalf("accepted=%v want=%v: %+v", len(out.Dropped) == 0, tc.ok, out.Dropped)
			}
			for _, issue := range out.Dropped {
				if issue.Message != "" {
					t.Fatal("logged prose")
				}
			}
		})
	}
}

func TestProtocolReplyQuestionPredicates(t *testing.T) {
	for template, reason := range protocolQuestionReasons {
		for _, match := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%v", template, match), func(t *testing.T) {
				r, s := replyFixture(t)
				if match {
					r.Ask = []turnproto.Ask{{Purpose: "clarify", Missing: []string{reason}, Choices: []turnproto.Choice{{ItemID: "rice", Label: "99999 invented calories"}}}}
				}
				r.Reply = replyRawParts(t, replyTextPart("question", template))
				out := replyRender(t, r, s)
				if (len(out.Dropped) == 0) != match {
					t.Fatal(out.Dropped)
				}
				text := strings.Join(textBlocks(out.Log.Blocks), " ")
				if strings.Contains(text, "99999") {
					t.Fatal("used model choice label")
				}
				if match && template == "choose_item" && text != "Please identify the item and the change you want." {
					t.Fatal(text)
				}
			})
		}
	}
}

func TestProtocolReplyMalformedParts(t *testing.T) {
	for _, tc := range []struct {
		name, raw      string
		parts, widgets int
	}{
		{"missing", "", 0, 0}, {"null", "null", 0, 0}, {"array", "[]", 0, 0}, {"string", `"reply"`, 0, 0},
		{"unknown_key", `{"parts":[],"widgets":[],"extra":true}`, 0, 0},
		{"missing_widgets", `{"parts":[]}`, 0, 0},
		{"invalid_parts", `{"parts":{},"widgets":["week"]}`, 0, 1},
		{"invalid_widget", `{"parts":[{"kind":"note","template":"missing_source","refs":[]}],"widgets":["unknown","week",4,"week"]}`, 1, 1},
		{"unknown_part_key", `{"parts":[{"kind":"note","template":"missing_source","refs":[],"extra":1},{"kind":"note","template":"missing_source","refs":[]}],"widgets":[]}`, 1, 0},
		{"bad_text_type", `{"parts":[{"kind":"note","template":"missing_source","refs":[],"text":3}],"widgets":[]}`, 0, 0},
		{"null_refs", `{"parts":[{"kind":"note","template":"missing_source","refs":null}],"widgets":[]}`, 0, 0},
		{"missing_refs", `{"parts":[{"kind":"note","template":"missing_source"}],"widgets":[]}`, 0, 0},
		{"bad_ref_type", `{"parts":[{"kind":"advice","template":"consider","refs":[{"kind":"item","key":3,"field":"name"}]}],"widgets":[]}`, 0, 0},
		{"unknown_ref_key", `{"parts":[{"kind":"advice","template":"consider","refs":[{"kind":"item","key":"rice","field":"name","extra":1}]}],"widgets":[]}`, 0, 0},
		{"unknown_source_key", `{"parts":[{"kind":"numbers","source":{"kind":"day","key":"2026-10-01","metrics":["kcal"],"extra":1}}],"widgets":[]}`, 0, 0},
		{"too_many_parts", `{"parts":[` + strings.Repeat(`{},`, 12) + `{}],"widgets":["week"]}`, 0, 1},
		{"too_many_widgets", `{"parts":[],"widgets":["week","fluids","streaks","macros_today","weight_trend"]}`, 0, 0},
		{"duplicate_keys", `{"parts":[],"parts":[],"widgets":["week"]}`, 0, 0},
		{"deep", `{"parts":` + strings.Repeat(`[`, 18) + `0` + strings.Repeat(`]`, 18) + `,"widgets":[]}`, 0, 0},
		{"too_large", `{"parts":[],"widgets":[],"padding":"` + strings.Repeat("x", 65536) + `"}`, 0, 0},
		{"trailing", `{"parts":[],"widgets":[]} true`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s := replyFixture(t)
			r.Reply = json.RawMessage(tc.raw)
			rr := protocolReplyRenderer{receipt: r, current: s}
			parts, widgets := rr.optional()
			if len(parts) != tc.parts || len(widgets) != tc.widgets {
				t.Fatalf("parts=%v widgets=%v dropped=%v", parts, widgets, rr.dropped)
			}
			f := executorFood("Rice")
			r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, Date: r.Entry.Date, After: &f}}
			out := replyRender(t, r, s)
			if out.Log.Blocks[0].Text != "Logged Rice (100 g, 100 kcal)." {
				t.Fatal("optional fault lost confirmation")
			}
		})
	}
}

func TestProtocolReplyLimitsAndPredicates(t *testing.T) {
	for _, tc := range []struct {
		kind, template string
		cap            int
	}{{"note", "missing_source", 2}, {"assumption", "food_assumption", 4}, {"question", "choose_date", 2}, {"advice", "consider", 2}, {"numbers", "", 4}} {
		t.Run(tc.kind, func(t *testing.T) {
			r, s := replyFixture(t)
			r.Ask = []turnproto.Ask{{Purpose: "clarify", Missing: []string{"date"}}}
			parts := []any{}
			for i := 0; i < tc.cap+1; i++ {
				var part any = replyTextPart(tc.kind, tc.template)
				switch tc.kind {
				case "assumption":
					part = replyTextPart(tc.kind, tc.template, turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "assumption"})
				case "advice":
					part = replyTextPart(tc.kind, tc.template, turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "name"})
				case "numbers":
					part = turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: r.Entry.Date, Metrics: []string{"kcal"}}}
				}
				parts = append(parts, part)
			}
			r.Reply = replyRawParts(t, parts...)
			out := replyRender(t, r, s)
			found := false
			for _, issue := range out.Dropped {
				found = found || issue.Code == "part_limit"
			}
			if !found {
				t.Fatal(out.Dropped)
			}
		})
	}
	for _, tc := range []string{"recommendation_unrequested", "missing_source_available", "values_without_numbers", "consumable_plan", "none_assumption", "repeated_advice", "removed_food", "bad_plan_index", "negative_index", "long_text"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			p := replyTextPart("advice", "consider", turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "name"})
			switch tc {
			case "recommendation_unrequested":
				s.RecommendationRequested = false
			case "missing_source_available":
				s.UnavailableSource = false
				p = replyTextPart("note", "missing_source")
			case "values_without_numbers":
				p = replyTextPart("note", "values")
			case "consumable_plan":
				s.Plans[0].Consumable = true
				p.Refs[0] = turnproto.ClaimRef{Kind: "plan", Key: "plan", Field: "name"}
			case "none_assumption":
				f := s.Foods["rice"]
				f.Assumption = "none"
				s.Foods["rice"] = f
				p = replyTextPart("assumption", "food_assumption", turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "assumption"})
			case "repeated_advice":
				r.Reply = replyRawParts(t, p)
				first := replyRender(t, r, s)
				s.AdviceHistory = first.AdviceKeys
				if len(s.AdviceHistory) == 0 {
					t.Fatal("no advice key")
				}
			case "removed_food":
				f := s.Foods["rice"]
				r.Changes = []ProtocolChange{{Kind: turnproto.RemoveKind, ItemID: "rice", Before: &f, Date: r.Entry.Date}}
			case "bad_plan_index", "negative_index":
				idx := 12
				if tc == "negative_index" {
					idx = -1
				}
				p.Refs[0] = turnproto.ClaimRef{Kind: "plan", Key: "plan", ItemIndex: &idx, Field: "name"}
			case "long_text":
				p.Text = replyPtr(strings.Repeat("a", 161))
			}
			r.Reply = replyRawParts(t, p)
			out := replyRender(t, r, s)
			if len(out.Dropped) == 0 {
				t.Fatal("accepted failed predicate")
			}
		})
	}
}

func TestProtocolReplyFinalReferencesAndWidgetCatalogue(t *testing.T) {
	for _, tc := range []string{"fixed", "moved", "removed", "widgets"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			before := s.Foods["rice"]
			after := before
			after.PortionG = protocolFloat(50)
			after.Assumption = "portion_estimate"
			r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, OpID: "add", ItemID: "rice", Date: r.Entry.Date, After: &before}, {Kind: turnproto.FixKind, ItemID: "rice", Date: r.Entry.Date, Before: &before, After: &after}}
			if tc == "moved" {
				r.Changes = append(r.Changes, ProtocolChange{Kind: turnproto.MoveKind, ItemID: "new_rice", PreviousItemID: "rice", Date: "2026-09-30", PreviousDate: r.Entry.Date, Before: &after, After: &after})
			}
			if tc == "removed" {
				r.Changes = append(r.Changes, ProtocolChange{Kind: turnproto.RemoveKind, ItemID: "rice", Date: r.Entry.Date, Before: &after})
			}
			r.Reply = replyRawParts(t, replyTextPart("assumption", "food_assumption", turnproto.ClaimRef{Kind: "item", Key: "add", Field: "assumption"}))
			if tc == "widgets" {
				for _, widgets := range [][]string{{"macros_today", "week", "fluids", "streaks"}, {"weight_trend", "body_fat_trend"}} {
					r.Reply, _ = json.Marshal(map[string]any{"parts": []any{}, "widgets": widgets})
					out := replyRender(t, r, s)
					for _, w := range widgets {
						found := false
						for _, b := range out.Log.Blocks {
							found = found || b.Widget == w
						}
						if !found {
							t.Fatal("missing widget", w)
						}
					}
				}
				return
			}
			out := replyRender(t, r, s)
			text := strings.Join(textBlocks(out.Log.Blocks), " ")
			if tc == "removed" {
				if strings.Contains(text, "Estimated") {
					t.Fatal(text)
				}
			} else if !strings.Contains(text, "Estimated \"Rice\" at about 50 g.") {
				t.Fatal(text)
			}
		})
	}
}

func TestProtocolReplyAdviceAndLineBudget(t *testing.T) {
	for _, tc := range []string{"reversed", "line_limit", "values_with_numbers", "values_trimmed", "long_label"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			rice := turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "name"}
			beans := turnproto.ClaimRef{Kind: "item", Key: "beans", Field: "name"}
			numbers := turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: r.Entry.Date, Metrics: []string{"kcal"}}}
			switch tc {
			case "reversed":
				r.Reply = replyRawParts(t, replyTextPart("advice", "compare", rice, beans), replyTextPart("advice", "compare", beans, rice))
			case "line_limit":
				f := executorFood("Toast")
				r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, Date: r.Entry.Date, After: &f}}
				r.Reply = replyRawParts(t, replyTextPart("note", "missing_source"), replyTextPart("advice", "consider", rice))
			case "values_with_numbers":
				r.Reply = replyRawParts(t, replyTextPart("note", "values"), numbers)
			case "values_trimmed":
				f := executorFood("Toast")
				r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, Date: r.Entry.Date, After: &f}}
				r.Reply = replyRawParts(t, replyTextPart("note", "values"), numbers)
			case "long_label":
				f := s.Foods["rice"]
				f.Item = strings.Repeat("R", 160)
				s.Foods["rice"] = f
				r.Reply = replyRawParts(t, replyTextPart("advice", "consider", rice))
			}
			out := replyRender(t, r, s)
			text := strings.Join(textBlocks(out.Log.Blocks), " ")
			switch tc {
			case "reversed":
				if strings.Count(text, "Compare ") != 1 || len(out.AdviceKeys) != 1 {
					t.Fatal(text, out.AdviceKeys)
				}
			case "line_limit":
				if len(textBlocks(out.Log.Blocks)) != 2 || strings.Contains(text, "Consider") {
					t.Fatal(text)
				}
			case "values_with_numbers":
				if !strings.Contains(text, "requested values") || !strings.Contains(text, "100 kcal") {
					t.Fatal(text)
				}
			case "values_trimmed":
				if strings.Contains(text, "requested values") || !strings.Contains(text, "100 kcal") {
					t.Fatal(text)
				}
			case "long_label":
				if len(out.AdviceKeys) != 0 || len(out.Dropped) == 0 {
					t.Fatal("accepted lengthy suggestion")
				}
			}
		})
	}
}

func TestProtocolReplyLabelsStayLiteral(t *testing.T) {
	for _, name := range []string{"{1}", "{0}", "{kcal} bar", "100% cacao", "%s", "{{x}}"} {
		for _, template := range []string{"consider", "compare"} {
			t.Run(template+"/"+name, func(t *testing.T) {
				r, s := replyFixture(t)
				f := s.Foods["rice"]
				f.Item = name
				s.Foods["rice"] = f
				refs := []turnproto.ClaimRef{{Kind: "item", Key: "rice", Field: "name"}}
				want := "Consider " + protocolReplyLabel(name) + "."
				if template == "compare" {
					refs = append(refs, turnproto.ClaimRef{Kind: "item", Key: "beans", Field: "name"})
					want = "Compare " + protocolReplyLabel(name) + " with " + protocolReplyLabel("Beans") + "."
				}
				r.Reply = replyRawParts(t, replyTextPart("advice", template, refs...))
				out := replyRender(t, r, s)
				if len(out.Dropped) != 0 || !strings.HasPrefix(out.Log.Blocks[0].Text, want) {
					t.Fatalf("literal label: %+v, want %s", out, want)
				}
			})
		}
	}
}
