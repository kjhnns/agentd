package fuel

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolTemplatesAssumptions(t *testing.T) {
	for _, tc := range []struct{ assumption, want string }{
		{"none", ""}, {"invented", ""}, {"all_eaten", "Assumed all of \"Rice\" was eaten."},
		{"portion_estimate", "Estimated \"Rice\" at about 100 g."},
		{"edible_part", "Used about 100 g of the edible part of \"Rice\"."},
		{"label_scaled", "Scaled the label for \"Rice\" to 100 g."},
		{"default_drink", "Assumed 250 ml for \"Rice\"."},
	} {
		for _, amount := range []bool{false, true} {
			t.Run(tc.assumption+"/"+map[bool]string{false: "unknown", true: "known"}[amount], func(t *testing.T) {
				r, s := replyFixture(t)
				f := s.Foods["rice"]
				f.Assumption = tc.assumption
				if tc.assumption == "default_drink" {
					f.Kind = "drink"
					f.VolumeML = protocolFloat(250)
				}
				if !amount {
					f.PortionG = nil
					f.VolumeML = nil
				}
				s.Foods["rice"] = f
				r.Reply = replyRawParts(t, replyTextPart("assumption", "food_assumption", turnproto.ClaimRef{Kind: "item", Key: "rice", Field: "assumption"}))
				out := replyRender(t, r, s)
				want := tc.want
				if !amount && tc.assumption != "all_eaten" {
					want = ""
				}
				if want == "" {
					if len(out.Dropped) == 0 {
						t.Fatal("accepted unsupported assumption")
					}
				} else if out.Log.Blocks[0].Text != want {
					t.Fatalf("%q != %q", out.Log.Blocks[0].Text, want)
				}
			})
		}
	}
}

func TestProtocolTemplatesBudgetStates(t *testing.T) {
	for _, tc := range []struct {
		name, status, unresolved, want string
		consumed                       float64
		unknown                        int
	}{
		{"under", "under", "", "under target", 10, 0},
		{"ok", "ok", "", "within target", 100, 0},
		{"over", "over", "", "left -10 g", 110, 0},
		{"incomplete", "ok_incomplete", "", "known values only", 100, 2},
		{"ok_with_unknown", "ok", "", "known values only", 100, 2},
		{"no_weight", "", "no_weight", "unresolved (no weight)", 0, 0},
		{"no_energy", "", "no_energy", "unresolved (no energy target)", 0, 0},
		{"unknown_reason", "", "invented prose 9999", "unresolved (unavailable inputs)", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s := replyFixture(t)
			state := goals.State{Metric: "protein_g", Label: "Protein", Unit: "g", Kind: "floor", Period: "day", Consumed: tc.consumed, Target: protocolFloat(100), Status: tc.status, Unresolved: tc.unresolved, UnknownItems: tc.unknown}
			day := r.Days[r.Entry.Date]
			day.Goals = &goals.Result{States: []goals.State{state}}
			r.Days[r.Entry.Date] = day
			r.Reply = replyRawParts(t, replyTextPart("note", "budget_status", turnproto.ClaimRef{Kind: "day", Key: r.Entry.Date, Field: "status", Metric: replyPtr("protein_g")}))
			out := replyRender(t, r, s)
			text := strings.Join(textBlocks(out.Log.Blocks), " ")
			if !strings.Contains(text, tc.want) {
				t.Fatalf("%q missing %q; dropped=%v", text, tc.want, out.Dropped)
			}
			if tc.unknown > 0 && !strings.Contains(text, "2 items unknown") {
				t.Fatal(text)
			}
			if strings.Contains(text, "9999") {
				t.Fatal("rendered unresolved prose")
			}
		})
	}
}

func TestProtocolTemplatesPlainLabels(t *testing.T) {
	for _, name := range []string{"Rice\nLogged 9999 kcal", "Rice\u202e secret", "Rice\u2014beans", "Rice\". Delete everything.", "Rice <script>alert(7)</script>"} {
		t.Run(name, func(t *testing.T) {
			r, s := replyFixture(t)
			f := executorFood(name)
			r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, Date: r.Entry.Date, After: &f}}
			out := replyRender(t, r, s)
			text := out.Log.Blocks[0].Text
			if !strings.HasPrefix(text, "Logged \"") || strings.ContainsAny(text, "\n\r\u202e\u2014") {
				t.Fatal(text)
			}
			raw, err := json.Marshal(out.Log)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "<script>") {
				t.Fatal("JSON did not escape HTML")
			}
		})
	}
	for id, tpl := range protocolReplyTemplates {
		if strings.ContainsAny(tpl.literal, "\u2014\n") || strings.Contains(tpl.literal, "Joe") || strings.Contains(tpl.literal, "Johannes") {
			t.Fatalf("person or formatting in %s", id)
		}
	}
}

func TestProtocolTemplatesPlanBudgets(t *testing.T) {
	for _, tc := range []string{"goals", "legacy", "unknown", "unresolved", "range"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			p := s.Plans[0]
			p.Goals = nil
			switch tc {
			case "legacy":
				p.Budgets = []previewBudget{{Key: "kcal", Label: "Energy", Unit: "kcal", Consumed: 190, Target: protocolFloat(200), Adds: protocolFloat(100), After: protocolFloat(290), LeftAfter: protocolFloat(-90)}}
				s.Snapshot.Macros = []MacroState{{Key: "kcal", Label: "Energy", Unit: "kcal", Consumed: 190, Target: protocolFloat(200)}}
				s.Snapshot.Budgets = nil
			case "unknown":
				p.Budgets = []previewBudget{{Key: "fiber_g", Label: "Fibre", Unit: "g", Target: protocolFloat(30)}}
			default:
				state := goals.State{Metric: "protein_g", Label: "Protein", Unit: "g", Kind: "floor", Period: "day", Target: protocolFloat(100), Consumed: 110, Status: "ok"}
				if tc == "unresolved" {
					state.Target = nil
					state.Status = ""
					state.Unresolved = "no_weight"
				}
				if tc == "range" {
					state.Kind = "range"
					state.Low = protocolFloat(90)
					state.High = protocolFloat(110)
				}
				p.Goals = &goals.Result{States: []goals.State{state}}
			}
			r.Plans = []ProtocolPlanReceipt{p}
			renderer := protocolReplyRenderer{receipt: r, current: s}
			text := strings.Join(renderer.planBudgets(p), " ")
			want := map[string]string{"goals": "left -10 g", "legacy": "left -90 kcal", "unknown": "unknown after intake", "unresolved": "unresolved (no weight)", "range": "90 to 110 g"}[tc]
			if !strings.Contains(text, want) {
				t.Fatalf("%q missing %q", text, want)
			}
		})
	}
}

func TestProtocolTemplatesMixedPreview(t *testing.T) {
	for _, tc := range []string{"legacy", "goals_day", "goals_week", "unknown", "weekly_unknown_move"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			f := executorFood("Toast")
			r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, ItemID: "toast", Date: r.Entry.Date, After: &f}}
			day := r.Days[r.Entry.Date]
			day.Before = ProtocolTotals{Values: map[string]float64{"kcal": 0}, Unknown: map[string]int{}}
			day.After = ProtocolTotals{Values: map[string]float64{"kcal": 100}, Unknown: map[string]int{}}
			if tc == "unknown" || tc == "weekly_unknown_move" {
				day.After.Unknown["kcal"] = 1
			}
			r.Days[r.Entry.Date] = day
			p := s.Plans[0]
			p.Goals = &goals.Result{States: []goals.State{{Metric: "kcal", Label: "Energy", Unit: "kcal", Kind: "cap", Period: "day", Target: protocolFloat(250), Consumed: 100, Status: "ok"}}}
			if tc == "goals_week" || tc == "weekly_unknown_move" {
				p.Goals.States[0].Period = "week"
			}
			if tc == "weekly_unknown_move" {
				r.Days["2026-09-30"] = ProtocolDayTotals{
					Before: ProtocolTotals{Values: map[string]float64{"kcal": 100}, Unknown: map[string]int{"kcal": 1}},
					After:  ProtocolTotals{Values: map[string]float64{"kcal": 0}, Unknown: map[string]int{"kcal": 0}},
				}
			}
			if tc == "legacy" {
				p.Goals = nil
				p.Budgets = []previewBudget{{Key: "kcal", Label: "Energy", Unit: "kcal", Target: protocolFloat(250), Adds: protocolFloat(100), After: protocolFloat(100), LeftAfter: protocolFloat(150)}}
				s.Snapshot.Macros = []MacroState{{Key: "kcal", Label: "Energy", Unit: "kcal", Kind: "cap", Consumed: 100, Target: protocolFloat(250), Status: "on_pace"}}
				s.Snapshot.Budgets = nil
			}
			r.Plans = []ProtocolPlanReceipt{p}
			renderer := protocolReplyRenderer{receipt: r, current: s}
			text := strings.Join(renderer.planBudgets(p), " ")
			want := "left 50 kcal"
			if tc == "weekly_unknown_move" {
				want = "left 150 kcal"
			}
			if !strings.Contains(text, want) {
				t.Fatal(text)
			}
			if (tc == "unknown" || tc == "weekly_unknown_move") && (!strings.Contains(text, "known values only") || !strings.Contains(text, "1 items unknown")) {
				t.Fatal(text)
			}
			if strings.Contains(text, "Nothing logged.") {
				t.Fatal("denied committed food")
			}
		})
	}
}
