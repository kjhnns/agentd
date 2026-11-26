package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const round31Energy = `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`

func TestGoalsRound31EvidenceBeforeRepair(t *testing.T) {
	for _, name := range []string{"accept before facts", "two facts", "invalid sibling", "invalid document sibling", "document after invalid facts", "wrong context"} {
		for _, repair := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/repair=%t", name, repair), func(t *testing.T) {
				h := newConsumerHarness(t)
				p := goalProposal(round21FactTurn(t, h, "adult", goalTestFacts()))
				if p == nil {
					t.Fatal("missing adult proposal")
				}
				accept := goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})
				minor := goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(16)}})
				calls := 0
				tr := protocolTransportFunc(func(_ context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					var c ProtocolGoalsContext
					if err := json.Unmarshal(req.Context, &c); err != nil {
						t.Fatal(err)
					}
					a := turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{accept, minor}}
					switch name {
					case "two facts":
						adult := goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(25)}})
						adult.OpID = "adult"
						a.Operations = []turnproto.GoalsOperation{adult, minor}
					case "invalid sibling":
						minor.Payload.Facts.HeightCM = gp(900.0)
						a.Operations = []turnproto.GoalsOperation{minor, accept}
					case "invalid document sibling", "document after invalid facts":
						doc := goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","profile":{"birth_year":2010,"height_cm":900},"targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`)})
						a.Operations = []turnproto.GoalsOperation{accept, doc}
						if name == "document after invalid facts" {
							a.Operations[0] = goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{HeightCM: gp(900.0)}})
						}
					case "wrong context":
						a.ContextID = "wrong"
					}
					if calls == 2 && repair {
						a = turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{accept}}
					}
					return goalWire(t, a), TransportUsage{}, nil
				})
				req := executorRequest(h, "minor", "Actually, I am 16.")
				req.Context.Turn.Mode = "goals"
				out, runErr := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: tr})
				if runErr != nil {
					t.Fatal(runErr)
				}
				if (out.Log.Status == StatusDone) != repair {
					t.Fatal(out.Log.Status)
				}
				if calls != 2 {
					t.Fatalf("calls=%d", calls)
				}
				if repair && goalReply(out) != goalMinorReply {
					t.Fatal(goalReply(out))
				}
				round31AssertRestricted(t, h)
				pending, err := h.svc.local.db.LocalMeta(context.Background(), goalProposalKey)
				if err != nil || pending != "" {
					t.Fatal("pending energy survived", pending, err)
				}
				out = goalRun(t, h, "later", "Save it", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{accept}}
				}))
				if goalReply(out) != goalMinorReply {
					t.Fatal(goalReply(out))
				}
				round31AssertRestricted(t, h)
			})
		}
	}
}

func round31AssertRestricted(t *testing.T, h *harness) {
	t.Helper()
	if !round21Safety(t, h).Ineligible {
		t.Fatal("minor restriction lost")
	}
	_, doc, err := consumerGoals(context.Background(), h.svc.local.db)
	if err != nil || doc != nil && goalHasEnergy(*doc) {
		t.Fatal("energy saved", doc, err)
	}
}

func TestGoalsRound31StickyPaths(t *testing.T) {
	for _, path := range []string{"model age 25", "adult paste", "adult PUT", "adult nonenergy PUT", "stale adult PUT", "incompatible adult PUT", "invalid energy adult PUT", "DELETE", "accept"} {
		t.Run(path, func(t *testing.T) {
			h := newConsumerHarness(t)
			saved := c7PutGoals(t, h, `{"schema":"fuel.goals/1","metrics":[{"id":"x_nuts","unit":"g","label":"Nuts","describe":"Tree nuts"}]}`, nil, 200)
			old := saved.Revision
			saved = c7PutGoals(t, h, `{"schema":"fuel.goals/1","notes":"new revision"}`, old, 200)
			round21FactTurn(t, h, "minor", goals.Facts{AgeYears: gp(16)})
			adult := `{"schema":"fuel.goals/1","profile":{"birth_year":2000},"targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`
			switch path {
			case "model age 25":
				out := goalRun(t, h, "adult", "Use 2000 kcal", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{
						goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(25)}}),
						goalOp("propose_goals", turnproto.GoalsPayload{BaseRevision: c.BaseRevision, Document: json.RawMessage(round31Energy)}),
					}}
				}))
				if goalReply(out) != goalMinorReply || goalProposal(out) != nil {
					t.Fatal(out.Log)
				}
				if age := round21Safety(t, h).Facts.AgeYears; age == nil || *age != 16 {
					t.Fatal("adult fact replaced minor age")
				}
			case "adult paste":
				out := goalRun(t, h, "adult", adult, goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
					t.Fatal("paste called model")
					return turnproto.GoalsAnswer{}
				}))
				if goalReply(out) != goalMinorReply {
					t.Fatal(goalReply(out))
				}
			case "adult PUT":
				c7PutGoals(t, h, adult, saved.Revision, 422)
			case "adult nonenergy PUT":
				saved = c7PutGoals(t, h, `{"schema":"fuel.goals/1","profile":{"birth_year":2000}}`, saved.Revision, 200)
			case "stale adult PUT":
				c7PutGoals(t, h, adult, old, 409)
			case "incompatible adult PUT":
				c7PutGoals(t, h, `{"schema":"fuel.goals/1","profile":{"birth_year":2000},"metrics":[{"id":"x_nuts","unit":"mg","label":"Nuts","describe":"Tree nuts"}]}`, saved.Revision, 422)
			case "invalid energy adult PUT":
				c7PutGoals(t, h, strings.Replace(adult, "2000}}]", "9000}}]", 1), saved.Revision, 422)
			case "DELETE":
				rev, _ := json.Marshal(saved.Revision)
				c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":`+string(rev)+`}`, 200)
				saved.Revision = nil
			case "accept":
				round21Meta(t, h, goalProposalKey, ProtocolGoalsProposal{ID: "gp_old", BaseRevision: saved.Revision, CreatedAt: h.clk.Now(), Document: json.RawMessage(round31Energy)})
				out := goalRun(t, h, "accept", "Save it", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: "gp_old"})}}
				}))
				if goalReply(out) != goalMinorReply {
					t.Fatal(goalReply(out))
				}
			}
			round31AssertRestricted(t, h)
			c7PutGoals(t, h, round31Energy, saved.Revision, 422)
			round31AssertRestricted(t, h)
		})
	}
}

func TestGoalsRound31PUTEvidenceBeforeValidation(t *testing.T) {
	for _, tc := range []struct {
		name, doc, extra string
		status           int
	}{
		{"stale", `{"schema":"fuel.goals/1","profile":{"birth_year":2010}}`, `"stale"`, 409},
		{"schema", `{"schema":"wrong","profile":{"birth_year":2010}}`, `null`, 422},
		{"invalid height", `{"schema":"fuel.goals/1","profile":{"birth_year":2010,"height_cm":900}}`, `null`, 422},
		{"invalid energy", `{"schema":"fuel.goals/1","profile":{"birth_year":2010},"energy":{"mode":"fixed","baseline_kcal":9000}}`, `null`, 422},
		{"invalid zone", `{"schema":"fuel.goals/1","tz":"invalid","profile":{"birth_year":2010}}`, `null`, 422},
		{"unknown field", `{"schema":"fuel.goals/1","profile":{"birth_year":2010},"unknown":true}`, `null`, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			p := goalProposal(round21FactTurn(t, h, "adult", goalTestFacts()))
			if p == nil {
				t.Fatal("missing proposal")
			}
			c7Request(t, h, "PUT", "/fuel/goals", fmt.Sprintf(`{"goals":%s,"base_revision":%s}`, tc.doc, tc.extra), tc.status)
			round31AssertRestricted(t, h)
			pending, _ := h.svc.local.db.LocalMeta(context.Background(), goalProposalKey)
			if pending != "" {
				t.Fatal("pending energy survived")
			}
		})
	}
}

func TestGoalsRound31NonEnergyAndInterview(t *testing.T) {
	for _, metric := range []string{"protein_g", "fiber_g", "x_nuts"} {
		t.Run(metric, func(t *testing.T) {
			h := newConsumerHarness(t)
			round21FactTurn(t, h, "minor", goals.Facts{AgeYears: gp(16)})
			doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: metric, Kind: "floor", Value: goals.Value{Abs: gp(30.0)}}}}
			if metric == "x_nuts" {
				doc.Metrics = []goals.Metric{{ID: metric, Label: "Nuts", Unit: "g", Describe: "Tree nuts"}}
			}
			raw, _ := json.Marshal(doc)
			out := goalRun(t, h, "propose", "Use 30 grams", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				if len(c.MissingGroup) != 0 || c.FirstMissing != "" || c.Template != nil {
					t.Fatal("energy interview remains", c)
				}
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{
					goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Notes: gp("More protein")}}),
					goalOp("propose_goals", turnproto.GoalsPayload{Document: raw}),
				}}
			}))
			p := goalProposal(out)
			if p == nil {
				t.Fatal(goalReply(out))
			}
			out = goalRun(t, h, "save", "Save", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
			}))
			if goalReply(out) != "Goals saved." {
				t.Fatal(goalReply(out))
			}
			round31AssertRestricted(t, h)
			for _, fact := range []string{"activity", "pace"} {
				out = goalRun(t, h, fact, "Continue", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk(fact)}}
				}))
				if goalReply(out) != goalMinorReply {
					t.Fatal(goalReply(out))
				}
			}
		})
	}
}

func TestGoalsRound31ToleranceSentence(t *testing.T) {
	for _, tc := range []struct {
		value float64
		want  string
	}{
		{1400, "I narrowed the range so that it stays inside the allowed limits: 1300 to 1500 kcal per day. The centre stayed at 1400 kcal per day."},
		{7500, "I narrowed the range so that it stays inside the allowed limits: 7010 to 8000 kcal per day. The centre stayed at 7500 kcal per day."},
		{900, "The lowest daily energy target I can propose for you is 1300 kcal per day. I used that."},
		{9000, "The highest daily energy target I can propose for you is 8000 kcal per day. I used that."},
	} {
		t.Run(fmt.Sprint(tc.value), func(t *testing.T) {
			doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "range", Value: goals.Value{Abs: &tc.value}, Tolerance: gp(.1)}}}
			h := newConsumerHarness(t)
			line := protocolAdjustGoalEnergy(&doc, round29Facts(), goals.Input{}, "", true, h.clk.Now())
			if line != tc.want {
				t.Fatal(line)
			}
		})
	}
}

func TestGoalsRound31InvalidDocumentAges(t *testing.T) {
	for _, year := range []string{"null", `"2010"`, "2010.5", "1899", "2027", "-1", "true", "{}"} {
		for _, source := range []string{"PUT", "answer"} {
			t.Run(source+"/"+year, func(t *testing.T) {
				h := newConsumerHarness(t)
				raw := json.RawMessage(fmt.Sprintf(`{"schema":"fuel.goals/1","profile":{"birth_year":%s}}`, year))
				if source == "PUT" {
					c7PutGoals(t, h, string(raw), nil, 422)
				} else {
					e := ProtocolExecutor{Service: h.svc}
					if err := e.rememberGoalEvidence(context.Background(), turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: raw})}}, "UTC", h.clk.Now()); err != nil {
						t.Fatal(err)
					}
				}
				if round21Safety(t, h).Ineligible {
					t.Fatal("invalid age became evidence")
				}
			})
		}
	}
}
