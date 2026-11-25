package turnproto

import (
	"fmt"
	"math"
	"testing"
)

func TestOrderedSequenceRules(t *testing.T) {
	cases := []struct {
		name string
		ops  []Operation
		ok   bool
	}{
		{"fix move remove", []Operation{fix("f", "share", .5), move("m"), remove("r")}, true},
		{"fix add", []Operation{fix("f", "share", .5), add("a", "butter")}, true},
		{"move remove", []Operation{move("m"), remove("r")}, true},
		{"fix remove", []Operation{fix("f", "share", .5), remove("r")}, true},
		{"move fix", []Operation{move("m"), fix("f", "share", .5)}, false},
		{"remove fix", []Operation{remove("r"), fix("f", "share", .5)}, false},
		{"remove move", []Operation{remove("r"), move("m")}, false},
		{"two fixes", []Operation{fix("f", "share", .5), fix("g", "share", .7)}, false},
		{"two moves", []Operation{move("m"), move("n")}, false},
		{"two removes", []Operation{remove("r"), remove("s")}, false},
		{"duplicate operation id", []Operation{add("a", "beans"), add("a", "butter")}, false},
		{"duplicate names", []Operation{add("a", "Beans"), add("b", "beans")}, false},
		{"write and answer", []Operation{add("a", "beans"), ask("q", "answer")}, true},
		{"write and scope", []Operation{add("a", "beans"), ask("q", "scope")}, false},
		{"write and identity", []Operation{add("a", "beans"), ask("q", "identity")}, false},
		{"write and no food", []Operation{add("a", "beans"), ask("q", "no_food")}, false},
		{"move repeats target", []Operation{op("m", MoveKind, Move{Targets: []ItemRef{{ItemID: "i1", Version: "v1"}, {ItemID: "i1", Version: "v1"}}, When: When{Date: "2026-11-24"}})}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ok {
				mustValidate(t, testContext(), tc.ops...)
			} else {
				wantInvalid(t, testContext(), "", tc.ops...)
			}
		})
	}
}
func TestModeMatrix(t *testing.T) {
	for _, mode := range []string{"auto", "log", "question", "later"} {
		for _, o := range []Operation{add("a", "beans"), fix("f", "share", .5), remove("r"), move("m"), relog("rl", "item", "i1", 1), save("s"), plan("p"), ask("q", "answer"), ask("q", "scope"), ask("q", "identity"), ask("q", "no_food")} {
			t.Run(mode+"/"+string(o.Kind)+"/"+o.OpID+fmt.Sprint(o.Payload), func(t *testing.T) {
				c := testContext()
				c.Mode = mode
				if o.Kind == SaveDishesKind {
					c.PhotoIDs = []string{"photo"}
				}
				allowed := mode == "auto" || mode == "log" || mode == "question" && (o.Kind == PlanKind || o.Kind == AskKind) || mode == "later" && (o.Kind == SaveDishesKind || o.Kind == AskKind && o.Payload.(Ask).Purpose == "no_food")
				if allowed {
					mustValidate(t, c, o)
				} else {
					wantInvalid(t, c, "", o)
				}
			})
		}
	}
	c := testContext()
	c.Mode = "later"
	c.PhotoIDs = []string{"photo"}
	mustValidate(t, c, save("s"), ask("q", "answer"))
	a := ask("q", "clarify").Payload.(Ask)
	a.Missing = []string{"item"}
	mustValidate(t, c, op("q", AskKind, a))
	wantInvalid(t, c, "", ask("q", "clarify"))
}
func TestFixAndEvidenceRejections(t *testing.T) {
	for _, tc := range []struct {
		name, form string
		value      float64
	}{{"zero share", "share", 0}, {"large share", "share", 4.1}, {"zero amount", "portion_g", 0}, {"large amount", "portion_g", 5001}, {"zero delta", "portion_g_delta", 0}, {"large delta", "portion_g_delta", 5001}, {"negative delta limit", "volume_ml_delta", -5001}, {"count below limit", "count_delta", -4.1}, {"count above limit", "count_delta", 10.1}, {"zero count", "count_delta", 0}, {"remove via delta", "portion_g_delta", -150}, {"negative result", "count_delta", -2}, {"result over four", "count_delta", 3}, {"absolute over four", "portion_g", 401}, {"wrong unit", "volume_ml", 200}, {"wrong delta unit", "volume_ml_delta", 200}, {"round to zero", "portion_g", .01}} {
		t.Run(tc.name, func(t *testing.T) { wantInvalid(t, testContext(), "", fix("f", tc.form, tc.value)) })
	}
	for _, tc := range []struct {
		name string
		edit func(*Fix, *Context)
	}{
		{"revised with value", func(f *Fix, c *Context) { f.Change.Form = "revised"; r := testFood("rice"); f.Change.Revised = &r }},
		{"revised missing food", func(f *Fix, c *Context) { f.Change = Change{Form: "revised"} }},
		{"numeric with revised", func(f *Fix, c *Context) { r := testFood("rice"); f.Change.Revised = &r }},
		{"numeric missing value", func(f *Fix, c *Context) { f.Change.Value = nil }},
		{"false literal span", func(f *Fix, c *Context) { f.Evidence.UserSpan = sp("more") }},
		{"missing description", func(f *Fix, c *Context) { f.Evidence.Basis = "user_description" }},
		{"missing photo", func(f *Fix, c *Context) { f.Evidence.Basis = "photo" }},
		{"unknown photo", func(f *Fix, c *Context) { f.Evidence.PhotoIDs = []string{"unknown"} }},
		{"empty label evidence", func(f *Fix, c *Context) { f.Evidence.Basis = "label" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			f := fix("f", "share", .5).Payload.(Fix)
			tc.edit(&f, &c)
			wantInvalid(t, c, "", op("f", FixKind, f))
		})
	}
	for _, basis := range []string{"photo", "label", "user_description"} {
		c := testContext()
		c.Message = "100 g"
		c.EvidencePhotoIDs = []string{"old"}
		f := fix("f", "portion_g", 100).Payload.(Fix)
		f.Evidence = Evidence{Basis: basis, PhotoIDs: []string{"old"}, UserSpan: sp("100 g")}
		mustValidate(t, c, op("f", FixKind, f))
	}
	c := testContext()

	mustValidate(t, c, fix("f", "count_delta", .5))
	it := c.Items["i1"]
	it.FuelOwned = false
	it.AllowedForms = []string{"share"}
	it.CanMove = true
	it.CanRemove = true
	c.Items["i1"] = it

	mustValidate(t, c, fix("f", "share", .5), move("m"), remove("r"))
}
func TestRevisionRejections(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Food, *Context)
	}{
		{"kind", func(f *Food, c *Context) { f.Kind = "drink" }},
		{"implausible", func(f *Food, c *Context) { f.Kcal = 500 }},
		{"class density", func(f *Food, c *Context) { f.FoodClass = "leafy_vegetable" }},
		{"imported", func(f *Food, c *Context) { it := c.Items["i1"]; it.FuelOwned = false; c.Items["i1"] = it }},
		{"lost drink volume", func(f *Food, c *Context) {
			it := c.Items["i1"]
			it.Food.Kind = "drink"
			it.Food.VolumeML = ptr(250)
			c.Items["i1"] = it
			f.Kind = "drink"
		}},
		{"lost caffeine", func(f *Food, c *Context) {
			it := c.Items["i1"]
			it.Food.Kind = "drink"
			it.Food.CaffeineMG = ptr(50)
			c.Items["i1"] = it
			f.Kind = "drink"
		}},
		{"lost alcohol", func(f *Food, c *Context) {
			it := c.Items["i1"]
			it.Food.Kind = "drink"
			it.Food.AlcoholG = ptr(5)
			c.Items["i1"] = it
			f.Kind = "drink"
		}},
		{"lost dish amount", func(f *Food, c *Context) {
			it := c.Items["i1"]
			it.Dish = &Association{Unit: Unit{G: ptr(25)}}
			c.Items["i1"] = it
			f.PortionG = nil
		}},
		{"discard scale", func(f *Food, c *Context) { it := c.Items["i1"]; it.Food.ScaleG = ptr(80); c.Items["i1"] = it }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			food := testFood("revised")
			tc.edit(&food, &c)
			f := fix("f", "share", 1).Payload.(Fix)
			f.Change = Change{Form: "revised", Revised: &food}
			wantInvalid(t, c, "", op("f", FixKind, f))
		})
	}
}
func TestFoodBounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Food)
	}{
		{"kcal", func(f *Food) { f.Kcal = 3001 }}, {"protein", func(f *Food) { f.ProteinG = 301 }}, {"sugar", func(f *Food) { f.SugarG = ptr(301) }}, {"negative fiber", func(f *Food) { f.FiberG = ptr(-1) }}, {"caffeine", func(f *Food) { f.CaffeineMG = ptr(1001) }}, {"alcohol", func(f *Food) { f.AlcoholG = ptr(301) }}, {"portion", func(f *Food) { f.PortionG = ptr(5001) }}, {"volume", func(f *Food) { f.VolumeML = ptr(5001) }}, {"lever", func(f *Food) { f.Levers = &LegacyLevers{NutsG: ptr(5001)} }}, {"scale", func(f *Food) { f.ScaleG = ptr(99) }}, {"missing scaled amount", func(f *Food) { f.ScaleG = ptr(100); f.PortionG = nil }}, {"sat fat", func(f *Food) { f.SatFatG = 10 }}, {"mass", func(f *Food) { f.PortionG = ptr(20) }}, {"above pure fat", func(f *Food) { f.PortionG = ptr(50); f.Kcal = 500 }}, {"NaN", func(f *Food) { f.Kcal = math.NaN() }}, {"Inf", func(f *Food) { f.Kcal = math.Inf(1) }}, {"unknown staple", func(f *Food) { f.StapleKey = sp("invented") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := add("a", "beans").Payload.(Add)
			tc.edit(&p.Item)
			wantInvalid(t, testContext(), "", op("a", AddKind, p))
		})
	}
	for _, tc := range []struct {
		unit string
		max  float64
	}{{"g", 5000}, {"mg", 1000000}, {"ml", 5000}, {"count", 10000}, {"servings", 1000}} {
		for _, valid := range []bool{true, false} {
			t.Run(tc.unit+fmt.Sprint(valid), func(t *testing.T) {
				c := testContext()
				c.Metrics["x_test"] = Metric{Unit: tc.unit, Active: true}
				v := tc.max
				if !valid {
					v++
				}
				a := add("a", "beans").Payload.(Add)
				a.Item.Custom = map[string]*float64{"x_test": ptr(v)}
				o := op("a", AddKind, a)
				if valid {
					mustValidate(t, c, o)
				} else {
					wantInvalid(t, c, "", o)
				}
			})
		}
	}
	p := add("a", "beans").Payload.(Add)
	p.Item.FoodClass = "leafy_vegetable"
	r := mustSimulate(t, mustValidate(t, testContext(), op("a", AddKind, p)))
	if len(r.Checks) != 1 {
		t.Fatal("new soft discrepancy should flag")
	}
}
