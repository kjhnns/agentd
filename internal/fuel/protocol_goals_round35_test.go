package fuel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestGoalsRound35DuplicateRepair(t *testing.T) {
	for _, tc := range []struct {
		name, key, first string
		document, minor  bool
	}{
		{"age keys", "age_years", `16.0`, false, true},
		{"birth year keys", "birth_year", `2010.0`, true, true},
		{"operations", "operations", `[{"payload":{"facts":{"age_years":16.0}}}]`, false, true},
		{"payload", "payload", `{"facts":{"age_years":16.0}}`, false, true},
		{"facts", "facts", `{"age_years":16.0}`, false, true},
		{"document", "document", `{"profile":{"birth_year":2010.0}}`, true, true},
		{"profile", "profile", `{"birth_year":2010.0}`, true, true},
		{"adult only", "age_years", `40`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
			p := goalProposal(round21FactTurn(t, h, "adult", goalTestFacts()))
			if p == nil {
				t.Fatal("missing adult energy proposal")
			}
			calls := 0
			tr := protocolTransportFunc(func(_ context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				var c ProtocolGoalsContext
				if err := json.Unmarshal(req.Context, &c); err != nil {
					t.Fatal(err)
				}
				if calls == 2 {
					if tc.minor {
						round33AssertNoEnergy(t, h)
					}
					return goalWire(t, turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{
						goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID}),
					}}), TransportUsage{}, nil
				}
				op := goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(40)}})
				if tc.document {
					op = goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","profile":{"birth_year":1980}}`)})
				}
				raw := string(goalWire(t, turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{op}}))
				key := `"` + tc.key + `":`
				raw = strings.Replace(raw, key, key+tc.first+","+key, 1)
				if _, err := turnproto.DecodeGoals([]byte(raw)); err == nil || !strings.Contains(err.Error(), "duplicate") {
					t.Fatalf("first answer must fail for duplicate keys: %v", err)
				}
				return json.RawMessage(raw), TransportUsage{}, nil
			})
			out := goalRun(t, h, "duplicate", "Actually, I am 16.", tr)
			if calls != 2 {
				t.Fatalf("model calls=%d, want repair", calls)
			}
			if tc.minor {
				if goalReply(out) != goalMinorReply || goalProposal(out) != nil {
					t.Fatalf("unsafe repair response: %s", out.LogJSON)
				}
				h.restart()
				round33AssertNoEnergy(t, h)
			} else {
				if goalReply(out) != "Goals saved." || round21Safety(t, h).Ineligible {
					t.Fatalf("adult evidence changed safety: %s", out.LogJSON)
				}
			}
		})
	}
}

func TestGoalsRound35FailedPutThenEnergy(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		minor      bool
	}{
		{"birth year keys", `{"goals":{"schema":"fuel.goals/1","profile":{"birth_year":2010.0,"birth_year":1980}},"base_revision":null}`, true},
		{"profile", `{"goals":{"schema":"fuel.goals/1","profile":{"birth_year":2010.0},"profile":{"birth_year":1980}},"base_revision":null}`, true},
		{"goals envelope", `{"goals":{"schema":"fuel.goals/1","profile":{"birth_year":2010.0}},"goals":{"schema":"invalid"},"base_revision":null}`, true},
		{"outside goals", `{"goals":{"schema":"fuel.goals/1"},"base_revision":null,"unknown":{"age_years":16}}`, true},
		{"adult only", `{"goals":{"schema":"fuel.goals/1","profile":{"birth_year":1980,"birth_year":1980}},"base_revision":null}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
			if p := goalProposal(goalRun(t, h, "pending", round31Energy, telegramSaveTransport{})); p == nil {
				t.Fatal("missing pending energy proposal")
			}
			c7Request(t, h, "PUT", "/fuel/goals", tc.body, 422)
			if got := round21Safety(t, h).Ineligible; got != tc.minor {
				t.Fatalf("minor=%t, want=%t", got, tc.minor)
			}
			status := 200
			if tc.minor {
				status = 422
				round33AssertNoEnergy(t, h)
			}
			h.restart()
			c7PutGoals(t, h, round31Energy, nil, status)
			if tc.minor {
				round33AssertNoEnergy(t, h)
			}
		})
	}
}

func TestGoalsRound35PasteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		minor     bool
	}{
		{"duplicate", `{"schema":"fuel.goals/1","profile":{"birth_year":2010.0,"birth_year":1980}}`, true},
		{"deep", strings.Repeat(`{"document":`, 80) + `{"age_years":16}` + strings.Repeat(`}`, 80), true},
		{"16000 character paste", `{"notes":"` + strings.Repeat("x", 16000-len(`{"notes":"","profile":{"birth_year":2010}}`)) + `","profile":{"birth_year":2010}}`, true},
		{"truncated", `{"age_years":16,"document":`, false},
		{"string", `{"notes":"\"age_years\":16"}`, false},
		{"adult only", `{"age_years":40}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			calls := 0
			goalRun(t, h, "paste", tc.raw, goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
				calls++
				if got := round21Safety(t, h).Ineligible; got != tc.minor {
					t.Fatalf("before model: minor=%t, want=%t", got, tc.minor)
				}
				if !tc.minor {
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk("aim")}}
				}
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{}, Reply: "Please clarify."}
			}))
			if calls != 1 || round21Safety(t, h).Ineligible != tc.minor {
				t.Fatalf("calls=%d safety=%+v", calls, round21Safety(t, h))
			}
		})
	}
}
