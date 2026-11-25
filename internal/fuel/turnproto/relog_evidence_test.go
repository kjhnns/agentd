package turnproto

import "testing"

func TestRelogServingEvidenceGuards(t *testing.T) {
	for _, source := range []string{"item", "recent"} {
		for _, tc := range []struct {
			name   string
			edit   func(*Context, *Relog)
			accept bool
		}{
			{"short span", func(c *Context, p *Relog) {}, true},
			{"model confirmed flag", func(c *Context, p *Relog) { p.Duplicate.Choice = "confirmed_second_serving" }, true},
			{"missing candidate", func(c *Context, p *Relog) { p.Duplicate.CandidateIDs = nil }, false},
			{"extra candidate", func(c *Context, p *Relog) { p.Duplicate.CandidateIDs = append(p.Duplicate.CandidateIDs, "other") }, false},
			{"stale source", func(c *Context, p *Relog) { p.Source.Version = "stale" }, false},
			{"other food", func(c *Context, p *Relog) { c.ServingEvidence[0].Name = "beans" }, false},
			{"other date", func(c *Context, p *Relog) { c.ServingEvidence[0].Date = "2026-11-24" }, false},
			{"invented words", func(c *Context, p *Relog) { c.ServingEvidence[0].Span = "another beans" }, false},
			{"incomplete", func(c *Context, p *Relog) { c.DuplicateSets[0].Complete = false }, false},
			{"pending telegram", func(c *Context, p *Relog) {
				c.DuplicateSets = append(c.DuplicateSets, DuplicateSet{Complete: true, Unresolved: true})
			}, false},
			{"different candidates", func(c *Context, p *Relog) { c.ServingEvidence[0].CandidateIDs = []string{"other"} }, false},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				c := testContext()
				c.Message = "I had another rice"
				c.DuplicateSets = []DuplicateSet{{Name: "rice", Date: c.Today, CandidateIDs: []string{"i1"}, Complete: true}}
				c.ServingEvidence = []ServingEvidence{{Name: "rice", Date: c.Today, CandidateIDs: []string{"i1"}, Span: c.Message}}
				c.Recent["i1"] = Source{Version: "v1", Item: c.Items["i1"]}
				p := relog("r", source, "i1", .5).Payload.(Relog)
				p.Duplicate = DuplicateEvidence{Choice: "additional_serving", CandidateIDs: []string{"i1"}, UserSpan: sp("another rice")}
				tc.edit(&c, &p)
				n, issues := Validate(testAnswer(op("r", RelogKind, p)), c)
				if (len(issues) == 0) != tc.accept {
					t.Fatalf("issues %v", issues)
				}
				if tc.accept {
					result := mustSimulate(t, n)
					if result.NewItems[0].Item.Food.Kcal != c.Items["i1"].Food.Kcal*.5 {
						t.Fatal("wrong serving")
					}
				}
			})
		}
	}
}
