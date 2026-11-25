package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolRound24RoutedPutArrival(t *testing.T) {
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
			lock, _ := h.svc.itemLocks.LoadOrStore("consumer:routes", &sync.Mutex{})
			mu := lock.(*sync.Mutex)
			mu.Lock()
			var release sync.Once
			defer release.Do(mu.Unlock)
			arrived := make(chan struct{})
			var once sync.Once
			h.svc.o.Now = func() time.Time {
				now := h.clk.Now()
				once.Do(func() { close(arrived) })
				return now
			}
			body := fmt.Sprintf(`{"goals":{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]},"base_revision":%q}`, revision)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- h.do("PUT", "/fuel/goals", strings.NewReader(body), "application/json") }()
			select {
			case <-arrived:
			case <-time.After(time.Second):
				t.Fatal("PUT did not arrive")
			}
			h.clk.Add(2 * time.Minute)
			release.Do(mu.Unlock)
			select {
			case response := <-done:
				if response.Code != 200 {
					t.Fatalf("PUT used the date after waiting: %d %s", response.Code, response.Body)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("PUT did not finish")
			}
		})
	}
}

func TestProtocolRound24UndatedReceiptRefused(t *testing.T) {
	for _, sameBytes := range []bool{false, true} {
		t.Run(fmt.Sprint("already stored=", sameBytes), func(t *testing.T) {
			ctx := context.Background()
			at := time.Date(2026, 11, 25, 1, 30, 0, 0, time.UTC)
			h := round23Setup(t, "", "-18000", at)
			raw := json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]}`)
			if sameBytes {
				c7PutGoals(t, h, string(raw), nil, 200)
			}
			old, err := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			if err != nil {
				t.Fatal(err)
			}
			r := ProtocolGoalsReceipt{GoalsBefore: old, Reply: "Goals saved.", Save: &ProtocolGoalsProposal{Document: raw, BaseRevision: consumerRevision(old)}}
			e, err := protocolTurnExecutor(h.svc)
			if err != nil {
				t.Fatal(err)
			}
			req := executorRequest(h, "undated", "/save")
			req.Context.Turn.Mode = "goals"
			req.Context.Turn.TurnID = "tu_undated"
			req.Context.Turn.Date = "2026-11-24"
			metadata, _ := json.Marshal(struct {
				Turn ProtocolTurn `json:"turn"`
			}{req.Context.Turn})
			turn, _, err := e.Store.AdmitTurn(ctx, sqlstore.TurnAdmission{ID: req.Context.Turn.TurnID, ClientID: req.ClientID, RequestHash: protocolRequestHash(req), Backend: req.Context.Turn.Provider, Profile: turnproto.GoalsProfile, At: at, Metadata: metadata})
			if err != nil {
				t.Fatal(err)
			}
			outcome, _ := json.Marshal(ProtocolReceipt{Schema: "fuel.turn.receipt/1", TurnID: turn.ID, Turn: req.Context.Turn, Goals: &r})
			if _, err := e.Store.CommitTurn(ctx, turn.ID, sqlstore.TurnCommit{At: at, Outcome: outcome}); err != nil {
				t.Fatal(err)
			}
			if err := h.svc.local.db.SetLocalMeta(ctx, "protocol.utc_offset", "50400"); err != nil {
				t.Fatal(err)
			}
			if err := e.applyGoalsReceipt(ctx, turn, r); !errors.Is(err, errGoalReceiptDate) {
				t.Fatalf("missing explicit internal error: %v", err)
			}
			h.restart()
			h.svc.Stop()
			out := round23Poll(t, h, turn.ID)
			if out.State != sqlstore.TurnFailed || out.Log.Status != StatusFailed || goalReply(out) != "Goals were not saved. Please send the request again." {
				t.Fatalf("unsafe reply: %+v", out)
			}
			stored, err := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			if err != nil || stored != old {
				t.Fatalf("document changed: %s %v", stored, err)
			}
			marker, err := h.svc.local.db.LocalMeta(ctx, "consumer.goal_applied/"+turn.ID)
			if err != nil || marker != "" {
				t.Fatalf("receipt applied: %q %v", marker, err)
			}
			h.restart()
			h.svc.Stop()
			replay := round23Poll(t, h, turn.ID)
			if replay.State != sqlstore.TurnFailed || !bytes.Equal(out.LogJSON, replay.LogJSON) {
				t.Fatal("failed reply changed after restart")
			}
		})
	}
}

func TestProtocolRound24PendingCalendarBasis(t *testing.T) {
	for _, tc := range []struct {
		zone, date string
		bmr, tdee  float64
	}{
		{"Asia/Tokyo", "2026-11-25", 1930, 2991.5},
		{"America/New_York", "2026-11-24", 1730, 2681.5},
		{"", "2026-11-24", 1730, 2681.5},
	} {
		for _, safe := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.zone, "/safe=", safe), func(t *testing.T) {
				at := time.Date(2026, 11, 25, 1, 30, 0, 0, time.UTC)
				h := round23Setup(t, "America/New_York", "0", at)
				_, revision, err := h.svc.consumerGoals(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				basis := goals.GoalBasis{Complete: true, BMRKcal: tc.bmr, TDEEKcal: tc.tdee}
				value := goals.EnergyFloor(basis)
				if !safe {
					value--
				}
				doc := goals.Doc{Schema: goals.Schema, TZ: tc.zone, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: &value}}}}
				raw, _ := json.Marshal(doc)
				proposal := ProtocolGoalsProposal{ID: "gp_tokyo", Type: "goals_proposal", Document: raw, BaseRevision: &revision, CreatedAt: at}
				round21Meta(t, h, goalProposalKey, proposal)
				before := round21Safety(t, h)
				tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					if c.Basis.BMRKcal != tc.bmr || c.Basis.TDEEKcal != tc.tdee {
						t.Fatalf("basis=%+v want BMR=%g TDEE=%g", c.Basis, tc.bmr, tc.tdee)
					}
					if c.Template == nil || c.Template.TZ != tc.zone {
						t.Fatalf("template uses another calendar: %+v", c.Template)
					}
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: proposal.ID})}}
				})
				result := round23Execute(t, h, "pending-calendar", "save", "America/New_York", tr)
				r := result.Receipt.Goals
				if (r.Save != nil) != safe || safe && r.DecisionDate != tc.date {
					t.Fatalf("guard disagrees with basis: %+v", r)
				}
				if !safe && !strings.Contains(r.Reply, fmt.Sprint(goals.EnergyFloor(basis))) {
					t.Fatalf("wrong guard floor: %s", r.Reply)
				}
				if after := round21Safety(t, h); before.StatedDates["weight_kg"] != after.StatedDates["weight_kg"] {
					t.Fatal("decision calendar changed statement date")
				}
			})
		}
	}
}

func TestProtocolRound24DelayedSaveRestart(t *testing.T) {
	for _, telegram := range []bool{false, true} {
		t.Run(fmt.Sprint("telegram=", telegram), func(t *testing.T) {
			at := time.Date(2026, 11, 25, 4, 59, 0, 0, time.UTC)
			h := round23Setup(t, "America/New_York", "-18000", at)
			_, revision, err := h.svc.consumerGoals(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]}`)
			proposal := ProtocolGoalsProposal{ID: "gp_delay", Type: "goals_proposal", Document: raw, BaseRevision: &revision, CreatedAt: at}
			round21Meta(t, h, goalProposalKey, proposal)
			var tr Transport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				h.clk.Add(2 * time.Minute)
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: proposal.ID})}}
			})
			if telegram {
				tr = protocolTransportFunc(func(ctx context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
					h.clk.Add(2 * time.Minute)
					return (telegramSaveTransport{}).Call(ctx, req)
				})
			}
			result := round23Execute(t, h, "delayed-save", "/save", "America/New_York", tr)
			if result.Receipt.Goals.Save == nil || result.Receipt.Goals.DecisionDate != "2026-11-24" {
				t.Fatalf("late answer changed date: %+v", result.Receipt.Goals)
			}
			h.restart()
			h.svc.Stop()
			out := round23Poll(t, h, result.TurnID)
			if goalReply(out) != "Goals saved." {
				t.Fatal(goalReply(out))
			}
			stored, err := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
			if err != nil || stored != string(raw) {
				t.Fatalf("publication: %s %v", stored, err)
			}
		})
	}
}

func TestProtocolRound24PutRacesSave(t *testing.T) {
	for _, phase := range []string{"model pending", "receipt committed", "identical bytes", "chat published"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			at := time.Date(2026, 11, 25, 1, 30, 0, 0, time.UTC)
			h := round23Setup(t, "America/New_York", "0", at)
			_, revision, err := h.svc.consumerGoals(ctx)
			if err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]}`)
			proposal := ProtocolGoalsProposal{ID: "gp_race", Type: "goals_proposal", Document: raw, BaseRevision: &revision, CreatedAt: at}
			round21Meta(t, h, goalProposalKey, proposal)
			winner := `{"schema":"fuel.goals/1","notes":"PUT won"}`
			if phase == "identical bytes" {
				winner = string(raw)
			}
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				if phase == "model pending" {
					c7PutGoals(t, h, winner, &revision, 200)
				}
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: proposal.ID})}}
			})
			e, err := protocolTurnExecutor(h.svc)
			if err != nil {
				t.Fatal(err)
			}
			e.Transport = tr
			req := executorRequest(h, "race-save", "save")
			req.Context.Turn.Mode = "goals"
			result, err := e.Execute(ctx, req)
			if phase == "model pending" {
				var conflict *apiError
				if !errors.As(err, &conflict) || conflict.status != 409 || result.State != sqlstore.TurnFailed {
					t.Fatalf("race was not refused: %+v %v", result, err)
				}
			} else {
				if err != nil || result.State != sqlstore.TurnCommitted {
					t.Fatalf("save: %+v %v", result, err)
				}
				if phase == "chat published" {
					round23Poll(t, h, result.TurnID)
					c7PutGoals(t, h, winner, &revision, 409)
					winner = string(raw)
				} else {
					c7PutGoals(t, h, winner, &revision, 200)
					out, err := PollProtocolTurn(ctx, h.svc, result.TurnID)
					if phase == "identical bytes" {
						if err != nil || goalReply(out) != "Goals saved." {
							t.Fatalf("identical save: %s %v", goalReply(out), err)
						}
					} else {
						var conflict *apiError
						if !errors.As(err, &conflict) || conflict.status != 409 {
							t.Fatalf("publication overwrote PUT: %v", err)
						}
					}
				}
			}
			stored, err := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			if err != nil || stored != winner {
				t.Fatalf("winner lost: %s %v", stored, err)
			}
		})
	}
}

func TestProtocolRound24TelegramSaveCalendar(t *testing.T) {
	for _, afterMidnight := range []bool{false, true} {
		t.Run(fmt.Sprint("after midnight=", afterMidnight), func(t *testing.T) {
			ctx := context.Background()
			f, bot, api, _ := round20Telegram(t, protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				t.Fatal("/save called a model")
				return nil, TransportUsage{}, nil
			}))
			svc, release := f.service(t, f.a.ID)
			defer release()
			clk := &clock{t: time.Date(2026, 11, 25, 4, 59, 0, 0, time.UTC)}
			svc.o.Now, bot.bot.o.Now = clk.Now, clk.Now
			stored := `{"schema":"fuel.goals/1","tz":"America/New_York"}`
			raw := json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2020}}]}`)
			proposal := ProtocolGoalsProposal{ID: "gp_telegram", Type: "goals_proposal", Document: raw, BaseRevision: consumerRevision(stored), CreatedAt: clk.Now()}
			f.ownerWrite(t, svc, func() error {
				for key, value := range map[string]any{
					goalSafetyKey:   protocolGoalSafety{Facts: round21Facts("moderate"), StatedDates: map[string]string{"weight_kg": "2026-11-23"}},
					goalProposalKey: proposal,
				} {
					data, err := json.Marshal(value)
					if err != nil {
						return err
					}
					if err := svc.local.db.SetLocalMeta(ctx, key, string(data)); err != nil {
						return err
					}
				}
				return svc.local.db.SetLocalMeta(ctx, consumerGoalsKey, stored)
			})
			requireCode(t, f.do("POST", "/fuel/weights", f.at, map[string]any{"client_id": "telegram-weight", "date": "2026-11-25", "kg": 100}), 200)
			for i, command := range []string{"/goals", "/save"} {
				if command == "/save" && afterMidnight {
					clk.Add(2 * time.Minute)
				}
				id := int64(i + 1)
				message := telegramMessage(tgJoe, id, command)
				message.Date = clk.Now().Unix()
				telegramAccept(t, bot, id, message)
				if !bot.execute(ctx, telegramOnlyJob(t, bot)) {
					t.Fatalf("%s failed", command)
				}
			}
			texts := api.sentTexts()
			if len(texts) == 0 {
				t.Fatal("missing Telegram reply")
			}
			want, reply := string(raw), "Goals saved."
			if afterMidnight {
				want, reply = stored, "2250"
			}
			if !strings.Contains(texts[len(texts)-1], reply) {
				t.Fatalf("reply=%s want=%s", texts[len(texts)-1], reply)
			}
			got, err := svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			if err != nil || got != want {
				t.Fatalf("stored=%s want=%s err=%v", got, want, err)
			}
		})
	}
}
