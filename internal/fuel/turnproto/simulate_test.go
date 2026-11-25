package turnproto

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestFixFormsExactArithmetic(t *testing.T) {
	for _, tc := range []struct {
		name, form                                  string
		value, amount, kcal, protein, custom, count float64
		volume                                      bool
	}{
		{"absolute grams", "portion_g", 120, 120, 240, 12, 6, 4.8, false},
		{"absolute volume", "volume_ml", 120, 120, 240, 12, 6, 4.8, true},
		{"revision share", "share", .5, 50, 100, 5, 2.5, 2, false},
		{"add grams", "portion_g_delta", 25, 175, 350, 17.5, 8.8, 7, false},
		{"subtract grams", "portion_g_delta", -25, 125, 250, 12.5, 6.3, 5, false},
		{"add volume", "volume_ml_delta", 25, 175, 350, 17.5, 8.8, 7, true},
		{"subtract volume", "volume_ml_delta", -25, 125, 250, 12.5, 6.3, 5, true},
		{"count from base", "count_delta", 1, 250, 500, 25, 12.5, 10, false},
		{"subtract base count", "count_delta", -.5, 100, 200, 10, 5, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Metrics["x_nuts"] = Metric{Unit: "g", Describe: "nuts", Active: true}
			it := c.Items["i1"]
			it.Base.Custom = map[string]*float64{"x_nuts": ptr(5)}
			it.Base.Levers = &LegacyLevers{NutsG: ptr(3), BrewMethod: sp("filtered")}
			it.Base.SugarG = nil
			unit := Unit{Label: "spoon", Plural: "spoons", G: ptr(25)}
			if tc.volume {
				it.Base.Kind = "drink"
				it.Base.VolumeML = it.Base.PortionG
				it.Base.PortionG = nil
				unit.ML = unit.G
				unit.G = nil
			}
			it.Food = scaleFood(it.Base, 1.5)
			it.Dish = &Association{SpreadID: "sp1", DishID: "d1", Unit: unit, Count: 6}
			c.Items["i1"] = it
			n := mustValidate(t, c, fix("f", tc.form, tc.value))
			r := mustSimulate(t, n)
			got := r.Items["i1"]
			amount := got.Food.PortionG
			if tc.volume {
				amount = got.Food.VolumeML
			}
			if val(amount) != tc.amount || got.Food.Kcal != tc.kcal || got.Food.ProteinG != tc.protein || val(got.Food.Custom["x_nuts"]) != tc.custom || got.Dish.Count != tc.count {
				t.Fatalf("wrong values: %+v dish=%+v", got.Food, got.Dish)
			}
			if got.Food.SugarG != nil || got.Food.Levers.PsylliumG != nil || *got.Food.Levers.BrewMethod != "filtered" {
				t.Fatal("unknowns or brew method lost")
			}
			if !reflect.DeepEqual(c.Items["i1"], it) {
				t.Fatal("mutated caller item")
			}
		})
	}
}
func TestRevisionMoveRemove(t *testing.T) {
	c := testContext()
	c.Metrics["x_nuts"] = Metric{Unit: "g", Describe: "nuts", Active: true}
	it := c.Items["i1"]
	it.Food.Custom = map[string]*float64{"x_nuts": ptr(6)}
	it.Base.Custom = map[string]*float64{"x_nuts": ptr(4)}
	it.Dish = &Association{SpreadID: "sp1", DishID: "d2", Unit: Unit{Label: "spoon", Plural: "spoons", G: ptr(25)}, Count: 6}
	c.Items["i1"] = it
	revised := testFood("new rice")
	revised.PortionG = ptr(80)
	revised.Kcal = 160
	revised.ProteinG = 8
	revised.CarbsG = 24
	revised.FatG = 3.2
	revised.Custom = map[string]*float64{"x_nuts": nil}
	f := fix("f", "share", 1).Payload.(Fix)
	f.Change = Change{Form: "revised", Revised: &revised}
	for _, withRemove := range []bool{false, true} {
		t.Run(map[bool]string{false: "move", true: "remove after move"}[withRemove], func(t *testing.T) {
			ops := []Operation{op("f", FixKind, f), move("m")}
			if withRemove {
				ops = append(ops, remove("r"))
			}
			r := mustSimulate(t, mustValidate(t, c, ops...))
			if r.Steps[1].After.Food.Kcal != 160 || r.Steps[1].After.Dish.Count != 3.2 || r.Steps[1].After.Version != "v1" || r.Steps[1].After.ID != "i1" || r.Steps[1].After.Dish.SpreadID != "sp1" {
				t.Fatal("move lost corrected values or identity")
			}
			if !reflect.DeepEqual(r.Steps[1].After.PhotoIDs, []string{"old_photo"}) {
				t.Fatal("photo provenance lost")
			}
			if r.Days["2026-11-25"].Before.Values["kcal"] != 300 || r.Days["2026-11-25"].After.Values["kcal"] != 0 {
				t.Fatal("source day delta wrong")
			}
			if withRemove {
				if len(r.Items) != 0 || len(r.Removed) != 1 || r.Steps[2].After != nil {
					t.Fatal("remove not terminal")
				}
			} else {
				if r.Days["2026-11-24"].After.Values["kcal"] != 160 || r.Days["2026-11-24"].After.Unknown["x_nuts"] != 1 {
					t.Fatal("destination totals or unknowns wrong")
				}
			}
		})
	}
}
func TestRelogExactSources(t *testing.T) {
	for _, kind := range []string{"item", "recent", "plan"} {
		for _, scale := range []float64{.5, 1, 1.5, 2} {
			t.Run(kind+"/"+jsonNumber(scale), func(t *testing.T) {
				c := testContext()
				c.Metrics["x_old"] = Metric{Unit: "g", Describe: "old", Active: false}
				c.Metrics["x_new"] = Metric{Unit: "g", Describe: "new", Active: true}
				it := c.Items["i1"]
				it.Food.Custom = map[string]*float64{"x_old": ptr(12.3)}
				it.Food.Levers = &LegacyLevers{NutsG: ptr(3.3), BrewMethod: sp("unfiltered")}
				it.Food.SugarG = nil
				it.Dish = &Association{SpreadID: "sp1", DishID: "d1", Unit: Unit{Label: "spoon", Plural: "spoons", G: ptr(25)}, Count: 6}
				c.Items["i1"] = it
				c.Recent["r1"] = Source{Version: "v1", Item: it, Selected: true}
				c.Plans["p1"] = FrozenPlan{Version: "v1", Purpose: "meal", Items: []Item{it}, Selected: true}
				key := map[string]string{"item": "i1", "recent": "r1", "plan": "p1"}[kind]
				o := relog("copy", kind, key, scale)
				if kind == "plan" && scale != 1 {
					wantInvalid(t, c, "plan", o)
					return
				}
				r := mustSimulate(t, mustValidate(t, c, o))
				got := r.NewItems[0].Item
				want := []float64{150 * scale, 300 * scale, round(12.3 * scale), round(3.3 * scale), 6 * scale}
				actual := []float64{*got.Food.PortionG, got.Food.Kcal, *got.Food.Custom["x_old"], *got.Food.Levers.NutsG, got.Dish.Count}
				if !reflect.DeepEqual(actual, want) {
					t.Fatalf("got %v want %v", actual, want)
				}
				if v, ok := got.Food.Custom["x_new"]; !ok || v != nil || got.Food.SugarG != nil || *got.Food.Levers.BrewMethod != "unfiltered" {
					t.Fatal("exact copy lost unknowns or metadata")
				}
				if kind == "plan" && !reflect.DeepEqual(r.ConsumedPlans, []string{"p1"}) {
					t.Fatal("plan was not consumed")
				}
			})
		}
	}
}
func jsonNumber(v float64) string { b, _ := json.Marshal(v); return string(b) }
func TestPlanTotalsAndNoIntake(t *testing.T) {
	c := testContext()
	c.Mode = "question"
	c.Metrics["x_nuts"] = Metric{Unit: "g", Active: true}
	a := testFood("beans")
	a.Custom = map[string]*float64{"x_nuts": ptr(12)}
	b := testFood("water")
	b.Kind = "drink"
	b.PortionG = nil
	b.VolumeML = ptr(250)
	b.Nutrients = Nutrients{}
	b.Custom = map[string]*float64{"x_nuts": nil}
	p := plan("p").Payload.(Plan)
	p.Date = "2026-11-26"
	p.Items = []Food{a, b}
	r := mustSimulate(t, mustValidate(t, c, op("p", PlanKind, p)))
	tot := r.Plans["p"].Totals
	for _, tc := range []struct {
		metric  string
		sum     float64
		unknown int
	}{{"kcal", 200, 0}, {"protein_g", 10, 0}, {"water_ml", 250, 0}, {"x_nuts", 12, 1}, {"sugar_g", 2, 1}, {"caffeine_mg", 0, 2}} {
		if tot.Values[tc.metric] != tc.sum || tot.Unknown[tc.metric] != tc.unknown {
			t.Fatalf("%s: %+v", tc.metric, tot)
		}
	}
	if len(r.NewItems) != 0 || len(r.Items) != 0 || len(r.Days) != 0 {
		t.Fatal("plan changed intake")
	}
}
func TestStapleAndCarbNormalization(t *testing.T) {
	for _, tc := range []struct {
		name, basis string
		fiber       *float64
		carbs, net  float64
	}{{"total", "total", ptr(10), 30, 25}, {"available", "available", ptr(10), 35, 30}, {"unknown fiber", "available", nil, 30, 30}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Metrics["x_nuts"] = Metric{Unit: "g", Active: true}
			label := testFood("label")
			label.CarbsG = 60
			label.FiberG = tc.fiber
			label.Kcal = 300
			label.Custom = map[string]*float64{"x_nuts": nil}
			c.Staples["bread"] = Staple{Per100G: label, CarbsBasis: tc.basis}
			p := add("a", "bread").Payload.(Add)
			p.Item.PortionG = ptr(50)
			p.Item.StapleKey = sp("bread")
			p.Item.Custom = map[string]*float64{"x_nuts": ptr(2)}
			r := mustSimulate(t, mustValidate(t, c, op("a", AddKind, p)))
			f := r.NewItems[0].Item.Food
			if f.CarbsG != tc.carbs || val(f.NetCarbsG) != tc.net || f.Kcal != 150 || val(f.Custom["x_nuts"]) != 2 {
				t.Fatalf("wrong label normalization: %+v", f)
			}
		})
	}
	for _, tc := range []struct {
		name       string
		net, fiber *float64
		want       float64
	}{{"derive", nil, ptr(5), 25}, {"no fiber", nil, nil, 30}, {"explicit", ptr(29), ptr(5), 29}, {"floor zero", nil, ptr(40), 0}} {
		t.Run(tc.name, func(t *testing.T) {
			p := add("a", "beans").Payload.(Add)
			p.Item.NetCarbsG = tc.net
			p.Item.FiberG = tc.fiber
			r := mustSimulate(t, mustValidate(t, testContext(), op("a", AddKind, p)))
			if *r.NewItems[0].Item.Food.NetCarbsG != tc.want {
				t.Fatal("wrong net carbs")
			}
		})
	}
}
func TestDishBindingAndImmutableTemplate(t *testing.T) {
	c := testContext()
	c.PhotoIDs = []string{"photo"}
	c.PhotoLog = true
	c.RequiredDishNames = []string{"beans"}
	a := add("a", "beans").Payload.(Add)
	a.Dish = &DishRef{SaveOpID: "save", UnitCount: 1}
	a.Item.Kcal = 210
	n := mustValidate(t, c, save("save"), op("a", AddKind, a))
	r := mustSimulate(t, n)
	if r.Spreads["save"].Dishes[0].PerUnit.Kcal != 200 || r.NewItems[0].Item.Food.Kcal != 210 || r.NewItems[0].Item.Dish.Count != 1 {
		t.Fatal("dish template was coupled to eaten estimate")
	}
	// Caller mutations must not alter the validated list or its snapshot.
	c.PhotoIDs[0] = "changed"
	ops := n.Operations()
	s := ops[0].Payload.(SaveDishes)
	s.Dishes[0].PerUnit.Kcal = 999
	r2 := mustSimulate(t, n)
	if !reflect.DeepEqual(r, r2) {
		t.Fatal("normalized snapshot is mutable")
	}
}
func TestRoundingAndSnapshots(t *testing.T) {
	c := testContext()
	p := add("a", "beans").Payload.(Add)
	p.Item.ProteinG = 10.05
	p.Item.CarbsG = 30.05
	p.Item.FiberG = ptr(5.04)
	p.Item.NetCarbsG = nil
	p.Item.Kcal = 200.05
	r := mustSimulate(t, mustValidate(t, c, op("a", AddKind, p)))
	f := r.NewItems[0].Item.Food
	if f.ProteinG != 10.1 || f.CarbsG != 30.1 || *f.NetCarbsG != 25 || f.Kcal != 200.1 {
		t.Fatalf("rounding: %+v", f)
	}
	r = mustSimulate(t, mustValidate(t, c, fix("f", "share", .5), move("m")))
	if r.Steps[0].Before.Food.Kcal != 300 || r.Steps[0].After.Food.Kcal != 100 || r.Steps[1].After.Food.Kcal != 100 {
		t.Fatal("step snapshots were overwritten")
	}
	r.Steps[1].After.Food.Kcal = 999
	if r.Steps[0].After.Food.Kcal != 100 {
		t.Fatal("step aliases")
	}
}
