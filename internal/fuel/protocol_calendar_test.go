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

func TestConsumerPhoneCalendar(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
	for _, tc := range []struct {
		name, local, saved, zone, want string
		account                        bool
	}{
		{"phone wins", "2026-11-26T21:31:28-03:00", "50400", "Europe/Zurich", "2026-11-26", true},
		{"remembered Telegram", "", "-10800", "Europe/Zurich", "2026-11-26", true},
		{"goals fallback", "", "", "Europe/Zurich", "2026-11-27", true},
		{"UTC fallback", "", "", "", "2026-11-27", true},
		{"legacy unchanged", "2026-11-26T21:31:28-03:00", "-10800", "Europe/Zurich", "2026-11-27", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			if tc.zone != "" {
				c7PutGoals(t, h, `{"schema":"fuel.goals/1","tz":"`+tc.zone+`","eating_window":{"start":"08:00","end":"22:00"}}`, nil, 200)
			}
			h.clk.Set(at)
			h.svc.o.PendingTelegram = &protocolPendingTelegramFake{turns: protocolCollection([]ProtocolTelegramTurn{})}
			if tc.account {
				h.svc.o.AccountID = "ac_calendar"
				defer func() { h.svc.o.AccountID = "" }()
			}
			if err := h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", tc.saved); err != nil {
				t.Fatal(err)
			}
			loc, err := h.svc.protocolRequestLocation(context.Background(), tc.local)
			if err != nil || accountDate(at, loc) != tc.want {
				t.Fatalf("location=%v err=%v", loc, err)
			}
			e, err := protocolTurnExecutor(h.svc)
			if err != nil {
				t.Fatal(err)
			}
			e.Guard = func(ctx context.Context, fn func() error) error {
				h.svc.accountWriteContext.Store(&accountWriteContext{ctx})
				defer h.svc.accountWriteContext.Store(nil)
				return fn()
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if c.Turn.Date != tc.want {
					t.Fatalf("context date=%s", c.Turn.Date)
				}
				return []turnproto.Operation{executorAdd(c, executorFood("Pizza"), "pizza")}
			}, &calls)
			req := executorRequest(h, "calendar", "Pizza")
			req.Context.Turn.ReceivedAt = at
			req.Context.Turn.EffectiveAt = at
			req.Context.Turn.TZ = loc.String()
			if tc.local != "" {
				parsed, _ := time.Parse(time.RFC3339, tc.local)
				_, offset := parsed.Zone()
				req.ClientOffset = &offset
			}
			out := executorRun(t, e, req)
			if len(out.Receipt.Changes) != 1 || out.Receipt.Changes[0].Date != tc.want {
				t.Fatalf("changes: %+v", out.Receipt.Changes)
			}
			remembered, err := h.svc.protocolRequestLocation(context.Background(), "")
			if err != nil || accountDate(at, remembered) != tc.want {
				t.Fatalf("remembered=%v err=%v", remembered, err)
			}
			date, err := h.svc.consumerToday(context.Background(), h.svc.local.db)
			if err != nil || date != tc.want {
				t.Fatalf("default date=%s err=%v", date, err)
			}
			in, err := h.svc.snapInputFor(tc.want)
			if err != nil {
				t.Fatal(err)
			}
			if in.today() != tc.want {
				t.Fatalf("snapshot today=%s", in.today())
			}
			if tc.zone != "" {
				_, minute, _ := in.goalsPace(tc.want)
				local := at.In(loc)
				want := float64(local.Hour()*60+local.Minute()) + float64(local.Second())/60
				if minute != want {
					t.Fatalf("pace minute=%v want=%v", minute, want)
				}
			}
			if tc.account {
				input, err := h.svc.protocolGoalInput(context.Background(), goals.Doc{TZ: "Europe/Zurich"}, at)
				if err != nil || input.Date != tc.want {
					t.Fatalf("goal input=%+v err=%v", input, err)
				}
			}
			doc, _, err := h.svc.consumerGoals(context.Background())
			if err != nil || tc.zone != "" && (doc == nil || doc.TZ != tc.zone) {
				t.Fatal("goals zone changed", err)
			}
		})
	}
}

func TestConsumerPhoneHTTPWeek(t *testing.T) {
	for _, atText := range []string{"2026-11-27T00:31:28Z", "2026-11-30T00:31:28Z"} {
		t.Run(atText, func(t *testing.T) {
			at, _ := time.Parse(time.RFC3339, atText)
			loc := protocolOffsetZone(-3 * 3600)
			want := accountDate(at, loc)
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, true
				o.Now = func() time.Time { return at }
				o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
				o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					if c.Turn.Date != want || c.Turn.TZ != "UTC-03:00" {
						t.Fatalf("turn: %+v", c.Turn)
					}
					name := "Pizza"
					if calls > 1 {
						name = "Sandwich"
					}
					return []turnproto.Operation{executorAdd(c, executorFood(name), "meal")}
				}, &calls)
			})
			requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": map[string]any{"schema": "fuel.goals/1", "tz": "Europe/Zurich", "targets": []any{map[string]any{"metric": "kcal", "kind": "cap", "period": "week", "value": map[string]any{"abs": 14000}}}}}), 200)
			for i := 0; i < 2; i++ {
				body := map[string]string{"client_id": fmt.Sprintf("calendar%d", i), "text": fmt.Sprintf("meal %d", i)}
				if i == 0 {
					body["local_time"] = at.In(loc).Format(time.RFC3339)
				}
				w := f.do("POST", "/fuel/log", f.bt, body)
				requireCode(t, w, 200)
				out := decode[LogResponse](t, w)
				if out.Snapshot.Date != want || len(out.Items) != 1 {
					t.Fatalf("log date=%s items=%d", out.Snapshot.Date, len(out.Items))
				}
			}
			w := f.do("GET", "/fuel/week", f.bt, nil)
			requireCode(t, w, 200)
			week := decode[WeekView](t, w)
			if week.Today != want || week.Week.From != mondayOf(want) {
				t.Fatalf("week=%+v", week)
			}
			found := false
			for _, budget := range week.Week.Budgets {
				if budget.Key != "kcal" {
					continue
				}
				found = true
				if budget.Consumed != 200 {
					t.Fatalf("week consumed=%v", budget.Consumed)
				}
				for _, day := range budget.Days {
					if day.Date == want && (day.Actual == nil || *day.Actual != 200) {
						t.Fatalf("day total=%+v", day)
					}
				}
			}
			if !found {
				t.Fatal("missing kcal week budget")
			}
			for _, route := range []string{"/fuel/weights", "/fuel/workouts"} {
				body := map[string]any{"client_id": "default-date", "kg": 80}
				if route == "/fuel/workouts" {
					body = map[string]any{"client_id": "default-date", "label": "Run", "kcal": 1, "minutes": 1}
				}
				w := f.do("POST", route, f.bt, body)
				requireCode(t, w, 200)
				if !strings.Contains(w.Body.String(), want) {
					t.Fatal(w.Body.String())
				}
			}
		})
	}
}

func TestConsumerPhoneOffsetChangesMoveUndo(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
	calls := 0
	f := newAccountFixture(t, func(o *Options) {
		o.Consumer, o.TurnProtocolEnabled = true, true
		o.Now = func() time.Time { return at }
		o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
		o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
			want := "2026-11-27"
			if calls == 1 {
				want = "2026-11-26"
			}
			if c.Turn.Date != want {
				t.Fatalf("call %d today=%s want=%s", calls, c.Turn.Date, want)
			}
			switch calls {
			case 1:
				return []turnproto.Operation{executorAdd(c, executorFood("Pizza"), "a")}
			case 2:
				return []turnproto.Operation{executorAdd(c, executorFood("Sandwich"), "a")}
			case 3, 5:
				return round34Undo(c)
			case 4:
				ref := executorTarget(t, c, "Pizza")
				return []turnproto.Operation{{OpID: "m", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{ref}, When: turnproto.When{Date: c.Turn.Date}}}}
			}
			t.Fatalf("unexpected call %d", calls)
			return nil
		}, &calls)
	})
	svc, release := f.service(t, f.b.ID)
	defer release()
	reader := ProtocolServiceReader{Service: svc}
	check := func(day string, kcal float64, ids ...string) {
		t.Helper()
		got, err := reader.ProtocolDay(context.Background(), day)
		if err != nil || got.Totals["kcal"] != kcal || len(got.Items) != len(ids) {
			t.Fatalf("%s: %+v err=%v", day, got, err)
		}
		for i, item := range got.Items {
			if item.ItemID != ids[i] || item.RecordDate != day {
				t.Fatalf("stored identity/date: %+v", item)
			}
		}
	}
	first := map[string]string{"client_id": "evening-first", "text": "Pizza", "local_time": "2026-11-26T21:31:28-03:00"}
	w := f.do("POST", "/fuel/log", f.bt, first)
	requireCode(t, w, 200)
	original := append([]byte(nil), w.Body.Bytes()...)
	pizza := decode[LogResponse](t, w).Items[0].ItemID
	check("2026-11-26", 100, pizza)
	at = at.Add(time.Minute)
	second := map[string]string{"client_id": "evening-second", "text": "Sandwich", "local_time": "2026-11-27T01:31:28+01:00"}
	w = f.do("POST", "/fuel/log", f.bt, second)
	requireCode(t, w, 200)
	sandwich := decode[LogResponse](t, w).Items[0].ItemID
	check("2026-11-27", 100, sandwich)
	replay := f.do("POST", "/fuel/log", f.bt, first)
	requireCode(t, replay, 200)
	if !bytes.Equal(original, replay.Body.Bytes()) || calls != 2 {
		t.Fatal("offset change altered replay")
	}
	at = at.Add(time.Minute)
	requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "evening-undo", "text": "undo that"}), 200)
	check("2026-11-27", 0)
	check("2026-11-26", 100, pizza)
	at = at.Add(time.Minute)
	w = f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "evening-move", "text": "Move Pizza to today"})
	requireCode(t, w, 200)
	pending := ""
	for _, block := range decode[LogResponse](t, w).Blocks {
		if block.Type == "confirm" {
			pending = block.PendingID
		}
	}
	if pending == "" {
		t.Fatalf("missing move confirmation: %s", w.Body)
	}
	at = at.Add(time.Minute)
	requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]any{"client_id": "evening-accept", "confirm": ProtocolConfirm{PendingID: pending, Accept: true}}), 200)
	moved, err := reader.ProtocolDay(context.Background(), "2026-11-27")
	if err != nil || len(moved.Items) != 1 || moved.Items[0].Name != "Pizza" {
		t.Fatalf("moved=%+v err=%v", moved, err)
	}
	if clock := moved.Items[0].EatenAt.In(protocolOffsetZone(3600)).Format("15:04"); clock != "01:31" {
		t.Fatalf("move changed the account wall clock: %s", clock)
	}
	check("2026-11-26", 0)
	check("2026-11-27", 100, moved.Items[0].ItemID)
	at = at.Add(time.Minute)
	requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "evening-undo-move", "text": "undo that"}), 200)
	check("2026-11-27", 0)
	check("2026-11-26", 100, pizza)
}

func TestConsumerPhoneOldCalendarReplay(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
	calls := 0
	f := newAccountFixture(t, func(o *Options) {
		o.Consumer, o.TurnProtocolEnabled = true, true
		o.Now = func() time.Time { return at }
		o.ProtocolProvider, o.ProtocolModel = "fake", "old-calendar"
		o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
			if c.Turn.Date != "2026-11-27" {
				t.Fatalf("old admission: %+v", c.Turn)
			}
			return []turnproto.Operation{executorAdd(c, executorFood("Old Pizza"), "a")}
		}, &calls)
	})
	requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": goals.Doc{Schema: goals.Schema, TZ: "Europe/Zurich"}}), 200)
	svc, release := f.service(t, f.b.ID)
	defer release()
	input := logInput{ClientID: "old-calendar", Text: "Old Pizza", LocalTime: "2026-11-26T21:31:28-03:00"}
	audit, _ := json.Marshal(map[string]string{"ingress_hash": input.hash()})
	var original ProtocolTurnResponse
	err := AccountOwnerCommit(context.Background(), f.h.lifecycle, f.b.ID, func(ctx context.Context) error {
		var err error
		original, err = RunProtocolTurn(ctx, svc, ProtocolTurnRequest{Transport: svc.o.ProtocolTransport, Request: ProtocolExecuteRequest{ClientID: input.ClientID, EffectiveAtExplicit: true, Metadata: audit, Context: ProtocolContextRequest{Turn: ProtocolTurn{StateRevision: "old-rule", TZ: "Europe/Zurich", ReceivedAt: at, EffectiveAt: at, Date: "2026-11-27", Provider: "fake", Model: "old-calendar", Mode: "auto", Via: "app"}, Message: ProtocolMessage{Text: input.Text}}}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.ownerWrite(t, svc, func() error { return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "-10800") })
	replay := f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": input.ClientID, "text": input.Text, "local_time": input.LocalTime})
	requireCode(t, replay, 200)
	if !bytes.Equal(bytes.TrimSpace(original.LogJSON), bytes.TrimSpace(replay.Body.Bytes())) || calls != 1 {
		t.Fatalf("old-rule replay changed: %s", replay.Body)
	}
	reader := ProtocolServiceReader{Service: svc}
	for date, count := range map[string]int{"2026-11-26": 0, "2026-11-27": 1} {
		day, err := reader.ProtocolDay(context.Background(), date)
		if err != nil || len(day.Items) != count {
			t.Fatalf("stored day: %+v err=%v", day, err)
		}
	}
}

func TestConsumerTelegramPhoneOffset(t *testing.T) {
	calls := 0
	f, bot, _, _ := round20Telegram(t, executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		if c.Turn.Date != "2026-11-26" || c.Turn.TZ != "UTC-03:00" {
			t.Fatalf("Telegram calendar=%+v", c.Turn)
		}
		return []turnproto.Operation{executorAdd(c, executorFood("Pizza"), "a")}
	}, &calls))
	svc, release := f.service(t, f.a.ID)
	defer release()
	at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
	svc.o.Now = func() time.Time { return at }
	bot.bot.o.Now = svc.o.Now
	f.ownerWrite(t, svc, func() error {
		if err := svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, `{"schema":"fuel.goals/1","tz":"Europe/Zurich"}`); err != nil {
			return err
		}
		return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "-10800")
	})
	message := telegramMessage(tgJoe, 1, "Pizza")
	message.Date = at.Unix()
	telegramAccept(t, bot, 1, message)
	if !bot.execute(context.Background(), telegramOnlyJob(t, bot)) {
		t.Fatal("Telegram execution failed")
	}
	reader := ProtocolServiceReader{Service: svc}
	day, err := reader.ProtocolDay(context.Background(), "2026-11-26")
	if err != nil || len(day.Items) != 1 || calls != 1 {
		t.Fatalf("day=%+v calls=%d err=%v", day, calls, err)
	}
	offset, err := svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
	if err != nil || offset != "-10800" {
		t.Fatalf("offset=%s err=%v", offset, err)
	}
}

func TestConsumerTelegramDelayedMessageCalendar(t *testing.T) {
	for _, tc := range []struct {
		name, saved, goals, zone string
		offset                   int
	}{
		{"remembered phone", "-10800", `{"schema":"fuel.goals/1","tz":"Europe/Zurich"}`, "UTC-03:00", -3 * 3600},
		{"never used app", "", "", "UTC", 0},
		{"goals fallback", "", `{"schema":"fuel.goals/1","tz":"Europe/Zurich"}`, "Europe/Zurich", 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc := time.FixedZone(tc.zone, tc.offset)
			sent := time.Date(2026, 11, 26, 23, 58, 37, 0, loc)
			processed := sent.Add(5 * time.Minute)
			calls := 0
			f, bot, _, _ := round20Telegram(t, executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if c.Turn.Date != "2026-11-26" || c.Turn.TZ != tc.zone || !c.Turn.EffectiveAt.Equal(sent) {
					t.Fatalf("Telegram turn=%+v, sent=%s", c.Turn, sent)
				}
				return []turnproto.Operation{executorAdd(c, executorFood("Pizza"), "a")}
			}, &calls))
			svc, release := f.service(t, f.a.ID)
			defer release()
			svc.o.Now = func() time.Time { return processed }
			bot.bot.o.Now = svc.o.Now
			f.ownerWrite(t, svc, func() error {
				if err := svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, tc.goals); err != nil {
					return err
				}
				return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", tc.saved)
			})
			message := telegramMessage(tgJoe, 1, "Pizza")
			message.Date = sent.Unix()
			telegramAccept(t, bot, 1, message)
			if !bot.execute(context.Background(), telegramOnlyJob(t, bot)) {
				t.Fatal("Telegram execution failed")
			}
			reader := ProtocolServiceReader{Service: svc}
			day, err := reader.ProtocolDay(context.Background(), "2026-11-26")
			if err != nil || len(day.Items) != 1 || calls != 1 {
				t.Fatalf("day=%+v calls=%d err=%v", day, calls, err)
			}
			item := day.Items[0]
			if item.RecordDate != "2026-11-26" || !item.EatenAt.Equal(sent) || item.EatenAt.In(loc).Format("15:04") != "23:58" {
				t.Fatalf("stored item=%+v sent=%s", item, sent)
			}
			svc.o.Now = func() time.Time { return sent }
			app := f.do("GET", "/fuel/day", f.at, nil)
			requireCode(t, app, 200)
			view := decode[round32Day](t, app)
			if view.Snapshot.Date != item.RecordDate || len(view.Items) != 1 || (view.Items[0].ItemID == nil || *view.Items[0].ItemID != item.ItemID) {
				t.Fatalf("app day differs from Telegram: %s", app.Body)
			}
			svc.o.Now = func() time.Time { return processed }
			saved, err := svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
			if err != nil || saved != tc.saved {
				t.Fatalf("Telegram changed phone offset: %q err=%v", saved, err)
			}
			next, err := reader.ProtocolDay(context.Background(), "2026-11-27")
			if err != nil || len(next.Items) != 0 {
				t.Fatalf("processing day=%+v err=%v", next, err)
			}
		})
	}
}

func TestConsumerTelegramRetryCalendar(t *testing.T) {
	calls := 0
	f, bot, api, _ := round20Telegram(t, executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("Pizza"), "a")}
	}, &calls))
	svc, release := f.service(t, f.a.ID)
	defer release()
	at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
	svc.o.Now = func() time.Time { return at }
	bot.bot.o.Now = svc.o.Now
	offset := func(value string) {
		f.ownerWrite(t, svc, func() error { return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", value) })
	}
	offset("-10800")
	message := telegramMessage(tgJoe, 1, "Pizza")
	message.Date = at.Unix()
	telegramAccept(t, bot, 1, message)
	job := telegramOnlyJob(t, bot)
	// An intermediate binary's column remains present but is ignored.
	if _, err := bot.db.Exec("ALTER TABLE telegram_jobs ADD COLUMN local_time TEXT"); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.db.Exec("UPDATE telegram_jobs SET local_time='2026-11-26T21:31:28-03:00' WHERE id=?", job.id); err != nil {
		t.Fatal(err)
	}
	if !bot.execute(context.Background(), job) {
		t.Fatal("first execution failed")
	}
	first := api.sentTexts()
	if len(first) != 1 {
		t.Fatal(first)
	}
	// Restore the queue state of a crash after the log committed but before work_done.
	raw, err := json.Marshal(job.msgs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bot.db.Exec("UPDATE telegram_jobs SET messages=?,work_done=0,done=0,terminal_at=0,replies=NULL,delivery='pending',reply_index=0 WHERE id=?", raw, job.id); err != nil {
		t.Fatal(err)
	}
	offset("3600")
	if !bot.execute(context.Background(), job) {
		t.Fatal("retry failed")
	}
	replies := api.sentTexts()
	if len(replies) != 2 || replies[0] != replies[1] || calls != 1 {
		t.Fatalf("replies=%v calls=%d", replies, calls)
	}
	reader := ProtocolServiceReader{Service: svc}
	for day, want := range map[string]int{"2026-11-26": 1, "2026-11-27": 0} {
		got, err := reader.ProtocolDay(context.Background(), day)
		if err != nil || len(got.Items) != want {
			t.Fatalf("day=%+v err=%v", got, err)
		}
	}
}

func TestTelegramBaseRequestGolden(t *testing.T) {
	at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
	api := newFakeTG(t)
	calls := 0
	bot := NewTelegramBot(TelegramOptions{Token: tgTok, API: "http://telegram.test", Client: api.client, Now: func() time.Time { return at }, DisableGauges: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		in, err := (&Service{serviceState: &serviceState{}}).readLogInput(w, r)
		if err != nil {
			t.Fatal(err)
		}
		want := logInput{ClientID: "tg-4200-7", Text: "Pizza", LocalTime: "2026-11-27T00:31:28Z"}
		if !reflect.DeepEqual(in, want) {
			t.Fatalf("request=%+v want=%+v", in, want)
		}
		// 41dba68 hashes log\0Pizza\02026-11-27T00:31:28Z\0 followed by 32 zero bytes.
		if in.hash() != "aeaf0beba7a95a58377c201f32ba0018ba5f85585e9b3ca67882ecb9dd66d3a5" {
			t.Fatal("base request hash changed", in.hash())
		}
		writeJSON(w, 200, LogResponse{Status: StatusDone})
	})})
	bot.accountMode = true
	replies := []telegramReply{}
	bot.outbox = &replies
	message := telegramMessage(4200, 7, "Pizza")
	message.Date = at.Unix()
	if !bot.handle(context.Background(), []*tgMessage{message}) || calls != 1 {
		t.Fatal("message did not make one request")
	}
}

func TestConsumerTelegramOldJobReplay(t *testing.T) {
	calls := 0
	f, bot, api, _ := round20Telegram(t, executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		if c.Turn.Date != "2026-11-27" || c.Turn.TZ != "UTC" {
			t.Fatalf("old calendar: %+v", c.Turn)
		}
		return []turnproto.Operation{executorAdd(c, executorFood("Pizza"), "a")}
	}, &calls))
	svc, release := f.service(t, f.a.ID)
	defer release()
	at := time.Date(2026, 11, 27, 0, 31, 28, 0, time.UTC)
	svc.o.Now = func() time.Time { return at }
	bot.bot.o.Now = svc.o.Now
	message := telegramMessage(tgJoe, 1, "Pizza")
	message.Date = at.Unix()
	f.ownerWrite(t, svc, func() error { return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "-10800") })
	telegramAccept(t, bot, 1, message)
	job := telegramOnlyJob(t, bot)
	// Seed a committed turn with the base UTC request and calendar, before queue completion.
	var original ProtocolTurnResponse
	err := AccountOwnerCommit(context.Background(), f.h.lifecycle, f.a.ID, func(ctx context.Context) error {
		var err error
		original, err = RunProtocolTurn(ctx, svc, ProtocolTurnRequest{Transport: svc.o.ProtocolTransport, Request: ProtocolExecuteRequest{
			ClientID: tgClientID(message), EffectiveAtExplicit: true,
			Metadata: json.RawMessage(`{"ingress_hash":"aeaf0beba7a95a58377c201f32ba0018ba5f85585e9b3ca67882ecb9dd66d3a5"}`),
			Context:  ProtocolContextRequest{Turn: ProtocolTurn{StateRevision: "old-rule", TZ: "UTC", ReceivedAt: at, EffectiveAt: at, Date: "2026-11-27", Provider: "test", Model: "test", Mode: "auto", Via: ViaTelegram}, Message: ProtocolMessage{Text: "Pizza"}},
		}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.ownerWrite(t, svc, func() error { return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "3600") })
	// Fresh queue schemas have no local_time column, as in 41dba68.
	var columns int
	if err = bot.db.QueryRow("SELECT count(*) FROM pragma_table_info('telegram_jobs') WHERE name='local_time'").Scan(&columns); err != nil || columns != 0 {
		t.Fatal(columns, err)
	}
	if !bot.execute(context.Background(), job) || calls != 1 {
		t.Fatal("old job did not replay", calls)
	}
	texts := api.sentTexts()
	if len(texts) != 1 || strings.HasPrefix(texts[0], "Not logged:") {
		t.Fatal(texts)
	}
	// The legacy UTC request still returns the exact saved bytes after the calendar changes.
	replay := f.do("POST", "/fuel/log", f.at, map[string]string{"client_id": tgClientID(message), "text": "Pizza", "local_time": "2026-11-27T00:31:28Z"})
	requireCode(t, replay, 200)
	if !bytes.Equal(bytes.TrimSpace(original.LogJSON), bytes.TrimSpace(replay.Body.Bytes())) {
		t.Fatal("old response changed")
	}
	day, err := (&ProtocolServiceReader{Service: svc}).ProtocolDay(context.Background(), "2026-11-27")
	if err != nil || len(day.Items) != 1 {
		t.Fatalf("day=%+v err=%v", day, err)
	}
}
