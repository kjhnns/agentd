package fuel

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolStructuredConfirmationQuota(t *testing.T) {
	for _, kind := range []string{"move_day", "fix", "remove"} {
		for _, accept := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%t", kind, accept), func(t *testing.T) {
				calls := 0
				f := newAccountFixture(t, func(o *Options) {
					o.Consumer, o.TurnProtocolEnabled = true, true
					o.ProtocolProvider, o.ProtocolModel = "fake", "confirmation"
					o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
						if calls == 1 {
							var ops []turnproto.Operation
							for i := 0; i < 5; i++ {
								ops = append(ops, executorAdd(c, executorFood(fmt.Sprintf("Food %d", i)), fmt.Sprintf("a%d", i)))
							}
							return ops
						}
						if kind == "move_day" {
							return []turnproto.Operation{{OpID: "m", Kind: turnproto.MoveDayKind, Payload: turnproto.MoveDay{From: c.Turn.Date, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}, Except: []turnproto.ItemRef{}}}}
						}
						var ops []turnproto.Operation
						for i := 0; i < 5; i++ {
							ref := executorTarget(t, c, fmt.Sprintf("Food %d", i))
							op := turnproto.Operation{OpID: fmt.Sprintf("r%d", i), Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: ref}}
							if kind == "fix" {
								op = executorFix(c, ref, "share", .5, nil)
								op.OpID = fmt.Sprintf("f%d", i)
							}
							ops = append(ops, op)
						}
						return ops
					}, &calls)
				})
				// Seed through the executor without a quota admission phase.
				svc, release := f.service(t, f.b.ID)
				defer release()
				err := AccountOwnerCommit(context.Background(), f.h.lifecycle, f.b.ID, func(ctx context.Context) error {
					_, err := RunProtocolTurn(ctx, svc, ProtocolTurnRequest{Transport: svc.o.ProtocolTransport, Request: ProtocolExecuteRequest{ClientID: "seed-quota", Context: ProtocolContextRequest{Turn: ProtocolTurn{TZ: "UTC", Mode: "auto", Via: "app", Provider: "fake", Model: "test", StateRevision: "test"}, Message: ProtocolMessage{Text: "seed"}}}})
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				f.h.cfg.QuotaTurnsDay = 1
				body := map[string]any{"client_id": "request-quota", "text": "change the day"}
				w := f.do("POST", "/fuel/log", f.bt, body)
				requireCode(t, w, 200)
				question := decode[LogResponse](t, w)
				pending := ""
				for _, b := range question.Blocks {
					if b.Type == "confirm" {
						pending = b.PendingID
					}
				}
				if pending == "" {
					t.Fatalf("missing confirmation: %s", w.Body)
				}
				countAdmissions := func() int {
					t.Helper()
					var count int
					if err := f.h.reads.QueryRowContext(context.Background(), "SELECT count(*) FROM admissions").Scan(&count); err != nil {
						t.Fatal(err)
					}
					return count
				}
				refused := func(label, token, pendingID string) {
					t.Helper()
					before := countAdmissions()
					for i := 0; i < 3; i++ {
						requireCode(t, f.do("POST", "/fuel/log", token, map[string]any{"client_id": fmt.Sprintf("%s-%d", label, i), "confirm": ProtocolConfirm{PendingID: pendingID, Accept: accept}}), 429)
					}
					if countAdmissions() != before || calls != 2 {
						t.Fatal("refused confirmation added an admission or called the model")
					}
				}
				originalNow := svc.o.Now
				svc.o.Now = func() time.Time { return originalNow().Add(time.Hour) }
				refused("expired", f.bt, pending)
				svc.o.Now = originalNow
				refused("unknown", f.bt, "pn_unknown")
				e, err := protocolTurnExecutor(svc)
				if err != nil {
					t.Fatal(err)
				}
				p, err := e.pending(context.Background(), pending)
				if err != nil || p == nil {
					t.Fatalf("pending=%+v err=%v", p, err)
				}
				f.ownerWrite(t, svc, func() error {
					return svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, `{"schema":"fuel.goals/1","tz":"Europe/Zurich"}`)
				})
				refused("invalidated", f.bt, pending)
				f.ownerWrite(t, svc, func() error {
					return svc.local.db.SetLocalMeta(context.Background(), consumerGoalsKey, p.Goals)
				})
				newer := *p
				newer.ID = "pn_newer"
				writePending := func(action protocolPendingAction) {
					f.ownerWrite(t, svc, func() error {
						return svc.local.db.CommitLocal(context.Background(), protocolEvent(action, protocolPendingStream).Rows.Events, nil, false)
					})
				}
				writePending(newer)
				refused("superseded", f.bt, pending)
				writePending(*p)
				// A reservation in this account cannot authorize another account.
				err = AccountOwnerCommit(context.Background(), f.h.lifecycle, f.a.ID, func(ctx context.Context) error {
					result, err := f.store.AdmitWithQuota(ctx, f.a.ID, "foreign-quota", "hash", false, accounts.Limits{Turns: 1}, time.Now().UTC().Format("2006-01-02"))
					if err == nil && result != accounts.New {
						return fmt.Errorf("foreign admission=%s", result)
					}
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				refused("foreign", f.at, pending)
				confirmation := map[string]any{"client_id": "accept-quota", "confirm": ProtocolConfirm{PendingID: pending, Accept: accept}}
				done := f.do("POST", "/fuel/log", f.bt, confirmation)
				requireCode(t, done, 200)
				if accept && !bytes.Contains(done.Body.Bytes(), []byte(`"status":"done"`)) {
					t.Fatal(done.Body)
				}
				refused("answered", f.bt, pending)
				// Replay remains free after the question expires and was consumed.
				svc.o.Now = func() time.Time { return originalNow().Add(time.Hour) }
				replay := f.do("POST", "/fuel/log", f.bt, confirmation)
				requireCode(t, replay, 200)
				if !bytes.Equal(done.Body.Bytes(), replay.Body.Bytes()) {
					t.Fatal("acceptance replay changed")
				}
				again := f.do("POST", "/fuel/log", f.bt, body)
				requireCode(t, again, 200)
				if !bytes.Equal(w.Body.Bytes(), again.Body.Bytes()) {
					t.Fatal("original request replay changed")
				}
				requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]any{"client_id": "accept-quota", "confirm": ProtocolConfirm{PendingID: pending, Accept: !accept}}), 409)
				usage, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
				if err != nil || usage.Turns != 1 {
					t.Fatalf("usage=%+v err=%v", usage, err)
				}
				requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "new-turn-quota", "text": "meal"}), 429)
			})
		}
	}
}
