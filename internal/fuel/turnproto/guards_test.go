package turnproto

import (
	"fmt"
	"testing"
)

func TestDuplicateEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Context, *Add)
		ok   bool
	}{
		{"no evidence", func(c *Context, p *Add) {}, false},
		{"omitted candidate", func(c *Context, p *Add) { p.Duplicate.CandidateIDs = nil }, false},
		{"extra candidate", func(c *Context, p *Add) { p.Duplicate.CandidateIDs = append(p.Duplicate.CandidateIDs, "other") }, false},
		{"model assertion", func(c *Context, p *Add) {
			p.Duplicate.Choice = "additional_serving"
			p.Duplicate.UserSpan = sp("more beans")
			c.Message = "more beans"
		}, false},
		{"literal plus", func(c *Context, p *Add) {
			p.Duplicate.Choice = "additional_serving"
			p.Duplicate.UserSpan = sp("plus")
			c.Message = "plus beans"
		}, false},
		{"other food evidence", func(c *Context, p *Add) {
			p.Duplicate.Choice = "additional_serving"
			p.Duplicate.UserSpan = sp("more beans")
			c.Message = "more beans"
			c.ServingEvidence = []ServingEvidence{{Name: "rice", Date: c.Today, Span: "more beans", CandidateIDs: []string{"candidate"}}}
		}, false},
		{"literal food evidence", func(c *Context, p *Add) {
			p.Duplicate.Choice = "additional_serving"
			p.Duplicate.UserSpan = sp("more beans")
			c.Message = "more beans"
			c.ServingEvidence = []ServingEvidence{{Name: "beans", Date: c.Today, Span: "more beans", CandidateIDs: []string{"candidate"}}}
		}, true},
		{"confirmed pending", func(c *Context, p *Add) {
			p.Duplicate.Choice = "confirmed_second_serving"
			c.ServingEvidence = []ServingEvidence{{Name: "beans", Date: c.Today, CandidateIDs: []string{"candidate"}, Confirmed: true}}
		}, true},
		{"unconfirmed pending", func(c *Context, p *Add) {
			p.Duplicate.Choice = "confirmed_second_serving"
			c.ServingEvidence = []ServingEvidence{{Name: "beans", Date: c.Today, CandidateIDs: []string{"candidate"}}}
		}, false},
		{"incomplete", func(c *Context, p *Add) { c.DuplicateSets[0].Complete = false }, false},
		{"unresolved telegram photo", func(c *Context, p *Add) {
			c.DuplicateSets[0].Name = ""
			c.DuplicateSets[0].Date = ""
			c.DuplicateSets[0].Unresolved = true
		}, false},
		{"telegram outside name window", func(c *Context, p *Add) {
			c.DuplicateSets = append(c.DuplicateSets, DuplicateSet{Name: "beans", Date: c.Today, CandidateIDs: []string{"telegram"}, Complete: true})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.DuplicateSets = []DuplicateSet{{Name: "beans", Date: c.Today, CandidateIDs: []string{"candidate"}, Complete: true}}
			p := add("a", "beans").Payload.(Add)
			p.Duplicate.CandidateIDs = []string{"candidate"}
			tc.edit(&c, &p)
			o := op("a", AddKind, p)
			if tc.ok {
				mustValidate(t, c, o)
			} else {
				wantInvalid(t, c, "", o)
			}
		})
	}
	c := testContext()
	p := add("a", "rice").Payload.(Add)
	wantInvalid(t, c, "duplicate", fix("f", "share", .5), op("a", AddKind, p))
	p.Duplicate = DuplicateEvidence{Choice: "additional_serving", CandidateIDs: []string{"i1"}, UserSpan: sp("more rice")}
	c.Message = "more rice"
	c.ServingEvidence = []ServingEvidence{{Name: "rice", Date: c.Today, Span: "more rice", CandidateIDs: []string{"i1"}}}
	mustValidate(t, c, fix("f", "share", .5), op("a", AddKind, p))
}
func TestRelogAndPlanGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Context, *Relog)
		ok   bool
	}{
		{"selected meal", func(c *Context, p *Relog) {}, true},
		{"unselected", func(c *Context, p *Relog) { plan := c.Plans["p1"]; plan.Selected = false; c.Plans["p1"] = plan }, false},
		{"consumed", func(c *Context, p *Relog) { plan := c.Plans["p1"]; plan.Consumed = true; c.Plans["p1"] = plan }, false},
		{"comparison", func(c *Context, p *Relog) { plan := c.Plans["p1"]; plan.Purpose = "comparison"; c.Plans["p1"] = plan }, false},
		{"stale", func(c *Context, p *Relog) { p.Source.Version = "v2" }, false},
		{"selector", func(c *Context, p *Relog) { p.Source.SelectorID = sp("s1") }, false},
		{"future consumption", func(c *Context, p *Relog) { p.When.Date = "2026-11-26" }, false},
		{"missing registry", func(c *Context, p *Relog) {
			plan := c.Plans["p1"]
			plan.Items[0].Food.Custom["x_removed"] = ptr(3)
			c.Plans["p1"] = plan
		}, false},
		{"confirmed meal duplicate", func(c *Context, p *Relog) {
			plan := c.Plans["p1"]
			plan.ConfirmedMeal = true
			c.Plans["p1"] = plan
			c.DuplicateSets = []DuplicateSet{{Name: "rice", Date: c.Today, CandidateIDs: []string{"old"}, Complete: true}}
			p.Duplicate.CandidateIDs = []string{"old"}
			p.Duplicate.Choice = "confirmed_second_serving"
		}, true},
		{"incomplete even confirmed", func(c *Context, p *Relog) {
			plan := c.Plans["p1"]
			plan.ConfirmedMeal = true
			c.Plans["p1"] = plan
			c.DuplicateSets = []DuplicateSet{{Name: "rice", Date: c.Today, Complete: false}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Plans["p1"] = FrozenPlan{Version: "v1", Purpose: "meal", Items: []Item{clone(c.Items["i1"])}, Selected: true}
			p := relog("r", "plan", "p1", 1).Payload.(Relog)
			tc.edit(&c, &p)
			o := op("r", RelogKind, p)
			if tc.ok {
				mustValidate(t, c, o)
			} else {
				wantInvalid(t, c, "", o)
			}
		})
	}
	c := testContext()
	c.Plans["p1"] = FrozenPlan{Version: "v1", Purpose: "meal", Items: []Item{c.Items["i1"]}, Selected: true}
	wantInvalid(t, c, "plan", relog("r1", "plan", "p1", 1), relog("r2", "plan", "p1", 1))
	for _, scale := range []float64{.75, 1.1} {
		wantInvalid(t, testContext(), "scale", relog("r", "item", "i1", scale))
	}
	for _, kind := range []string{"recent", "item", "plan"} {
		wantInvalid(t, testContext(), "", relog("r", kind, "missing", 1))
	}
	wantInvalid(t, testContext(), "removed", remove("d"), relog("r", "item", "i1", 1))
	c = testContext()
	r := relog("r", "item", "i1", 1).Payload.(Relog)
	r.Source.SelectorID = nil
	mustValidate(t, c, op("r", RelogKind, r))
	c.Recent["r1"] = Source{Version: "v1", Item: c.Items["i1"]}
	mustValidate(t, c, relog("r", "recent", "r1", 1))
}
func TestPhotoDishGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Context, *SaveDishes, *Add)
	}{
		{"no photos", func(c *Context, s *SaveDishes, a *Add) { c.PhotoIDs = nil }},
		{"photo outside current", func(c *Context, s *SaveDishes, a *Add) { s.PhotoIndexes = []int{1} }},
		{"duplicate photos", func(c *Context, s *SaveDishes, a *Add) { s.PhotoIndexes = []int{0, 0} }},
		{"dish photo uses subset index", func(c *Context, s *SaveDishes, a *Add) { s.Dishes[0].PhotoIndex = 1 }},
		{"both units", func(c *Context, s *SaveDishes, a *Add) { s.Dishes[0].Unit.ML = ptr(100) }},
		{"no unit", func(c *Context, s *SaveDishes, a *Add) { s.Dishes[0].Unit.G = nil }},
		{"coordinates", func(c *Context, s *SaveDishes, a *Add) { s.Dishes[0].X = ptr(1.1) }},
		{"binding index", func(c *Context, s *SaveDishes, a *Add) { a.Dish.DishIndex = 1 }},
		{"mismatched amount", func(c *Context, s *SaveDishes, a *Add) { a.Item.PortionG = ptr(102) }},
		{"wrong binding unit", func(c *Context, s *SaveDishes, a *Add) {
			s.Dishes[0].Unit.ML = s.Dishes[0].Unit.G
			s.Dishes[0].Unit.G = nil
		}},
		{"binding kind", func(c *Context, s *SaveDishes, a *Add) { s.Dishes[0].Kind = "drink" }},
		{"bound staple", func(c *Context, s *SaveDishes, a *Add) {
			a.Item.StapleKey = sp("beans")
			c.Staples["beans"] = Staple{Per100G: testFood("beans")}
		}},
		{"missing visible binding", func(c *Context, s *SaveDishes, a *Add) { a.Dish = nil }},
		{"missing background", func(c *Context, s *SaveDishes, a *Add) { c.RequiredDishNames = append(c.RequiredDishNames, "butter") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			c.PhotoLog = true
			c.RequiredDishNames = []string{"beans"}
			s := save("s").Payload.(SaveDishes)
			a := add("a", "beans").Payload.(Add)
			a.Dish = &DishRef{SaveOpID: "s", UnitCount: 1}
			tc.edit(&c, &s, &a)
			wantInvalid(t, c, "", op("s", SaveDishesKind, s), op("a", AddKind, a))
		})
	}
	c := testContext()
	c.PhotoIDs = []string{"photo"}
	c.PhotoLog = true
	wantInvalid(t, c, "photo", add("a", "beans"))
	wantInvalid(t, c, "photo", save("s"), save("t"))
	a := add("a", "beans").Payload.(Add)
	a.Dish = &DishRef{SaveOpID: "s", UnitCount: 1}
	wantInvalid(t, c, "", op("a", AddKind, a), save("s"))
	c.PhotoLog = false
	wantInvalid(t, c, "reference", op("a", AddKind, a), save("s"))
}
func TestLimits(t *testing.T) {
	for _, size := range []int{12, 13} {
		t.Run(fmt.Sprintf("new/%d", size), func(t *testing.T) {
			ops := []Operation{}
			for i := 0; i < size; i++ {
				ops = append(ops, add(fmt.Sprint(i), fmt.Sprint("food", i)))
			}
			if size == 12 {
				mustValidate(t, testContext(), ops...)
			} else {
				wantInvalid(t, testContext(), "limit", ops...)
			}
		})
	}
	for _, size := range []int{32, 33} {
		t.Run(fmt.Sprintf("ops/%d", size), func(t *testing.T) {
			ops := []Operation{}
			for i := 0; i < size; i++ {
				ops = append(ops, ask(fmt.Sprint(i), "answer"))
			}
			if size == 32 {
				mustValidate(t, testContext(), ops...)
			} else {
				wantInvalid(t, testContext(), "count", ops...)
			}
		})
	}
	for _, size := range []int{12, 13} {
		t.Run(fmt.Sprintf("targets/%d", size), func(t *testing.T) {
			c := testContext()
			ops := []Operation{}
			for i := 0; i < size; i++ {
				id := fmt.Sprint("i", i)
				it := clone(c.Items["i1"])
				it.ID = id
				c.Items[id] = it
				c.Selectors[id] = Selector{Candidates: []string{id}, Resolved: []string{id}, Complete: true}
				ops = append(ops, op(id+"op", RemoveKind, Remove{ItemRef{id, "v1", id}}))
			}
			if size == 12 {
				mustValidate(t, c, ops...)
			} else {
				wantInvalid(t, c, "limit", ops...)
			}
		})
	}
	for _, size := range []int{20, 21} {
		t.Run(fmt.Sprintf("dishes/%d", size), func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			s := save("s").Payload.(SaveDishes)
			for len(s.Dishes) < size {
				s.Dishes = append(s.Dishes, clone(s.Dishes[0]))
			}
			if size == 20 {
				mustValidate(t, c, op("s", SaveDishesKind, s))
			} else {
				wantInvalid(t, c, "union", op("s", SaveDishesKind, s))
			}
		})
	}
	c := testContext()
	c.Limits.NewItems = 1
	wantInvalid(t, c, "limit", add("a", "beans"), add("b", "rice"))
	c = testContext()
	c.Plans["p1"] = FrozenPlan{Version: "v1", Purpose: "meal", Selected: true}
	p := c.Plans["p1"]
	for i := 0; i < 12; i++ {
		it := clone(c.Items["i1"])
		it.Food.Item = fmt.Sprint("food", i)
		p.Items = append(p.Items, it)
	}
	c.Plans["p1"] = p
	mustValidate(t, c, relog("r", "plan", "p1", 1))
	wantInvalid(t, c, "limit", relog("r", "plan", "p1", 1), add("a", "extra"))
	for _, l := range []Limits{{Operations: 33}, {NewItems: 13}, {MutationTargets: 13}, {Dishes: 21}, {NewItems: -1}} {
		c := testContext()
		c.Limits = l
		wantInvalid(t, c, "limit", ask("q", "answer"))
	}
	c = testContext()
	c.Limits.Operations = 1
	wantInvalid(t, c, "limit", ask("q", "answer"), ask("r", "answer"))
	c = testContext()
	c.Limits.MutationTargets = 1
	it := c.Items["i1"]
	it.ID = "i2"
	c.Items["i2"] = it
	c.Selectors["s2"] = Selector{Candidates: []string{"i2"}, Resolved: []string{"i2"}, Complete: true}
	wantInvalid(t, c, "limit", remove("r"), op("r2", RemoveKind, Remove{ItemRef{"i2", "v1", "s2"}}))
	c = testContext()
	c.Limits.Dishes = 1
	c.PhotoIDs = []string{"photo"}
	s := save("s").Payload.(SaveDishes)
	s.Dishes = append(s.Dishes, s.Dishes[0])
	wantInvalid(t, c, "limit", op("s", SaveDishesKind, s))
}
func TestDatesAndClarification(t *testing.T) {
	for _, date := range []string{"2026-02-30", "2026-11-26", "2026-11-01"} {
		c := testContext()
		a := add("a", "beans").Payload.(Add)
		a.When.Date = date
		wantInvalid(t, c, "", op("a", AddKind, a))
	}
	for _, projected := range []bool{true, false} {
		c := testContext()
		c.Dates["2026-11-26"] = DateContext{TargetsAvailable: true, Projected: projected}
		p := plan("p").Payload.(Plan)
		p.Date = "2026-11-26"
		if projected {
			mustValidate(t, c, op("p", PlanKind, p))
		} else {
			wantInvalid(t, c, "preview", op("p", PlanKind, p))
		}
	}
	c := testContext()
	c.Dates[c.Today] = DateContext{}
	mustValidate(t, c, plan("p"))
	c = testContext()
	p := ask("q", "clarify").Payload.(Ask)
	p.Choices = []Choice{{SelectorID: "s1", ItemID: "i1", Label: "ignored label"}}
	mustValidate(t, c, op("q", AskKind, p))
	p.Choices[0].ItemID = "invented"
	wantInvalid(t, c, "selector", op("q", AskKind, p))
	p.Choices = nil
	p.Missing = []string{"item", "item"}
	wantInvalid(t, c, "union", op("q", AskKind, p))
	p = ask("q", "answer").Payload.(Ask)
	p.Missing = []string{"date"}
	wantInvalid(t, c, "ask", op("q", AskKind, p))
	a := testAnswer(ask("q", "answer"))
	a.ContextID = "other"
	if n, errs := Validate(a, c); n != nil || len(errs) == 0 {
		t.Fatal("context mismatch accepted")
	}
}

func TestLiveRelogSources(t *testing.T) {
	for _, kind := range []string{"item", "recent"} {
		for _, tc := range []struct {
			name  string
			edit  func(*Context, *Relog)
			valid bool
		}{
			{"no selection", func(c *Context, p *Relog) { c.Selectors = nil }, true},
			{"stale", func(c *Context, p *Relog) { p.Source.Version = "stale" }, false},
			{"missing", func(c *Context, p *Relog) { p.Source.Key = "missing" }, false},
			{"hidden", func(c *Context, p *Relog) {
				it := c.Items["i1"]
				it.Hidden = true
				c.Items["i1"] = it
				s := c.Recent["r1"]
				s.Item = it
				c.Recent["r1"] = s
			}, false},
			{"yesterday", func(c *Context, p *Relog) { it := c.Items["i1"]; it.When.Date = "2026-11-24"; c.Items["i1"] = it }, true},
			{"old item", func(c *Context, p *Relog) {
				if p.Source.Kind == "item" {
					it := c.Items["i1"]
					it.When.Date = "2026-11-23"
					c.Items["i1"] = it
				}
			}, kind == "recent"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				c := testContext()
				c.Recent["r1"] = Source{Version: "v1", Item: c.Items["i1"]}
				key := "i1"
				if kind == "recent" {
					key = "r1"
				}
				p := relog("r", kind, key, 1).Payload.(Relog)
				p.Source.SelectorID = nil
				tc.edit(&c, &p)
				if tc.valid {
					mustSimulate(t, mustValidate(t, c, op("r", RelogKind, p)))
				} else {
					wantInvalid(t, c, "", op("r", RelogKind, p))
				}
			})
		}
	}
}

func TestLiveEmptyDuplicateNormalization(t *testing.T) {
	for _, tc := range []struct {
		name, choice                  string
		ids                           []string
		span                          *string
		incomplete, unresolved, valid bool
	}{
		{"no candidate", "no_candidate", []string{}, nil, false, false, true},
		{"redundant span", "no_candidate", []string{}, sp("another beans"), false, false, true},
		{"additional without candidate", "additional_serving", []string{}, sp("another beans"), false, false, true},
		{"confirmed without candidate", "confirmed_second_serving", []string{}, sp("another beans"), false, false, true},
		{"invented candidate", "additional_serving", []string{"invented"}, sp("another beans"), false, false, false},
		{"incomplete", "additional_serving", []string{}, sp("another beans"), true, false, false},
		{"pending", "additional_serving", []string{}, sp("another beans"), false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Message = "another beans"
			c.DuplicateSets = []DuplicateSet{{Name: "beans", Date: c.Today, Complete: !tc.incomplete, Unresolved: tc.unresolved}}
			p := add("a", "beans").Payload.(Add)
			p.Duplicate = DuplicateEvidence{Choice: tc.choice, CandidateIDs: tc.ids, UserSpan: tc.span}
			if !tc.valid {
				wantInvalid(t, c, "duplicate", op("a", AddKind, p))
				return
			}
			r := mustSimulate(t, mustValidate(t, c, op("a", AddKind, p)))
			writes := WriteIntents(r)
			d := writes[0].NewItem.Duplicate
			if d.Choice != "no_candidate" || d.UserSpan != nil || len(d.CandidateIDs) != 0 {
				t.Fatalf("not normalized: %+v", d)
			}
		})
	}
}

func TestLivePhotoEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, mode, purpose, missing string
		photo, selection, valid      bool
	}{
		{"photo item", "auto", "clarify", "item", true, false, false},
		{"menu source", "question", "clarify", "source", true, false, false},
		{"present photo", "auto", "clarify", "photo", true, false, false},
		{"menu answer", "question", "answer", "", true, false, true},
		{"no visible food", "auto", "no_food", "", true, false, true},
		{"missing amount", "auto", "clarify", "amount", true, false, true},
		{"ambiguous old item", "auto", "clarify", "item", true, true, true},
		{"absent photo", "auto", "clarify", "photo", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Mode = tc.mode
			if !tc.selection {
				c.Selectors = nil
			}
			if tc.photo {
				c.PhotoIDs = []string{"current"}
			}
			p := ask("q", tc.purpose).Payload.(Ask)
			if tc.missing != "" {
				p.Missing = []string{tc.missing}
			} else {
				p.Missing = []string{}
			}
			if tc.valid {
				mustValidate(t, c, op("q", AskKind, p))
			} else {
				wantInvalid(t, c, "photo", op("q", AskKind, p))
			}
		})
	}
}
