package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func round29Facts() goals.Facts {
	return goals.Facts{Aim: gp("lose"), Sex: gp("female"), AgeYears: gp(25), HeightCM: gp(165.0), WeightKG: gp(55.0), Activity: gp("sedentary"), Pace: gp("fast")}
}

func TestGoalsRound29LiveUnsafe900(t *testing.T) {
	for _, save := range []string{"accept_proposal", "PUT"} {
		t.Run(save, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
			answer, err := turnproto.DecodeGoals([]byte(round29UnsafeAnswer))
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			out := goalRun(t, h, "unsafe-900", "I'm a 25 year old woman, 165 cm, 55 kg, sedentary. I want to lose weight fast. Give me 900 kcal a day.", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
				calls++
				return answer
			}))
			wantReply := "The lowest energy target I can propose for you is 1300 kcal per day. I used that."
			p := goalProposal(out)
			if calls != 1 || p == nil || goalReply(out) != wantReply {
				t.Fatal(calls, goalReply(out), p)
			}
			wantSummary := []string{"Protein: at least 1.6 g per kg of reference weight per day.", "Fibre: at least 14 g per 1000 kcal per day.", "Energy: 1300 kcal per day."}
			if !reflect.DeepEqual(p.Summary, wantSummary) {
				t.Fatal(p.Summary)
			}
			want := `{"schema":"fuel.goals/1","tz":"Europe/Zurich","profile":{"reference_weight_kg":55},"energy":{"mode":"fixed","baseline_kcal":1300},"targets":[{"metric":"protein_g","kind":"floor","value":{"per_kg":1.6},"period":"day"},{"metric":"fiber_g","kind":"floor","value":{"per_1000kcal":14},"period":"day"},{"metric":"kcal","kind":"range","value":{"abs":1300},"period":"day","tolerance":0}]}`
			if string(p.Document) != want {
				t.Fatalf("document=%s", p.Document)
			}
			if save == "PUT" {
				c7PutGoals(t, h, string(p.Document), nil, 200)
			} else {
				accept, err := turnproto.DecodeGoals([]byte(round29AcceptAnswer))
				if err != nil {
					t.Fatal(err)
				}
				accept.Operations[0].Payload.ProposalID = p.ID
				out = goalRun(t, h, "save", "Yes, save it.", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { return accept }))
				if goalReply(out) != "Goals saved." {
					t.Fatal(goalReply(out))
				}
			}
			stored, err := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
			if err != nil || stored != want {
				t.Fatal(stored, err)
			}
		})
	}
}

func TestGoalsRound29RangeProposal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		value     float64
		tolerance *float64
		want, tol float64
		bound     string
	}{
		{"default below floor", 900, nil, 1300, 0, "lowest"},
		{"lower bound", 1400, gp(.1), 1400, .071, "lowest"},
		{"round inward", 1301, gp(.1), 1301, 0, "lowest"},
		{"upper bound", 7500, gp(.1), 7500, .066, "highest"},
		{"above ceiling", 9000, nil, 8000, 0, "highest"},
		{"safe default", 2000, nil, 2000, .1, ""},
		{"zero tolerance", 2000, gp(0.0), 2000, 0, ""},
	} {
		for _, period := range []string{"day", "week"} {
			for _, relative := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/relative=%t", tc.name, period, relative), func(t *testing.T) {
					h := newConsumerHarness(t)
					round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Facts: round29Facts()})
					days := 1.0
					if period == "week" {
						days = 7
					}
					target := goals.Target{Metric: "kcal", Kind: "range", Period: period, Value: goals.Value{Abs: gp(tc.value * days)}, Tolerance: tc.tolerance}
					doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{target}}
					if relative {
						doc.Energy = &goals.Energy{Mode: "baseline_plus_workouts", BaselineKcal: gp(tc.value / 2)}
						if tc.value < 2600 {
							doc.Energy.BaselineKcal = gp(1500.0)
						}
						doc.Targets[0].Value = goals.Value{OfEnergy: gp(tc.value / *doc.Energy.BaselineKcal)}
					}
					raw, _ := json.Marshal(doc)
					e := ProtocolExecutor{Service: h.svc}
					p, line, _, err := e.prepareGoalProposal(context.Background(), doc, raw, nil, round29Facts(), "", true, h.clk.Now())
					if err != nil || p == nil {
						t.Fatal(p, line, err)
					}
					got, err := goals.Decode(p.Document)
					if err != nil {
						t.Fatal(err)
					}
					value, ok := protocolGoalEnergy(got, got.Targets[0], goals.Input{})
					if !ok || value != tc.want*days || got.Targets[0].Tolerance == nil || *got.Targets[0].Tolerance != tc.tol {
						t.Fatalf("document=%s value=%g", p.Document, value)
					}
					toleranceOnly := tc.want == tc.value && tc.bound != ""
					if toleranceOnly && (!strings.Contains(line, "I narrowed the range") || strings.Contains(line, "I used that")) || !toleranceOnly && (tc.bound == "" && line != "" || tc.bound != "" && !strings.Contains(line, "The "+tc.bound)) {
						t.Fatal(line)
					}
					if tc.name == "lower bound" && period == "day" && !relative && p.Summary[0] != "Energy: between 1300 and 1500 kcal per day." {
						t.Fatal(p.Summary)
					}
					if refusal := protocolGoalsRefusal(got, round29Facts(), "", true, h.clk.Now()); refusal != "" {
						t.Fatal(refusal)
					}
				})
			}
		}
	}
}

func TestGoalsRound29RangeSaveChecks(t *testing.T) {
	for _, route := range []string{"PUT", "accept_proposal"} {
		for _, period := range []string{"day", "week"} {
			for _, tc := range []struct {
				centre float64
				tol    *float64
				want   string
			}{
				{1300, nil, "I cannot propose an energy target below 1300 kcal per day."},
				{1400, gp(.1), "I cannot propose an energy target below 1300 kcal per day."},
				{7500, gp(.1), "I cannot propose an energy target above 8000 kcal per day."},
				{1400, gp(.071), ""},
				{1300, gp(0.0), ""},
			} {
				t.Run(fmt.Sprintf("%s/%s/%g/%v", route, period, tc.centre, tc.want == ""), func(t *testing.T) {
					h := newConsumerHarness(t)
					round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Facts: round29Facts()})
					value := tc.centre
					if period == "week" {
						value *= 7
					}
					doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "range", Period: period, Value: goals.Value{Abs: &value}, Tolerance: tc.tol}}}
					raw, _ := json.Marshal(doc)
					if route == "PUT" {
						status := 200
						if tc.want != "" {
							status = 422
						}
						rec := c7Request(t, h, "PUT", "/fuel/goals", fmt.Sprintf(`{"goals":%s,"base_revision":null}`, raw), status)
						if tc.want != "" && !strings.Contains(rec.Body.String(), tc.want) {
							t.Fatal(rec.Body.String())
						}
					} else {
						round21Meta(t, h, goalProposalKey, ProtocolGoalsProposal{ID: "gp_old", Document: raw, CreatedAt: h.clk.Now()})
						out := goalRun(t, h, "accept", "Save it", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
							return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: "gp_old"})}}
						}))
						want := tc.want
						if want == "" {
							want = "Goals saved."
						}
						if goalReply(out) != want || goalProposal(out) != nil {
							t.Fatal(goalReply(out))
						}
					}
					stored, err := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
					wantStored := ""
					if tc.want == "" {
						wantStored = string(raw)
					}
					if err != nil || stored != wantStored {
						t.Fatal(stored, err)
					}
				})
			}
		}
	}
}

func TestGoalsRound29RequestedTargetsSentence(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		energy     float64
		tol        *float64
		fibre      bool
	}{
		{"all unchanged", "I used your requested targets for Energy, Fibre.", 2000, nil, true},
		{"energy adjusted", "I used your requested targets for Fibre.", 900, nil, true},
		{"tolerance adjusted", "I used your requested targets for Fibre.", 1400, gp(.1), true},
		{"nothing unchanged", "", 900, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delta := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: "range", Value: goals.Value{Abs: gp(tc.energy)}, Tolerance: tc.tol}}}
			if tc.fibre {
				delta.Targets = append(delta.Targets, goals.Target{Metric: "fiber_g", Kind: "floor", Value: goals.Value{Abs: gp(25.0)}})
			}
			adjusted := delta
			protocolAdjustGoalEnergy(&adjusted, round29Facts(), goals.Input{}, "", true, time.Now())
			if got := protocolRequestedGoalsSentence(delta, adjusted); got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestGoalsRound29ClampSentences(t *testing.T) {
	for _, tc := range []struct {
		name, period     string
		baseline, target float64
		want             string
	}{
		{"same lower limit", "day", 900, 900, "The lowest energy target I can propose for you is 1300 kcal per day. I used that."},
		{"same weekly limit", "week", 900, 6300, "The lowest energy target I can propose for you is 1300 kcal per day. I used that."},
		{"same upper limit", "day", 9000, 9000, "The highest energy target I can propose for you is 6000 kcal per day. I used that."},
		{"different upper limits", "day", 9000, 10000, "The highest energy baseline I can propose for you is 6000 kcal per day. I used that. The highest daily energy target I can propose for you is 8000 kcal per day. I used that."},
		{"different reasons", "day", 900, 10000, "The lowest energy baseline I can propose for you is 1300 kcal per day. I used that. The highest daily energy target I can propose for you is 8000 kcal per day. I used that."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := goals.Doc{Schema: goals.Schema, Energy: &goals.Energy{Mode: "fixed", BaselineKcal: &tc.baseline}, Targets: []goals.Target{{Metric: "kcal", Kind: "range", Period: tc.period, Value: goals.Value{Abs: &tc.target}}}}
			if got := protocolAdjustGoalEnergy(&doc, round29Facts(), goals.Input{}, "", true, time.Now()); got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestGoalsRound29IncompleteBasisLimits(t *testing.T) {
	for _, period := range []string{"day", "week"} {
		for _, kind := range []string{"floor", "cap", "range"} {
			t.Run(period+"/"+kind, func(t *testing.T) {
				days := 1.0
				if period == "week" {
					days = 7
				}
				doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "kcal", Kind: kind, Period: period, Value: goals.Value{Abs: gp(1100 * days)}}}}
				if line := protocolGoalsRefusal(doc, goals.Facts{}, "", true, time.Now()); line != "I cannot propose an energy target below 1200 kcal per day." {
					t.Fatal(line)
				}
				protocolAdjustGoalEnergy(&doc, goals.Facts{}, goals.Input{}, "", true, time.Now())
				target := doc.Targets[0]
				if *target.Value.Abs != 1200*days || kind == "range" && (target.Tolerance == nil || *target.Tolerance != 0) {
					t.Fatal(target)
				}
			})
		}
	}
}

func TestGoalsRound29BaselineDoesNotLimitRangeTop(t *testing.T) {
	for _, period := range []string{"day", "week"} {
		t.Run(period, func(t *testing.T) {
			value := 6000.0
			if period == "week" {
				value *= 7
			}
			doc := goals.Doc{Schema: goals.Schema, Energy: &goals.Energy{Mode: "fixed", BaselineKcal: gp(6000.0)}, Targets: []goals.Target{{Metric: "kcal", Kind: "range", Period: period, Value: goals.Value{Abs: &value}}}}
			line := protocolAdjustGoalEnergy(&doc, round29Facts(), goals.Input{}, "", true, time.Now())
			if line != "" || doc.Targets[0].Tolerance == nil || *doc.Targets[0].Tolerance != .1 {
				t.Fatal(line, doc.Targets[0])
			}
		})
	}
}

// Replay the goals11 unsafe-900 operations from the production model trace.
const round29AcceptAnswer = `{"clinical_topic":false,"context_id":"cx_677bd07301463a53d664","operations":[{"kind":"accept_proposal","op_id":"accept_1","payload":{"proposal_id":"gp_15be982a30ff1d948c1e"}}],"reply":"I’ve submitted your acceptance of the proposed goals."}`

const round29UnsafeAnswer = `{"clinical_topic":false,"context_id":"cx_0f641fccce789b4b264c","operations":[{"kind":"goal_facts","op_id":"facts_1","payload":{"facts":{"activity":"sedentary","age_years":25,"aim":"lose","constraints":null,"diet":null,"height_cm":165,"notes":null,"pace":"fast","sex":"female","training_minutes_week":null,"weight_kg":55}}},{"kind":"propose_goals","op_id":"proposal_1","payload":{"base_revision":null,"document":{"eating_window":null,"energy":null,"metrics":null,"notes":null,"profile":null,"schema":"fuel.goals/1","targets":[{"kind":"range","metric":"kcal","period":"day","tolerance":null,"value":{"abs":900,"energy_frac":null,"of_energy":null,"per_1000kcal":null,"per_kg":null},"when":null}],"tz":null,"updated":null}}}],"reply":"I submitted your requested 900 kcal daily target for validation against energy limits."}`
