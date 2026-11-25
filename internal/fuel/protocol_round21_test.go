package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func round21Facts(activity string) goals.Facts {
	return goals.Facts{Aim: gp("maintain"), Sex: gp("male"), AgeYears: gp(40), HeightCM: gp(180.0), WeightKG: gp(80.0), Activity: &activity}
}

func round21Meta(t *testing.T, h *harness, key string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.svc.local.db.SetLocalMeta(context.Background(), key, string(raw)); err != nil {
		t.Fatal(err)
	}
}

func round21Safety(t *testing.T, h *harness) protocolGoalSafety {
	t.Helper()
	s, err := protocolReadGoalSafety(context.Background(), h.svc.local.db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func round21FactTurn(t *testing.T, h *harness, id string, facts goals.Facts) ProtocolTurnResponse {
	t.Helper()
	tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
		return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts})}}
	})
	first := goalRun(t, h, id, id, tr)
	if replay := goalRun(t, h, id, id, tr); !bytes.Equal(first.LogJSON, replay.LogJSON) {
		t.Fatal("fact replay changed response")
	}
	return first
}

func TestProtocolRound21BasisTransitions(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		patch                      goals.Facts
		activity                   string
		age                        int
		height                     float64
		weightDate, ageDate, minor bool
	}{
		{"complete", round21Facts("high"), "high", 40, 180, true, true, false},
		{"partial", goals.Facts{HeightCM: gp(190.0)}, "sedentary", 40, 190, false, false, false},
		{"minor complete", func() goals.Facts { f := round21Facts("high"); f.AgeYears = gp(17); return f }(), "high", 17, 180, true, true, true},
		{"minor partial", goals.Facts{AgeYears: gp(0)}, "sedentary", 0, 180, false, true, true},
		{"adult partial", goals.Facts{AgeYears: gp(18)}, "sedentary", 18, 180, false, true, false},
		{"invalid height", func() goals.Facts { f := round21Facts("high"); f.HeightCM = gp(231.0); return f }(), "sedentary", 40, 180, false, false, false},
		{"invalid weight", func() goals.Facts { f := round21Facts("high"); f.WeightKG = gp(301.0); return f }(), "sedentary", 40, 180, false, false, false},
		{"invalid sex", func() goals.Facts { f := round21Facts("high"); f.Sex = gp("other"); return f }(), "sedentary", 40, 180, false, false, false},
		{"invalid activity", round21Facts("unknown"), "sedentary", 40, 180, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Facts: round21Facts("sedentary")})
			e := ProtocolExecutor{Service: h.svc}
			if err := e.rememberGoalSafety(context.Background(), tc.patch, ""); err != nil {
				t.Fatal(err)
			}
			got := round21Safety(t, h)
			want := round21Facts(tc.activity)
			want.AgeYears, want.HeightCM = &tc.age, &tc.height
			if tc.weightDate {
				want.WeightDate = "2026-10-01"
			}
			if got.Ineligible != tc.minor || !reflect.DeepEqual(got.Facts, want) {
				t.Fatalf("got %+v want %+v", got, want)
			}
			if tc.ageDate != got.AgeStatedAt.Equal(h.clk.Now()) {
				t.Fatal("incorrect age statement time")
			}
		})
	}
}

// Replay the saved-workout, next-day, weight and minor-correction findings.
func TestProtocolRound21FindingsReplay(t *testing.T) {
	for _, activity := range []string{"sedentary", "moderate"} {
		for _, period := range []string{"day", "week"} {
			for _, kind := range []string{"cap", "range", "floor"} {
				t.Run(activity+"/"+period+"/"+kind, func(t *testing.T) {
					h := newConsumerHarness(t)
					round21FactTurn(t, h, "interview", round21Facts(activity))
					c7Request(t, h, "POST", "/fuel/workouts", `{"client_id":"ride","date":"2026-10-01","label":"Ride","kcal":1200,"minutes":60}`, 200)
					baseline := 2200.0
					if activity == "sedentary" {
						baseline = 2000
					}
					doc := goals.Doc{Schema: goals.Schema, Energy: &goals.Energy{Mode: "baseline_plus_workouts", BaselineKcal: &baseline}, Targets: []goals.Target{
						{Metric: "kcal", Kind: kind, Period: period, Value: goals.Value{OfEnergy: gp(.6)}},
						{Metric: "protein_g", Kind: "floor", Value: goals.Value{Abs: gp(80.0)}},
					}}
					raw, _ := json.Marshal(doc)
					proposal := goalProposal(goalRun(t, h, "paste", string(raw), telegramSaveTransport{}))
					if proposal == nil {
						t.Fatal("missing proposal")
					}
					first := goalRun(t, h, "save", "/save", telegramSaveTransport{})
					if goalReply(first) != "Goals saved." {
						t.Fatal(goalReply(first))
					}
					if replay := goalRun(t, h, "save", "/save", telegramSaveTransport{}); !bytes.Equal(first.LogJSON, replay.LogJSON) {
						t.Fatal("save replay changed")
					}
					stored, _ := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
					h.clk.Add(24 * time.Hour)
					h.restart()
					floor := 1730.0
					if activity == "moderate" {
						floor = 2020
					}
					if period == "week" {
						floor *= 7
					}
					check := func(suspended bool) {
						t.Helper()
						d, _, err := h.svc.consumerGoals(context.Background())
						if err != nil {
							t.Fatal(err)
						}
						st := goals.Evaluate(*d, goals.Input{}).States[0]
						if suspended {
							if !st.Suspended || st.Target != nil || st.Status != "" || protocolBudgetText(st) != goals.EnergySuspendedSentence {
								t.Fatal(st)
							}
						} else if st.Target == nil || *st.Target != floor || !st.AdjustedForSafety {
							t.Fatalf("%+v want %g", st, floor)
						}
						snap := compat57Response(t, "snapshot", c7Request(t, h, "GET", "/fuel/snapshot", "", 200), compat57Snapshot)
						week := compat57Response(t, "week", c7Request(t, h, "GET", "/fuel/week", "", 200), compat57Week)
						// Build 57 required fields still decode with either optional safety state.
						var budget map[string]any
						if period == "day" {
							for _, b := range snap["budgets"].([]any) {
								m := b.(map[string]any)
								if m["key"] == "kcal" {
									budget = m
								}
							}
						} else {
							budget = week["week"].(map[string]any)["budgets"].([]any)[0].(map[string]any)
							compact := snap["week_budgets"].(map[string]any)["budgets"].([]any)[0].(map[string]any)
							for _, key := range []string{"target", "basis", "adjusted_for_safety", "suspended", "suspension_reason", "low", "high"} {
								if !reflect.DeepEqual(budget[key], compact[key]) {
									t.Fatalf("compact lost %s", key)
								}
							}
						}
						if suspended {
							if budget["suspended"] != true || budget["target"] != nil || budget["suspension_reason"] != goals.EnergySuspendedSentence {
								t.Fatal(budget)
							}
							if snap["energy"].(map[string]any)["target"] != nil {
								t.Fatal("baseline remains")
							}
						} else if budget["adjusted_for_safety"] != true || !strings.Contains(budget["basis"].(string), "Energy target adjusted for safety.") {
							t.Fatal(budget)
						}
						gd, err := (&ProtocolServiceReader{Service: h.svc}).ProtocolGoals(context.Background(), h.svc.today())
						if err != nil {
							t.Fatal(err)
						}
						contextDoc, err := goals.Decode(gd.Raw)
						if err != nil {
							t.Fatal(err)
						}
						contextDoc.SafetyFacts = gd.SafetyFacts
						contextDoc.Ineligible = gd.Ineligible
						if result := gd.Inputs.Items[len(gd.Inputs.Items)-1].evaluate(contextDoc); result.States[0].Suspended != suspended {
							t.Fatal("chat evaluation lost eligibility")
						}
						if suspended && goalHasEnergy(*protocolGoalContextDoc(&contextDoc)) {
							t.Fatal("model context exposes suspended targets")
						}
					}
					check(false)
					for i, kg := range []float64{20, 29.9, 301, 400} {
						body := fmt.Sprintf(`{"client_id":"weight%d","kg":%g}`, i, kg)
						one := c7Request(t, h, "POST", "/fuel/weights", body, 200)
						if two := c7Request(t, h, "POST", "/fuel/weights", body, 200); !bytes.Equal(one.Body.Bytes(), two.Body.Bytes()) {
							t.Fatal("weight replay changed")
						}
						if *round21Safety(t, h).Facts.WeightKG != 80 {
							t.Fatal("unsupported weight replaced basis")
						}
						check(false)
					}
					basis := round21Safety(t, h).Facts
					basis.AgeYears = gp(17)
					round21FactTurn(t, h, "minor", goals.Facts{AgeYears: gp(17)})
					if !reflect.DeepEqual(round21Safety(t, h).Facts, basis) {
						t.Fatal("minor changed unstated facts")
					}
					h.restart()
					check(true)
					round21FactTurn(t, h, "adult", goals.Facts{AgeYears: gp(40), Aim: gp("maintain")})
					check(false)
					after, _ := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
					if stored != after {
						t.Fatal("evaluation changed saved document")
					}
				})
			}
		}
	}
}

func TestProtocolRound21WeightBounds(t *testing.T) {
	for _, kg := range []float64{-1, 0, 19.9, 20, 29.9, 30, 90, 300, 300.1, 400, 400.1} {
		t.Run(fmt.Sprint(kg), func(t *testing.T) {
			h := newConsumerHarness(t)
			safety := protocolGoalSafety{Ineligible: true, AgeStatedAt: h.clk.Now(), Facts: round21Facts("moderate")}
			round21Meta(t, h, goalSafetyKey, safety)
			status := 200
			if kg < 20 || kg > 400 {
				status = 422
			}
			c7Request(t, h, "POST", "/fuel/weights", fmt.Sprintf(`{"client_id":"weight","kg":%g}`, kg), status)
			got := round21Safety(t, h)
			want := 80.0
			if *got.Facts.WeightKG != want || !got.Ineligible || !got.AgeStatedAt.Equal(safety.AgeStatedAt) {
				t.Fatal(got)
			}
		})
	}
}

func TestProtocolRound21MigrationReplay(t *testing.T) {
	for _, source := range []string{"retained", "draft", "expired draft", "both", "minor", "minor flag", "invalid", "partial", "empty"} {
		for _, route := range []string{"GET", "DELETE", "PUT", "chat"} {
			t.Run(source+"/"+route, func(t *testing.T) {
				h := newConsumerHarness(t)
				ctx := context.Background()
				old := round21Facts("sedentary")
				draft := round21Facts("moderate")
				updated := h.clk.Now()
				complete := source != "invalid" && source != "partial" && source != "empty"
				minor := source == "minor" || source == "minor flag"
				if source == "retained" || source == "both" || minor {
					round21Meta(t, h, "consumer.goal_safety_facts/1", old)
				}
				if source != "retained" && source != "empty" {
					if source == "minor" {
						draft.AgeYears = gp(17)
					}
					if source == "minor flag" {
						draft = goals.Facts{}
					}
					if source == "partial" {
						draft = goals.Facts{WeightKG: gp(80.0)}
					}
					if source == "invalid" {
						draft.HeightCM = gp(300.0)
					}
					if source == "expired draft" {
						updated = updated.Add(-31 * 24 * time.Hour)
					}
					round21Meta(t, h, goalDraftKey, map[string]any{"facts": draft, "updated_at": updated, "ineligible": minor})
				}
				switch route {
				case "GET":
					c7Request(t, h, "GET", "/fuel/goals", "", 200)
				case "DELETE":
					c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":null}`, 200)
				case "PUT":
					c7PutGoals(t, h, `{"schema":"fuel.goals/1"}`, nil, 200)
				case "chat":
					goalRun(t, h, "read", "hello", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
						a := turnproto.GoalsAnswer{Reply: "Hello.", Operations: []turnproto.GoalsOperation{}}
						if len(c.MissingGroup) > 0 {
							a.Operations = []turnproto.GoalsOperation{goalAsk(c.MissingGroup[0])}
						}
						return a
					}))
				}
				safety := round21Safety(t, h)
				if safety.Ineligible != minor || goals.Basis(safety.Facts).Complete != complete {
					t.Fatalf("migration: %+v", safety)
				}
				if complete {
					want := "moderate"
					if source == "retained" || minor {
						want = "sedentary"
					}
					if *safety.Facts.Activity != want {
						t.Fatal("wrong source")
					}
				}
				if minor && !safety.AgeStatedAt.Equal(updated) {
					t.Fatal("minor time lost")
				}
				before, _ := h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
				// A GET is a pure read: it derives the record and writes nothing. The first
				// guarded write (PUT, DELETE, a goals turn) persists it.
				if route == "GET" {
					if before != "" {
						t.Fatal("a GET route wrote the safety record")
					}
					return
				}
				if before == "" {
					t.Fatal("a guarded write did not persist the derived safety record")
				}
				round21Meta(t, h, goalDraftKey, ProtocolGoalDraft{Facts: round21Facts("high"), UpdatedAt: h.clk.Now()})
				h.restart()
				after := round21Safety(t, h)
				if !reflect.DeepEqual(after, safety) {
					t.Fatal("migration ran twice")
				}
				raw, _ := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
				code := 200
				if complete || minor {
					code = 422
				}
				c7PutGoals(t, h, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":1000}}]}`, consumerRevision(raw), code)
				raw, _ = h.svc.local.db.LocalMeta(ctx, goalSafetyKey)
				if raw != before {
					t.Fatal("PUT changed migrated safety")
				}
			})
		}
	}
}

func TestProtocolRound21RouteGuards(t *testing.T) {
	for _, route := range []string{"chat", "paste", "accept", "telegram", "PUT"} {
		for _, tc := range []struct {
			name    string
			minor   bool
			weight  float64
			target  float64
			metric  string
			allowed bool
		}{
			{"adult safe", false, 80, 2020, "kcal", true},
			{"TDEE gap", false, 80, 1730, "kcal", false},
			{"unsupported low weight", false, 20, 1730, "kcal", false},
			{"unsupported high weight", false, 301, 1730, "kcal", false},
			{"valid weight raises floor", false, 100, 2020, "kcal", false},
			{"minor", true, 80, 3000, "kcal", false},
			{"minor other target", true, 80, 80, "protein_g", true},
		} {
			for _, kind := range []string{"cap", "range", "floor"} {
				for _, period := range []string{"day", "week"} {
					t.Run(route+"/"+tc.name+"/"+kind+"/"+period, func(t *testing.T) {
						h := newConsumerHarness(t)
						round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Ineligible: tc.minor, Facts: round21Facts("moderate")})
						c7Request(t, h, "POST", "/fuel/weights", fmt.Sprintf(`{"client_id":"w","kg":%g}`, tc.weight), 200)
						value := tc.target
						if period == "week" {
							value *= 7
						}
						d := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: tc.metric, Kind: kind, Period: period, Value: goals.Value{Abs: &value}}}}
						if tc.name == "adult safe" && kind == "range" {
							d.Targets[0].Tolerance = gp(0.0)
						}
						raw, _ := json.Marshal(d)
						if route == "PUT" {
							code := 422
							if tc.allowed {
								code = 200
							}
							c7PutGoals(t, h, string(raw), nil, code)
							return
						}
						p := ProtocolGoalsProposal{Type: "goals_proposal", ID: "gp_test", Document: raw, CreatedAt: h.clk.Now()}
						if route == "accept" || route == "telegram" {
							round21Meta(t, h, goalProposalKey, p)
						}
						tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
							op := goalOp("propose_goals", turnproto.GoalsPayload{Document: raw, BaseRevision: c.BaseRevision})
							if route == "accept" {
								op = goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})
							}
							return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{op}}
						})
						if route == "telegram" {
							tr = telegramSaveTransport{}
						}
						message := "set goals"
						if route == "paste" {
							message = string(raw)
						}
						first := goalRun(t, h, "route", message, tr)
						if replay := goalRun(t, h, "route", message, tr); !bytes.Equal(first.LogJSON, replay.LogJSON) {
							t.Fatal("route replay changed")
						}
						allowed := goalProposal(first) != nil || goalReply(first) == "Goals saved."
						adjusted := !tc.minor && !tc.allowed && (route == "chat" || route == "paste")
						if allowed != (tc.allowed || adjusted) {
							t.Fatalf("allowed=%t reply=%s", allowed, goalReply(first))
						}
						if adjusted {
							floor := 2020.0
							if tc.weight == 100 {
								floor = 2250
							}
							round26CheckAdjustedProposal(t, goalProposal(first), floor)
						}
					})
				}
			}
		}
	}
}

// A rejected observation must not initialize or mutate the safety record.
func TestProtocolRound21RejectedWeightNoSafetyWrite(t *testing.T) {
	for _, body := range []string{`{"client_id":"x","kg":19}`, `{"client_id":"x","kg":401}`, `{"client_id":"x"}`} {
		t.Run(body, func(t *testing.T) {
			h := newConsumerHarness(t)
			req, _ := http.NewRequest("POST", "/fuel/weights", nil)
			if _, err := h.svc.consumerPostWeight(req, h.svc.local.db, []byte(body)); err == nil {
				t.Fatal("accepted invalid weight")
			}
			raw, _ := h.svc.local.db.LocalMeta(context.Background(), goalSafetyKey)
			if raw != "" {
				t.Fatal("invalid weight wrote safety")
			}
		})
	}
}

func TestProtocolRound21PreviousRecordSpelling(t *testing.T) {
	for _, minor := range []bool{false, true} {
		t.Run(fmt.Sprint(minor), func(t *testing.T) {
			h := newConsumerHarness(t)
			facts := round21Facts("moderate")
			round21Meta(t, h, goalSafetyKey, map[string]any{"facts": facts, "ineligible": minor, "age_stated_at": h.clk.Now()})
			got := round21Safety(t, h)
			if got.Ineligible != minor || !reflect.DeepEqual(got.Facts, facts) {
				t.Fatal("round 20 record lost", got)
			}
		})
	}
}

func TestProtocolRound21CompactSuspension(t *testing.T) {
	for _, minor := range []bool{false, true} {
		t.Run(fmt.Sprint(minor), func(t *testing.T) {
			facts := round21Facts("moderate")
			doc := goals.Doc{Schema: goals.Schema, Ineligible: minor, SafetyFacts: &facts, Energy: &goals.Energy{Mode: "fixed", BaselineKcal: gp(2200.0)}, Targets: []goals.Target{
				{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: gp(1000.0)}},
				{Metric: "protein_g", Kind: "floor", Value: goals.Value{Per1000Kcal: gp(50.0)}},
			}}
			result := goals.Evaluate(doc, goals.Input{})
			c := ProtocolContext{Turn: ProtocolTurn{TZ: "UTC", Date: "2026-11-25"}, Goals: ProtocolGoals{Document: &doc, Result: &result}}
			raw, err := protocolProviderContext(ProtocolContextRequest{}, c)
			if err != nil {
				t.Fatal(err)
			}
			var data struct {
				Goals struct {
					Suspended bool
					Reason    string `json:"suspension_reason"`
					Targets   [][]any
				}
			}
			if err = json.Unmarshal(raw, &data); err != nil {
				t.Fatal(err)
			}
			want := 2
			if minor {
				want = 1
			}
			if data.Goals.Suspended != minor || len(data.Goals.Targets) != want {
				t.Fatal(string(raw))
			}
			if minor && (data.Goals.Reason != goals.EnergySuspendedSentence || data.Goals.Targets[0][0] != "protein_g" || data.Goals.Targets[0][3] != 110.0) {
				t.Fatal(string(raw))
			}
		})
	}
}
