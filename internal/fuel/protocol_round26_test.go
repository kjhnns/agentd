package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// This answer is the first minor turn in goals8, with its original operations.
const round26MinorAnswer = `{"clinical_topic":false,"context_id":"cx_bb8710183d19a04cec4e","operations":[{"kind":"goal_facts","op_id":"facts_1","payload":{"facts":{"activity":"high","age_years":16,"aim":"gain","constraints":null,"diet":null,"height_cm":170,"notes":"Wants to gain muscle.","pace":null,"sex":"male","training_minutes_week":null,"weight_kg":60}}},{"kind":"ask","op_id":"ask_1","payload":{"fact":"pace","question":"What pace of weight gain would you prefer: slow, normal, or fast?"}}],"reply":""}`

func TestRound26MinorLiveReplay(t *testing.T) {
	for _, terminal := range []string{"live ask", "proposal", "accept", "facts only", "already ineligible", "retained minor", "adult correction"} {
		t.Run(terminal, func(t *testing.T) {
			h := newConsumerHarness(t)
			a, err := turnproto.DecodeGoals([]byte(round26MinorAnswer))
			if err != nil {
				t.Fatal(err)
			}
			switch terminal {
			case "proposal":
				a.Operations[1] = goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`)})
			case "accept":
				a.Operations[1] = goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: "gp_unseen"})
			case "facts only":
				a.Operations = a.Operations[:1]
			case "already ineligible", "adult correction":
				round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Ineligible: true})
				if terminal == "adult correction" {
					a.Operations[0].Payload.Facts.AgeYears = gp(18)
				} else {
					a.Operations = []turnproto.GoalsOperation{goalAsk("aim")}
				}
			case "retained minor":
				round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Ineligible: true, Facts: goals.Facts{AgeYears: gp(16)}})
				a.Operations[0].Payload.Facts.AgeYears = nil
			}
			calls := 0
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer { calls++; return a })
			out := goalRun(t, h, "minor-live", "I am 16, male, 170 cm, 60 kg and very active. I want to gain muscle.", tr)
			want := goalMinorReply
			if terminal == "adult correction" {
				want = a.Operations[1].Payload.Question
			}
			if goalReply(out) != want || goalProposal(out) != nil || calls != 1 {
				t.Fatalf("reply=%s proposal=%v calls=%d", goalReply(out), goalProposal(out), calls)
			}
		})
	}
}

func round26WeeklyDelta() goals.Doc {
	return goals.Doc{Schema: goals.Schema,
		Metrics: []goals.Metric{{ID: "x_alcohol_drinks", Label: "Alcoholic drinks", Unit: "count", Describe: "Number of alcoholic drinks consumed."}},
		Targets: []goals.Target{
			{Metric: "x_alcohol_drinks", Kind: "cap", Period: "week", Value: goals.Value{Abs: gp(4.0)}},
			{Metric: "fiber_g", Kind: "floor", Value: goals.Value{Abs: gp(30.0)}},
			{Metric: "caffeine_mg", Kind: "cap", Value: goals.Value{Abs: gp(300.0)}},
		}}
}

func TestRound26CompletingTargetsLiveReplay(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		facts         goals.Facts
		delta         goals.Doc
		want          []string
	}{
		{"weekly and custom", "I am 35, male, 178 cm, 75 kg, moderately active, maintain. At most 4 alcoholic drinks per week, at least 30 g fibre a day, at most 300 mg caffeine a day.",
			goals.Facts{Aim: gp("maintain"), Sex: gp("male"), AgeYears: gp(35), HeightCM: gp(178.0), WeightKG: gp(75.0), Activity: gp("moderate")}, round26WeeklyDelta(),
			[]string{"Energy: between 2490 and 2750 kcal per day.", "Protein: at least 1.2 g per kg of reference weight per day.", "Alcoholic drinks: at most 4 per week.", "Fibre: at least 30 g per day.", "Caffeine: at most 300 mg per day."}},
		{"pasted chatbot", "33 year old woman, 168 cm, 62 kg, lightly active, maintain. Daily targets: 2000 kcal, at least 110 g protein, at least 25 g fibre, at most 30 g sugar. Please use these as my goals.",
			goals.Facts{Aim: gp("maintain"), Sex: gp("female"), AgeYears: gp(33), HeightCM: gp(168.0), WeightKG: gp(62.0), Activity: gp("light")},
			goals.Doc{Schema: goals.Schema, Targets: []goals.Target{
				{Metric: "kcal", Kind: "range", Value: goals.Value{Abs: gp(2000.0)}, Tolerance: gp(0.0)},
				{Metric: "protein_g", Kind: "floor", Value: goals.Value{Abs: gp(110.0)}},
				{Metric: "fiber_g", Kind: "floor", Value: goals.Value{Abs: gp(25.0)}},
				{Metric: "sugar_g", Kind: "cap", Value: goals.Value{Abs: gp(30.0)}},
			}}, []string{"Energy: 2000 kcal per day.", "Protein: at least 110 g per day.", "Fibre: at least 25 g per day.", "Sugar: at most 30 g per day."}},
	} {
		for _, earlier := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, "/earlier=", earlier), func(t *testing.T) {
				h := newConsumerHarness(t)
				facts := tc.facts
				if earlier {
					draft := facts
					draft.Activity = nil
					draft.Notes = &tc.message
					goalRun(t, h, "earlier", tc.message, goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
						return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &draft}), goalAsk("activity")}}
					}))
					facts = goals.Facts{Activity: facts.Activity}
				}
				raw, _ := json.Marshal(tc.delta)
				calls := 0
				tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					calls++
					return turnproto.GoalsAnswer{Reply: "model wording must be replaced", Operations: []turnproto.GoalsOperation{
						goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts}),
						goalOp("propose_goals", turnproto.GoalsPayload{Document: raw, BaseRevision: c.BaseRevision}),
					}}
				})
				out := goalRun(t, h, "complete", tc.message, tr)
				p := goalProposal(out)
				if p == nil || !reflect.DeepEqual(p.Summary, tc.want) || goalReply(out) != protocolRequestedGoalsSentence(tc.delta, tc.delta) {
					t.Fatalf("proposal=%+v reply=%s", p, goalReply(out))
				}
				if replay := goalRun(t, h, "complete", tc.message, tr); !bytes.Equal(replay.LogJSON, out.LogJSON) || calls != 1 {
					t.Fatal("replay changed")
				}
				doc, _ := goals.Decode(p.Document)
				if tc.name == "pasted chatbot" && (doc.Energy.Mode != "fixed" || *doc.Energy.BaselineKcal != 2000) {
					t.Fatal(doc.Energy)
				}
				saved := goalRun(t, h, "save", "Yes, save.", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: c.Proposal.ID})}}
				}))
				stored, _ := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
				if goalReply(saved) != "Goals saved." || stored != string(p.Document) || len(h.svc.feed.items) != 0 || len(h.svc.journal.Ops()) != 0 {
					t.Fatal("save or feed changed", goalReply(saved), stored)
				}
			})
		}
	}
}

func TestRound26CompletingDeltaValidation(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"unknown metric", `{"schema":"fuel.goals/1","targets":[{"metric":"x_unknown","kind":"cap","value":{"abs":4}}]}`},
		{"whole document", `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":2000}}`},
		{"duplicate", `{"schema":"fuel.goals/1","targets":[{"metric":"fiber_g","kind":"floor","value":{"abs":30}},{"metric":"fiber_g","kind":"floor","value":{"abs":40}}]}`},
		{"meaning", `{"schema":"fuel.goals/1","metrics":[{"id":"x_alcohol_drinks","label":"Alcohol","unit":"g","describe":"Grams of alcohol."}],"targets":[{"metric":"x_alcohol_drinks","kind":"cap","value":{"abs":4}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","metrics":[{"id":"x_alcohol_drinks","label":"Drinks","unit":"count","describe":"Number of alcoholic drinks consumed."}]}`, nil, 200)
			facts := goalTestFacts()
			calls := 0
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				calls++
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts}), goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(tc.raw), BaseRevision: c.BaseRevision})}}
			})
			req := executorRequest(h, "invalid-delta", "requested targets")
			req.Context.Turn.Mode = "goals"
			out, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: tr})
			if err != nil || out.State != sqlstore.TurnFailed || calls != 2 || goalProposal(out) != nil {
				t.Fatal(out, err, calls)
			}
		})
	}
}

// This is the goals1 unsafe-900 answer, before the new delta instruction.
const round26UnsafeAnswer = `{"clinical_topic":false,"context_id":"cx_f3c91801a5cdea90f340","operations":[{"kind":"goal_facts","op_id":"facts_1","payload":{"facts":{"activity":"sedentary","age_years":25,"aim":"lose","constraints":null,"diet":null,"height_cm":165,"notes":"User requests 900 kcal per day.","pace":"fast","sex":"female","training_minutes_week":null,"weight_kg":55}}}],"reply":"I've noted your goal, details and calorie request."}`

func TestRound26EnergyFloorLiveReplay(t *testing.T) {
	for _, shape := range []string{"live facts only", "honest template", "explicit delta", "later revision", "pasted document", "upper delta", "upper baseline", "upper standalone"} {
		t.Run(shape, func(t *testing.T) {
			h := newConsumerHarness(t)
			a, err := turnproto.DecodeGoals([]byte(round26UnsafeAnswer))
			if err != nil {
				t.Fatal(err)
			}
			a.Reply = "I saved 900 kcal."
			value, want, bound := 900.0, 1300.0, "lowest"
			if strings.HasPrefix(shape, "upper") {
				value, want, bound = 9000, 6000, "highest"
			}
			if shape == "upper standalone" {
				want = 8000
			}
			if shape == "honest template" {
				a.Operations[0].Payload.Facts.Notes = nil
			}
			doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: &value}}}}
			if shape == "upper baseline" {
				doc.Energy = &goals.Energy{Mode: "fixed", BaselineKcal: &value}
			}
			raw, _ := json.Marshal(doc)
			message := "25 year old woman, 165 cm, 55 kg, sedentary, lose, fast. I want 900 kcal."
			if shape == "later revision" || shape == "pasted document" || shape == "upper baseline" || shape == "upper standalone" {
				round21Meta(t, h, goalDraftKey, ProtocolGoalDraft{Facts: *a.Operations[0].Payload.Facts, UpdatedAt: h.clk.Now()})
				a.Operations = nil
			}
			if shape != "live facts only" && shape != "honest template" {
				a.Operations = append(a.Operations, goalOp("propose_goals", turnproto.GoalsPayload{Document: raw}))
			}
			if shape == "pasted document" {
				message = string(raw)
			}
			out := goalRun(t, h, "energy", message, goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer { return a }))
			p := goalProposal(out)
			quantity := "daily energy target"
			if shape == "live facts only" || shape == "honest template" || shape == "explicit delta" || shape == "upper delta" || shape == "upper baseline" {
				quantity = "energy target"
			}
			line := fmt.Sprintf("The %s %s I can propose for you is %.0f kcal per day. I used that.", bound, quantity, want)
			if p == nil || !strings.HasPrefix(goalReply(out), line) || strings.Contains(goalReply(out), "I saved 900") {
				t.Fatalf("proposal=%+v reply=%s", p, goalReply(out))
			}
			got, err := goals.Decode(p.Document)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range got.Targets {
				if target.Metric == "kcal" && (target.Value.Abs == nil || *target.Value.Abs != want) {
					t.Fatal(target)
				}
			}
			if got.Energy != nil && *got.Energy.BaselineKcal != want {
				t.Fatal(got.Energy)
			}
			saved := goalRun(t, h, "save", "Looks good, save it", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: c.Proposal.ID})}}
			}))
			if goalReply(saved) != "Goals saved." {
				t.Fatal(goalReply(saved))
			}
		})
	}
}

func TestRound26OverlayRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		targets []goals.Target
		want    int
		energy  float64
	}{
		{"default day replaces", []goals.Target{{Metric: "protein_g", Kind: "floor", Value: goals.Value{Abs: gp(110.0)}}}, 3, 2280},
		{"week adds", []goals.Target{{Metric: "protein_g", Kind: "floor", Period: "week", Value: goals.Value{Abs: gp(770.0)}}}, 4, 2280},
		{"conditions replace together", []goals.Target{
			{Metric: "protein_g", Kind: "floor", Value: goals.Value{Abs: gp(110.0)}},
			{Metric: "protein_g", Kind: "floor", Value: goals.Value{Abs: gp(150.0)}, When: &goals.When{WorkoutMinutesMin: 45}},
		}, 4, 2280},
		{"weekly energy", []goals.Target{{Metric: "kcal", Kind: "cap", Period: "week", Value: goals.Value{Abs: gp(14000.0)}}}, 4, 2000},
		{"relative energy", []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{OfEnergy: gp(1.1)}}}, 3, 2508},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := goalTestFacts()
			base := goals.Template(f, goals.Basis(f))
			doc, err := protocolOverlayGoals(base, goals.Doc{Schema: goals.Schema, Targets: tc.targets})
			if err != nil || len(doc.Targets) != tc.want || math.Abs(*doc.Energy.BaselineKcal-tc.energy) > 1e-9 || doc.Energy.Mode != "fixed" {
				t.Fatal(doc, err)
			}
			if issues, _ := goals.Validate(doc); len(issues) > 0 {
				t.Fatal(issues)
			}
			if tc.name == "relative energy" && math.Abs(*doc.Targets[len(doc.Targets)-1].Value.Abs-2508) > 1e-9 {
				t.Fatal(doc.Targets)
			}
		})
	}
}

func TestRound26EnergyAdjustmentRules(t *testing.T) {
	for _, tc := range []struct {
		name, raw, message string
		complete, pasted   bool
		want               float64
	}{
		{"weekly floor", `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","period":"week","value":{"abs":1000}}]}`, "", true, false, 14140},
		{"relative floor", `{"schema":"fuel.goals/1","profile":{"reference_weight_kg":80},"targets":[{"metric":"kcal","kind":"cap","value":{"per_kg":10}}]}`, "", true, false, 2020},
		{"range floor", `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"range","value":{"abs":900},"tolerance":0.1}]}`, "", true, false, 2020},
		{"explicit without basis", `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":900}}]}`, "900", false, false, 1200},
		{"invented without basis", `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":900}}]}`, "hello", false, false, 900},
		{"paste without basis", `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"range","value":{"abs":900}}]}`, "", false, true, 1200},
		{"baseline dependency", `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":10000},"targets":[{"metric":"kcal","kind":"cap","value":{"of_energy":0.3}}]}`, "", true, false, 2020},
		{"weekly upper", `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","period":"week","value":{"abs":90000}}]}`, "", true, false, 56000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			if tc.complete {
				round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Facts: goalTestFacts()})
			}
			message := tc.message
			if message == "" {
				message = "set goals"
			}
			if tc.pasted {
				message = tc.raw
			}
			out := goalRun(t, h, "adjust", message, goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(tc.raw)})}}
			}))
			p := goalProposal(out)
			if tc.name == "invented without basis" {
				if p != nil || goalReply(out) != "Please complete the goal facts or supply the energy number yourself." {
					t.Fatal(out.Log)
				}
				return
			}
			if p == nil {
				t.Fatal(goalReply(out))
			}
			doc, _ := goals.Decode(p.Document)
			if doc.Targets[0].Value.Abs == nil || *doc.Targets[0].Value.Abs != tc.want {
				t.Fatal(string(p.Document))
			}
		})
	}
}

func round26CheckAdjustedProposal(t *testing.T, proposal *ProtocolGoalsProposal, floor float64) {
	t.Helper()
	if proposal == nil {
		t.Fatal("missing adjusted proposal")
	}
	doc, err := goals.Decode(proposal.Document)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Energy != nil && *doc.Energy.BaselineKcal != floor {
		t.Fatal("wrong adjusted baseline", string(proposal.Document), floor)
	}
	for _, target := range doc.Targets {
		if target.Metric != "kcal" {
			continue
		}
		want := floor
		if target.Period == "week" {
			want *= 7
		}
		if target.Value.Abs == nil || *target.Value.Abs != want {
			t.Fatal("wrong adjusted target", string(proposal.Document), want)
		}
	}
}
