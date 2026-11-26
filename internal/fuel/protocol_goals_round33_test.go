package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestGoalsRound33AgeRepair(t *testing.T) {
	for _, value := range []string{"16.0", "16e0", "1.6e1"} {
		for _, repair := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/repair=%t", value, repair), func(t *testing.T) {
				h := newConsumerHarness(t)
				p := goalProposal(round21FactTurn(t, h, "adult", goalTestFacts()))
				if p == nil {
					t.Fatal("missing proposal")
				}
				calls := 0
				tr := protocolTransportFunc(func(_ context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					var c ProtocolGoalsContext
					if err := json.Unmarshal(req.Context, &c); err != nil {
						t.Fatal(err)
					}
					facts := goals.Facts{AgeYears: gp(16)}
					if repair {
						facts.HeightCM = gp(900.0)
					}
					a := turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts})}}
					if calls == 2 {
						a.Operations = []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}
					}
					raw := strings.Replace(string(goalWire(t, a)), `"age_years":16`, `"age_years":`+value, 1)
					return json.RawMessage(raw), TransportUsage{}, nil
				})
				out := goalRun(t, h, "minor", "Actually, I am 16.", tr)
				wantCalls := 1
				if repair {
					wantCalls = 2
				}
				if calls != wantCalls || goalReply(out) != goalMinorReply || goalProposal(out) != nil {
					t.Fatalf("calls=%d, response=%s", calls, out.LogJSON)
				}
				round33AssertNoEnergy(t, h)
			})
		}
	}
}

func round33AssertNoEnergy(t *testing.T, h *harness) {
	t.Helper()
	round31AssertRestricted(t, h)
	pending, err := h.svc.local.db.LocalMeta(context.Background(), goalProposalKey)
	if err != nil || pending != "" {
		t.Fatalf("pending energy: %s, %v", pending, err)
	}
}

func TestGoalsRound33BirthYearEvidence(t *testing.T) {
	for _, tc := range []struct {
		year  string
		minor bool
	}{
		{"2010", true}, {"2010.0", true}, {"2010e0", true}, {"2.010e3", true}, {"201000e-2", true},
		{"2010.5", false}, {"2010.00000000000000001", false}, {`"2010"`, false}, {"null", false}, {"[]", false}, {"{}", false}, {"true", false}, {"1899.0", false}, {"2027e0", false}, {"-1", false},
	} {
		for _, source := range []string{"PUT", "model", "paste"} {
			t.Run(source+"/"+tc.year, func(t *testing.T) {
				h := newConsumerHarness(t)
				raw := fmt.Sprintf(`{"schema":"fuel.goals/1","profile":{"birth_year":%s},"energy":{"mode":"fixed","baseline_kcal":9000}}`, tc.year)
				if source == "PUT" {
					c7PutGoals(t, h, raw, nil, 422)
				} else if source == "model" {
					e := ProtocolExecutor{Service: h.svc}
					evidence := turnproto.GoalsEvidence([]byte(`{"operations":[{"kind":"propose_goals","payload":{"document":` + raw + `}}]}`))
					if err := e.rememberGoalEvidence(context.Background(), evidence, "UTC", h.clk.Now()); err != nil {
						t.Fatal(err)
					}
				} else {
					e, err := protocolTurnExecutor(h.svc)
					if err != nil {
						t.Fatal(err)
					}
					err = e.guarded(context.Background(), func() error {
						return h.svc.rememberGoalDocument(context.Background(), protocolGoalAgeDocument([]byte(raw)), h.clk.Now())
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				if got := round21Safety(t, h).Ineligible; got != tc.minor {
					t.Fatalf("minor=%t", got)
				}
				status := 200
				if tc.minor {
					status = 422
				}
				c7PutGoals(t, h, round31Energy, nil, status)
				if tc.minor {
					round33AssertNoEnergy(t, h)
				}
			})
		}
	}
}

func TestGoalsRound33IntegralBirthYearDecodePaths(t *testing.T) {
	for _, value := range []string{"2010.0", "2010e0", "2.010e3"} {
		for _, source := range []string{"PUT", "model", "paste"} {
			t.Run(source+"/"+value, func(t *testing.T) {
				h := newConsumerHarness(t)
				doc := `{"schema":"fuel.goals/1","profile":{"birth_year":` + value + `},"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":30}}]}`
				if source == "PUT" {
					c7PutGoals(t, h, doc, nil, 200)
					return
				}
				message := "Set my protein target"
				if source == "paste" {
					message = doc
				}
				calls := 0
				tr := protocolTransportFunc(func(_ context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					var c ProtocolGoalsContext
					if err := json.Unmarshal(req.Context, &c); err != nil {
						t.Fatal(err)
					}
					a := turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(doc)})}}
					raw := strings.Replace(string(goalWire(t, a)), `"birth_year":2010`, `"birth_year":`+value, 1)
					return json.RawMessage(raw), TransportUsage{}, nil
				})
				out := goalRun(t, h, "proposal", message, tr)
				wantCalls := 1
				if source == "paste" {
					wantCalls = 0
				}
				if calls != wantCalls || goalProposal(out) == nil {
					t.Fatalf("calls=%d response=%s", calls, out.LogJSON)
				}
				if !round21Safety(t, h).Ineligible {
					t.Fatal("restriction missing")
				}
			})
		}
	}
}

func TestGoalsRound33ReceiptPublication(t *testing.T) {
	for _, phase := range []string{"before commit", "after commit", "restart", "cached replay", "cached replay restart", "applied marker", "direct application", "save before marker"} {
		for _, action := range []string{"proposal", "save", "interview proposal", "baseline proposal", "nonenergy proposal", "nonenergy save"} {
			t.Run(phase+"/"+action, func(t *testing.T) {
				h := newConsumerHarness(t)
				doc := round31Energy
				nonenergy := strings.HasPrefix(action, "nonenergy")
				save := strings.HasSuffix(action, "save")
				if phase == "save before marker" && !save {
					return
				}
				if nonenergy {
					doc = strings.Replace(doc, `"kcal"`, `"protein_g"`, 1)
					doc = strings.Replace(doc, "2000", "30", 1)
				}
				if action == "baseline proposal" {
					doc = `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":2000}}`
				}
				message := doc
				var tr Transport = telegramSaveTransport{}
				if action == "interview proposal" {
					message = "Here are my facts"
					tr = goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
						return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: gp(goalTestFacts())})}}
					})
				}
				if save {
					proposed := round23Execute(t, h, "initial", doc, "UTC", tr)
					p := goalProposal(round23Poll(t, h, proposed.TurnID))
					if p == nil {
						t.Fatal("missing initial proposal")
					}
					message = "Save it"
					tr = goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
						return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
					})
				}
				reject := func() {
					c7PutGoals(t, h, `{"schema":"fuel.goals/1","profile":{"birth_year":2010},"energy":{"mode":"fixed","baseline_kcal":9000}}`, nil, 422)
				}
				if phase == "before commit" {
					if !save && action != "interview proposal" {
						message = "Use this target: " + doc
						tr = goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
							reject()
							return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(doc)})}}
						})
					} else {
						original := tr
						tr = protocolTransportFunc(func(ctx context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
							reject()
							return original.Call(ctx, req)
						})
					}
				}
				result := round23Execute(t, h, "candidate", message, "UTC", tr)
				if phase == "cached replay" || phase == "cached replay restart" {
					first := round23Poll(t, h, result.TurnID)
					if !save && goalProposal(first) == nil {
						t.Fatal("normal proposal missing")
					}
					if save && goalReply(first) != "Goals saved." {
						t.Fatal(goalReply(first))
					}
				}
				if phase == "save before marker" {
					e, err := protocolTurnExecutor(h.svc)
					if err != nil {
						t.Fatal(err)
					}
					receipt := result.Receipt.Goals
					base, _ := json.Marshal(receipt.Save.BaseRevision)
					err = e.guarded(context.Background(), func() error {
						return h.svc.local.db.ConsumerTransact(context.Background(), func(tx *sqlstore.ConsumerTransaction) error {
							_, err := h.svc.consumerWriteGoals(context.Background(), tx, receipt.Save.Document, base, receipt.DecisionDate)
							return err
						})
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				if phase == "applied marker" {
					e, err := protocolTurnExecutor(h.svc)
					if err != nil {
						t.Fatal(err)
					}
					err = e.guarded(context.Background(), func() error {
						return e.applyGoalsReceipt(context.Background(), sqlstore.Turn{ID: result.TurnID}, *result.Receipt.Goals)
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				// The channel holds publication after commit while the PUT records evidence.
				publish := make(chan struct{})
				done := make(chan struct {
					out ProtocolTurnResponse
					err error
				}, 1)
				go func() {
					<-publish
					out, err := PollProtocolTurn(context.Background(), h.svc, result.TurnID)
					done <- struct {
						out ProtocolTurnResponse
						err error
					}{out, err}
				}()
				if phase != "before commit" {
					reject()
				}
				if phase == "direct application" {
					e, err := protocolTurnExecutor(h.svc)
					if err != nil {
						t.Fatal(err)
					}
					err = e.guarded(context.Background(), func() error {
						return e.applyGoalsReceipt(context.Background(), sqlstore.Turn{ID: result.TurnID}, *result.Receipt.Goals)
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				if phase == "restart" || phase == "cached replay restart" {
					h.restart()
				}
				close(publish)
				got := <-done
				if got.err != nil {
					t.Fatal(got.err)
				}
				if !nonenergy {
					if goalReply(got.out) != goalMinorReply || goalProposal(got.out) != nil || strings.Contains(string(got.out.LogJSON), `"goals_proposal"`) {
						t.Fatalf("unsafe response %s", got.out.LogJSON)
					}
					pending, err := h.svc.local.db.LocalMeta(context.Background(), goalProposalKey)
					if err != nil || pending != "" {
						t.Fatalf("pending=%s %v", pending, err)
					}
					if phase != "cached replay" && phase != "cached replay restart" && phase != "applied marker" && phase != "save before marker" {
						round31AssertRestricted(t, h)
					}
				} else if save {
					if goalReply(got.out) != "Goals saved." {
						t.Fatal(goalReply(got.out))
					}
				} else if goalProposal(got.out) == nil {
					t.Fatal("nonenergy proposal suppressed")
				}
				again := round23Poll(t, h, result.TurnID)
				if string(got.out.LogJSON) != string(again.LogJSON) {
					t.Fatal("replay differs")
				}
			})
		}
	}
}
