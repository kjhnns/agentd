package turnproto

import (
	"fmt"
	"testing"
	"time"
)

func TestRound15TargetGuards(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*Context, *ItemRef)
		valid bool
	}{
		{"unique ID", func(c *Context, r *ItemRef) {}, true},
		{"missing", func(c *Context, r *ItemRef) { r.ItemID = "absent" }, false},
		{"stale", func(c *Context, r *ItemRef) { r.Version = "old" }, false},
		{"photo only", func(c *Context, r *ItemRef) { c.Message = ""; c.PhotoIDs = []string{"photo"} }, false},
		{"twin absent evidence", func(c *Context, r *ItemRef) { addTwin(c) }, false},
		{"amount unique", func(c *Context, r *ItemRef) {
			addTwin(c)
			c.Message = "150 g"
			r.Disambiguator = &Disambiguator{Kind: "amount", Value: "150 g", UserSpan: "150 g"}
		}, true},
		{"amount missing from text", func(c *Context, r *ItemRef) {
			addTwin(c)
			r.Disambiguator = &Disambiguator{Kind: "amount", Value: "150 g", UserSpan: "150 g"}
		}, false},
		{"amount wrong target", func(c *Context, r *ItemRef) {
			addTwin(c)
			c.Message = "250 g"
			r.Disambiguator = &Disambiguator{Kind: "amount", Value: "250 g"}
		}, false},
		{"amount tie", func(c *Context, r *ItemRef) {
			addTwin(c)
			it := c.Items["i2"]
			it.Food.PortionG = ptr(150)
			c.Items["i2"] = it
			c.Message = "150 g"
			r.Disambiguator = &Disambiguator{Kind: "amount", Value: "150 g", UserSpan: "150 g"}
		}, false},
		{"clock", func(c *Context, r *ItemRef) {
			addTwin(c)
			c.Message = "09:00"
			r.Disambiguator = &Disambiguator{Kind: "time", Value: "09:00", UserSpan: "09:00"}
		}, true},
		{"clock missing", func(c *Context, r *ItemRef) {
			addTwin(c)
			r.Disambiguator = &Disambiguator{Kind: "time", Value: "09:00", UserSpan: "09:00"}
		}, false},
		{"clock tie", func(c *Context, r *ItemRef) {
			addTwin(c)
			it := c.Items["i2"]
			it.When.Time = sp("09:00")
			c.Items["i2"] = it
			c.Message = "09:00"
			r.Disambiguator = &Disambiguator{Kind: "time", Value: "09:00", UserSpan: "09:00"}
		}, false},
		{"order first", func(c *Context, r *ItemRef) {
			addTwin(c)
			c.Message = "zz span"
			r.Disambiguator = &Disambiguator{Kind: "order", Value: "first", UserSpan: "span"}
		}, true},
		{"order last", func(c *Context, r *ItemRef) {
			addTwin(c)
			r.ItemID = "i2"
			c.Message = "zz span"
			r.Disambiguator = &Disambiguator{Kind: "order", Value: "last", UserSpan: "span"}
		}, true},
		{"order unquoted", func(c *Context, r *ItemRef) {
			addTwin(c)
			r.Disambiguator = &Disambiguator{Kind: "order", Value: "first", UserSpan: "span"}
		}, false},
		{"order tie", func(c *Context, r *ItemRef) {
			addTwin(c)
			it := c.Items["i2"]
			it.EatenAt = c.Items["i1"].EatenAt
			c.Items["i2"] = it
			c.Message = "span"
			r.Disambiguator = &Disambiguator{Kind: "order", Value: "first", UserSpan: "span"}
		}, false},
	} {
		for _, kind := range []Kind{FixKind, RemoveKind, MoveKind} {
			t.Run(tc.name+"/"+string(kind), func(t *testing.T) {
				c := testContext()
				ref := ItemRef{ItemID: "i1", Version: "v1"}
				tc.edit(&c, &ref)
				var payload any
				switch kind {
				case FixKind:
					payload = Fix{Target: ref, Change: Change{Form: "share", Value: ptr(.5)}, Evidence: Evidence{Basis: "stored_amount", PhotoIDs: []string{}}}
				case RemoveKind:
					payload = Remove{Target: ref}
				case MoveKind:
					payload = Move{Targets: []ItemRef{ref}, When: When{Date: c.Today}}
				}
				_, issues := Validate(testAnswer(op("change", kind, payload)), c)
				if (len(issues) == 0) != tc.valid {
					t.Fatalf("valid=%v issues=%v", tc.valid, issues)
				}
			})
		}
	}
}
func addTwin(c *Context) {
	it := c.Items["i1"]
	it.EatenAt = time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	it.When.Time = sp("09:00")
	c.Items["i1"] = it
	it.ID = "i2"
	it.Food.PortionG = ptr(250)
	it.When.Time = sp("10:00")
	it.EatenAt = it.EatenAt.Add(time.Hour)
	c.Items["i2"] = it
}
func TestRound15MutationLimitsAndDates(t *testing.T) {
	for _, tc := range []struct {
		count               int
		group, partial, fix bool
		ok                  bool
	}{{4, false, false, false, true}, {5, false, false, false, true}, {5, true, false, false, true}, {5, true, true, false, true}, {5, true, false, true, true}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			c := testContext()
			c.Items = map[string]Item{}
			ops := []Operation{}
			n := tc.count
			if tc.partial {
				n++
			}
			for i := 0; i < n; i++ {
				id := fmt.Sprint("i", i)
				food := testFood(id)
				it := Item{ID: id, Version: "v", Food: food, Base: food, Share: 1, FuelOwned: true, When: When{Date: c.Today}}
				if tc.group {
					it.EntryID = "entry"
				}
				c.Items[id] = it
				if i == tc.count {
					continue
				}
				ref := ItemRef{ItemID: id, Version: "v"}
				if tc.fix {
					ops = append(ops, op("op"+id, FixKind, Fix{Target: ref, Change: Change{Form: "share", Value: ptr(.5)}, Evidence: Evidence{Basis: "stored_amount", PhotoIDs: []string{}}}))
				} else {
					ops = append(ops, op("op"+id, RemoveKind, Remove{Target: ref}))
				}
			}
			_, issues := Validate(testAnswer(ops...), c)
			if (len(issues) == 0) != tc.ok {
				t.Fatal(issues)
			}
		})
	}
	for _, tc := range []struct {
		date string
		ok   bool
	}{{"2026-11-18", true}, {"2026-11-26", true}, {"2026-11-17", false}, {"2026-11-27", false}, {"2026-02-30", false}} {
		t.Run(tc.date, func(t *testing.T) {
			c := testContext()
			m := move("m").Payload.(Move)
			m.When.Date = tc.date
			_, issues := Validate(testAnswer(op("m", MoveKind, m)), c)
			if (len(issues) == 0) != tc.ok {
				t.Fatal(issues)
			}
		})
	}
}
func TestRound15LanguageInvariance(t *testing.T) {
	for _, text := range []string{"change this 150 g at 09:00 span", "ändere dies 150 g um 09:00 span", "altere isto 150 g às 09:00 span", "xqvv zz 150 g 09:00 span"} {
		for _, d := range []*Disambiguator{nil, {Kind: "amount", Value: "150 g", UserSpan: "150 g"}, {Kind: "time", Value: "09:00", UserSpan: "09:00"}, {Kind: "order", Value: "first", UserSpan: "span"}} {
			t.Run(text+fmt.Sprint(d), func(t *testing.T) {
				c := testContext()
				addTwin(&c)
				c.Message = text
				r := remove("r").Payload.(Remove)
				r.Target.Disambiguator = d
				_, issues := Validate(testAnswer(op("r", RemoveKind, r)), c)
				if (len(issues) == 0) != (d != nil) {
					t.Fatal(issues)
				}
			})
		}
	}
}
func TestRound15Names(t *testing.T) {
	for _, tc := range []struct{ name, assumption, want, detail string }{{"Fruit (peeled)", "", "Fruit", "peeled"}, {"Soup [warm]", "none", "Soup", "warm"}, {"Rice {steamed}", "portion_estimate", "Rice", "portion_estimate"}, {"A food with a long descriptive name beyond the limit, extra detail", "", "A food with a long descriptive name beyond the limit", "extra detail"}, {"Short, plain", "", "Short, plain", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			name, detail := cleanName(tc.name, tc.assumption)
			if name != tc.want || detail != tc.detail {
				t.Fatalf("%q %q", name, detail)
			}
		})
	}
}
func TestRound15DuplicateQuestionReferences(t *testing.T) {
	for _, tc := range []struct {
		name, pending, ref string
		ok                 bool
	}{{"ordinary", "", "", true}, {"valid", "q", "q", false}, {"missing", "", "q", false}, {"wrong", "q", "other", false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.PendingQuestionID = tc.pending
			p := add("a", "rice").Payload.(Add)
			if tc.ref != "" {
				p.Duplicate.QuestionID = &tc.ref
			}
			_, issues := Validate(testAnswer(op("a", AddKind, p)), c)
			if (len(issues) == 0) != tc.ok {
				t.Fatal(issues)
			}
		})
	}
}

func TestRound15TemplateNames(t *testing.T) {
	for _, name := range []string{"Food (detail)", "Food [detail]", "Food {detail}"} {
		t.Run(name, func(t *testing.T) {
			c := testContext()
			c.Mode = "later"
			c.PhotoIDs = []string{"photo"}
			op := save("s")
			p := op.Payload.(SaveDishes)
			p.Dishes[0].Name = name
			op.Payload = p
			r := mustSimulate(t, mustValidate(t, c, op))
			if r.Spreads["s"].Dishes[0].Name != "Food" {
				t.Fatal("unclean template name")
			}
		})
	}
}
