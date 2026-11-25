package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestC6AccountSnapshotWithoutTargetsCompat57(t *testing.T) {
	for _, file := range []string{"missing", "personal", "invalid"} {
		t.Run(file, func(t *testing.T) {
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer = true
				o.TargetsFile = filepath.Join(o.StateDir, "targets.json")
				if file != "missing" {
					if err := os.MkdirAll(o.StateDir, 0700); err != nil {
						t.Fatal(err)
					}
					raw := DefaultTargetsJSON
					if file == "invalid" {
						raw = "invalid private targets"
					}
					if err := os.WriteFile(o.TargetsFile, []byte(raw), 0600); err != nil {
						t.Fatal(err)
					}
				}
			})
			svc, release := f.service(t, f.b.ID)
			defer release()
			if strings.Contains(logs.String(), "targets file") {
				t.Fatalf("account logged targets fallback: %s", &logs)
			}
			for _, load := range []func() (*Targets, error){svc.loadTargets, (&ProtocolServiceReader{Service: svc}).protocolTargets} {
				targets, err := load()
				if err != nil || targets.isDefaults || targets.Protein.For("rest") != nil || targets.loc != time.UTC {
					t.Fatalf("account fallback: %+v %v", targets, err)
				}
			}
			rec := f.do("GET", "/fuel/snapshot", f.bt, nil)
			compat57HTTPResponse(t, rec, 200, compat57Snapshot)
			compat57HTTPResponse(t, rec, 200, compat57WatchSnapshot)
			snap := decode[Snapshot](t, rec)
			for _, m := range append(snap.Macros, snap.Intake...) {
				if m.Target != nil || m.PaceTargetNow != nil || m.Status != "on_pace" {
					t.Fatalf("personal target leaked: %+v", m)
				}
			}
			if snap.DayScore.Of != 0 || snap.Week.StrengthTarget != 0 || snap.NextAction != nil {
				t.Fatalf("personal guidance leaked: %+v", snap)
			}
		})
	}
}

func TestSnapshotConsumerCalendarSeams(t *testing.T) {
	for _, tc := range []struct {
		name, doc, date string
		consumer        bool
		wantErr         bool
	}{
		{"legacy ignores goals", `{"schema":"fuel.goals/1","tz":"Pacific/Honolulu"}`, "2026-10-02", false, false},
		{"consumer goals", `{"schema":"fuel.goals/1","tz":"Pacific/Honolulu"}`, "2026-10-01", true, false},
		{"consumer fallback", "", "2026-10-02", true, false},
		{"consumer read failure fallback", "invalid", "2026-10-02", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.svc.o.Consumer = tc.consumer
			h.clk.Add(13 * time.Hour)
			if err := h.svc.cache.RefreshDay(context.Background(), "2026-10-02"); err != nil {
				t.Fatal(err)
			}
			if err := h.svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, tc.doc); err != nil {
				t.Fatal(err)
			}
			if got := h.svc.today(); got != tc.date {
				t.Fatalf("today %s want %s", got, tc.date)
			}
			in, err := h.svc.snapInputFor("2026-09-30")
			if (err != nil) != tc.wantErr {
				t.Fatal(err)
			}
			if err != nil {
				return
			}
			if in.today() != tc.date {
				t.Fatalf("snapshot today %s", in.today())
			}
			_, captured := in.rowsFor("2026-10-02")
			if captured != (tc.date == "2026-10-02") {
				t.Fatalf("snapshot window capture %v for account today %s", captured, tc.date)
			}
		})
	}
}

func TestProtocolServiceStartupRecoveryFlagOff(t *testing.T) {
	for _, state := range []sqlstore.TurnState{sqlstore.TurnAccepted, sqlstore.TurnCommitted} {
		t.Run(string(state), func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			req := executorRequest(h, "service-restart", "nuts")
			id := "en_interrupted_service"
			calls := 0
			if state == sqlstore.TurnAccepted {
				metadata, _ := json.Marshal(struct {
					Turn ProtocolTurn `json:"turn"`
				}{req.Context.Turn})
				if _, _, err := e.Store.AdmitTurn(context.Background(), sqlstore.TurnAdmission{ID: id, ClientID: req.ClientID, RequestHash: protocolRequestHash(req), Backend: "original", Profile: "minimum", At: h.clk.Now(), Metadata: metadata}); err != nil {
					t.Fatal(err)
				}
			} else {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorAdd(c, protocolMetricFood(), "add")}
				}, &calls)
				id = executorRun(t, e, req).TurnID
			}
			orphan := filepath.Join(h.svc.o.StateDir, "protocol-snapshot-orphan")
			if err := os.Mkdir(orphan, 0700); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			h.restart()
			h.svc.Stop()
			logged := strings.Count(logs.String(), "protocol turn failed")
			if (state == sqlstore.TurnAccepted && logged != 1) || (state == sqlstore.TurnCommitted && logged != 0) {
				t.Fatalf("startup diagnostics: %s", &logs)
			}

			if h.svc.o.TurnProtocolEnabled {
				t.Fatal("dispatch enabled on restart")
			}
			if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("orphan survived automatic recovery: %v", err)
			}
			turn, err := h.svc.local.db.GetTurn(context.Background(), id)
			want := state
			if state == sqlstore.TurnAccepted {
				want = sqlstore.TurnFailed
			}
			if err != nil || turn.State != want {
				t.Fatalf("recovery: %+v %v", turn, err)
			}
			logs.Reset()
			h.restart()
			h.svc.Stop()
			if strings.Contains(logs.String(), "protocol turn failed") {
				t.Fatal("recovery logged an old failure again")
			}
			if state == sqlstore.TurnCommitted && (turn.Receipt == nil || turn.Receipt.ProjectedAt == nil || calls != 1) {
				t.Fatal("commit was not projected once")
			}
		})
	}
}

func TestSnapshotConsumerTodayWithinTransaction(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{"no goals", "", "2026-10-02"},
		{"no timezone", `{"schema":"fuel.goals/1"}`, "2026-10-02"},
		{"goals timezone", `{"schema":"fuel.goals/1","tz":"Pacific/Honolulu"}`, "2026-10-01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Add(13 * time.Hour)
			if err := h.svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, tc.doc); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := h.svc.local.db.ConsumerTransact(ctx, func(tx *sqlstore.ConsumerTransaction) error {
				date, err := h.svc.consumerToday(ctx, tx)
				if err != nil {
					return err
				}
				if date != tc.want || h.svc.today() != tc.want {
					t.Fatalf("wrong transaction calendar: %s want %s", date, tc.want)
				}
				return ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
