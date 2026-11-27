package fuel

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestConsumerCalendarFlagOffRememberedInterleaving(t *testing.T) {
	for _, tc := range calendarRouteCases[:2] {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("protocol-off/%s/explicit=%v", tc.name, explicit), func(t *testing.T) {
				at, _ := time.Parse(time.RFC3339, tc.now)
				loc := protocolOffsetZone(tc.offset)
				other := -3 * 3600
				if tc.offset < 0 {
					other = 10 * 3600
				}
				entered, resume := make(chan struct{}), make(chan struct{})
				var once sync.Once
				unblock := func() { once.Do(func() { close(resume) }) }
				f := newAccountFixture(t, func(o *Options) {
					o.Consumer, o.TurnProtocolEnabled = true, false
					o.Now = func() time.Time { return at }
					o.Model = &fakeModel{fn: func(in ModelInput) string {
						close(entered)
						<-resume
						return skyrWalnuts
					}}
				})
				svc, release := f.service(t, f.b.ID)
				t.Cleanup(release)
				t.Cleanup(unblock)
				requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": map[string]any{
					"schema": "fuel.goals/1", "tz": "UTC", "eating_window": map[string]string{"start": "00:00", "end": "23:59"},
					"targets": []any{map[string]any{"metric": "protein_g", "kind": "floor", "value": map[string]any{"abs": 100}}},
				}}), 200)
				f.ownerWrite(t, svc, func() error {
					initial := tc.offset
					return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", strconv.Itoa(initial))
				})
				result := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					body := map[string]any{"client_id": "held-model", "text": "meal"}
					if explicit {
						body["local_time"] = at.In(protocolOffsetZone(other)).Format(time.RFC3339)
					}
					result <- f.do("POST", "/fuel/log", f.bt, body)
				}()
				select {
				case <-entered:
				case w := <-result:
					t.Fatalf("model never entered: %s", w.Body)
				case <-time.After(5 * time.Second):
					t.Fatal("model did not start")
				}
				second := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					second <- f.do("POST", "/fuel/items", f.bt, map[string]any{"client_id": "second-device", "local_time": at.In(protocolOffsetZone(other)).Format(time.RFC3339), "items": []any{calendarFood("Lentils")}})
				}()
				select {
				case w := <-second:
					requireCode(t, w, 200)
				case <-time.After(5 * time.Second):
					t.Fatal("second request blocked behind model work")
				}
				saved, err := svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
				if err != nil || saved != strconv.Itoa(other) {
					t.Fatalf("second request offset=%q err=%v", saved, err)
				}
				unblock()
				var w *httptest.ResponseRecorder
				select {
				case w = <-result:
				case <-time.After(5 * time.Second):
					t.Fatal("model request did not finish")
				}
				requireCode(t, w, 200)
				saved, err = svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
				if err != nil || saved != strconv.Itoa(other) {
					t.Fatalf("flag-off log changed remembered offset=%q err=%v", saved, err)
				}
				out := decode[LogResponse](t, w)
				wantDate := at.In(loc).Format("2006-01-02")
				if len(out.Items) == 0 || out.Snapshot.Date != wantDate {
					t.Fatal(w.Body.String())
				}
				for _, line := range out.Items {
					item, ok := svc.journal.Item(line.ItemID)
					if !ok || item.Date != wantDate || !item.EatenAt.Equal(at) {
						t.Fatalf("item=%+v want=%s %s", item, wantDate, at)
					}
				}
				clock := at.In(loc)
				wantPace := round1(100 * (float64(clock.Hour()*60+clock.Minute()) + float64(clock.Second())/60) / (23*60 + 59))
				protein := macro(out.Snapshot, "protein_g")
				if protein.PaceTargetNow == nil || *protein.PaceTargetNow != wantPace {
					t.Fatalf("response pace=%v want=%g; calendar changed during model call", protein.PaceTargetNow, wantPace)
				}
			})
		}
	}

}

func TestConsumerCalendarRefusalsDoNotRemember(t *testing.T) {
	at := time.Date(2026, 11, 27, 18, 10, 43, 0, time.UTC)
	for _, tc := range []struct {
		name, path string
		fields     map[string]any
		status     int
	}{
		{"bad day", "/fuel/items", map[string]any{"day": "2026-11-29", "items": []any{calendarFood("Lentils")}}, 400},
		{"unknown relog", "/fuel/relog", map[string]any{"key": "missing"}, 404},
		{"spread removal", "/fuel/spread/sp_calendar/tap", map[string]any{"dish_id": "d1", "delta": -1}, 409},
		{"spread batch removal", "/fuel/spread/sp_calendar/apply", map[string]any{"changes": []any{map[string]any{"dish_id": "d1", "delta": -1}}}, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCalendarRoutes(t, true, at, 10*3600)
			sp := testSpread()
			sp.ID, sp.CreatedAt = "sp_calendar", at
			if err := sp.validate(); err != nil {
				t.Fatal(err)
			}
			h.write(func() error { return h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Spread: &sp}) })
			h.write(func() error {
				return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "-10800")
			})
			tc.fields["client_id"], tc.fields["local_time"] = "rejected-calendar", "2026-11-28T04:10:43+10:00"
			requireCode(t, h.do("POST", tc.path, tc.fields), tc.status)
			saved, err := h.svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
			if err != nil || saved != "-10800" {
				t.Fatalf("rejected request changed offset=%q err=%v", saved, err)
			}
			w := h.do("GET", "/fuel/day", nil)
			requireCode(t, w, 200)
			if decode[struct{ Date string }](t, w).Date != "2026-11-27" {
				t.Fatal(w.Body.String())
			}
		})
	}
}

func TestConsumerCalendarDSTMoves(t *testing.T) {
	for _, tc := range []struct{ name, date, want string }{
		{"gap", "2026-03-29", "2026-03-29T01:30:00Z"},
		{"fold", "2026-10-25", "2026-10-25T00:30:00Z"},
	} {
		for _, account := range []bool{false, true} {
			for _, protocol := range []bool{false, true} {
				if protocol && !account {
					continue
				}
				t.Run(fmt.Sprintf("%s/account=%v/protocol=%v", tc.name, account, protocol), func(t *testing.T) {
					at, _ := time.Parse(time.RFC3339, tc.date+"T12:00:00Z")
					var h calendarRouteHarness
					if protocol {
						calls := 0
						f := newAccountFixture(t, func(o *Options) {
							o.Consumer, o.TurnProtocolEnabled = true, true
							o.Now = func() time.Time { return at }
							o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
							o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
								ref := executorTarget(t, c, "Lentils")
								return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{ref}, When: turnproto.When{Date: c.Turn.Date}}}}
							}, &calls)
						})
						svc, release := f.service(t, f.b.ID)
						t.Cleanup(release)
						h = calendarRouteHarness{svc: svc, do: func(method, path string, body any) *httptest.ResponseRecorder { return f.do(method, path, f.bt, body) }}
					} else {
						h = newCalendarRoutes(t, account, at, 0)
					}
					requireCode(t, h.do("PUT", "/fuel/goals", map[string]any{"base_revision": nil, "goals": map[string]any{"schema": "fuel.goals/1", "tz": "Europe/Zurich"}}), 200)
					w := h.do("POST", "/fuel/items", map[string]any{"client_id": "dst-source", "day": "yesterday", "time": "02:30", "items": []any{calendarFood("Lentils")}})
					requireCode(t, w, 200)
					id := decode[LogResponse](t, w).Items[0].ItemID
					if protocol {
						w = h.do("POST", "/fuel/log", map[string]any{"client_id": "dst-move", "text": "move Lentils to today"})
					} else {
						w = h.do("POST", "/fuel/move", map[string]any{"client_id": "dst-move", "item_id": id, "day": "today"})
					}
					requireCode(t, w, 200)
					day, err := (&ProtocolServiceReader{Service: h.svc}).ProtocolDay(context.Background(), tc.date)
					if err != nil || len(day.Items) != 1 {
						t.Fatalf("destination=%+v err=%v", day, err)
					}
					item := day.Items[0]
					want, _ := time.Parse(time.RFC3339, tc.want)
					if !account {
						loc, _ := time.LoadLocation("Europe/Zurich")
						want = localClock(tc.date, 150, loc)
					}
					if item.RecordDate != tc.date || !item.EatenAt.Equal(want) {
						t.Fatalf("moved=%+v want=%s", item, want)
					}
					saved, err := h.svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
					if err != nil || saved != "" {
						t.Fatalf("goals-only calendar offset=%q err=%v", saved, err)
					}
				})
			}
		}
	}
}

func TestConsumerCalendarCorrectionTimes(t *testing.T) {
	at := time.Date(2026, 11, 27, 18, 10, 43, 0, time.UTC)
	for _, account := range []bool{false, true} {
		t.Run(fmt.Sprintf("account=%v", account), func(t *testing.T) {
			h := newCalendarRoutes(t, account, at, 10*3600)
			w := h.do("POST", "/fuel/items", map[string]any{"client_id": "correction-source", "local_time": "2026-11-28T04:10:43+10:00", "items": []any{calendarFood("Lentils")}})
			requireCode(t, w, 200)
			out := decode[LogResponse](t, w)
			requireCode(t, h.do("POST", "/fuel/fix", map[string]any{"client_id": "correction", "item_id": out.Items[0].ItemID, "share": 0.5}), 200)
			h.write(func() error {
				return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "-10800")
			})
			reader := ProtocolServiceReader{Service: h.svc}
			for _, admitted := range []bool{false, true} {
				ctx := context.Background()
				want := "18:10"
				if account {
					want = "15:10"
				}
				if admitted {
					ctx = context.WithValue(ctx, protocolLocationKey{}, protocolOffsetZone(10*3600))
					if account {
						want = "04:10"
					}
				}
				day, err := reader.ProtocolDay(ctx, out.Snapshot.Date)
				if err != nil || len(day.Items) != 1 {
					t.Fatalf("day=%+v err=%v", day, err)
				}
				changes := day.Items[0].Changes.Items
				if len(changes) != 1 || !strings.HasPrefix(changes[0], want) {
					t.Fatalf("admitted=%v changes=%v want=%s", admitted, changes, want)
				}
			}
		})
	}
}

func TestConsumerCalendarMoveAfterOffsetChange(t *testing.T) {
	for _, tc := range calendarRouteCases[:2] {
		for _, account := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/account=%v", tc.name, account), func(t *testing.T) {
				at, _ := time.Parse(time.RFC3339, tc.now)
				h := newCalendarRoutes(t, account, at, tc.offset)
				previous := -3 * 3600
				if tc.offset < 0 {
					previous = 10 * 3600
				}
				w := h.do("POST", "/fuel/items", map[string]any{
					"client_id": "move-source", "local_time": at.In(protocolOffsetZone(previous)).Format(time.RFC3339),
					"day": dateAdd(at.In(protocolOffsetZone(previous)).Format("2006-01-02"), -2), "time": "08:00", "items": []any{calendarFood("Lentils")},
				})
				requireCode(t, w, 200)
				source, _ := h.svc.journal.Item(decode[LogResponse](t, w).Items[0].ItemID)
				// The move has no local_time. Its remembered offset differs from the source's offset.
				h.write(func() error {
					return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", strconv.Itoa(tc.offset))
				})
				w = h.do("POST", "/fuel/move", map[string]any{"client_id": "move-new-offset", "item_id": source.ID, "day": "today"})
				requireCode(t, w, 200)
				out := decode[LogResponse](t, w)
				if len(out.Items) != 1 {
					t.Fatal(w.Body.String())
				}
				item, _ := h.svc.journal.Item(out.Items[0].ItemID)
				wantDay := at.In(h.loc).Format("2006-01-02")
				clock := source.EatenAt.In(h.loc)
				wantAt := localClock(wantDay, clock.Hour()*60+clock.Minute(), h.loc)
				if item.Date != wantDay || !item.EatenAt.Equal(wantAt) || out.Snapshot.Date != wantDay {
					t.Fatalf("moved=%+v response date=%s want=%s %s", item, out.Snapshot.Date, wantDay, wantAt)
				}
			})
		}
	}
}
