package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestConsumerCalendarGoalsRetainsMinorEvidence(t *testing.T) {
	f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
	svc, release := f.service(t, f.b.ID)
	defer release()
	body := json.RawMessage(`{"base_revision":null,"goals":{"schema":"fuel.goals/1","profile":{"birth_year":2010}},"local_time":"invalid"}`)
	requireCode(t, f.do("PUT", "/fuel/goals", f.bt, body), 422)
	safety, err := protocolReadGoalSafety(context.Background(), svc.local.db)
	if err != nil || !safety.Ineligible {
		t.Fatalf("safety=%+v err=%v", safety, err)
	}
	adult := json.RawMessage(`{"base_revision":null,"goals":{"schema":"fuel.goals/1","profile":{"birth_year":1980},"targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}}`)
	requireCode(t, f.do("PUT", "/fuel/goals", f.bt, adult), 422)
	_, doc, err := consumerGoalsDocument(context.Background(), svc.local.db)
	if err != nil || doc != nil {
		t.Fatalf("refused energy goals persisted: %+v err=%v", doc, err)
	}
}

type calendarUnreadBody struct{ reads atomic.Int32 }

func (b *calendarUnreadBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	return 0, errors.New("upload read before slot admission")
}
func (b *calendarUnreadBody) Close() error { return nil }

func TestConsumerCalendarUploadWaitsBeforeReading(t *testing.T) {
	for _, protocol := range []bool{false, true} {
		t.Run(fmt.Sprintf("protocol=%v", protocol), func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer = true
				o.BusyWait = 20 * time.Millisecond
				o.TurnProtocolEnabled = protocol
				o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
				o.ProtocolTransport = telegramSaveTransport{}
			})
			svc, release := f.service(t, f.b.ID)
			defer release()
			for range cap(svc.slots) {
				svc.slots <- struct{}{}
			}
			defer func() {
				for range cap(svc.slots) {
					<-svc.slots
				}
			}()
			body := &calendarUnreadBody{}
			r := httptest.NewRequest("POST", "/fuel/log", body)
			r.ContentLength = 24 << 20
			r.Header.Set("Content-Type", "multipart/form-data; boundary=calendar")
			r.Header.Set("Authorization", "Bearer "+f.bt)
			w := httptest.NewRecorder()
			f.h.Handler().ServeHTTP(w, r)
			requireCode(t, w, 503)
			if n := body.reads.Load(); n != 0 {
				t.Fatalf("blocked upload read body %d times", n)
			}
		})
	}
}

func TestConsumerCalendarProtocolSurvivesHTTPDisconnect(t *testing.T) {
	for _, tc := range calendarRouteCases[:2] {
		t.Run(tc.name, func(t *testing.T) {
			at, _ := time.Parse(time.RFC3339, tc.now)
			loc := protocolOffsetZone(tc.offset)
			entered, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(resume) }) }
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, true
				o.Now = func() time.Time { return at }
				o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
				o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					close(entered)
					<-resume
					return []turnproto.Operation{executorAdd(c, executorFood("Lentils"), "food")}
				}, &calls)
			})
			svc, release := f.service(t, f.b.ID)
			t.Cleanup(release)
			t.Cleanup(unblock)
			requireCode(t, f.do("PUT", "/fuel/goals", f.bt, calendarPaceGoals()), 200)
			f.ownerWrite(t, svc, func() error { return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "0") })
			body := map[string]any{"client_id": "disconnect-calendar", "text": "Lentils", "local_time": at.In(loc).Format(time.RFC3339)}
			raw, _ := json.Marshal(body)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := httptest.NewRequest("POST", "/fuel/log", bytes.NewReader(raw)).WithContext(ctx)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+f.bt)
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() { w := httptest.NewRecorder(); f.h.Handler().ServeHTTP(w, r); result <- w }()
			select {
			case <-entered:
			case w := <-result:
				t.Fatalf("model did not start: %s", w.Body)
			case <-time.After(5 * time.Second):
				t.Fatal("model did not start")
			}
			cancel()
			unblock()
			var w *httptest.ResponseRecorder
			select {
			case w = <-result:
			case <-time.After(5 * time.Second):
				t.Fatal("detached operation did not finish")
			}
			requireCode(t, w, 200)
			out := decode[LogResponse](t, w)
			if out.Status != StatusDone || len(out.Items) != 1 {
				t.Fatal(w.Body.String())
			}
			wantDate := at.In(loc).Format("2006-01-02")
			item, _ := svc.journal.Item(out.Items[0].ItemID)
			if item.Date != wantDate || !item.EatenAt.Equal(at) {
				t.Fatalf("item=%+v", item)
			}
			assertCalendarPace(t, out.Snapshot, at, loc)
			turn, err := svc.local.db.GetTurn(context.Background(), out.EntryID)
			if err != nil || turn.State != sqlstore.TurnCommitted || turn.Receipt == nil || turn.Receipt.ProjectedAt == nil {
				t.Fatalf("turn=%+v err=%v", turn, err)
			}
			events, err := svc.local.db.LocalEvents(context.Background(), "idem")
			if err != nil {
				t.Fatal(err)
			}
			stored := false
			for _, raw := range events {
				var rec idemRec
				if err := json.Unmarshal(raw, &rec); err != nil {
					t.Fatal(err)
				}
				if rec.ClientID == "disconnect-calendar" && bytes.Equal(bytes.TrimSpace(rec.Response), bytes.TrimSpace(w.Body.Bytes())) {
					stored = true
				}
			}
			if !stored {
				t.Fatal("rendered response was not persisted")
			}
			replay := f.do("POST", "/fuel/log", f.bt, body)
			requireCode(t, replay, 200)
			if calls != 1 || !bytes.Equal(w.Body.Bytes(), replay.Body.Bytes()) {
				t.Fatal("disconnect replay changed response or called the model")
			}
		})
	}
}

func calendarPaceGoals() map[string]any {
	return map[string]any{"base_revision": nil, "goals": map[string]any{
		"schema": "fuel.goals/1", "eating_window": map[string]string{"start": "00:00", "end": "23:59"},
		"targets": []any{map[string]any{"metric": "protein_g", "kind": "floor", "value": map[string]any{"abs": 100}}},
	}}
}
func assertCalendarPace(t *testing.T, s Snapshot, at time.Time, loc *time.Location) {
	t.Helper()
	clock := at.In(loc)
	want := round1(100 * (float64(clock.Hour()*60+clock.Minute()) + float64(clock.Second())/60) / (23*60 + 59))
	pace := macro(s, "protein_g").PaceTargetNow
	if pace == nil || *pace != want {
		t.Fatalf("response pace=%v want=%g in %s", pace, want, loc)
	}
}

func TestConsumerCalendarMutationRendering(t *testing.T) {
	for _, tc := range calendarRouteCases[:2] {
		for _, account := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/account=%v", tc.name, account), func(t *testing.T) {
				at, _ := time.Parse(time.RFC3339, tc.now)
				h := newCalendarRoutes(t, account, at, tc.offset)
				requireCode(t, h.do("PUT", "/fuel/goals", calendarPaceGoals()), 200)
				w := h.do("POST", "/fuel/items", map[string]any{"client_id": "mutation-source", "local_time": at.In(protocolOffsetZone(tc.offset)).Format(time.RFC3339), "items": []any{calendarFood("Lentils")}})
				requireCode(t, w, 200)
				source, _ := h.svc.journal.Item(decode[LogResponse](t, w).Items[0].ItemID)
				source.NeedsFraction = true
				h.write(func() error {
					return h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Items: []Item{source}})
				})
				for _, kind := range []string{"fix", "fraction", "undo"} {
					h.write(func() error {
						return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", strconv.Itoa(tc.offset))
					})
					body := map[string]any{"client_id": "render-" + kind, "item_id": source.ID}
					if kind == "fix" {
						body["share"] = 0.75
					}
					if kind == "fraction" {
						body["fraction"] = 0.5
					}
					w = h.do("POST", "/fuel/"+kind, body)
					requireCode(t, w, 200)
					assertCalendarPace(t, decode[LogResponse](t, w).Snapshot, at, h.loc)
				}
			})
		}
	}
}

type countedCalendarStore struct {
	calendarStore
	mu   sync.Mutex
	keys []string
}

func (s *countedCalendarStore) LocalMeta(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	s.keys = append(s.keys, key)
	s.mu.Unlock()
	return s.calendarStore.LocalMeta(ctx, key)
}

func TestConsumerCalendarCompleteRouteReadCounts(t *testing.T) {
	for _, tc := range calendarRouteCases[:2] {
		for _, source := range []string{"request", "remembered", "goals", "UTC"} {
			for _, route := range []string{"items", "relog", "snapshot"} {
				if route == "snapshot" && source == "request" {
					continue
				}
				t.Run(tc.name+"/"+source+"/"+route, func(t *testing.T) {
					at, _ := time.Parse(time.RFC3339, tc.now)
					h := newCalendarRoutes(t, true, at, tc.offset)
					w := h.do("POST", "/fuel/items", map[string]any{"client_id": "count-source", "day": "yesterday", "items": []any{calendarFood("Lentils")}})
					requireCode(t, w, 200)
					recent := h.do("GET", "/fuel/recent", nil)
					requireCode(t, recent, 200)
					key := decode[struct{ Items []RecentItem }](t, recent).Items[0].Key
					saved, doc := "", ""
					want := 2
					loc := time.UTC
					switch source {
					case "request":
						saved = "0"
						want = 0
						loc = protocolOffsetZone(tc.offset)
					case "remembered":
						saved = strconv.Itoa(tc.offset)
						want = 1
						loc = protocolOffsetZone(tc.offset)
					case "goals":
						zone := "Etc/GMT-10"
						if tc.offset < 0 {
							zone = "Etc/GMT+3"
						}
						loc, _ = time.LoadLocation(zone)
						doc = `{"schema":"fuel.goals/1","tz":"` + zone + `"}`
					}
					h.write(func() error { return h.svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", saved) })
					h.write(func() error { return h.svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, doc) })
					counter := &countedCalendarStore{calendarStore: h.svc.local.calendar}
					h.svc.local.calendar = counter
					body := map[string]any{"client_id": "count-operation"}
					if source == "request" {
						body["local_time"] = at.In(loc).Format(time.RFC3339)
					}
					if route == "items" {
						body["items"] = []any{calendarFood("Yogurt")}
					}
					if route == "relog" {
						body["key"] = key
					}
					if route == "snapshot" {
						w = h.do("GET", "/fuel/snapshot", nil)
					} else {
						w = h.do("POST", "/fuel/"+route, body)
					}
					requireCode(t, w, 200)
					counter.mu.Lock()
					keys := append([]string(nil), counter.keys...)
					counter.mu.Unlock()
					if len(keys) != want {
						t.Fatalf("calendar reads=%v want=%d", keys, want)
					}
					var date string
					if route == "snapshot" {
						date = decode[Snapshot](t, w).Date
					} else {
						date = decode[LogResponse](t, w).Snapshot.Date
					}
					if date != at.In(loc).Format("2006-01-02") {
						t.Fatalf("response date=%s in %s", date, loc)
					}
				})
			}
		}
	}
}

func TestConsumerCalendarFreezesOnFirstUse(t *testing.T) {
	at := time.Date(2026, 11, 27, 18, 10, 43, 0, time.UTC)
	h := newCalendarRoutes(t, true, at, 10*3600)
	counter := &countedCalendarStore{calendarStore: h.svc.local.calendar}
	h.svc.local.calendar = counter
	view := h.svc.calendarView(nil)
	if _, err := view.loadTargets(); err != nil {
		t.Fatal(err)
	}
	if len(counter.keys) != 0 || view.calendar.cached() != nil {
		t.Fatal("static configuration resolved a calendar")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := view.accountLocation(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation ignored: %v", err)
	}
	if view.calendar.cached() != nil {
		t.Fatal("failed read froze calendar")
	}
	detached, done := context.WithTimeout(context.WithoutCancel(cancelled), time.Second)
	defer done()
	loc, err := view.protocolRequestLocation(detached, "2026-11-28T04:10:43+10:00")
	if err != nil || loc.String() != "UTC+10:00" {
		t.Fatalf("detached location=%v err=%v", loc, err)
	}
	if _, err := view.protocolRequestLocation(detached, "2026-11-28T05:10:43+10:00"); err != nil {
		t.Fatal(err)
	}
	if view.calendar.conflicts != 0 {
		t.Fatal("valid calendar reads conflicted")
	}
	for range 2 {
		kept, err := view.protocolRequestLocation(detached, "2026-11-27T15:10:43-03:00")
		if err != nil || kept != loc {
			t.Fatalf("conflict changed the calendar: %v %v", kept, err)
		}
	}
	if view.calendar.conflicts != 2 {
		t.Fatal("conflicting offsets were not counted")
	}
}
