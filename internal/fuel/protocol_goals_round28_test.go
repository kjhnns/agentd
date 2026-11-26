package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestGoalsRound28FactsBeforeEarlyReturns(t *testing.T) {
	for _, terminal := range []string{"clinical", "proposal", "accept", "invalid proposal"} {
		t.Run(terminal, func(t *testing.T) {
			h := newConsumerHarness(t)
			p := goalProposal(round21FactTurn(t, h, "adult", goalTestFacts()))
			if p == nil {
				t.Fatal("missing adult proposal")
			}
			ops := []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(16)}})}
			switch terminal {
			case "proposal":
				ops = append(ops, goalOp("propose_goals", turnproto.GoalsPayload{Document: p.Document}))
			case "accept":
				ops = append(ops, goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID}))
			case "invalid proposal":
				ops = append(ops, goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"unknown","kind":"cap","value":{"abs":2000}}]}`)}))
			}
			out := goalRun(t, h, "minor", "Actually I am 16. What about my medicines?", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{ClinicalTopic: terminal == "clinical", Operations: ops}
			}))
			want := goalMinorReply
			if terminal == "clinical" {
				want = "For medical questions, please contact a clinician."
			}
			if goalReply(out) != want || !round21Safety(t, h).Ineligible {
				t.Fatal(goalReply(out), round21Safety(t, h))
			}
			pending, err := h.svc.local.db.LocalMeta(context.Background(), goalProposalKey)
			if err != nil || pending != "" {
				t.Fatal("pending energy proposal survived", pending, err)
			}
			out = goalRun(t, h, "accept", "Save it", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
			}))
			stored, _ := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
			if goalReply(out) != goalMinorReply || stored != "" {
				t.Fatal(goalReply(out), stored)
			}
		})
	}
	for _, clinical := range []bool{false, true} {
		t.Run(fmt.Sprintf("adult facts persist/clinical=%t", clinical), func(t *testing.T) {
			h := newConsumerHarness(t)
			e := ProtocolExecutor{Service: h.svc}
			a := turnproto.GoalsAnswer{ClinicalTopic: clinical, Operations: []turnproto.GoalsOperation{
				goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(25), WeightKG: gp(70.0)}}),
				goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"unknown","kind":"cap","value":{"abs":1}}]}`)}),
			}}
			_, err := e.checkGoalsAnswer(context.Background(), ProtocolGoalsContext{}, a, "UTC", false, h.clk.Now())
			if (err == nil) != clinical {
				t.Fatal(err)
			}
			safety := round21Safety(t, h)
			if safety.Facts.AgeYears == nil || *safety.Facts.AgeYears != 25 || safety.Facts.WeightKG == nil || *safety.Facts.WeightKG != 70 {
				t.Fatal(safety)
			}
		})
	}
}

func TestGoalsRound28DocumentAgePersists(t *testing.T) {
	for _, source := range []string{"paste target", "paste block", "paste no energy", "PUT target", "PUT block", "PUT no energy"} {
		t.Run(source, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
			doc := goals.Doc{Schema: goals.Schema, Profile: &goals.Profile{BirthYear: gp(2010)}}
			switch {
			case strings.HasSuffix(source, "target"):
				doc.Targets = []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: gp(2000.0)}}}
			case strings.HasSuffix(source, "block"):
				doc.Energy = &goals.Energy{Mode: "fixed", BaselineKcal: gp(2000.0)}
			}
			raw, _ := json.Marshal(doc)
			var revision *string
			if strings.HasPrefix(source, "PUT") {
				status := 200
				if goalHasEnergy(doc) {
					status = 422
				}
				rec := c7Request(t, h, "PUT", "/fuel/goals", fmt.Sprintf(`{"goals":%s,"base_revision":null}`, raw), status)
				if status == 422 {
					if !strings.Contains(rec.Body.String(), goalMinorReply) {
						t.Fatal(rec.Body.String())
					}
				} else {
					revision = decode[c7GoalsResponse](t, rec).Revision
				}
			} else {
				out := goalRun(t, h, "paste", string(raw), goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
					t.Fatal("paste called model")
					return turnproto.GoalsAnswer{}
				}))
				if goalHasEnergy(doc) && (goalProposal(out) != nil || goalReply(out) != goalMinorReply) {
					t.Fatal(out.Log)
				}
			}
			if !round21Safety(t, h).Ineligible {
				t.Fatal("birth year was not retained")
			}
			out := goalRun(t, h, "without-profile", "Use 2000 kcal", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{BaseRevision: c.BaseRevision, Document: json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`)})}}
			}))
			if goalReply(out) != goalMinorReply || goalProposal(out) != nil {
				t.Fatal(out.Log)
			}
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":2000}}`, revision, 422)
			adult := `{"schema":"fuel.goals/1","profile":{"birth_year":1990},"targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`
			out = goalRun(t, h, "adult-paste", adult, goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { return turnproto.GoalsAnswer{} }))
			if goalReply(out) != goalMinorReply || !round21Safety(t, h).Ineligible {
				t.Fatal("adult chat document cleared eligibility")
			}
			c7PutGoals(t, h, adult, revision, 422)
			if !round21Safety(t, h).Ineligible {
				t.Fatal("adult PUT cleared eligibility")
			}
		})
	}
}

func TestGoalsRound28EmptyFactsAlongsideOperations(t *testing.T) {
	for _, terminal := range []string{"ask", "propose_goals", "accept_proposal", "goal_facts"} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/first=%t", terminal, first), func(t *testing.T) {
				h := newConsumerHarness(t)
				e := ProtocolExecutor{Service: h.svc}
				p := &ProtocolGoalsProposal{ID: "gp_test", CreatedAt: h.clk.Now(), Document: json.RawMessage(`{"schema":"fuel.goals/1"}`)}
				op := goalAsk("aim")
				switch terminal {
				case "propose_goals":
					op = goalOp(terminal, turnproto.GoalsPayload{Document: p.Document})
				case "accept_proposal":
					op = goalOp(terminal, turnproto.GoalsPayload{ProposalID: p.ID})
				case "goal_facts":
					op = goalOp(terminal, turnproto.GoalsPayload{Facts: &goals.Facts{}})
				}
				empty := goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{}})
				empty.OpID = "empty"
				ops := []turnproto.GoalsOperation{empty, op}
				if !first {
					ops = []turnproto.GoalsOperation{op, empty}
				}
				c := ProtocolGoalsContext{Proposal: p}
				if terminal == "goal_facts" {
					ops = append(ops, goalAsk("aim"))
				}
				r, err := e.checkGoalsAnswer(context.Background(), c, turnproto.GoalsAnswer{Operations: ops}, "UTC", false, h.clk.Now())
				if err != nil || r.DraftChanged {
					t.Fatal(r, err)
				}
				safety, _ := h.svc.local.db.LocalMeta(context.Background(), goalSafetyKey)
				if safety != "" {
					t.Fatal("empty facts wrote safety", safety)
				}
			})
		}
	}
}

func TestGoalsRound28CompletingLoggedWeight(t *testing.T) {
	for _, kg := range []float64{80, 90} {
		t.Run(fmt.Sprint(kg), func(t *testing.T) {
			h := newConsumerHarness(t)
			c7Request(t, h, "POST", "/fuel/weights", fmt.Sprintf(`{"client_id":"weight","date":%q,"kg":%v,"source":"api"}`, h.clk.Now().Format("2006-01-02"), kg), 200)
			facts := goalTestFacts()
			facts.WeightKG, facts.Activity = nil, nil
			round21Meta(t, h, goalDraftKey, ProtocolGoalDraft{Facts: facts, UpdatedAt: h.clk.Now()})
			calls := 0
			out := goalRun(t, h, "complete", "Moderate activity, use 10 kcal per kg", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				calls++
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{
					goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Activity: gp("moderate")}}),
					goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"per_kg":10}}]}`)}),
				}}
			}))
			p := goalProposal(out)
			if calls != 1 || p == nil || !strings.Contains(goalReply(out), "I used that.") {
				t.Fatal(calls, out.Log)
			}
			doc, _ := goals.Decode(p.Document)
			if doc.Profile != nil && doc.Profile.ReferenceWeightKg != nil {
				t.Fatal("logged weight became a profile statement")
			}
			if *doc.Energy.BaselineKcal < 1200 {
				t.Fatal(doc)
			}
		})
	}
}

func TestGoalsRound28ClampQuantitySentences(t *testing.T) {
	for _, tc := range []struct {
		name             string
		baseline, target float64
		duplicate        bool
		want             string
	}{
		{"different upper limits", 9000, 10000, false, "The highest energy baseline I can propose for you is 6000 kcal per day. I used that. The highest daily energy target I can propose for you is 8000 kcal per day. I used that."},
		{"identical conditional adjustments", 0, 10000, true, "The highest daily energy target I can propose for you is 8000 kcal per day. I used that."},
		{"number scan only", 0, 900, false, "The lowest daily energy target I can propose for you is 1200 kcal per day. I used that."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: gp(tc.target)}}}}
			if tc.baseline != 0 {
				doc.Energy = &goals.Energy{Mode: "fixed", BaselineKcal: gp(tc.baseline)}
			}
			if tc.duplicate {
				doc.Targets = append(doc.Targets, goals.Target{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: gp(tc.target)}, When: &goals.When{WorkoutMinutesMin: 45}})
			}
			raw, _ := json.Marshal(doc)
			e := ProtocolExecutor{Service: h.svc}
			p, line, _, err := e.prepareGoalProposal(context.Background(), doc, raw, nil, goals.Facts{}, "900 mg caffeine", tc.name != "number scan only", h.clk.Now())
			if err != nil || p == nil || line != tc.want {
				t.Fatal(p, line, err)
			}
		})
	}
}

func TestGoalsRound28LabelCollision(t *testing.T) {
	for _, label := range []string{"Alcohol", " alcohol ", "ALCOHOL"} {
		t.Run(label, func(t *testing.T) {
			h := newConsumerHarness(t)
			doc := goals.Doc{Schema: goals.Schema, Metrics: []goals.Metric{{ID: "x_drinks", Label: label, Unit: "count", Describe: "Number of alcoholic drinks"}}}
			err := protocolCheckProposalStructure(doc)
			if err == nil || !strings.Contains(err.Error(), "collides") || !strings.Contains(err.Error(), "same measurement") || !strings.Contains(err.Error(), "distinct label") || !strings.Contains(err.Error(), "alcohol_g") {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(doc)
			out := goalRun(t, h, "collision", string(raw), goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { return turnproto.GoalsAnswer{} }))
			if goalReply(out) != err.Error() || goalProposal(out) != nil {
				t.Fatal(goalReply(out))
			}
		})
	}
}

const round28SaveAnswer = `{"clinical_topic":false,"context_id":"cx_60defade3c296bba2bcc","operations":[{"kind":"goal_facts","op_id":"facts_2","payload":{"facts":{"activity":null,"age_years":null,"aim":null,"constraints":null,"diet":null,"height_cm":null,"notes":null,"pace":null,"sex":null,"training_minutes_week":null,"weight_kg":null}}},{"kind":"accept_proposal","op_id":"accept_1","payload":{"proposal_id":"gp_2272cf625779320189c4"}}],"reply":"I’m accepting your proposed goals as requested."}`

const round28CompletingAnswer = `{"clinical_topic":false,"context_id":"cx_20d03afee0e504a1e9b5","operations":[{"kind":"goal_facts","op_id":"facts_1","payload":{"facts":{"activity":"light","age_years":33,"aim":"maintain","constraints":null,"diet":null,"height_cm":168,"notes":null,"pace":null,"sex":"female","training_minutes_week":null,"weight_kg":62}}},{"kind":"propose_goals","op_id":"proposal_1","payload":{"base_revision":null,"document":{"eating_window":null,"energy":{"baseline_kcal":2000,"basis":null,"mode":"fixed"},"metrics":null,"notes":null,"profile":null,"schema":"fuel.goals/1","targets":[{"kind":"floor","metric":"protein_g","period":"day","tolerance":null,"value":{"abs":110,"energy_frac":null,"of_energy":null,"per_1000kcal":null,"per_kg":null},"when":null},{"kind":"floor","metric":"fiber_g","period":"day","tolerance":null,"value":{"abs":25,"energy_frac":null,"of_energy":null,"per_1000kcal":null,"per_kg":null},"when":null},{"kind":"cap","metric":"sugar_g","period":"day","tolerance":null,"value":{"abs":30,"energy_frac":null,"of_energy":null,"per_1000kcal":null,"per_kg":null},"when":null}],"tz":null,"updated":null}}}],"reply":"I proposed your daily goals of 2000 kcal, at least 110 g protein and 25 g fibre, and at most 30 g sugar."}`

func TestGoalsRound28LiveFirstAnswers(t *testing.T) {
	for _, kind := range []string{"save", "completing energy block"} {
		t.Run(kind, func(t *testing.T) {
			h := newConsumerHarness(t)
			if kind == "save" {
				p := goalProposal(round21FactTurn(t, h, "adult", goalTestFacts()))
				a, err := turnproto.DecodeGoals([]byte(round28SaveAnswer))
				if err != nil {
					t.Fatal(err)
				}
				a.Operations[1].Payload.ProposalID = p.ID
				calls := 0
				out := goalRun(t, h, "save", "Save", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
					calls++
					return a
				}))
				if calls != 1 || goalReply(out) != "Goals saved." {
					t.Fatal(calls, goalReply(out))
				}
			} else {
				a, err := turnproto.DecodeGoals([]byte(round28CompletingAnswer))
				if err != nil {
					t.Fatal(err)
				}
				e := ProtocolExecutor{Service: h.svc}
				_, err = e.checkGoalsAnswer(context.Background(), ProtocolGoalsContext{ContextID: a.ContextID}, a, "UTC", false, h.clk.Now())
				want := "an explicit energy request in the completing turn must be a target on metric kcal; leave document.energy out of that proposal"
				if err == nil || err.Error() != want {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestGoalsRound28DocumentAgeBeforeEarlyReturn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		clinical bool
		revision *string
	}{
		{"clinical", true, nil},
		{"wrong revision", false, gp("stale")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
			e := ProtocolExecutor{Service: h.svc}
			a := turnproto.GoalsAnswer{ClinicalTopic: tc.clinical, Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{BaseRevision: tc.revision, Document: json.RawMessage(`{"schema":"fuel.goals/1","profile":{"birth_year":2010},"targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`)})}}
			raw, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.rememberGoalEvidence(context.Background(), raw, h.clk.Now()); err != nil {
				t.Fatal(err)
			}
			r, err := e.checkGoalsAnswer(context.Background(), ProtocolGoalsContext{}, a, "UTC", false, h.clk.Now())
			if !round21Safety(t, h).Ineligible || (err == nil) != tc.clinical {
				t.Fatal(r, err)
			}
			if tc.clinical && r.Reply != "For medical questions, please contact a clinician." {
				t.Fatal(r.Reply)
			}
		})
	}
}

func TestGoalsRound28OverlayUsesDatedSafetyFacts(t *testing.T) {
	for _, tc := range []struct {
		name, statedDate string
		want             float64
	}{
		{"newer statement", "2026-11-25", 900},
		{"newer observation", "2026-11-23", 800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := goalTestFacts()
			facts.WeightKG, facts.WeightDate = gp(90.0), tc.statedDate
			in := goals.Input{Date: "2026-11-25", WeightKg: gp(80.0), Weights: []goals.WeightObservation{
				{ID: "current", RecordDate: "2026-11-24", KG: 80},
				{ID: "future", RecordDate: "2026-11-26", KG: 100},
			}}
			base := goals.Template(facts, goals.Basis(facts))
			base.SafetyFacts = &facts
			delta := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{PerKg: gp(10.0)}}}}
			doc, err := protocolOverlayGoals(base, delta, in)
			if err != nil || *doc.Energy.BaselineKcal != tc.want {
				t.Fatal(doc, err)
			}
		})
	}
}

func TestGoalsRound28AccountDecisionAge(t *testing.T) {
	for _, tc := range []struct {
		name, zone string
		minor      bool
	}{
		{"previous calendar year", "Etc/GMT+12", true},
		// Review 15: the scan takes the age in the earliest calendar on Earth
		// (UTC-12), so it is never more lenient than a later check in another
		// calendar. At 01:00 UTC on 1 January that is still the old year.
		{"account already in the new year", "UTC", true},
	} {
		for _, source := range []string{"PUT", "chat"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				h := newConsumerHarness(t)
				h.clk.Set(time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC))
				base := c7PutGoals(t, h, fmt.Sprintf(`{"schema":"fuel.goals/1","tz":%q}`, tc.zone), nil, 200)
				// Raw evidence uses the earliest calendar year, whatever zone the account or the candidate names.
				doc := goals.Doc{Schema: goals.Schema, TZ: "UTC", Profile: &goals.Profile{BirthYear: gp(2008)}}
				raw, _ := json.Marshal(doc)
				if source == "PUT" {
					c7PutGoals(t, h, string(raw), base.Revision, 200)
				} else {
					goalRun(t, h, "paste", string(raw), goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { return turnproto.GoalsAnswer{} }))
				}
				if round21Safety(t, h).Ineligible != tc.minor {
					t.Fatal(round21Safety(t, h))
				}
				if tc.minor {
					out := goalRun(t, h, "adult", "I am 18", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
						return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{
							goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(18)}}),
							goalAsk("aim"),
						}}
					}))
					if !round21Safety(t, h).Ineligible || goalReply(out) != goalMinorReply {
						t.Fatal(goalReply(out))
					}
				}
			})
		}
	}
}

func TestGoalsRound28SafetyAndInvalidationAreAtomic(t *testing.T) {
	for _, source := range []string{"facts", "document", "answer"} {
		t.Run(source, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
			p := goalProposal(round21FactTurn(t, h, "adult", goalTestFacts()))
			if p == nil {
				t.Fatal("missing proposal")
			}
			ctx := context.Background()
			before, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
			pending, _ := h.svc.local.db.LocalMeta(ctx, goalProposalKey)
			c7SQL(t, h, `CREATE TRIGGER fail_minor BEFORE UPDATE ON store_metadata WHEN NEW.key='consumer.goal_proposal/1' BEGIN SELECT RAISE(ABORT,'injected invalidation failure'); END`)
			e := ProtocolExecutor{Service: h.svc}
			var err error
			if source == "facts" {
				err = e.rememberGoalSafety(ctx, goals.Facts{AgeYears: gp(16)}, "UTC")
			} else if source == "document" {
				err = h.svc.rememberGoalDocument(ctx, []byte(`{"schema":"fuel.goals/1","profile":{"birth_year":2010}}`), h.clk.Now())
			} else {
				err = e.rememberGoalEvidence(ctx, []byte(`{"operations":[{"kind":"goal_facts","payload":{"facts":{"age_years":16,"height_cm":900}}}]}`), h.clk.Now())
			}
			if err == nil {
				t.Fatal("invalidation failure ignored")
			}
			after, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
			stillPending, _ := h.svc.local.db.LocalMeta(ctx, goalProposalKey)
			if before != after || pending != stillPending {
				t.Fatal("partial safety write")
			}
		})
	}
}
