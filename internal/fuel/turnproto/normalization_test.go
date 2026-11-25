package turnproto

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

func TestNormalizedDishAmounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		volume bool
		amount float64
		kcal   float64
		want   float64
	}{{"review density regression", false, 1.06, 9.8, 1.1}, {"drink amount", true, 1.06, 0, 1.1}, {"round down", false, 1.04, 0, 1}, {"zero grams", false, .04, 0, 0}, {"zero ml", true, .04, 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			s := save("s").Payload.(SaveDishes)
			s.Dishes[0].Unit.G = ptr(tc.amount)
			s.Dishes[0].PerUnit = DishNutrients{Kcal: tc.kcal}
			if tc.volume {
				s.Dishes[0].Kind = "drink"
				s.Dishes[0].Unit.G = nil
				s.Dishes[0].Unit.ML = ptr(tc.amount)
			}
			if tc.want == 0 {
				wantInvalid(t, c, "rounding", op("s", SaveDishesKind, s))
				return
			}
			n := mustValidate(t, c, op("s", SaveDishesKind, s))
			r := mustSimulate(t, n)
			d := r.Spreads["s"].Dishes[0]
			if val(d.Unit.G)+val(d.Unit.ML) != tc.want || !reflect.DeepEqual(d, n.Operations()[0].Payload.(SaveDishes).Dishes[0]) {
				t.Fatalf("normalized dish changed: %+v", d)
			}
		})
	}
}

func TestDishToleranceUsesRawUnit(t *testing.T) {
	for _, tc := range []struct {
		amount float64
		ok     bool
	}{{1.06, true}, {1.07, true}, {1.075, false}, {1.1, false}} {
		t.Run(jsonNumber(tc.amount), func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			s := save("s").Payload.(SaveDishes)
			s.Dishes[0].Unit.G = ptr(1.06)
			s.Dishes[0].PerUnit = DishNutrients{}
			a := add("a", "beans").Payload.(Add)
			a.Item.Nutrients = Nutrients{}
			a.Item.PortionG = ptr(tc.amount)
			a.Dish = &DishRef{SaveOpID: "s", UnitCount: 1}
			ops := []Operation{op("s", SaveDishesKind, s), op("a", AddKind, a)}
			if tc.ok {
				r := mustSimulate(t, mustValidate(t, c, ops...))
				if val(r.NewItems[0].Item.Dish.Unit.G) != 1.1 || r.NewItems[0].Item.Dish.Count != 1 {
					t.Fatal("binding did not copy normalized unit")
				}
			} else {
				wantInvalid(t, c, "dish", ops...)
			}
		})
	}
}

func TestValidateNormalizedSimulationProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(20261125))
	for i := 0; i < 300; i++ {
		// Generate valid mixed turns without rejection sampling.
		c := testContext()
		c.Metrics["x_value"] = Metric{Unit: "servings", Describe: "servings", Active: true}
		c.PhotoIDs = []string{"photo"}
		food := func(name string) Food {
			f := testFood(name)
			f.PortionG = ptr(100 + rng.Float64()*200)
			f.Kcal += rng.Float64()
			f.Custom["x_value"] = ptr(rng.Float64() / 10)
			return f
		}
		a := add("a", "beans").Payload.(Add)
		a.Item = food("beans")
		s := save("s").Payload.(SaveDishes)
		s.Dishes[0].Unit.G = a.Item.PortionG
		s.Dishes[0].PerUnit = a.Item.Nutrients.DishValues()
		if i%2 == 0 {
			a.Item.Kind = "drink"
			a.Item.VolumeML, a.Item.PortionG = a.Item.PortionG, nil
			s.Dishes[0].Kind = "drink"
			s.Dishes[0].Unit.ML, s.Dishes[0].Unit.G = s.Dishes[0].Unit.G, nil
		}
		a.Dish = &DishRef{SaveOpID: "s", UnitCount: 1}
		p := plan("p").Payload.(Plan)
		p.Items = []Food{food("soup"), food("bread")}
		f := fix("f", "share", .25+rng.Float64()*2)
		if i%3 == 0 {
			revised := food("new rice")
			if i%6 == 0 {
				it := c.Items["i1"]
				it.Food.ScaleG = ptr(350.06)
				c.Items["i1"] = it
				revised.ScaleG = ptr(400.06)
				c.Message = "400.06 g"
			}
			payload := f.Payload.(Fix)
			payload.Change = Change{Form: "revised", Revised: &revised}
			f.Payload = payload
		}
		fp := f.Payload.(Fix)
		fp.Evidence = Evidence{Basis: "photo", PhotoIDs: c.PhotoIDs}
		f.Payload = fp
		scale := []float64{.5, 1, 1.5, 2}[rng.Intn(4)]
		ops := []Operation{op("s", SaveDishesKind, s), op("a", AddKind, a), op("p", PlanKind, p), f, relog("r", "item", "i1", scale)}
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			n := mustValidate(t, c, ops...)
			// Reproduce the validation pass to retain its computed result.
			validation := &Normalized{validated: true, context: n.context, operations: cloneOperations(ops)}
			want, errs := run(validation, true)
			if len(errs) != 0 {
				t.Fatal(errs)
			}
			got := mustSimulate(t, n)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("simulation differs from validation\ngot: %s\nwant: %s", mustJSON(t, got), mustJSON(t, want))
			}
		})
	}
}

func TestNormalizedRevisionScaleReadings(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprint(fresh), func(t *testing.T) {
			c := testContext()
			it := c.Items["i1"]
			it.Food.ScaleG = ptr(150.06)
			c.Items["i1"] = it
			food := testFood("rice")
			want := 150.1
			if fresh {
				food.ScaleG = ptr(200.06)
				c.Message = "200.06 g"
				want = 200.1
			}
			f := fix("f", "share", 1).Payload.(Fix)
			f.Change = Change{Form: "revised", Revised: &food}
			n := mustValidate(t, c, op("f", FixKind, f))
			r := mustSimulate(t, n)
			if val(r.Items["i1"].Food.ScaleG) != want || !reflect.DeepEqual(r.Items["i1"].Food, *n.Operations()[0].Payload.(Fix).Change.Revised) {
				t.Fatal("simulation reinterpreted the normalized scale reading")
			}
		})
	}
}
