package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestConsumerCalendarOffsetChangeThenRetry(t *testing.T) {
	for _, tc := range calendarRouteCases[1:3] {
		for _, route := range []string{"tap", "apply", "items", "relog", "button"} {
			for _, missingFinal := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/missingFinal=%v", tc.name, route, missingFinal), func(t *testing.T) {
					at, _ := time.Parse(time.RFC3339, tc.now)
					clk := &clock{t: at}
					loc := protocolOffsetZone(tc.offset)
					other := -3 * 3600
					if tc.offset == other {
						other = 10 * 3600
					}
					f := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Now = clk.Now })
					svc, release := f.service(t, f.b.ID)
					defer release()
					requireCode(t, f.do("PUT", "/fuel/goals", f.bt, calendarPaceGoals()), 200)
					phone := at.In(loc).Format(time.RFC3339)
					requireCode(t, f.do("POST", "/fuel/items", f.bt, map[string]any{
						"client_id": "retry-source", "local_time": phone, "items": []any{calendarFood("Lentils")},
					}), 200)
					body := map[string]any{"client_id": "calendar-retry", "local_time": phone}
					path := "/fuel/" + route
					switch route {
					case "items":
						body["items"] = []any{calendarFood("Yogurt")}
					case "relog":
						w := f.do("GET", "/fuel/recent", f.bt, nil)
						requireCode(t, w, 200)
						body["key"] = decode[struct{ Items []RecentItem }](t, w).Items[0].Key
					case "button":
						w := f.do("GET", "/fuel/buttons", f.bt, nil)
						requireCode(t, w, 200)
						buttons := decode[c7ButtonsResponse](t, w)
						if len(buttons.Suggested) == 0 {
							t.Fatal("missing source button")
						}
						path = "/fuel/buttons/" + buttons.Suggested[0].Key + "/log"
					case "tap", "apply":
						sp := testSpread()
						sp.ID, sp.CreatedAt = "sp_retry", at
						if err := sp.validate(); err != nil {
							t.Fatal(err)
						}
						f.ownerWrite(t, svc, func() error {
							return svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Spread: &sp})
						})
						path = "/fuel/spread/" + sp.ID + "/" + route
						if route == "tap" {
							body["dish_id"], body["delta"] = "d1", 1
						} else {
							body["changes"] = []any{map[string]any{"dish_id": "d1", "delta": 1}}
						}
					}
					// Leave the committed write intact while final response persistence fails.
					persist := svc.idem.local
					if missingFinal {
						svc.idem.local = func(raw []byte) error {
							var rec idemRec
							if err := json.Unmarshal(raw, &rec); err != nil {
								return err
							}
							if rec.ClientID == "calendar-retry" && len(rec.Response) != 0 {
								return errors.New("injected final response persistence failure")
							}
							return persist(raw)
						}
						defer func() { svc.idem.local = persist }()
					}
					first := f.do("POST", path, f.bt, body)
					requireCode(t, first, 200)
					out := decode[LogResponse](t, first)
					assertCalendarPace(t, out.Snapshot, at, loc)
					if len(out.Items) != 1 {
						t.Fatal(first.Body.String())
					}
					item, ok := svc.journal.Item(out.Items[0].ItemID)
					if !ok || item.Date != at.In(loc).Format("2006-01-02") || !item.EatenAt.Equal(at) {
						t.Fatalf("committed item=%+v", item)
					}
					if missingFinal {
						rec, _ := svc.idem.Get("calendar-retry")
						if len(rec.Response) != 0 {
							t.Fatal("final response unexpectedly saved")
						}
					}
					requireCode(t, f.do("POST", "/fuel/items", f.bt, map[string]any{
						"client_id": "change-offset", "local_time": at.In(protocolOffsetZone(other)).Format(time.RFC3339),
						"items": []any{calendarFood("Oats")},
					}), 200)
					for _, age := range []time.Duration{0, 72 * time.Hour} {
						clk.Set(at.Add(age))
						if age != 0 && route != "tap" && route != "apply" {
							// These routes hash the trimmed timestamp.
							body["local_time"] = " " + phone + " "
						}
						replay := f.do("POST", path, f.bt, body)
						requireCode(t, replay, 200)
						retried := decode[LogResponse](t, replay)
						if retried.EntryID != out.EntryID || retried.Snapshot.Date != item.Date || len(retried.Items) != 1 || retried.Items[0].ItemID != item.ID {
							t.Fatalf("retry changed the write: %s", replay.Body)
						}
						if age == 0 {
							assertCalendarPace(t, retried.Snapshot, at, loc)
						}
						if !missingFinal && route != "tap" && route != "apply" && !bytes.Equal(first.Body.Bytes(), replay.Body.Bytes()) {
							t.Fatal("saved final response changed")
						}
						saved, err := svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
						if err != nil || saved != strconv.Itoa(other) {
							t.Fatalf("retry remembered offset: %s %v", saved, err)
						}
					}
				})
			}
		}
	}
}

func TestConsumerCalendarFlagOffGoalsOffset(t *testing.T) {
	for _, tc := range calendarRouteCases[1:3] {
		t.Run(tc.name, func(t *testing.T) {
			at, _ := time.Parse(time.RFC3339, tc.now)
			loc := protocolOffsetZone(tc.offset)
			other := -3 * 3600
			if tc.offset == other {
				other = 10 * 3600
			}
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, false
				o.Now = func() time.Time { return at }
				o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
				o.ProtocolTransport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					calls++
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk("aim")}}
				})
			})
			svc, release := f.service(t, f.b.ID)
			defer release()
			requireCode(t, f.do("PUT", "/fuel/goals", f.bt, calendarPaceGoals()), 200)
			f.ownerWrite(t, svc, func() error {
				return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", strconv.Itoa(other))
			})
			body := map[string]string{"client_id": "goals-offset", "mode": "goals", "text": "Help me set goals", "local_time": at.In(loc).Format(time.RFC3339)}
			w := f.do("POST", "/fuel/log", f.bt, body)
			requireCode(t, w, 200)
			out := decode[LogResponse](t, w)
			if out.Snapshot.Date != at.In(loc).Format("2006-01-02") || calls != 1 {
				t.Fatal(w.Body.String())
			}
			assertCalendarPace(t, out.Snapshot, at, loc)
			turn, err := svc.local.db.GetTurn(context.Background(), out.EntryID)
			if err != nil {
				t.Fatalf("turn=%+v err=%v", turn, err)
			}
			stored, err := protocolStoredResult(turn, false)
			if err != nil || stored.Receipt == nil || stored.Receipt.Turn.TZ != loc.String() {
				t.Fatalf("receipt=%+v err=%v", stored.Receipt, err)
			}
			replay := f.do("POST", "/fuel/log", f.bt, body)
			requireCode(t, replay, 200)
			if calls != 1 || !bytes.Equal(w.Body.Bytes(), replay.Body.Bytes()) {
				t.Fatal("goals retry changed response or called the model")
			}
		})
	}
}
