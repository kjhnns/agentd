package turnproto

import (
	"bytes"
	"fmt"
	"math"
	"testing"
)

func TestCustomPrecision(t *testing.T) {
	for _, unit := range []string{"g", "mg", "ml", "count", "servings"} {
		for _, tc := range []struct {
			value, scale, want float64
		}{{.04, 1, .04}, {12.3, .5, 6.15}, {.003, .5, .0015}} {
			t.Run(unit+"/"+jsonNumber(tc.value), func(t *testing.T) {
				c := testContext()
				c.Metrics["x_value"] = Metric{Unit: unit, Describe: "custom value", Active: true}
				f := testFood("beans")
				f.Custom["x_value"] = ptr(tc.value)
				nf, err := normalizedFood(f, c)
				if err != nil || val(nf.Custom["x_value"]) != tc.value {
					t.Fatalf("normalization lost precision: %+v, %v", nf, err)
				}
				got := scaleFood(nf, tc.scale)
				if val(got.Custom["x_value"]) != tc.want {
					t.Fatalf("scaled custom = %.17g, want %.17g", val(got.Custom["x_value"]), tc.want)
				}
				sum := totals([]Item{{Food: got}}, c)
				if sum.Values["x_value"] != tc.want {
					t.Fatalf("total = %.17g, want %.17g", sum.Values["x_value"], tc.want)
				}
			})
		}
	}
}

func TestCustomSmallSums(t *testing.T) {
	for _, tc := range []struct {
		count int
		value float64
	}{{12, .04}, {1000, .00004}, {10000, .000003}} {
		t.Run(fmt.Sprintf("%d/%g", tc.count, tc.value), func(t *testing.T) {
			c := testContext()
			c.Metrics["x_value"] = Metric{Unit: "servings", Active: true}
			items := make([]Item, tc.count+1)
			for i := 0; i < tc.count; i++ {
				items[i].Food.Custom = map[string]*float64{"x_value": ptr(tc.value)}
			}
			got := totals(items, c)
			want := float64(tc.count) * tc.value
			if math.Abs(got.Values["x_value"]-want) > 1e-12 || got.Unknown["x_value"] != 1 {
				t.Fatalf("totals = %+v, want %.17g and one unknown", got, want)
			}
		})
	}
}

func TestCustomSmallTurnTotals(t *testing.T) {
	for _, count := range []int{1, 8, 12} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			c := testContext()
			c.Metrics["x_value"] = Metric{Unit: "servings", Active: true}
			var ops []Operation
			for i := 0; i < count; i++ {
				p := add(fmt.Sprint(i), fmt.Sprint("food", i)).Payload.(Add)
				p.Item.Custom["x_value"] = ptr(.04)
				ops = append(ops, op(fmt.Sprint(i), AddKind, p))
			}
			r := mustSimulate(t, mustValidate(t, c, ops...))
			got := r.Days[c.Today].After
			if math.Abs(got.Values["x_value"]-.04*float64(count)) > 1e-15 || got.Unknown["x_value"] != 0 {
				t.Fatalf("turn totals = %+v", got)
			}
			for _, item := range r.NewItems {
				if val(item.Item.Food.Custom["x_value"]) != .04 {
					t.Fatal("turn lost item precision")
				}
			}
		})
	}
}

func TestCustomPrecisionOperationPaths(t *testing.T) {
	for _, path := range []string{"add", "plan", "save", "revised", "fix", "relog", "staple"} {
		t.Run(path, func(t *testing.T) {
			c := testContext()
			c.Metrics["x_value"] = Metric{Unit: "servings", Describe: "servings", Active: true}
			f := testFood("beans")
			f.Custom["x_value"] = ptr(.04)
			var o Operation
			switch path {
			case "add", "staple":
				p := add("o", "beans").Payload.(Add)
				p.Item = f
				if path == "staple" {
					label := clone(f)
					label.Custom["x_value"] = ptr(.08)
					c.Staples["beans"] = Staple{Per100G: label}
					p.Item.PortionG = ptr(50)
					p.Item.StapleKey = sp("beans")
				}
				o = op("o", AddKind, p)
			case "plan":
				p := plan("o").Payload.(Plan)
				p.Items = []Food{f}
				o = op("o", PlanKind, p)
			case "save":
				c.PhotoIDs = []string{"photo"}
				p := save("o").Payload.(SaveDishes)
				o = op("o", SaveDishesKind, p)
			case "revised":
				p := fix("o", "share", 1).Payload.(Fix)
				p.Change = Change{Form: "revised", Revised: &f}
				o = op("o", FixKind, p)
			case "fix", "relog":
				it := c.Items["i1"]
				it.Base.Custom["x_value"] = ptr(.08)
				it.Food.Custom["x_value"] = ptr(.08)
				c.Items["i1"] = it
				o = fix("o", "share", .5)
				if path == "relog" {
					o = relog("o", "item", "i1", .5)
				}
			}
			r := mustSimulate(t, mustValidate(t, c, o))
			var got float64
			switch path {
			case "plan":
				got = r.Plans["o"].Totals.Values["x_value"]
			case "save":
				raw := mustJSON(t, r.Spreads["o"].Dishes[0])
				if bytes.Contains(raw, []byte(`"custom"`)) || bytes.Contains(raw, []byte(`"sugar_g"`)) {
					t.Fatal("template contains item metrics")
				}
				return
			default:
				got = r.Days[c.Today].After.Values["x_value"]
			}
			if got != .04 {
				t.Fatalf("custom = %.17g, want .04", got)
			}
		})
	}
}
