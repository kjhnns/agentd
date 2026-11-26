package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func round34Undo(ProtocolContext) []turnproto.Operation {
	return []turnproto.Operation{{OpID: "u", Kind: turnproto.UndoLastKind}}
}

func TestRound34PinnedUndo(t *testing.T) {
	for _, name := range []string{"explicit revert during model", "button after chat", "button during model", "chat during model", "empty before model"} {
		t.Run(name, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			ctx := context.Background()
			var seeds []ProtocolResult
			if name == "button after chat" {
				n := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					food := executorFood("skyr")
					food.PortionG = gp(125.0)
					return []turnproto.Operation{executorAdd(c, food, "a")}
				}, &n)
				seeds = []ProtocolResult{executorRun(t, e, executorRequest(h, "seed-A", "125 g skyr"))}
			} else if name != "empty before model" {
				seeds = round30Seed(t, h, e)
			}
			button := func() {
				key := recentKey("food", "skyr", gp(125.0), nil)
				c7Request(t, h, "POST", "/fuel/buttons/"+key+"/log", `{"client_id":"button-B"}`, 200)
			}
			if name == "button after chat" {
				button()
			}
			var wantRows []Value
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				switch name {
				case "explicit revert during model":
					if _, err := e.revert(ctx, seeds[1].TurnID, "explicit-B"); err != nil {
						t.Fatal(err)
					}
				case "button during model":
					button()
				case "chat during model", "empty before model":
					other := *e
					n := 0
					other.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
						return []turnproto.Operation{executorAdd(c, executorFood("pear"), "a")}
					}, &n)
					executorRun(t, &other, executorRequest(h, "new-chat", "a pear"))
				}
				var err error
				wantRows, err = e.protocolRows(ctx, h.svc.today())
				if err != nil {
					t.Fatal(err)
				}
				return round34Undo(c)
			}, &calls)
			req := executorRequest(h, "implicit", "undo that")
			result := executorRun(t, e, req)
			want := "The last change was already undone or changed meanwhile."
			if name == "button after chat" {
				want = "The last change cannot be undone by a chat message."
			}
			if name == "empty before model" {
				want = "There is no recent change to undo."
			}
			if result.Receipt.FixedReply != want || result.Receipt.RevertedTurnID != "" {
				t.Fatalf("reply=%q reverted=%q", result.Receipt.FixedReply, result.Receipt.RevertedTurnID)
			}
			got, err := e.protocolRows(ctx, h.svc.today())
			if err != nil || protocolHash(got) != protocolHash(wantRows) {
				t.Fatalf("undo changed food: %v", err)
			}
			if name == "explicit revert during model" && (len(got) != 1 || got[0].Data["portion_g"] != float64(250)) {
				t.Fatal("undo removed A", got)
			}
			other := *e
			n := 0
			other.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("oats"), "a")}
			}, &n)
			executorRun(t, &other, executorRequest(h, "after-refusal", "some oats"))
			replayed := executorRun(t, e, req)
			if calls != 1 || !replayed.Replay || !bytes.Equal(result.ReceiptJSON, replayed.ReceiptJSON) {
				t.Fatal("retry selected again")
			}
		})
	}
}

func TestRound34UndoAge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		age, delay time.Duration
		allowed    bool
	}{
		{"within", 24*time.Hour - time.Nanosecond, 0, true},
		{"boundary", 24 * time.Hour, 0, true},
		{"old", 24*time.Hour + time.Nanosecond, 0, false},
		{"crosses during model", 24 * time.Hour, time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			seeds := round30Seed(t, h, e)
			h.clk.Add(tc.age - time.Minute)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				h.clk.Add(tc.delay)
				return round34Undo(c)
			}, &calls)
			req := executorRequest(h, "age-undo", "undo that")
			r := executorRun(t, e, req)
			if tc.allowed {
				if r.Receipt.RevertedTurnID != seeds[1].TurnID {
					t.Fatal("recent turn refused", r.Receipt.FixedReply)
				}
			} else if r.Receipt.FixedReply != "There is no recent change to undo." || r.Receipt.RevertedTurnID != "" {
				t.Fatal("old turn selected", r.Receipt)
			}
			replay := executorRun(t, e, req)
			if !replay.Replay || calls != 1 || !bytes.Equal(r.ReceiptJSON, replay.ReceiptJSON) {
				t.Fatal("age retry changed")
			}
		})
	}
}

func TestRound34CustomPair(t *testing.T) {
	for _, tc := range []struct{ before, after float64 }{
		{1, 1.000000000000004}, {1, math.Nextafter(1, 2)},
		{1e-100, math.Nextafter(1e-100, 1)}, {math.SmallestNonzeroFloat64, 2 * math.SmallestNonzeroFloat64},
		{math.MaxFloat64, math.Nextafter(math.MaxFloat64, 0)}, {0, math.SmallestNonzeroFloat64},
		{-1, math.Nextafter(-1, 0)}, {1, 1}, {0, 0},
	} {
		t.Run(strconv.FormatFloat(tc.before, 'g', -1, 64)+"/"+strconv.FormatFloat(tc.after, 'g', -1, 64), func(t *testing.T) {
			a, b := protocolCustomPair(tc.before, tc.after)
			if (a == b) != (tc.before == tc.after) {
				t.Fatalf("%g -> %g rendered %q -> %q", tc.before, tc.after, a, b)
			}
		})
	}
}

func TestRound34TelegramUndoParity(t *testing.T) {
	for _, name := range []string{"other chat", "button", "old", "empty", "reverted", "changed after pin", "old queued pin", "unavailable"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			tr := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood(c.Message.Text), "a")}
			}, &calls)
			f, b, api, send := round20Telegram(t, tr)
			if name != "empty" {
				send(tgJoe, 1, "A")
				send(tgJoe+1, 2, "B")
			}
			svc, release := f.service(t, f.a.ID)
			defer release()
			e := &ProtocolExecutor{Service: svc}
			ctx := context.Background()
			pinned, err := e.selectUndo(ctx)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "button":
				key := recentKey("food", "B", gp(100.0), nil)
				requireCode(t, f.do("POST", "/fuel/buttons/"+key+"/log", f.at, map[string]string{"client_id": "button-log"}), 200)
			case "old":
				now := svc.o.Now()
				svc.o.Now = func() time.Time { return now.Add(24*time.Hour + time.Nanosecond) }
			case "reverted", "changed after pin":
				requireCode(t, f.do("POST", "/fuel/turn/"+pinned.TurnID+"/revert", f.at, map[string]string{"client_id": "explicit"}), 200)
			case "unavailable":
				svc.local.export = true
			}
			before, err := e.protocolRows(ctx, "2026-10-01")
			if err != nil {
				t.Fatal(err)
			}
			selected, err := e.selectUndo(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if name == "changed after pin" || name == "old queued pin" {
				m := telegramMessage(tgJoe, 3, "/undo")
				telegramAccept(t, b, 3, m)
				job := telegramOnlyJob(t, b)
				raw, _ := json.Marshal(pinned)
				if name == "old queued pin" {
					raw = []byte(pinned.TurnID)
				}
				if _, err := b.db.Exec("UPDATE telegram_jobs SET action_target=? WHERE id=?", string(raw), job.id); err != nil {
					t.Fatal(err)
				}
				if !b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("pinned command failed")
				}
				selected.Refusal = protocolUndoConflict
			} else {
				send(tgJoe, 3, "/undo")
			}
			texts := api.sentTexts()
			last := texts[len(texts)-1]
			after, err := e.protocolRows(ctx, "2026-10-01")
			if err != nil {
				t.Fatal(err)
			}
			if name == "other chat" {
				if !strings.Contains(last, "Removed B") || len(after) != 1 || after[0].Data["item"] != "A" {
					t.Fatalf("wrong account-wide target: %s rows=%v", last, after)
				}
			} else if !strings.Contains(last, selected.Refusal) || protocolHash(before) != protocolHash(after) {
				t.Fatalf("reply=%q want=%q food changed=%v", last, selected.Refusal, protocolHash(before) != protocolHash(after))
			}
			if calls != 2 && name != "empty" || calls != 0 && name == "empty" {
				t.Fatal("command called model", calls)
			}
			// A duplicate Telegram client id cannot select another change.
			telegramAccept(t, b, 3, telegramMessage(tgJoe, 3, "/undo"))
			jobs, err := b.pending(ctx)
			if err != nil || len(jobs) != 0 {
				t.Fatal("command replay created work", jobs, err)
			}
		})
	}
}

func TestRound34PinnedTelegramHTTPReplay(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(strconv.FormatBool(newer), func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			round30Seed(t, h, e)
			pinned, err := e.selectUndo(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			request := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/fuel/turn/"+pinned.TurnID+"/revert", strings.NewReader(`{"client_id":"telegram-retry"}`))
				r.SetPathValue("turn_id", pinned.TurnID)
				r = r.WithContext(context.WithValue(r.Context(), protocolUndoKey{}, pinned))
				w := httptest.NewRecorder()
				h.svc.handleProtocolRevert(w, r)
				return w
			}
			first := request()
			requireCode(t, first, 200)
			if newer {
				c7Request(t, h, "POST", "/fuel/buttons/"+recentKey("food", "skyr", gp(250.0), nil)+"/log", `{"client_id":"later-button"}`, 200)
			}
			second := request()
			requireCode(t, second, 200)
			if first.Body.String() != second.Body.String() {
				t.Fatal("retry rechecked or changed the committed result")
			}
		})
	}
}

func TestRound34NewestFoodChange(t *testing.T) {
	for _, name := range []string{"chat add", "chat fix", "chat move", "chat remove", "chat relog", "button fix", "button move", "button remove", "button relog", "revert", "goals", "workout", "weight", "question", "plan"} {
		t.Run(name, func(t *testing.T) {
			h := round32New(t)
			seed := h.seed()
			wantID, wantReply := seed.EntryID, ""
			rows := h.day("2026-10-01").Items
			switch name {
			case "chat fix", "chat move", "chat remove":
				kind := turnproto.Kind(strings.TrimPrefix(name, "chat "))
				changed := h.chat(func(c ProtocolContext) []turnproto.Operation { return round32Targets(c, kind) })
				wantID = changed.EntryID
			case "chat relog":
				changed := h.chat(func(c ProtocolContext) []turnproto.Operation {
					for _, d := range c.Days.Items {
						for _, it := range d.Items {
							return []turnproto.Operation{{OpID: "r", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: it.ItemID, Version: it.Version}, Scale: 0.5, When: turnproto.When{Date: c.Turn.Date}}}}
						}
					}
					t.Fatal("missing relog source")
					return nil
				})
				wantID = changed.EntryID
			case "button fix", "button move", "button remove", "button relog":
				path := "/fuel/fix"
				body := map[string]any{"client_id": h.id(), "row_key": rows[0].RowKey, "portion_g": 80}
				switch name {
				case "button move":
					path, body = "/fuel/move", map[string]any{"client_id": h.id(), "item_id": rows[0].RowKey, "day": "yesterday"}
				case "button remove":
					path, body = "/fuel/undo", map[string]any{"client_id": h.id(), "row_key": rows[0].RowKey}
				case "button relog":
					path, body = "/fuel/relog", map[string]any{"client_id": h.id(), "key": rows[0].RecentKey, "scale": 0.5}
				}
				requireCode(t, h.f.do("POST", path, h.f.bt, body), 200)
				wantID, wantReply = "", protocolUndoUnsupported
			case "revert":
				h.revert(seed.EntryID)
				wantID, wantReply = "", protocolUndoConflict
			case "goals":
				requireCode(t, h.f.do("PUT", "/fuel/goals", h.f.bt, map[string]any{"base_revision": nil, "goals": map[string]any{"schema": "fuel.goals/1"}}), 200)
			case "workout":
				requireCode(t, h.f.do("POST", "/fuel/workouts", h.f.bt, map[string]any{"client_id": h.id(), "label": "Run", "kcal": 100, "minutes": 10}), 200)
			case "weight":
				requireCode(t, h.f.do("POST", "/fuel/weights", h.f.bt, map[string]any{"client_id": h.id(), "kg": 80}), 200)
			case "question":
				h.chat(func(ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "q", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
				})
			case "plan":
				h.chat(func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "p", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "later", Date: c.Turn.Date, Purpose: "meal", Items: []turnproto.Food{executorFood("apple")}}}}
				})
			}
			svc, release := h.f.service(t, h.f.b.ID)
			defer release()
			e := &ProtocolExecutor{Service: svc}
			ctx := context.Background()
			before, err := svc.local.db.LocalEvents(ctx, "journal")
			if err != nil {
				t.Fatal(err)
			}
			selection, err := e.selectUndo(ctx)
			if err != nil || selection.TurnID != wantID || selection.Refusal != wantReply {
				t.Fatalf("selection=%+v want=%s/%s error=%v", selection, wantID, wantReply, err)
			}
			after, err := svc.local.db.LocalEvents(ctx, "journal")
			if err != nil || protocolHash(before) != protocolHash(after) {
				t.Fatal("selection wrote journal", err)
			}
			out := h.chat(round34Undo)
			turn, err := svc.local.db.GetTurn(ctx, out.EntryID)
			if err != nil {
				t.Fatal(err)
			}
			var receipt ProtocolReceipt
			if err := json.Unmarshal(turn.Receipt.Outcome, &receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.RevertedTurnID != wantID || wantReply != "" && receipt.FixedReply != wantReply {
				t.Fatalf("reverted=%s reply=%q", receipt.RevertedTurnID, receipt.FixedReply)
			}
		})
	}
}

func TestRound34UndoIgnoresReplyPublication(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(strconv.FormatBool(during), func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			ctx := context.Background()
			seeds := round30Seed(t, h, e)
			reverted, err := e.revert(ctx, seeds[1].TurnID, "revert-B")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("pear"), "a")}
			}, &calls)
			latest := executorRun(t, e, executorRequest(h, "food-C", "a pear"))
			publish := func() {
				for _, result := range []ProtocolResult{seeds[0], reverted} {
					if _, err := e.protocolTurnResponse(ctx, result); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !during {
				publish()
			}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if during {
					publish()
				}
				return round34Undo(c)
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "undo-C", "undo that"))
			if result.Receipt.RevertedTurnID != latest.TurnID {
				t.Fatalf("publication displaced food C: %q", result.Receipt.FixedReply)
			}
		})
	}
}
