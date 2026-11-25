package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolFlagOffRecovery(t *testing.T) {
	for _, state := range []sqlstore.TurnState{sqlstore.TurnAccepted, sqlstore.TurnCommitted} {
		t.Run(string(state), func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			h.svc.o.TurnProtocolEnabled = true
			req := executorRequest(h, "restart-pinned", "nuts")
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, protocolMetricFood(), "add")}
			}, &calls)
			var id string
			if state == sqlstore.TurnAccepted {
				id = "en_interrupted"
				metadata, _ := json.Marshal(struct {
					Turn ProtocolTurn `json:"turn"`
				}{req.Context.Turn})
				_, _, err := e.Store.AdmitTurn(context.Background(), sqlstore.TurnAdmission{ID: id, ClientID: req.ClientID, RequestHash: protocolRequestHash(req), Backend: "original-provider", Profile: "minimum", At: h.clk.Now(), Metadata: metadata})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				id = executorRun(t, e, req).TurnID
			}
			orphan := filepath.Join(h.svc.o.StateDir, "protocol-snapshot-orphan")
			if err := os.Mkdir(orphan, 0700); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(h.svc.o.StateDir, "unrelated-snapshot")
			if err := os.Mkdir(kept, 0700); err != nil {
				t.Fatal(err)
			}
			h.restart()
			h.svc.Stop()
			if h.svc.o.TurnProtocolEnabled {
				t.Fatal("restart must disable new dispatch")
			}
			// service.go must call this for consumer stores even with dispatch off.
			if err := h.svc.recoverProtocolStartup(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("orphan snapshot survived", err)
			}
			if _, err := os.Stat(kept); err != nil {
				t.Fatal("startup removed unrelated data", err)
			}
			out, err := PollProtocolTurn(context.Background(), h.svc, id)
			want := state
			if state == sqlstore.TurnAccepted {
				want = sqlstore.TurnFailed
			}
			if err != nil || out.HTTPStatus != 200 || out.State != want {
				t.Fatalf("poll %+v: %v", out, err)
			}
			replay, err := PollProtocolTurn(context.Background(), h.svc, id)
			if err != nil || string(replay.LogJSON) != string(out.LogJSON) {
				t.Fatal("terminal replay changed", err)
			}
			if state == sqlstore.TurnCommitted && calls != 1 || state == sqlstore.TurnAccepted && calls != 0 {
				t.Fatal("recovery dispatched a model")
			}
		})
	}
}

func TestProtocolContextLifecycleWrites(t *testing.T) {
	for _, phase := range []string{"allowed", "revoked", "cancelled", "direct"} {
		t.Run(phase, func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			id, err := h.svc.photos.save(testJPEG(8, 8))
			if err != nil {
				t.Fatal(err)
			}
			h.svc.o.AccountID = "ac_context_test"
			defer func() { h.svc.o.AccountID = "" }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			guarded, captures, closes, guards := false, 0, 0, 0
			r := (&ProtocolServiceReader{Service: h.svc, Plans: ProtocolPlanStore{Store: h.svc.local.db}}).Readers()
			capture := r.Snapshot
			r.Snapshot = func(ctx context.Context, requested ProtocolReaders) (ProtocolReaders, func(), error) {
				if !guarded {
					t.Fatal("context writes outside lifecycle guard")
				}
				captures++
				frozen, closeSnapshot, err := capture(ctx, requested)
				if err != nil {
					return frozen, closeSnapshot, err
				}
				return frozen, func() {
					if !guarded {
						t.Fatal("snapshot close writes outside lifecycle guard")
					}
					closes++
					closeSnapshot()
				}, nil
			}
			e.Readers = r
			e.Guard = func(ctx context.Context, fn func() error) error {
				guards++
				if guards > 1 && phase == "revoked" {
					return accounts.ErrUnauthorized
				}
				if guards > 1 && phase == "cancelled" {
					cancel()
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				guarded = true
				h.svc.accountWriteContext.Store(&accountWriteContext{ctx})
				defer func() { guarded = false; h.svc.accountWriteContext.Store(nil) }()
				return fn()
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "ask", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "clarify", Choices: []turnproto.Choice{}, Missing: []string{"duplicate"}}}}
			}, &calls)
			if phase == "direct" {
				if _, _, err := capture(ctx, r); !errors.Is(err, accounts.ErrUnauthorized) {
					t.Fatalf("unguarded snapshot: %v", err)
				}
			} else {
				result, err := e.Execute(ctx, executorRequest(h, "capture-guard", "hello"))
				if phase == "allowed" && (err != nil || captures != 2 || closes != 2 || calls != 1) {
					t.Fatalf("capture %d close %d call %d: %v result %+v", captures, closes, calls, err, result.Failure)
				}
				if phase != "allowed" && (err == nil && result.State != sqlstore.TurnFailed || captures != 0 || calls != 0) {
					t.Fatalf("denied context wrote or dispatched: %d %d %v", captures, calls, err)
				}
			}
			dirs, err := filepath.Glob(filepath.Join(h.svc.o.StateDir, "protocol-snapshot-*"))
			if err != nil || len(dirs) != 0 || h.svc.photos.path(id) == "" {
				t.Fatal("scratch leak or source photo removed", dirs, err)
			}
		})
	}
}

func TestProtocolAccountCalendar(t *testing.T) {
	for _, tc := range []struct{ zone, at, date string }{
		{"America/Los_Angeles", "2026-11-25T23:30:00Z", "2026-11-25"},
		{"America/Los_Angeles", "2026-11-26T07:59:00Z", "2026-11-25"},
		{"America/Los_Angeles", "2026-11-26T08:00:00Z", "2026-11-26"},
		{"Pacific/Kiritimati", "2026-11-25T10:01:00Z", "2026-11-26"},
		{"", "2026-11-25T23:30:00Z", "2026-11-26"},
	} {
		t.Run(tc.zone+tc.at, func(t *testing.T) {
			h := newConsumerHarness(t)
			at, _ := time.Parse(time.RFC3339, tc.at)
			h.svc.o.Now = func() time.Time { return at }
			c7PutGoals(t, h, `{"schema":"fuel.goals/1"`+func() string {
				if tc.zone != "" {
					return `,"tz":"` + tc.zone + `"`
				}
				return ""
			}()+`}`, nil, 200)
			date, err := h.svc.accountToday(context.Background())
			if err != nil || date != tc.date {
				t.Fatal("account date", date, err)
			}
			in, err := h.svc.snapInputFor(date)
			if err != nil || in.today() != date {
				t.Fatal("snapshot calendar differs", err)
			}
			loc, err := h.svc.accountLocation(context.Background())
			if err != nil || accountDate(at, loc) != date {
				t.Fatal("ingress calendar differs", err)
			}
		})
	}
}

func TestProtocolSnapshotWeeklyUnknowns(t *testing.T) {
	for _, metric := range []string{"sugar_g", "x_nuts", "water_ml", "caffeine_mg", "alcohol_g", "protein_g"} {
		for _, unknown := range []bool{false, true} {
			t.Run(metric+map[bool]string{false: "/known", true: "/unknown"}[unknown], func(t *testing.T) {
				doc := goals.Doc{Metrics: []goals.Metric{{ID: "x_nuts"}}, Targets: []goals.Target{{Metric: metric, Kind: "cap", Period: "week", Value: goals.Value{Abs: protocolFloat(210)}}}}
				current := map[string]any{"item": "today", "kind": "drink", "volume_ml": 1.0, "caffeine_mg": 1.0, "alcohol_g": 1.0, "protein_g": 1.0, "sugar_g": 1.0, "custom": map[string]any{"x_nuts": 1.0}}
				if unknown {
					current = map[string]any{"item": "today"}
				}
				in := snapInput{date: "2026-11-24", goals: &snapshotGoals{doc: doc}, rowsFor: func(date string) ([]Value, bool) {
					if date == "2026-11-23" {
						return []Value{row("monday", map[string]any{"item": "old"})}, true
					}
					return []Value{row("tuesday", current)}, true
				}}
				got := in.goalsResult(in.date)
				rows, _ := in.rowsFor(in.date)
				sums, counts := goalsIntake(doc, rows)
				want := (ProtocolGoalInput{Date: in.date, Intake: sums, WeekIntake: sums, Unknown: counts}).evaluate(doc)
				if !reflect.DeepEqual(got, want) || got.States[0].UnknownItems != map[bool]int{false: 0, true: 1}[unknown] {
					t.Fatalf("snapshot %+v differs from protocol %+v", got, want)
				}
			})
		}
	}
}

func TestProtocolAdmissionPhotoRollback(t *testing.T) {
	for _, phase := range []string{"cancelled", "revoked", "admitted", "duplicate", "uncertain"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			old, err := h.svc.photos.save(testJPEG(8, 8))
			if err != nil {
				t.Fatal(err)
			}
			id, err := h.svc.photos.save(testJPEG(9, 9))
			if err != nil {
				t.Fatal(err)
			}
			path := h.svc.photos.path(id)
			if phase == "admitted" || phase == "duplicate" {
				photoID := id
				if phase == "duplicate" {
					photoID = old
				}
				raw, _ := json.Marshal(FeedItem{Role: "user", PhotoIDs: []string{photoID}})
				_, _, err := h.svc.local.db.AdmitTurn(context.Background(), sqlstore.TurnAdmission{ID: "en_photo", ClientID: "photo", RequestHash: "hash", Backend: "fake", Profile: "minimum", At: h.clk.Now(), Events: []sqlstore.LocalEvent{{Stream: "feed", Data: raw}}})
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if phase == "cancelled" {
				cancel()
			}
			if phase == "revoked" {
				h.svc.photos.guard = func() error { return accounts.ErrUnauthorized }
			}
			if phase == "uncertain" {
				if err := h.svc.local.db.Close(); err != nil {
					t.Fatal(err)
				}
				if err := h.svc.rollbackProtocolPhotos(ctx, []ProtocolCurrentPhoto{{ID: id}}); err == nil {
					t.Fatal("unreadable admission must retain photos")
				}
				if h.svc.photos.path(id) == "" {
					t.Fatal("removed a photo with uncertain ownership")
				}
				return
			}
			for i := 0; i < 2; i++ {
				if err := h.svc.rollbackProtocolPhotos(ctx, []ProtocolCurrentPhoto{{ID: id}}); err != nil {
					t.Fatal(err)
				}
			}
			_, err = os.Stat(path)
			if (err == nil) != (phase == "admitted") || h.svc.photos.path(old) == "" {
				t.Fatal("wrong photo ownership", err)
			}
			reopened, err := openPhotoStore(h.svc.photos.dir, h.clk.Now)
			if err != nil || (reopened.path(id) != "") != (phase == "admitted") {
				t.Fatal("rollback did not persist", err)
			}
		})
	}
}

func TestProtocolHTTPMetricMutations(t *testing.T) {
	values := map[string]*float64{"unknown": nil, "zero": protocolFloat(0), "positive": protocolFloat(1.234567890123)}
	for _, operation := range []string{"move", "revised"} {
		for beforeName, before := range values {
			for afterName, after := range values {
				if operation == "move" && beforeName != afterName {
					continue
				}
				t.Run(operation+"/"+beforeName+"/"+afterName, func(t *testing.T) {
					h, _ := protocolMetricHarness(t)
					h.svc.o.TurnProtocolEnabled = true
					h.svc.o.ProtocolProvider, h.svc.o.ProtocolModel = "fake", "test"
					food := protocolMetricFood()
					food.SugarG = before
					food.Custom = map[string]*float64{"x_nuts": before, "x_servings": nil}
					calls := 0
					h.svc.o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
						if calls == 1 {
							return []turnproto.Operation{executorAdd(c, food, "add")}
						}
						target := executorTarget(t, c, food.Item)
						if operation == "move" {
							return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
						}
						revised := food
						revised.SugarG = after
						revised.Custom = map[string]*float64{"x_nuts": after, "x_servings": nil}
						return []turnproto.Operation{executorFix(c, target, "revised", 0, &revised)}
					}, &calls)
					first := h.logText("http-metric-add", "Nuts")
					if first.Code != 200 || decode[LogResponse](t, first).Status != StatusDone {
						t.Fatalf("add: %s", first.Body)
					}
					h.clk.Add(4 * time.Hour)
					text := "correct Nuts"
					if operation == "move" {
						text = "move Nuts to yesterday"
					}
					second := h.logText("http-metric-change", text)
					out := decode[LogResponse](t, second)
					if second.Code != 200 || out.Status != StatusDone {
						t.Fatalf("change: %s", second.Body)
					}
					date := h.svc.today()
					if operation == "move" {
						date = dateAdd(date, -1)
					}
					reader := &ProtocolServiceReader{Service: h.svc}
					day, err := reader.ProtocolDay(context.Background(), date)
					if err != nil {
						t.Fatal(err)
					}
					for _, metric := range []string{"sugar_g", "x_nuts"} {
						if after == nil {
							if day.Unknown[metric] != 1 {
								t.Fatal("lost unknown", metric, day.Unknown)
							}
						} else {
							want := *after
							if metric == "sugar_g" {
								want = round1(want)
							}
							if day.Unknown[metric] != 0 || day.Totals[metric] != want {
								t.Fatal("lost metric", metric, day.Totals, day.Unknown)
							}
						}
					}
					poll := h.get("/fuel/entry/" + out.EntryID)
					if poll.Code != 200 {
						t.Fatal("poll", poll.Code, poll.Body)
					}
					replay := h.logText("http-metric-change", text)
					if replay.Code != 200 || replay.Body.String() != second.Body.String() || calls != 2 {
						t.Fatal("mutation replay changed", replay.Body, calls)
					}
				})
			}
		}
	}
}
