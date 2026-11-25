package turnproto

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRound27CompactLevers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		ok    bool
	}{
		{"unknown", nil, true}, {"zero shorthand", float64(0), true}, {"nonzero shorthand", float64(1), false}, {"known zero", []any{0, 0, 0, 0, 0, nil}, true},
		{"all levers", []any{1, 2, 3, 4, 5, "unfiltered"}, true},
		{"individual unknown", []any{nil, 2, nil, 4, nil, "filtered"}, true},
		{"short", []any{0}, false}, {"long", []any{0, 0, 0, 0, 0, nil, 0}, false},
		{"brew in numeric column", []any{"filtered", 0, 0, 0, 0, nil}, false},
		{"numeric brew", []any{0, 0, 0, 0, 0, 1}, false}, {"bad brew", []any{0, 0, 0, 0, 0, "moka"}, false},
		{"negative", []any{-1, 0, 0, 0, 0, nil}, false}, {"over bound", []any{5001, 0, 0, 0, 0, nil}, false},
	} {
		for _, kind := range []string{"add", "plan", "fix", "save_dishes"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				var m fields
				_ = json.Unmarshal([]byte(compactTextGolden), &m)
				op := m["operations"].([]any)[0].(fields)
				p := op["payload"].(fields)
				f := p["foods"].([]any)[0].(fields)
				f["l"] = tc.value
				switch kind {
				case "plan":
					op["payload"] = fields{"date": "2026-11-25", "purpose": "meal", "items": []any{f}}
				case "fix":
					op["payload"] = fields{"target": fields{"item_id": "i1", "version": "v1", "disambiguator": nil}, "change": fields{"form": "revised", "value": nil, "revised": f}, "evidence": nil}
				case "save_dishes":
					op["payload"] = fields{"photo_indexes": []any{0}, "dishes": []any{fields{"name": "Rice", "kind": nil, "photo_index": 0, "x": nil, "y": nil, "unit": fields{"label": "spoon", "plural": "spoons", "g": 50, "ml": nil}, "per_unit": []any{65, 1.3, 14.3, .3, .1, 14, .3, nil, 0, 0}, "l": tc.value}}}
				}
				op["kind"] = kind
				a, err := DecodeProviderAt(mustJSON(t, m), Minimum, nil, When{Date: "2026-11-25"})
				if (err == nil) != tc.ok {
					t.Fatal(err)
				}
				if !tc.ok {
					return
				}
				var l *LegacyLevers
				switch p := a.Operations[0].Payload.(type) {
				case Add:
					l = p.Item.Levers
				case Plan:
					l = p.Items[0].Levers
				case Fix:
					l = p.Change.Revised.Levers
				case SaveDishes:
					l = p.Dishes[0].Levers
				}
				if tc.value == nil {
					if l != nil {
						t.Fatal(l)
					}
					return
				}
				want, ok := tc.value.([]any)
				if !ok {
					want = []any{0, 0, 0, 0, 0, nil}
				}
				raw, _ := json.Marshal([]any{l.PsylliumG, l.BetaGlucanG, l.NutsG, l.PulsesG, l.PlantProteinG, l.BrewMethod})
				var got []any
				_ = json.Unmarshal(raw, &got)
				expected, _ := json.Marshal(want)
				if string(raw) != string(expected) {
					t.Fatalf("%s != %s", raw, expected)
				}
			})
		}
	}
}

func TestRound27StorageBounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Food)
		path string
	}{
		{"sugar exceeds carbs", func(f *Food) { f.SugarG = ptr(f.CarbsG + .1) }, "sugar_g"},
		{"zero volume", func(f *Food) { f.VolumeML = ptr(0) }, "volume_ml"},
		{"volume rounds to zero", func(f *Food) { f.VolumeML = ptr(.04) }, "volume_ml"},
		{"grams round to zero", func(f *Food) { f.PortionG = ptr(.04); f.Nutrients = Nutrients{} }, "portion_g"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			p := add("a", "food").Payload.(Add)
			tc.edit(&p.Item)
			_, issues := Validate(Answer{Schema: AnswerSchema, ContextID: c.ID, Operations: []Operation{op("a", AddKind, p)}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}, c)
			if len(issues) != 1 || issues[0].Path != "operations.a."+tc.path {
				t.Fatal(issues)
			}
		})
	}
}

func TestRound27LeverNormalization(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Food, *Context)
		want *LegacyLevers
	}{
		{"known zero", func(f *Food, c *Context) { f.Levers = &LegacyLevers{NutsG: ptr(0)} }, &LegacyLevers{NutsG: ptr(0)}},
		{"nuts above portion", func(f *Food, c *Context) { f.Levers = &LegacyLevers{NutsG: ptr(106)} }, &LegacyLevers{}},
		{"psyllium above portion", func(f *Food, c *Context) { f.Levers = &LegacyLevers{PsylliumG: ptr(106)} }, &LegacyLevers{}},
		{"pulses without factor", func(f *Food, c *Context) { f.Levers = &LegacyLevers{PulsesG: ptr(200)} }, &LegacyLevers{}},
		{"pulses with factor", func(f *Food, c *Context) { c.PulsesDryToCooked = 3; f.Levers = &LegacyLevers{PulsesG: ptr(300)} }, &LegacyLevers{PulsesG: ptr(300)}},
		{"beta exceeds fibre", func(f *Food, c *Context) { f.FiberG = ptr(2); f.Levers = &LegacyLevers{BetaGlucanG: ptr(3)} }, &LegacyLevers{}},
		{"plant exceeds protein", func(f *Food, c *Context) { f.Levers = &LegacyLevers{PlantProteinG: ptr(f.ProteinG + 1)} }, &LegacyLevers{}},
		{"non drink brew", func(f *Food, c *Context) { f.Levers = &LegacyLevers{BrewMethod: sp("unfiltered")} }, &LegacyLevers{}},
		{"default brew", func(f *Food, c *Context) {
			f.Kind = "drink"
			c.CoffeeDefaultBrew = "filtered"
			f.Levers = &LegacyLevers{BrewMethod: sp("unknown")}
		}, &LegacyLevers{BrewMethod: sp("filtered")}},
		{"explicit brew", func(f *Food, c *Context) {
			f.Kind = "drink"
			c.CoffeeDefaultBrew = "filtered"
			f.Levers = &LegacyLevers{BrewMethod: sp("unfiltered")}
		}, &LegacyLevers{BrewMethod: sp("unfiltered")}},
		{"no name heuristic", func(f *Food, c *Context) { f.Item = "Bialetti moka stovetop"; f.Kind = "drink" }, nil},
		{"staple wins", func(f *Food, c *Context) {
			label := testFood("label")
			label.Levers = &LegacyLevers{NutsG: ptr(20)}
			c.Staples["s"] = Staple{Per100G: label}
			f.StapleKey = sp("s")
			f.Levers = &LegacyLevers{NutsG: ptr(10)}
		}, &LegacyLevers{NutsG: ptr(20)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			f := testFood("food")
			f.PortionG = ptr(100)
			tc.edit(&f, &c)
			got, err := normalizedFood(f, c)
			if err != nil || !reflect.DeepEqual(got.Levers, tc.want) {
				t.Fatalf("%+v want %+v err %v", got.Levers, tc.want, err)
			}
		})
	}
}

func TestRound27LeverWireInstructions(t *testing.T) {
	s, _ := ProviderSchema(Minimum, nil)
	raw := string(mustJSON(t, s))
	if !strings.Contains(raw, `"l"`) || strings.Contains(raw, `"levers"`) {
		t.Fatal("wrong compact lever schema")
	}
}
