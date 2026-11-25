package turnproto

import (
	"reflect"
	"testing"
)

func TestStapleCustomUnknowns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		label    *float64
		estimate *float64
		want     *float64
	}{{"unknown", nil, nil, nil}, {"explicit estimate", nil, ptr(.04), ptr(.04)}, {"label takes precedence", ptr(12.3), ptr(1), ptr(6.15)}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Metrics["x_value"] = Metric{Unit: "servings", Active: true}
			label := testFood("label")
			label.Custom["x_value"] = tc.label
			c.Staples["beans"] = Staple{Per100G: label}
			p := add("a", "beans").Payload.(Add)
			p.Item.PortionG = ptr(50)
			p.Item.StapleKey = sp("beans")
			p.Item.Custom["x_value"] = tc.estimate
			r := mustSimulate(t, mustValidate(t, c, op("a", AddKind, p)))
			if !reflect.DeepEqual(r.NewItems[0].Item.Food.Custom["x_value"], tc.want) {
				t.Fatal("staple custom precedence or unknown changed")
			}
		})
	}
}

func TestFrozenPlanMetricEvolution(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
		new    bool
	}{{"deactivated", false, false}, {"new active metric", false, true}, {"restored retained metric", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Metrics["x_old"] = Metric{Unit: "servings", Describe: "original meaning", Active: tc.active}
			if tc.new {
				c.Metrics["x_new"] = Metric{Unit: "count", Describe: "new meaning", Active: true}
			}
			f := testFood("beans")
			f.Custom["x_old"] = ptr(.04)
			f.StapleKey = sp("beans")
			f.Kcal = 200.123
			f.SugarG = nil
			f.NetCarbsG = nil
			frozen := FrozenPlan{Version: "v1", Purpose: "meal", Items: []Item{expectedNewFood(f, When{Date: "2026-11-26"}, nil)}, Selected: true}
			c.Plans["p1"] = clone(frozen)
			c.GoalsRevision = "changed_after_plan"
			changedLabel := testFood("beans")
			changedLabel.Kcal = 999
			c.Staples["beans"] = Staple{Per100G: changedLabel}
			r := mustSimulate(t, mustValidate(t, c, relog("r", "plan", "p1", 1)))
			want := clone(f)
			if tc.new {
				want.Custom["x_new"] = nil
			}
			if !reflect.DeepEqual(r.NewItems[0].Item.Food, want) || !reflect.DeepEqual(c.Plans["p1"], frozen) {
				t.Fatal("plan changed or exact relog re-estimated frozen food")
			}
			totals := r.Days[c.Today].After
			_, hasOld := totals.Values["x_old"]
			if hasOld != tc.active || tc.active && totals.Values["x_old"] != .04 || tc.new && totals.Unknown["x_new"] != 1 {
				t.Fatal("current totals lost inactive or unknown semantics")
			}
		})
	}
}

func TestProposalModeMatrix(t *testing.T) {
	for _, mode := range []string{"auto", "log", "later", "question"} {
		t.Run(mode, func(t *testing.T) {
			c := testContext()
			c.Profile, c.Mode = Full, mode
			o := proposal(t, proposalDocument())
			if mode == "later" || mode == "question" {
				wantInvalid(t, c, "mode", o)
				return
			}
			r := mustSimulate(t, mustValidate(t, c, o))
			if len(r.Proposals) != 1 || len(r.Days) != 0 || len(r.NewItems) != 0 || c.GoalsRevision != "g1" {
				t.Fatal("proposal changed active state")
			}
		})
	}
}
