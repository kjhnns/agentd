package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolExecutorPlans(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same_process"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			legacy, _ := executorHarness(t)
			h, e := executorHarness(t)
			foods := []turnproto.Food{executorFood("Almonds"), executorFood("Walnuts")}
			foods[0].PortionG = protocolFloat(30)
			foods[1].PortionG = protocolFloat(20)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "plan", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Nuts", Date: c.Turn.Date, Purpose: "meal", Items: foods}}}
			}, &calls)
			request := executorRequest(h, "protocol-plan", "Plan 30 g almonds and 20 g walnuts")
			request.Context.Turn.Mode = "question"
			planned := executorRun(t, e, request)
			if !planned.Receipt.Plans[0].Consumable {
				t.Fatal("question meal cannot be consumed")
			}
			if len(h.svc.journal.Ops()) != 0 || len(planned.Receipt.Plans) != 1 || planned.Receipt.Plans[0].Totals.Values["kcal"] != 200 || planned.Receipt.Plans[0].Totals.Values["protein_g"] != 20 {
				t.Fatalf("plan %+v", planned.Receipt.Plans)
			}
			if restart {
				h.restart()
				h.svc.Stop()
				db, err := sqlstore.Open(h.svc.o.StorePath, sqlstore.WithConsumerSchema())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				e.Service = h.svc
				e.Store = db
				e.Readers = (&ProtocolServiceReader{Service: h.svc, Plans: ProtocolPlanStore{Store: db}}).Readers()
				if err = e.RebuildProtocolMemory(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			h.clk.Add(time.Minute)
			legacy.clk.Add(time.Minute)
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if len(c.Plans.Items) != 1 {
					t.Fatalf("plans %+v", c.Plans)
				}
				p := c.Plans.Items[0]
				return []turnproto.Operation{{OpID: "eat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "plan", Key: p.ID, Version: p.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
			}, &calls)
			req := executorRequest(h, "protocol-eat", "ate it")
			req.Context.PlanReference = true
			consumed := executorRun(t, e, req)
			executorLegacyLog(t, legacy, foods...)
			executorCompareReads(t, legacy, h)
			replay := executorRun(t, e, req)
			if !replay.Replay || calls != 2 || string(replay.ReceiptJSON) != string(consumed.ReceiptJSON) {
				t.Fatal("consumption replay")
			}
			plans, err := e.Readers.Plans.ProtocolPlans(context.Background())
			if err != nil || len(plans.Items) != 0 {
				t.Fatalf("consumed plans %+v %v", plans, err)
			}
			req.ClientID = "protocol-eat-again"
			old := planned.Receipt.Plans[0]
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "eat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "plan", Key: old.ID, Version: old.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
			}, &calls)
			result, err := e.Execute(context.Background(), req)
			if err != nil || result.State != sqlstore.TurnFailed || len(h.svc.journal.Ops()) != 2 {
				t.Fatalf("second consume %+v %v", result, err)
			}
		})
	}
}

func TestProtocolPlanKinds(t *testing.T) {
	for _, purpose := range []string{"meal", "comparison"} {
		t.Run(purpose, func(t *testing.T) {
			f := executorFood("Food")
			p, err := protocolFreezePlan(turnproto.Preview{Plan: turnproto.Plan{Label: "Plan", Date: "2026-11-25", Purpose: purpose, Items: []turnproto.Food{f}}}, "source", time.Now())
			if err != nil || p.Consumable != (purpose == "meal") {
				t.Fatalf("%+v %v", p, err)
			}
			var got []turnproto.Food
			if err = json.Unmarshal(p.Items, &got); err != nil || len(got) != 1 || !protocolSameFood(got[0], f) {
				t.Fatalf("frozen %+v %v", got, err)
			}
		})
	}
}

func TestProtocolPlanConsumptionRollsBack(t *testing.T) {
	h, e := executorHarness(t)
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{{OpID: "p", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Meal", Purpose: "meal", Date: c.Turn.Date, Items: []turnproto.Food{executorFood("Food")}}}}
	}, &calls)
	planned := executorRun(t, e, executorRequest(h, "rollback-plan", "plan"))
	db, err := sql.Open("sqlite", h.svc.o.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TRIGGER protocol_food_fault BEFORE INSERT ON food_rows BEGIN SELECT RAISE(ABORT,'food fault'); END`); err != nil {
		t.Fatal(err)
	}
	p := planned.Receipt.Plans[0]
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{{OpID: "eat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "plan", Key: p.ID, Version: p.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
	}, &calls)
	req := executorRequest(h, "rollback-eat", "ate it")
	req.Context.PlanReference = true
	result, err := e.Execute(context.Background(), req)
	if err != nil || result.State != sqlstore.TurnFailed {
		t.Fatalf("result %+v %v", result, err)
	}
	plans, err := e.Readers.Plans.ProtocolPlans(context.Background())
	if err != nil || len(plans.Items) != 1 || plans.Items[0].Consumed || len(h.svc.journal.Ops()) != 0 {
		t.Fatalf("plan lost %+v %v", plans, err)
	}
}

func TestProtocolPlanGoalNumbers(t *testing.T) {
	for _, purpose := range []string{"meal", "comparison"} {
		t.Run(purpose, func(t *testing.T) {
			h, e := executorHarness(t)
			fake, _ := protocolFixture()
			fake.goals = ProtocolGoalsData{Raw: []byte(`{"schema":"fuel.goals/1","tz":"Europe/Zurich","energy":{"mode":"fixed","baseline_kcal":2000},"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":100}}]}`), Revision: "goals", Inputs: protocolCollection([]ProtocolGoalInput{})}
			for date := mondayOf(h.svc.today()); date <= h.svc.today(); date = dateAdd(date, 1) {
				fake.goals.Inputs.Items = append(fake.goals.Inputs.Items, ProtocolGoalInput{Date: date, Intake: map[string]float64{}, WeekIntake: map[string]float64{}, Unknown: map[string]int{}})
			}
			e.Readers.Goals = fake
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "p", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Meal", Purpose: purpose, Date: c.Turn.Date, Items: []turnproto.Food{executorFood("Food")}}}}
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "plan-goals", "plan"))
			p := result.Receipt.Plans[0]
			if p.Goals == nil || *p.Goals.EnergyKcal != 2000 || len(p.Goals.States) != 1 || p.Goals.States[0].Consumed != 10 || *p.Goals.States[0].Target != 100 || p.Totals.Values["kcal"] != 100 {
				t.Fatalf("numbers %+v", p)
			}
		})
	}
}
