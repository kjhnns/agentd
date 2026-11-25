package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type round22Weight struct {
	date     string
	kg       float64
	deleted  bool
	sourceID string
}

func round22Log(t *testing.T, h *harness, id string, w round22Weight) {
	t.Helper()
	body := map[string]any{"client_id": id, "date": w.date, "kg": w.kg}
	if w.sourceID != "" {
		body["source"] = "import"
		body["source_id"] = w.sourceID
	}
	raw, _ := json.Marshal(body)
	first := c7Request(t, h, "POST", "/fuel/weights", string(raw), 200)
	second := c7Request(t, h, "POST", "/fuel/weights", string(raw), 200)
	if !bytes.Equal(first.Body.Bytes(), second.Body.Bytes()) {
		t.Fatal("weight replay changed")
	}
	if w.deleted {
		var out struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(first.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		c7Request(t, h, "DELETE", "/fuel/weights/"+out.ID, "", 200)
	}
}

// One chronology table drives evaluation, context and every energy guard.
func TestProtocolRound22WeightChronology(t *testing.T) {
	for _, tc := range []struct {
		name, stated string
		weights      []round22Weight
		want         float64
	}{
		{"statement only", "2026-09-30", nil, 80},
		{"logged newer", "2026-09-29", []round22Weight{{date: "2026-09-30", kg: 100}}, 100},
		{"statement newer", "2026-10-01", []round22Weight{{date: "2026-09-30", kg: 100}}, 80},
		{"same date", "2026-10-01", []round22Weight{{date: "2026-10-01", kg: 100}}, 100},
		{"out of order", "2026-08-01", []round22Weight{{date: "2026-10-01", kg: 100}, {date: "2026-09-01", kg: 50}}, 100},
		{"backdated after statement", "2026-09-01", []round22Weight{{date: "2026-09-15", kg: 100}}, 100},
		{"backdated before statement", "2026-09-15", []round22Weight{{date: "2026-09-01", kg: 50}}, 80},
		{"deleted newest", "2026-08-01", []round22Weight{{date: "2026-09-30", kg: 90}, {date: "2026-10-01", kg: 100, deleted: true}}, 90},
		{"deleted only", "2026-08-01", []round22Weight{{date: "2026-10-01", kg: 100, deleted: true}}, 80},
		{"low observation", "2026-08-01", []round22Weight{{date: "2026-09-30", kg: 100}, {date: "2026-10-01", kg: 20}}, 100},
		{"high observation", "2026-08-01", []round22Weight{{date: "2026-09-30", kg: 100}, {date: "2026-10-01", kg: 400}}, 100},
		{"future", "2026-08-01", []round22Weight{{date: "2026-09-30", kg: 100}, {date: "2026-10-02", kg: 50}}, 100},
		{"source update", "2026-08-01", []round22Weight{{date: "2026-10-01", kg: 100, sourceID: "scale"}, {date: "2026-09-01", kg: 50, sourceID: "scale"}}, 50},
	} {
		for _, route := range []string{"evaluate", "chat", "paste", "accept", "telegram", "PUT"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				h := newConsumerHarness(t)
				ctx := context.Background()
				f := round21Facts("moderate")
				round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Facts: f, StatedDates: map[string]string{"weight_kg": tc.stated}})
				before, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
				for i, w := range tc.weights {
					round22Log(t, h, fmt.Sprint("w", i), w)
				}
				after, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
				if before != after {
					t.Fatal("weights wrote safety")
				}
				f.WeightKG = &tc.want
				floor := goals.EnergyFloor(goals.Basis(f))
				if route == "evaluate" {
					for _, period := range []string{"day", "week"} {
						d := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "range", Period: period, Value: goals.Value{PerKg: gp(10.0)}}}}
						round21Meta(t, h, consumerGoalsKey, d)
						doc, _, err := h.svc.consumerGoals(ctx)
						if err != nil {
							t.Fatal(err)
						}
						want := floor
						if period == "week" {
							want *= 7
						}
						in := goals.Input{Date: "2026-10-01", WeightKg: gp(20.0)}
						state := goals.Evaluate(*doc, in).States[0]
						if state.Target == nil || *state.Target != want || !state.AdjustedForSafety {
							t.Fatalf("state=%+v want=%g", state, want)
						}
						resolved, _, _ := goals.ResolveTarget(*doc, doc.Targets[0], in)
						massTarget := 10 * tc.want
						if period == "week" {
							massTarget *= 7
						}
						if resolved == nil || *resolved != massTarget {
							t.Fatalf("resolved %v want %g", resolved, massTarget)
						}
						path := "/fuel/snapshot"
						if period == "week" {
							path = "/fuel/week"
						}
						var response map[string]any
						json.Unmarshal(c7Request(t, h, "GET", path, "", 200).Body.Bytes(), &response)
						var budgets []any
						if period == "day" {
							budgets = response["budgets"].([]any)
						} else {
							budgets = response["week"].(map[string]any)["budgets"].([]any)
						}
						found := false
						for _, v := range budgets {
							b := v.(map[string]any)
							if b["key"] == "kcal" {
								found = true
								if b["target"] != want {
									t.Fatalf("budget=%v want=%g", b, want)
								}
							}
						}
						if !found {
							t.Fatal("no kcal budget")
						}
						gd, err := (&ProtocolServiceReader{Service: h.svc}).ProtocolGoals(ctx, "2026-10-01")
						if err != nil {
							t.Fatal(err)
						}
						chatDoc, err := goals.Decode(gd.Raw)
						if err != nil {
							t.Fatal(err)
						}
						chatDoc.SafetyFacts = gd.SafetyFacts
						st := gd.Inputs.Items[len(gd.Inputs.Items)-1].evaluate(chatDoc).States[0]
						if st.Target == nil || *st.Target != want {
							t.Fatalf("chat evaluation: %+v", st)
						}
					}
					c7Request(t, h, "GET", "/fuel/goals", "", 200)
					after, _ = h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
					if before != after {
						t.Fatal("read wrote safety")
					}
					return
				}
				for _, safe := range []bool{false, true} {
					value := floor - 10
					if safe {
						value = floor
					}
					d := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: &value}}}}
					raw, _ := json.Marshal(d)
					if route == "PUT" {
						code := 422
						if safe {
							code = 200
						}
						c7PutGoals(t, h, string(raw), nil, code)
						continue
					}
					p := ProtocolGoalsProposal{Type: "goals_proposal", ID: fmt.Sprint("gp_", safe), Document: raw, CreatedAt: h.clk.Now()}
					if route == "accept" || route == "telegram" {
						round21Meta(t, h, goalProposalKey, p)
					}
					tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
						if c.Basis.BMRKcal != goals.Basis(f).BMRKcal {
							t.Fatalf("context basis %+v want weight %g", c.Basis, tc.want)
						}
						op := goalOp("propose_goals", turnproto.GoalsPayload{Document: raw, BaseRevision: c.BaseRevision})
						if route == "accept" {
							op = goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})
						}
						return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{op}}
					})
					message := "set goals"
					if route == "paste" {
						message = string(raw)
					}
					if route == "telegram" {
						message = "/save"
						tr = telegramSaveTransport{}
					}
					id := fmt.Sprint("route-", safe)
					first := goalRun(t, h, id, message, tr)
					if replay := goalRun(t, h, id, message, tr); !bytes.Equal(first.LogJSON, replay.LogJSON) {
						t.Fatal("route replay changed")
					}
					allowed := goalProposal(first) != nil || goalReply(first) == "Goals saved."
					adjusted := !safe && (route == "chat" || route == "paste")
					if allowed != (safe || adjusted) {
						t.Fatalf("allowed=%t want=%t reply=%s", allowed, safe || adjusted, goalReply(first))
					}
					if adjusted {
						round26CheckAdjustedProposal(t, goalProposal(first), floor)
					}
				}
			})
		}
	}
}

func TestProtocolRound22ReviewReplays(t *testing.T) {
	for _, sequence := range []string{"model barrier", "late historical import"} {
		t.Run(sequence, func(t *testing.T) {
			h := newConsumerHarness(t)
			round21FactTurn(t, h, "interview", round21Facts("moderate"))
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]}`, nil, 200)
			before := round21Safety(t, h)
			if sequence == "model barrier" {
				tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					if c.Basis.BMRKcal != 1730 {
						t.Fatal(c.Basis)
					}
					round22Log(t, h, "current", round22Weight{date: "2026-10-01", kg: 100})
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Aim: gp("health")}})}}
				})
				first := goalRun(t, h, "aim", "change aim", tr)
				if second := goalRun(t, h, "aim", "change aim", telegramSaveTransport{}); !bytes.Equal(first.LogJSON, second.LogJSON) {
					t.Fatal("turn replay changed")
				}
			} else {
				round22Log(t, h, "current", round22Weight{date: "2026-10-01", kg: 100})
				round22Log(t, h, "historical", round22Weight{date: "2026-06-01", kg: 50})
			}
			if after := round21Safety(t, h); !reflect.DeepEqual(before, after) {
				t.Fatalf("statements changed: %+v", after)
			}
			h.restart()
			doc, _, err := h.svc.consumerGoals(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			st := goals.Evaluate(*doc, goals.Input{Date: "2026-10-01"}).States[0]
			if st.Target == nil || *st.Target != 2250 || !st.AdjustedForSafety {
				t.Fatal(st)
			}
		})
	}
}

func TestProtocolRound22StatementDates(t *testing.T) {
	for _, patch := range []goals.Facts{{HeightCM: gp(190.0)}, {WeightKG: gp(90.0)}, {AgeYears: gp(17)}, {Sex: gp("female"), Activity: gp("high")}, {Aim: gp("health")}} {
		raw, _ := json.Marshal(patch)
		t.Run(string(raw), func(t *testing.T) {
			h := newConsumerHarness(t)
			round21FactTurn(t, h, "first", round21Facts("moderate"))
			before := round21Safety(t, h)
			h.clk.Add(24 * time.Hour)
			round21FactTurn(t, h, "patch", patch)
			after := round21Safety(t, h)
			for _, field := range []struct {
				key      string
				supplied bool
			}{{"sex", patch.Sex != nil}, {"age_years", patch.AgeYears != nil}, {"height_cm", patch.HeightCM != nil}, {"weight_kg", patch.WeightKG != nil}, {"activity", patch.Activity != nil}} {
				want := before.StatedDates[field.key]
				if field.supplied {
					want = "2026-10-02"
				}
				if after.StatedDates[field.key] != want {
					t.Fatalf("%s date=%s want=%s", field.key, after.StatedDates[field.key], want)
				}
			}
			if patch.WeightKG == nil && *after.Facts.WeightKG != *before.Facts.WeightKG {
				t.Fatal("unstated weight changed")
			}
		})
	}
}

func TestProtocolRound22LoggedWeightIsNeverAStatement(t *testing.T) {
	for _, kg := range []float64{30, 100, 300} {
		t.Run(fmt.Sprint(kg), func(t *testing.T) {
			h := newConsumerHarness(t)
			ctx := context.Background()
			round22Log(t, h, "observation", round22Weight{date: "2026-10-01", kg: kg})
			raw, err := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
			if err != nil || raw != "" {
				t.Fatalf("weight initialized safety: %q %v", raw, err)
			}
			facts := round21Facts("moderate")
			facts.WeightKG = nil
			first := round21FactTurn(t, h, "interview", facts)
			p := goalProposal(first)
			if p == nil {
				t.Fatal(goalReply(first))
			}
			safety := round21Safety(t, h)
			if safety.Facts.WeightKG != nil || safety.StatedDates["weight_kg"] != "" {
				t.Fatal("logged weight became a statement")
			}
			draftRaw, err := h.svc.local.db.LocalMeta(ctx, goalDraftKey)
			if err != nil {
				t.Fatal(err)
			}
			var draft ProtocolGoalDraft
			if err := json.Unmarshal([]byte(draftRaw), &draft); err != nil {
				t.Fatal(err)
			}
			if draft.Facts.WeightKG != nil {
				t.Fatal("logged weight copied to draft")
			}
			doc, err := goals.Decode(p.Document)
			if err != nil {
				t.Fatal(err)
			}
			if doc.Profile != nil && (doc.Profile.WeightKg != nil || doc.Profile.ReferenceWeightKg != nil) {
				t.Fatal("logged weight copied to proposal")
			}
		})
	}
}

func TestProtocolRound22StatementUsesToday(t *testing.T) {
	for _, tc := range []struct{ tz, want string }{{"UTC", "2026-10-01"}, {"Europe/Zurich", "2026-10-02"}, {"America/New_York", "2026-10-01"}} {
		t.Run(tc.tz, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 10, 1, 23, 30, 0, 0, time.UTC))
			e := ProtocolExecutor{Service: h.svc}
			if err := e.rememberGoalSafety(context.Background(), goals.Facts{WeightKG: gp(80.0)}, tc.tz); err != nil {
				t.Fatal(err)
			}
			if got := round21Safety(t, h).StatedDates["weight_kg"]; got != tc.want {
				t.Fatalf("date=%s want=%s", got, tc.want)
			}
		})
	}
}
