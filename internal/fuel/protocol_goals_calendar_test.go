package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestGoalsAccountProposalCalendar(t *testing.T) {
	for _, storedZone := range []string{"", "Europe/Zurich"} {
		t.Run(storedZone, func(t *testing.T) {
			at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, true
				o.Now = func() time.Time { return at }
				o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
				o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorAdd(c, executorFood("Oats"), "a")}
				}, &calls)
			})
			requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": goals.Doc{Schema: goals.Schema, TZ: storedZone, EatingWindow: &goals.EatingWindow{Start: "08:00", End: "22:00"}, Targets: []goals.Target{{Metric: "protein_g", Kind: "floor", Period: "day", Value: goals.Value{Abs: gp(100.0)}}}}}), 200)
			requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "seed-calendar", "text": "Oats", "local_time": "2026-11-26T21:31:28-03:00"}), 200)
			buttons := decode[c7ButtonsResponse](t, f.do("GET", "/fuel/buttons", f.bt, nil))
			if len(buttons.Suggested) == 0 {
				t.Fatal("no button")
			}
			svc, release := f.service(t, f.b.ID)
			defer release()
			svc.o.ProtocolTransport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				// A second request changes the remembered offset while the model is running.
				requireCode(t, f.do("POST", "/fuel/buttons/"+buttons.Suggested[0].Key+"/log", f.bt, map[string]string{"client_id": "concurrent-button", "local_time": "2026-11-27T14:31:28+14:00"}), 200)
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Aim: gp("maintain"), Sex: gp("male"), AgeYears: gp(40), HeightCM: gp(180.0), WeightKG: gp(80.0), Activity: gp("moderate")}})}}
			})
			body := map[string]string{"client_id": "goal-calendar", "text": "I want to maintain. Male, 40, 180 cm, 80 kg, moderate activity.", "mode": "goals", "local_time": "2026-11-26T21:31:28-03:00"}
			w := f.do("POST", "/fuel/log", f.bt, body)
			requireCode(t, w, 200)
			out := decode[LogResponse](t, w)
			if out.Snapshot.Date != "2026-11-26" {
				t.Fatalf("snapshot: %+v", out.Snapshot)
			}
			foundPace := false
			for _, m := range out.Snapshot.Macros {
				if m.Key == "protein_g" {
					foundPace = m.PaceTargetNow != nil && *m.PaceTargetNow == 96.6
				}
			}
			if !foundPace {
				t.Fatalf("accepted calendar pace: %+v", out.Snapshot.Macros)
			}
			turn, err := svc.local.db.GetTurn(context.Background(), out.EntryID)
			if err != nil {
				t.Fatal(err)
			}
			result, err := protocolStoredResult(turn, false)
			if err != nil || result.Receipt == nil || result.Receipt.Goals == nil {
				t.Fatalf("receipt=%+v err=%v", result, err)
			}
			receipt := result.Receipt.Goals
			if receipt.DecisionDate != "2026-11-26" || receipt.Proposal == nil {
				t.Fatalf("goals=%+v", receipt)
			}
			var doc goals.Doc
			if err := json.Unmarshal(receipt.Proposal.Document, &doc); err != nil || doc.TZ != storedZone {
				t.Fatalf("document=%+v err=%v", doc, err)
			}
			loc, err := svc.protocolRequestLocation(context.Background(), "")
			if err != nil || loc.String() != "UTC+14:00" {
				t.Fatalf("remembered=%v err=%v", loc, err)
			}
			replay := f.do("POST", "/fuel/log", f.bt, body)
			requireCode(t, replay, 200)
			if !bytes.Equal(w.Body.Bytes(), replay.Body.Bytes()) {
				t.Fatal("calendar replay changed")
			}
		})
	}
}

func TestGoalsTimeoutAfterFacts(t *testing.T) {
	for _, kind := range []string{"empty", "facts", "repeated facts", "minor"} {
		t.Run(kind, func(t *testing.T) {
			h := newConsumerHarness(t)
			if kind == "repeated facts" {
				e, err := protocolTurnExecutor(h.svc)
				if err != nil {
					t.Fatal(err)
				}
				if err := e.rememberGoalSafety(context.Background(), goals.Facts{WeightKG: gp(80.0)}, "Europe/Zurich"); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			tr := protocolTransportFunc(func(ctx context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				if calls == 2 || kind == "empty" {
					return nil, TransportUsage{}, &CodexFailure{Class: "timeout", ExitCode: -1}
				}
				var c ProtocolGoalsContext
				if err := json.Unmarshal(r.Context, &c); err != nil {
					t.Fatal(err)
				}
				a := turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{WeightKG: gp(80.0)}})}}
				if kind == "minor" {
					// A valid raw minor record survives typed decoding failure and repair.
					return json.RawMessage(`{"context_id":"` + c.ContextID + `","age_years":16}`), TransportUsage{}, nil
				}
				// Missing the required next question triggers repair after facts are stored.
				return goalWire(t, a), TransportUsage{}, nil
			})
			run := func() ProtocolTurnResponse {
				t.Helper()
				req := executorRequest(h, "timeout-goals", "My details")
				req.Context.Turn.Mode = "goals"
				out, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: tr})
				if err != nil || out.Log.Status != StatusFailed {
					t.Fatalf("failure: %+v err=%v", out, err)
				}
				return out
			}
			out := run()
			want := protocolTimeoutSentence
			if kind != "empty" {
				want = protocolTimeoutSavedSentence
			}
			if goalReply(out) != want {
				t.Fatalf("reply=%q want=%q", goalReply(out), want)
			}
			saved := round21Safety(t, h)
			if kind == "minor" && !saved.Ineligible {
				t.Fatal("minor restriction lost")
			}
			if kind == "facts" && (saved.Facts.WeightKG == nil || *saved.Facts.WeightKG != 80) {
				t.Fatalf("facts=%+v", saved)
			}
			replay := run()
			if !bytes.Equal(out.LogJSON, replay.LogJSON) {
				t.Fatal("timeout replay changed")
			}
		})
	}
}
