package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func round23Setup(t *testing.T, storedZone, offset string, at time.Time) *harness {
	t.Helper()
	h := newConsumerHarness(t)
	h.clk.Set(at)
	round21Meta(t, h, goalSafetyKey, protocolGoalSafety{Facts: round21Facts("moderate"), StatedDates: map[string]string{"weight_kg": "2026-11-23"}})
	if storedZone != "" {
		c7PutGoals(t, h, fmt.Sprintf(`{"schema":"fuel.goals/1","tz":%q}`, storedZone), nil, 200)
	}
	if err := h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", offset); err != nil {
		t.Fatal(err)
	}
	round22Log(t, h, "current-weight", round22Weight{date: "2026-11-25", kg: 100})
	return h
}

func round23Execute(t *testing.T, h *harness, id, message, tz string, tr Transport) ProtocolResult {
	t.Helper()
	e, err := protocolTurnExecutor(h.svc)
	if err != nil {
		t.Fatal(err)
	}
	e.Transport = tr
	req := executorRequest(h, id, message)
	req.Context.Turn.Mode, req.Context.Turn.TZ = "goals", tz
	// A client's effective and received instants cannot move the decision date.
	req.Context.Turn.EffectiveAt = req.Context.Turn.EffectiveAt.Add(-24 * time.Hour)
	req.Context.Turn.ReceivedAt = req.Context.Turn.ReceivedAt.Add(-24 * time.Hour)
	result, err := e.Execute(context.Background(), req)
	if err != nil || result.State != sqlstore.TurnCommitted {
		t.Fatalf("execute: %+v %v", result, err)
	}
	return result
}

func round23Poll(t *testing.T, h *harness, id string) ProtocolTurnResponse {
	t.Helper()
	out, err := PollProtocolTurn(context.Background(), h.svc, id)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The review's save sequence must survive publication and replay.
func TestProtocolRound23ReviewReplay(t *testing.T) {
	for _, route := range []string{"accept", "telegram", "PUT"} {
		t.Run(route, func(t *testing.T) {
			at := time.Date(2026, 11, 25, 1, 30, 0, 0, time.UTC)
			h := round23Setup(t, "America/New_York", "0", at)
			raw := `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]}`
			proposed := round23Execute(t, h, "paste", raw, "America/New_York", telegramSaveTransport{})
			first := round23Poll(t, h, proposed.TurnID)
			p := goalProposal(first)
			if p == nil {
				t.Fatalf("paste refused: %s", goalReply(first))
			}
			if replay := round23Poll(t, h, proposed.TurnID); !bytes.Equal(first.LogJSON, replay.LogJSON) {
				t.Fatal("proposal replay changed")
			}
			if route == "PUT" {
				c7PutGoals(t, h, raw, p.BaseRevision, 200)
				return
			}
			var tr Transport = telegramSaveTransport{}
			if route == "accept" {
				tr = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
				})
			}
			result := round23Execute(t, h, "save", "/save", "America/New_York", tr)
			if result.Receipt.Goals.Save == nil || result.Receipt.Goals.DecisionDate != "2026-11-24" {
				t.Fatalf("receipt: %+v", result.Receipt.Goals)
			}
			// Recovery happens after midnight and after the stored offset changes.
			h.clk.Add(24 * time.Hour)
			if err := h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "50400"); err != nil {
				t.Fatal(err)
			}
			h.restart()
			saved := round23Poll(t, h, result.TurnID)
			if goalReply(saved) != "Goals saved." {
				t.Fatal(goalReply(saved))
			}
			stored, err := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
			if err != nil || stored != raw {
				t.Fatalf("stored=%s err=%v", stored, err)
			}
			h.restart()
			if replay := round23Poll(t, h, result.TurnID); !bytes.Equal(saved.LogJSON, replay.LogJSON) {
				t.Fatal("save replay changed")
			}
		})
	}
}

func TestProtocolRound23CalendarCallers(t *testing.T) {
	for _, calendar := range []struct{ name, candidate, stored, offset, zone string }{
		{"candidate zone", "America/New_York", "Asia/Tokyo", "50400", "America/New_York"},
		{"stored zone", "", "America/New_York", "0", "America/New_York"},
		{"stored offset", "", "", "-18000", "Etc/GMT+5"},
		{"UTC", "", "", "", "UTC"},
	} {
		loc, err := time.LoadLocation(calendar.zone)
		if err != nil {
			t.Fatal(err)
		}
		for _, minute := range []int{-1, 1} {
			for _, route := range []string{"chat", "paste", "accept", "telegram", "PUT"} {
				for _, safe := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%d/%s/%t", calendar.name, minute, route, safe), func(t *testing.T) {
						at := time.Date(2026, 11, 25, 0, 0, 0, 0, loc).Add(time.Duration(minute) * time.Minute)
						h := round23Setup(t, calendar.stored, calendar.offset, at)
						date, floor := "2026-11-24", 2020.0
						if minute > 0 {
							date, floor = "2026-11-25", 2250
						}
						value := floor
						if !safe {
							value -= 10
						}
						doc := goals.Doc{Schema: goals.Schema, TZ: calendar.candidate, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: &value}}}}
						raw, err := json.Marshal(doc)
						if err != nil {
							t.Fatal(err)
						}
						input, err := h.svc.protocolGoalInput(context.Background(), doc, at)
						if err != nil || input.Date != date {
							t.Fatalf("input=%+v err=%v want=%s", input, err, date)
						}
						_, revision, err := h.svc.consumerGoals(context.Background())
						if err != nil {
							t.Fatal(err)
						}
						var base *string
						if revision != "" {
							base = &revision
						}
						if route == "PUT" {
							code := 422
							if safe {
								code = 200
							}
							c7PutGoals(t, h, string(raw), base, code)
							return
						}
						proposal := ProtocolGoalsProposal{ID: "gp_midnight", Type: "goals_proposal", Document: raw, BaseRevision: base, CreatedAt: at}
						if route == "accept" || route == "telegram" {
							round21Meta(t, h, goalProposalKey, proposal)
						}
						var tr Transport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
							// The accepted date remains fixed while a provider crosses midnight.
							h.clk.Add(2 * time.Minute)
							op := goalOp("propose_goals", turnproto.GoalsPayload{Document: raw, BaseRevision: base})
							if route == "accept" {
								op = goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: proposal.ID})
							}
							return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{op}}
						})
						message := "set my goals"
						if route == "paste" {
							message = string(raw)
						}
						if route == "telegram" {
							message, tr = "/save", telegramSaveTransport{}
						}
						// The interview zone is deliberately different from the candidate calendar.
						result := round23Execute(t, h, "decision", message, "Asia/Tokyo", tr)
						r := result.Receipt.Goals
						allowed := r.Proposal != nil || r.Save != nil
						adjusted := !safe && (route == "chat" || route == "paste")
						if allowed != (safe || adjusted) {
							t.Fatalf("allowed=%t want=%t reply=%s", allowed, safe || adjusted, r.Reply)
						}
						if adjusted {
							round26CheckAdjustedProposal(t, r.Proposal, value+10)
						}
						if allowed && r.DecisionDate != date {
							t.Fatalf("receipt date=%s want=%s", r.DecisionDate, date)
						}
						h.clk.Add(24 * time.Hour)
						out := round23Poll(t, h, result.TurnID)
						if safe && (route == "accept" || route == "telegram") && goalReply(out) != "Goals saved." {
							t.Fatal(goalReply(out))
						}
						if replay := round23Poll(t, h, result.TurnID); !bytes.Equal(out.LogJSON, replay.LogJSON) {
							t.Fatal("replay changed")
						}
					})
				}
			}
		}
	}
}

func TestProtocolRound23LegacyIsolation(t *testing.T) {
	for _, path := range []string{"/fuel/snapshot", "/fuel/week", "/fuel/day?date=2026-10-01"} {
		t.Run(path, func(t *testing.T) {
			h := newLocalHarness(t)
			localCheck(t, h.logText("legacy-food", "skyr and walnuts"))
			before := c7Request(t, h, "GET", path, "", 200).Body.Bytes()
			for _, key := range []string{consumerGoalsKey, goalSafetyKey, goalDraftKey, "protocol.utc_offset"} {
				// Invalid consumer metadata must never reach a legacy reader.
				if err := h.svc.local.db.SetLocalMeta(context.Background(), key, "invalid consumer metadata"); err != nil {
					t.Fatal(err)
				}
			}
			after := c7Request(t, h, "GET", path, "", 200).Body.Bytes()
			if !bytes.Equal(before, after) {
				t.Fatalf("legacy response changed\nbefore=%s\nafter=%s", before, after)
			}
		})
	}
}

type round23Metadata map[string]string

func (m round23Metadata) LocalMeta(_ context.Context, key string) (string, error) { return m[key], nil }

func TestProtocolRound23DecisionDateValidation(t *testing.T) {
	for _, tc := range []struct {
		name, candidate, stored, offset string
		bad                             bool
	}{
		{"invalid candidate", "Not/AZone", "", "", true},
		{"invalid stored document", "", "broken", "", true},
		{"invalid stored zone", "", `{"schema":"fuel.goals/1","tz":"Not/AZone"}`, "", true},
		{"invalid offset", "", "", "no", true},
		{"offset too low", "", "", "-43201", true},
		{"offset too high", "", "", "50401", true},
		{"candidate overrides broken fallback", "UTC", "broken", "no", false},
		{"stored zone overrides broken offset", "", `{"schema":"fuel.goals/1","tz":"UTC"}`, "no", false},
		{"empty stored document falls back", "", `{"schema":"fuel.goals/1"}`, "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2026, 11, 25, 1, 30, 0, 0, time.UTC)
			db := round23Metadata{consumerGoalsKey: tc.stored, "protocol.utc_offset": tc.offset}
			date, err := protocolGoalDecisionDate(context.Background(), db, goals.Doc{TZ: tc.candidate}, at)
			if (err != nil) != tc.bad || !tc.bad && date != "2026-11-25" {
				t.Fatalf("date=%s err=%v", date, err)
			}
		})
	}
}

func TestProtocolRound23ReceiptDateCompatibility(t *testing.T) {
	for _, date := range []string{"", "2026-11-24", "2026-11-99"} {
		t.Run("date="+date, func(t *testing.T) {
			at := time.Date(2026, 11, 25, 1, 30, 0, 0, time.UTC)
			h := round23Setup(t, "America/New_York", "0", at)
			ctx := context.Background()
			old, err := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			if err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]}`)
			r := ProtocolGoalsReceipt{DecisionDate: date, GoalsBefore: old, Save: &ProtocolGoalsProposal{Document: raw, BaseRevision: consumerRevision(old)}}
			h.clk.Add(24 * time.Hour)
			e := ProtocolExecutor{Service: h.svc}
			err = e.applyGoalsReceipt(ctx, sqlstore.Turn{ID: "old-receipt", AcceptedAt: at}, r)
			if (err != nil) != (date != "2026-11-24") {
				t.Fatalf("publication error=%v", err)
			}
			stored, readErr := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			if readErr != nil {
				t.Fatal(readErr)
			}
			want := string(raw)
			if err != nil {
				want = old
			}
			if stored != want {
				t.Fatalf("stored=%s want=%s", stored, want)
			}
		})
	}
}

func TestProtocolRound23PutRequestInstant(t *testing.T) {
	for _, zone := range []string{"America/New_York", "UTC"} {
		t.Run(zone, func(t *testing.T) {
			loc, err := time.LoadLocation(zone)
			if err != nil {
				t.Fatal(err)
			}
			at := time.Date(2026, 11, 24, 23, 59, 0, 0, loc)
			h := round23Setup(t, zone, "0", at)
			_, revision, err := h.svc.consumerGoals(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			h.svc.o.Now = func() time.Time {
				calls++
				if calls == 1 {
					return at
				}
				return at.Add(24 * time.Hour)
			}
			body := []byte(fmt.Sprintf(`{"goals":{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]},"base_revision":%q}`, revision))
			req := httptest.NewRequest("PUT", "/fuel/goals", nil)
			if _, err := h.svc.consumerPutGoals(req, h.svc.local.db, body, h.svc.o.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProtocolRound23TemplateAcceptedInstant(t *testing.T) {
	for _, zone := range []string{"America/New_York", "UTC-05:00"} {
		t.Run(zone, func(t *testing.T) {
			at := time.Date(2026, 11, 25, 4, 59, 0, 0, time.UTC)
			h := round23Setup(t, "", "-18000", at)
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				if c.Basis.BMRKcal != 1730 {
					t.Fatalf("basis=%+v", c.Basis)
				}
				h.clk.Add(2 * time.Minute)
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Aim: gp("health")}})}}
			})
			result := round23Execute(t, h, "template", "change aim", zone, tr)
			r := result.Receipt.Goals
			if r.Proposal == nil || r.DecisionDate != "2026-11-24" {
				t.Fatalf("receipt=%+v", r)
			}
			doc, err := goals.Decode(r.Proposal.Document)
			if err != nil {
				t.Fatal(err)
			}
			if doc.Energy == nil || *doc.Energy.BaselineKcal != 2680 {
				t.Fatalf("template=%+v", doc)
			}
		})
	}
}
