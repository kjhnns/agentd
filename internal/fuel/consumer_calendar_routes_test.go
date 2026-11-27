package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type calendarRouteHarness struct {
	svc   *Service
	do    func(string, string, any) *httptest.ResponseRecorder
	write func(func() error)
	loc   *time.Location
}

func newCalendarRoutes(t *testing.T, account bool, at time.Time, offset int) calendarRouteHarness {
	t.Helper()
	loc := protocolOffsetZone(offset)
	if account {
		f := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Now = func() time.Time { return at } })
		svc, release := f.service(t, f.b.ID)
		t.Cleanup(release)
		return calendarRouteHarness{svc, func(method, path string, body any) *httptest.ResponseRecorder { return f.do(method, path, f.bt, body) }, func(fn func() error) { f.ownerWrite(t, svc, fn) }, loc}
	}
	h := newConsumerHarness(t)
	h.clk.Set(at)
	loc, _ = time.LoadLocation("Europe/Zurich")
	return calendarRouteHarness{h.svc, func(method, path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		return h.do(method, path, bytes.NewReader(raw), "application/json")
	}, func(fn func() error) {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}, loc}
}

func calendarFood(name string) map[string]any {
	return map[string]any{"item": name, "portion_g": 100, "kcal": 100, "protein_g": 5, "carbs_g": 10, "fat_g": 4, "sat_fat_g": 1, "fiber_g": 1}
}

var calendarRouteCases = []struct {
	name, now string
	offset    int
}{
	{"ahead", "2026-11-29T23:10:43Z", 10 * 3600},
	{"behind", "2026-11-30T00:10:43Z", -3 * 3600},
	{"live relog", "2026-11-27T18:10:43Z", 10 * 3600},
	{"live items", "2026-11-27T08:10:43Z", 3600},
}

func TestConsumerCalendarItemRelogMoveRoutes(t *testing.T) {
	for _, tc := range calendarRouteCases {
		for _, account := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/account=%v", tc.name, account), func(t *testing.T) {
				at, _ := time.Parse(time.RFC3339, tc.now)
				h := newCalendarRoutes(t, account, at, tc.offset)
				phone := at.In(protocolOffsetZone(tc.offset)).Format(time.RFC3339)
				today := at.In(h.loc).Format("2006-01-02")
				// A conflicting goals zone must not override the request offset.
				requireCode(t, h.do("PUT", "/fuel/goals", map[string]any{"base_revision": nil, "goals": map[string]any{"schema": "fuel.goals/1", "tz": "Europe/Zurich"}}), 200)
				for i, tc := range []struct{ day, clock string }{{"", ""}, {"", "08:00"}, {"today", "08:00"}, {today, "08:00"}, {dateAdd(today, -1), "08:00"}, {today, "23:59"}} {
					body := map[string]any{"client_id": fmt.Sprintf("calendar-items-%d", i), "local_time": phone, "items": []any{calendarFood(fmt.Sprintf("Meal %d", i))}}
					if tc.day != "" {
						body["day"] = tc.day
					}
					if tc.clock != "" {
						body["time"] = tc.clock
					}
					if account {
						h.write(func() error { return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "0") })
					}
					w := h.do("POST", "/fuel/items", body)
					requireCode(t, w, 200)
					out := decode[LogResponse](t, w)
					date := today
					if tc.day != "" && tc.day != "today" {
						date = tc.day
					}
					wantAt := at
					if tc.clock == "08:00" {
						candidate, _ := time.ParseInLocation("2006-01-02 15:04", date+" 08:00", h.loc)
						if !candidate.After(at) {
							wantAt = candidate
						}
					}
					if len(out.Items) != 1 {
						t.Fatalf("items: %s", w.Body)
					}
					item, _ := h.svc.journal.Item(out.Items[0].ItemID)
					if item.Date != date || !item.EatenAt.Equal(wantAt) {
						t.Fatalf("stored %s %s, want %s %s", item.Date, item.EatenAt, date, wantAt)
					}
				}
				saved, err := h.svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
				wantSaved := ""
				if account {
					wantSaved = strconv.Itoa(tc.offset)
				}
				if err != nil || saved != wantSaved {
					t.Fatalf("offset=%q err=%v", saved, err)
				}
				recent := h.do("GET", "/fuel/recent", nil)
				requireCode(t, recent, 200)
				items := decode[struct {
					Items []RecentItem `json:"items"`
				}](t, recent).Items
				if len(items) == 0 {
					t.Fatal("empty recent")
				}
				body := map[string]any{"client_id": "calendar-relog", "key": items[0].Key, "local_time": phone}
				if account {
					h.write(func() error { return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "0") })
				}
				w := h.do("POST", "/fuel/relog", body)
				requireCode(t, w, 200)
				out := decode[LogResponse](t, w)
				if out.Snapshot.Date != today {
					t.Fatalf("relog date=%s want=%s", out.Snapshot.Date, today)
				}
				original, _ := h.svc.journal.Item(out.Items[0].ItemID)
				if original.Date != today || !original.EatenAt.Equal(at) {
					t.Fatalf("relog=%+v", original)
				}
				// A retry keeps its saved date even after the remembered calendar changes.
				h.write(func() error { return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "0") })
				replay := h.do("POST", "/fuel/relog", body)
				requireCode(t, replay, 200)
				if !bytes.Equal(w.Body.Bytes(), replay.Body.Bytes()) {
					t.Fatal("relog replay changed")
				}
				h.write(func() error {
					return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", wantSaved)
				})
				for i, day := range []string{"yesterday", "today"} {
					moved := h.do("POST", "/fuel/move", map[string]any{"client_id": fmt.Sprintf("calendar-move-%d", i), "item_id": original.ID, "day": day})
					requireCode(t, moved, 200)
					result := decode[LogResponse](t, moved)
					date := today
					if i == 0 {
						date = dateAdd(today, -1)
					}
					if result.Snapshot.Date != date || len(result.Items) != 1 {
						t.Fatalf("move=%s", moved.Body)
					}
					next, _ := h.svc.journal.Item(result.Items[0].ItemID)
					if next.Date != date || next.EatenAt.In(h.loc).Format("15:04") != original.EatenAt.In(h.loc).Format("15:04") {
						t.Fatalf("moved=%+v original=%+v", next, original)
					}
					original = next
				}
				original.NeedsFraction = true
				h.write(func() error {
					return h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Items: []Item{original}})
				})
				for _, kind := range []string{"fix", "fraction", "undo"} {
					body := map[string]any{"client_id": "calendar-" + kind, "item_id": original.ID}
					if kind == "fix" {
						body["share"] = 0.75
					}
					if kind == "fraction" {
						body["fraction"] = 0.5
					}
					mutation := h.do("POST", "/fuel/"+kind, body)
					requireCode(t, mutation, 200)
					if decode[LogResponse](t, mutation).Snapshot.Date != today {
						t.Fatalf("%s date: %s", kind, mutation.Body)
					}
				}
			})
		}
	}
}

func TestConsumerCalendarReadAndRecordRoutes(t *testing.T) {
	for _, tc := range calendarRouteCases[:2] {
		for _, account := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/account=%v", tc.name, account), func(t *testing.T) {
				at, _ := time.Parse(time.RFC3339, tc.now)
				h := newCalendarRoutes(t, account, at, tc.offset)
				h.write(func() error {
					return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", strconv.Itoa(tc.offset))
				})
				today := at.In(h.loc).Format("2006-01-02")
				// Seed both sides of the recent window without changing the current clock.
				for i, delta := range []int{-34, -35, 0} {
					date := dateAdd(today, delta)
					entry := Entry{ID: fmt.Sprintf("en_calendar_%d", i), Date: date, Intent: "log", EatenAt: localClock(date, 8*60, h.loc), CreatedAt: at}
					item := Item{ID: fmt.Sprintf("it_calendar_%d", i), EntryID: entry.ID, Date: date, Name: []string{"Lentils", "Salmon", "Yogurt"}[i], Kind: "food", EatenAt: entry.EatenAt, Orig: Macros{Kcal: known(1000), Protein: known(50), Carbs: known(100), Fat: known(40), SatFat: known(10)}}
					entry.ItemIDs = []string{item.ID}
					opID := fmt.Sprintf("op_calendar_%d", i)
					op := Op{ID: opID, Kind: "original", EntryID: entry.ID, ItemID: item.ID, RowItemID: item.ID, Date: date, Data: originalRowData(item, opID, ""), Macros: item.Orig, CreatedAt: at, State: OpPending}
					h.write(func() error {
						return h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Entry: &entry, Items: []Item{item}, Ops: []Op{op}})
					})
				}
				for _, path := range []string{"/fuel/day", "/fuel/snapshot", "/fuel/week"} {
					w := h.do("GET", path, nil)
					requireCode(t, w, 200)
					switch path {
					case "/fuel/day":
						out := decode[struct {
							Date     string
							Items    []DayItem
							Snapshot Snapshot
						}](t, w)
						if out.Date != today || out.Snapshot.Date != today {
							t.Fatal(w.Body.String())
						}
					case "/fuel/snapshot":
						if decode[Snapshot](t, w).Date != today {
							t.Fatal(w.Body.String())
						}
					case "/fuel/week":
						out := decode[WeekView](t, w)
						if out.Today != today || out.Week.From != mondayOf(today) {
							t.Fatal(w.Body.String())
						}
					}
				}
				for _, path := range []string{"/fuel/recent", "/fuel/frequent"} {
					w := h.do("GET", path, nil)
					requireCode(t, w, 200)
					if !strings.Contains(w.Body.String(), "Lentils") || strings.Contains(w.Body.String(), "Salmon") || !strings.Contains(w.Body.String(), "Yogurt") {
						t.Fatalf("%s window: %s", path, w.Body)
					}
				}
				for _, path := range []string{"/fuel/workouts", "/fuel/weights"} {
					body := map[string]any{"client_id": "calendar-record", "kg": 80}
					if path == "/fuel/workouts" {
						body = map[string]any{"client_id": "calendar-workout", "label": "Run", "kcal": 100, "minutes": 20}
					}
					w := h.do("POST", path, body)
					requireCode(t, w, 200)
					if !strings.Contains(w.Body.String(), `"date":"`+today+`"`) {
						t.Fatal(w.Body.String())
					}
				}
				requireCode(t, h.do("GET", "/fuel/day?date="+dateAdd(today, -34), nil), 200)
				requireCode(t, h.do("GET", "/fuel/day?date="+dateAdd(today, -35), nil), 400)
				requireCode(t, h.do("GET", "/fuel/day?date="+dateAdd(today, 1), nil), 400)
			})
		}
	}
}

func TestConsumerCalendarSpreadRoutes(t *testing.T) {
	for _, tc := range calendarRouteCases[:2] {
		for _, account := range []bool{true, false} {
			for _, action := range []string{"tap", "apply"} {
				t.Run(fmt.Sprintf("%s/%s/account=%v", tc.name, action, account), func(t *testing.T) {
					at, _ := time.Parse(time.RFC3339, tc.now)
					h := newCalendarRoutes(t, account, at, tc.offset)
					sp := testSpread()
					sp.ID, sp.CreatedAt = "sp_calendar", at
					if err := sp.validate(); err != nil {
						t.Fatal(err)
					}
					h.write(func() error { return h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Spread: &sp}) })
					body := map[string]any{"client_id": "calendar-spread", "local_time": at.In(protocolOffsetZone(tc.offset)).Format(time.RFC3339)}
					if action == "tap" {
						body["dish_id"], body["delta"] = "d1", 1
					} else {
						body["changes"] = []any{map[string]any{"dish_id": "d1", "delta": 1}}
					}
					if account {
						h.write(func() error { return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "0") })
					}
					w := h.do("POST", "/fuel/spread/"+sp.ID+"/"+action, body)
					requireCode(t, w, 200)
					out := decode[LogResponse](t, w)
					today := at.In(h.loc).Format("2006-01-02")
					if out.Snapshot.Date != today || len(out.Items) != 1 {
						t.Fatal(w.Body.String())
					}
					item, _ := h.svc.journal.Item(out.Items[0].ItemID)
					if item.Date != today || !item.EatenAt.Equal(at) {
						t.Fatalf("item=%+v", item)
					}
					saved, _ := h.svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
					if account && saved != strconv.Itoa(tc.offset) {
						t.Fatalf("offset=%s", saved)
					}
				})
			}
		}
	}
}

func TestConsumerCalendarTargetsFallbackAndIsolation(t *testing.T) {
	at := time.Date(2026, 11, 27, 23, 30, 0, 0, time.UTC)
	h := newCalendarRoutes(t, true, at, 0)
	for _, tc := range []struct{ zone, saved, want string }{{"", "", "2026-11-27"}, {"Europe/Zurich", "", "2026-11-28"}, {"Europe/Zurich", "-10800", "2026-11-27"}} {
		h.write(func() error {
			doc := ""
			if tc.zone != "" {
				doc = `{"schema":"fuel.goals/1","tz":"` + tc.zone + `"}`
			}
			if err := h.svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, doc); err != nil {
				return err
			}
			return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", tc.saved)
		})
		targets, err := h.svc.accountCalendarTargets(context.Background(), "")
		if err != nil || at.In(targets.loc).Format("2006-01-02") != tc.want {
			t.Fatalf("targets=%+v err=%v", targets, err)
		}
		w := h.do("GET", "/fuel/day", nil)
		requireCode(t, w, 200)
		if decode[struct{ Date string }](t, w).Date != tc.want {
			t.Fatal(w.Body.String())
		}
	}
	var wg sync.WaitGroup
	for _, offset := range []int{10 * 3600, -3 * 3600} {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				targets, err := h.svc.accountCalendarTargets(context.Background(), at.In(protocolOffsetZone(offset)).Format(time.RFC3339))
				if err != nil {
					t.Error(err)
					return
				}
				_, got := at.In(targets.loc).Zone()
				if got != offset {
					t.Errorf("offset=%d want=%d", got, offset)
				}
			}
		}(offset)
	}
	wg.Wait()
}
