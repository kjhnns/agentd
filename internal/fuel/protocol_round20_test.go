package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolRound20SafetyReplay(t *testing.T) {
	for _, saved := range []bool{false, true} {
		for _, minor := range []bool{false, true} {
			for _, order := range []string{"PUT DELETE", "DELETE PUT", "DELETE DELETE", "PUT PUT", "expiry"} {
				t.Run(fmt.Sprintf("saved=%t/minor=%t/%s", saved, minor, order), func(t *testing.T) {
					ctx := context.Background()
					h := newConsumerHarness(t)
					facts := goalTestFacts()
					tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
						return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts})}}
					})
					out := goalRun(t, h, "adult", "adult", tr)
					proposal := goalProposal(out)
					if proposal == nil {
						t.Fatal("missing proposal")
					}
					if saved {
						goalRun(t, h, "save", "save", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
							return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: proposal.ID})}}
						}))
					}
					if minor {
						facts = goals.Facts{AgeYears: gp(17)}
						first := goalRun(t, h, "minor", "minor correction", tr)
						replay := goalRun(t, h, "minor", "minor correction", tr)
						if !bytes.Equal(first.LogJSON, replay.LogJSON) || goalReply(first) != goalMinorReply {
							t.Fatal("minor correction replay")
						}
					}
					before, err := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
					if err != nil || before == "" {
						t.Fatal("missing safety", err)
					}
					if order == "expiry" {
						h.clk.Add(31 * 24 * time.Hour)
					} else {
						for _, method := range strings.Fields(order) {
							stored, _ := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
							body := map[string]any{"base_revision": consumerRevision(stored)}
							if method == "PUT" {
								body["goals"] = goals.Doc{Schema: goals.Schema}
							}
							raw, _ := json.Marshal(body)
							req, _ := http.NewRequestWithContext(ctx, method, "/fuel/goals", nil)
							if method == "PUT" {
								_, err = h.svc.consumerPutGoals(req, h.svc.local.db, raw, h.svc.o.Now())
							} else {
								_, err = h.svc.consumerDeleteGoals(req, h.svc.local.db, raw)
							}
							if err != nil {
								t.Fatal(method, err)
							}
						}
					}
					h.restart()
					energy := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: gp(1000.0)}}}}
					stored, _ := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
					raw, _ := json.Marshal(map[string]any{"base_revision": consumerRevision(stored), "goals": energy})
					req, _ := http.NewRequestWithContext(ctx, "PUT", "/fuel/goals", nil)
					if _, err = h.svc.consumerPutGoals(req, h.svc.local.db, raw, h.svc.o.Now()); err == nil {
						t.Fatal("unsafe PUT allowed")
					}
					raw, _ = json.Marshal(energy)
					first := goalRun(t, h, "unsafe", string(raw), tr)
					replay := goalRun(t, h, "unsafe", string(raw), tr)
					if (goalProposal(first) == nil) != minor || !bytes.Equal(first.LogJSON, replay.LogJSON) {
						t.Fatal("unsafe proposal or replay")
					}
					if !minor {
						round26CheckAdjustedProposal(t, goalProposal(first), goals.EnergyFloor(goals.Basis(facts)))
					}
					if minor && goalReply(first) != goalMinorReply {
						t.Fatal(goalReply(first))
					}
					after, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
					if before != after {
						t.Fatal("clearing or expiry changed safety")
					}
					if minor {
						nonenergy := `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":80}}]}`
						allowed := goalRun(t, h, "nonenergy", nonenergy, tr)
						p := goalProposal(allowed)
						if p == nil {
							t.Fatal("minor nonenergy refused", goalReply(allowed))
						}
						goalRun(t, h, "nonenergy-save", "save", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
							return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
						}))
						facts = goals.Facts{AgeYears: gp(40)}
						// A new interview also needs its conversation-only aim.
						facts.Aim = gp("maintain")
						corrected := goalRun(t, h, "adult-correction", "actually 40", tr)
						if goalProposal(corrected) != nil || goalReply(corrected) != goalMinorReply {
							t.Fatal("adult correction accepted", goalReply(corrected))
						}
						safety, err := protocolReadGoalSafety(ctx, h.svc.local.db)
						if err != nil || !safety.Ineligible || *safety.Facts.AgeYears >= 18 {
							t.Fatal("adult flag", safety, err)
						}
					}
				})
			}
		}
	}
}

func TestProtocolRound20RevisionBase(t *testing.T) {
	for _, share := range []float64{.5, 1} {
		t.Run(fmt.Sprint(share), func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Rice"), "add")}
			}, &calls)
			executorRun(t, e, executorRequest(h, "add", "rice"))
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Rice"), "share", share, nil)}
			}, &calls)
			executorRun(t, e, executorRequest(h, "share", "share"))
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				ref := executorTarget(t, c, "Rice")
				food := executorFood("Rice")
				food.PortionG = gp(100 * share)
				food.Kcal *= share
				food.ProteinG *= share
				food.CarbsG *= share
				food.FatG *= share
				food.SatFatG *= share
				food.NetCarbsG = gp(8 * share)
				food.FiberG = gp(2 * share)
				return []turnproto.Operation{executorFix(c, ref, "revised", 0, &food)}
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "revision", "restated"))
			summary := protocolConfirmation(*result.Receipt)
			if strings.Contains(summary, "serving to") != (share != 1) {
				t.Fatal(summary)
			}
		})
	}
}

func TestProtocolRound20PromptSchemaParity(t *testing.T) {
	for _, profile := range []string{"minimum", "compact/3", "goals"} {
		for _, operation := range []string{"add", "relog"} {
			t.Run(profile+"/"+operation, func(t *testing.T) {
				if profile == "goals" {
					if !strings.Contains(ProtocolGoalsInstructions, "Use null for facts not supplied") {
						t.Fatal("missing null rule")
					}
					raw := goalWire(t, turnproto.GoalsAnswer{ContextID: "ctx", Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(40)}})}})
					if _, err := turnproto.DecodeGoals(raw); err != nil {
						t.Fatal(err)
					}
					var wire map[string]any
					json.Unmarshal(raw, &wire)
					op := wire["operations"].([]any)[0].(map[string]any)
					op["kind"] = operation
					raw, _ = json.Marshal(wire)
					if _, err := turnproto.DecodeGoals(raw); err == nil {
						t.Fatal("food operation in goals profile")
					}
					return
				}
				var raw []byte
				if profile == "minimum" {
					if !strings.Contains(ProtocolInstructions, `duplicate {"question_id":null}`) {
						t.Fatal("missing object rule")
					}
					c := ProtocolContext{Turn: ProtocolTurn{Date: "2026-11-25"}}
					op := executorAdd(c, executorFood("Rice"), "add")
					if operation == "relog" {
						op = turnproto.Operation{OpID: "relog", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: "it_source", Version: "v1"}, Scale: 1, When: turnproto.When{Date: "2026-11-25"}}}
					}
					raw, _ = json.Marshal(turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: "ctx", Operations: []turnproto.Operation{op}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)})
				} else {
					if !strings.Contains(ProtocolOptimizedInstructions, "For add set duplicate to null") {
						t.Fatal("missing compact null rule")
					}
					payload := `{"when":null,"duplicate":null,"foods":[{"item":"Rice","kind":null,"portion_g":100,"volume_ml":null,"nutrients":[100,10,10,2,1,null,null,null,null,null],"custom":null,"details":null}]}`
					if operation == "relog" {
						payload = `{"source":{"kind":"item","key":"it_source","version":"v1"},"scale":1,"when":null,"duplicate":{"question_id":null}}`
					}
					raw = []byte(fmt.Sprintf(`{"context_id":"ctx","clinical_topic":false,"operations":[{"op_id":"a","kind":%q,"payload":%s}],"reply":null}`, operation, payload))
				}
				decode := func(raw []byte) error {
					if profile == "minimum" {
						_, err := turnproto.Decode(raw, turnproto.Minimum, nil)
						return err
					}
					_, err := turnproto.DecodeProviderAt(raw, turnproto.Minimum, nil, turnproto.When{Date: "2026-11-25"})
					return err
				}
				if err := decode(raw); err != nil {
					t.Fatal(err, string(raw))
				}
				var wire map[string]any
				json.Unmarshal(raw, &wire)
				payload := wire["operations"].([]any)[0].(map[string]any)["payload"].(map[string]any)
				if profile == "minimum" {
					payload["duplicate"] = nil
				} else {
					payload["duplicate"] = "invalid"
				}
				raw, _ = json.Marshal(wire)
				if err := decode(raw); err == nil {
					t.Fatal("accepted contradictory duplicate type")
				}
			})
		}
	}
}

func TestProtocolRound20EnergyLifetime(t *testing.T) {
	for _, period := range []string{"day", "week"} {
		t.Run(period, func(t *testing.T) {
			h := newConsumerHarness(t)
			ctx := context.Background()
			facts := goals.Facts{Aim: gp("maintain"), Sex: gp("male"), AgeYears: gp(40), HeightCM: gp(180.0), WeightKG: gp(80.0), Activity: gp("sedentary")}
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts})}}
			})
			goalRun(t, h, "basis", "basis", tr)
			c7Request(t, h, "POST", "/fuel/workouts", `{"client_id":"workout","date":"2026-10-01","label":"Ride","kcal":1000,"minutes":60}`, 200)
			doc := goals.Doc{Schema: goals.Schema, Energy: &goals.Energy{Mode: "baseline_plus_workouts", BaselineKcal: gp(2000.0)}, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Period: period, Value: goals.Value{OfEnergy: gp(.6)}}}}
			raw, _ := json.Marshal(doc)
			proposed := goalRun(t, h, "relative", string(raw), tr)
			p := goalProposal(proposed)
			if p == nil {
				t.Fatal(goalReply(proposed))
			}
			accepted := goalRun(t, h, "accept", "yes", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
			}))
			if goalReply(accepted) != "Goals saved." {
				t.Fatal(goalReply(accepted))
			}
			before, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
			h.clk.Add(24 * time.Hour)
			h.restart()
			stored, _, err := h.svc.consumerGoals(ctx)
			if err != nil {
				t.Fatal(err)
			}
			in, err := h.svc.protocolGoalInput(ctx, *stored, h.clk.Now())
			if err != nil {
				t.Fatal(err)
			}
			state := goals.Evaluate(*stored, in).States[0]
			want := 1730.0
			if period == "week" {
				want *= 7
			}
			if !state.AdjustedForSafety || *state.Target != want || !strings.Contains(protocolBudgetText(state), "Energy target adjusted for safety.") {
				t.Fatalf("state=%+v want=%g", state, want)
			}
			after, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
			if before != after {
				t.Fatal("evaluation changed safety facts")
			}
			if period == "day" {
				snap, err := h.svc.snapshotFor(in.Date)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, budget := range snap.Budgets {
					if budget.Key == "kcal" {
						found = budget.Target != nil && *budget.Target == want && budget.Basis != nil && strings.Contains(*budget.Basis, "adjusted for safety")
					}
				}
				if !found {
					t.Fatal("snapshot missed safety floor", snap.Budgets)
				}
			}
		})
	}
}
