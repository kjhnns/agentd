package turnproto

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestMoveDay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*Context, *MoveDay)
		count int
		valid bool
	}{
		{"all", nil, 32, true},
		{"one exception", func(c *Context, p *MoveDay) { p.Except = []ItemRef{{ItemID: "keep", Version: "v1"}} }, 31, true},
		{"empty", func(c *Context, p *MoveDay) { c.Items = map[string]Item{} }, 0, true},
		{"all excepted", func(c *Context, p *MoveDay) {
			c.Items = map[string]Item{"keep": c.Items["keep"]}
			p.Except = []ItemRef{{ItemID: "keep", Version: "v1"}}
		}, 0, true},
		{"hidden", func(c *Context, p *MoveDay) { it := c.Items["keep"]; it.Hidden = true; c.Items["keep"] = it }, 31, true},
		{"alias", func(c *Context, p *MoveDay) { c.Items["alias"] = c.Items["keep"] }, 32, true},
		{"same day", func(c *Context, p *MoveDay) { p.When.Date = p.From }, 0, false},
		{"missing source", func(c *Context, p *MoveDay) { delete(c.Dates, p.From) }, 0, false},
		{"older source", func(c *Context, p *MoveDay) { p.From = "2026-11-23"; c.Dates[p.From] = DateContext{} }, 0, false},
		{"incomplete", func(c *Context, p *MoveDay) { c.IncompleteDates = map[string]bool{p.From: true} }, 0, false},
		{"stale exception", func(c *Context, p *MoveDay) { p.Except = []ItemRef{{ItemID: "keep", Version: "old"}} }, 0, false},
		{"foreign exception", func(c *Context, p *MoveDay) { p.Except = []ItemRef{{ItemID: "foreign", Version: "v1"}} }, 0, false},
		{"wrong day exception", func(c *Context, p *MoveDay) {
			it := c.Items["keep"]
			it.When.Date = p.When.Date
			c.Items["keep"] = it
			p.Except = []ItemRef{{ItemID: "keep", Version: "v1"}}
		}, 0, false},
		{"repeated exception", func(c *Context, p *MoveDay) {
			p.Except = []ItemRef{{ItemID: "keep", Version: "v1"}, {ItemID: "keep", Version: "v1"}}
		}, 0, false},
		{"exception twins", func(c *Context, p *MoveDay) {
			it := c.Items["keep"]
			it.Food.Item = "Pizza"
			c.Items["keep"] = it
			p.Except = []ItemRef{{ItemID: "keep", Version: "v1"}}
		}, 0, false},
		{"time override", func(c *Context, p *MoveDay) { p.When.Time = sp("09:00") }, 0, false},
		{"photo", func(c *Context, p *MoveDay) { c.PhotoIDs = []string{"photo"} }, 0, false},
		{"question", func(c *Context, p *MoveDay) { c.Mode = "question" }, 0, false},
		{"no text", func(c *Context, p *MoveDay) { c.Message = "" }, 0, false},
		{"ownership", func(c *Context, p *MoveDay) { it := c.Items["keep"]; it.FuelOwned = false; c.Items["keep"] = it }, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Items = map[string]Item{}
			for i := 0; i < 32; i++ {
				id := fmt.Sprintf("i%d", i)
				name := "Pizza"
				if i == 31 {
					id = "keep"
					name = "Sandwich"
				}
				f := testFood(name)
				c.Items[id] = Item{ID: id, Version: "v1", When: When{Date: c.Today, Time: sp(fmt.Sprintf("21:%02d", i))}, Food: f, Base: f, Share: 1, FuelOwned: true}
			}
			p := MoveDay{From: c.Today, When: When{Date: "2026-11-24"}, Except: []ItemRef{}}
			if tc.edit != nil {
				tc.edit(&c, &p)
			}
			n, issues := Validate(testAnswer(op("m", MoveDayKind, p)), c)
			if !tc.valid {
				if len(issues) == 0 {
					t.Fatal("accepted invalid day move")
				}
				return
			}
			if len(issues) > 0 {
				t.Fatal(issues)
			}
			// Validation owns its candidate snapshot.
			late := c.Items["keep"]
			late.ID = "late"
			c.Items["late"] = late
			r := mustSimulate(t, n)
			if len(r.Steps) != tc.count || len(WriteIntents(r)) != tc.count {
				t.Fatalf("steps=%d intents=%d want=%d", len(r.Steps), len(WriteIntents(r)), tc.count)
			}
			for _, s := range r.Steps {
				if s.After.When.Date != p.When.Date || *s.After.When.Time != *s.Before.When.Time {
					t.Fatal("lost placement")
				}
			}
		})
	}
}

func TestMoveDayWire(t *testing.T) {
	for _, profile := range []Profile{Minimum, Full} {
		for _, compact := range []bool{false, true} {
			for _, count := range []int{0, 12, 13} {
				t.Run(fmt.Sprintf("%s/compact=%t/except=%d", profile, compact, count), func(t *testing.T) {
					refs := []ItemRef{}
					for i := 0; i < count; i++ {
						refs = append(refs, ItemRef{ItemID: fmt.Sprint(i), Version: "v"})
					}
					a := testAnswer(op("m", MoveDayKind, MoveDay{From: "2026-11-25", When: When{Date: "2026-11-24"}, Except: refs}))
					raw := mustJSON(t, a)
					if compact {
						var wire map[string]any
						_ = json.Unmarshal(raw, &wire)
						delete(wire, "schema")
						wire["reply"] = nil
						raw = mustJSON(t, wire)
					}
					_, err := DecodeProvider(raw, profile, nil)
					if (err == nil) != (count <= 12) {
						t.Fatalf("decode: %v", err)
					}
				})
			}
		}
	}
}

func TestMoveDaySequence(t *testing.T) {
	c := testContext()
	day := op("d", MoveDayKind, MoveDay{From: c.Today, When: When{Date: "2026-11-24"}, Except: []ItemRef{}})
	for _, tc := range []struct {
		name  string
		ops   []Operation
		valid bool
	}{
		{"fix then day", []Operation{fix("f", "share", .5), day}, true},
		{"day then remove", []Operation{day, remove("r")}, true},
		{"day then fix", []Operation{day, fix("f", "share", .5)}, false},
		{"two moves", []Operation{day, move("m")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, issues := Validate(testAnswer(tc.ops...), c)
			if (len(issues) == 0) != tc.valid {
				t.Fatal(issues)
			}
		})
	}
}
