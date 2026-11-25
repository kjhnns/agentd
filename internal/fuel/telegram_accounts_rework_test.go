package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

func telegramOnlyJob(t *testing.T, b *TelegramAccountsBot) telegramAcceptedJob {
	t.Helper()
	jobs, err := b.pending(context.Background())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v error=%v", jobs, err)
	}
	return jobs[0]
}

func telegramState(t *testing.T, b *TelegramAccountsBot, id int64) (string, bool) {
	t.Helper()
	var state string
	var done bool
	if err := b.db.QueryRow("SELECT delivery,done FROM telegram_jobs WHERE id=?", id).Scan(&state, &done); err != nil {
		t.Fatal(err)
	}
	return state, done
}

func TestTelegramReworkCommandAcceptance(t *testing.T) {
	for _, command := range []string{"start", "unlink"} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%v", command, fail), func(t *testing.T) {
				f := newTelegramAccountFixture(t)
				b := f.bot(t)
				code, err := f.store.CreateLinkCode(context.Background(), f.b.ID, accounts.PurposeTelegram)
				if err != nil {
					t.Fatal(err)
				}
				text := "/unlink"
				if command == "start" {
					text = "/start " + code
				}
				if fail {
					_, err = b.db.Exec(`CREATE TRIGGER fail_cursor BEFORE UPDATE ON telegram_cursor BEGIN SELECT RAISE(ABORT,'test'); END`)
					if err != nil {
						t.Fatal(err)
					}
				}
				err = b.accept(context.Background(), tgJob{first: 1, msgs: []*tgMessage{telegramMessage(tgJoe, 1, text)}}, 1)
				if (err != nil) != fail {
					t.Fatal(err)
				}
				link, err := f.store.ResolveTelegram(context.Background(), tgJoe)
				if err != nil || link.ID != f.a.ID || len(f.api.sentTexts()) != 0 {
					t.Fatal("acceptance acted before dispatch")
				}
				var cursor, rows, attempts int
				if err = b.db.QueryRow("SELECT offset FROM telegram_cursor").Scan(&cursor); err != nil {
					t.Fatal(err)
				}
				if err = b.db.QueryRow("SELECT count(*) FROM telegram_jobs").Scan(&rows); err != nil {
					t.Fatal(err)
				}
				if err = b.db.QueryRow("SELECT count(*) FROM telegram_link_attempts").Scan(&attempts); err != nil {
					t.Fatal(err)
				}
				want := 1
				if fail {
					want = 0
				}
				if cursor != want || rows != want || (fail && attempts != 0) {
					t.Fatalf("cursor=%d jobs=%d attempts=%d", cursor, rows, attempts)
				}
			})
		}
	}
}

func TestTelegramReworkCommandRestart(t *testing.T) {
	for _, name := range []string{"start", "unlink"} {
		for _, stage := range []string{"accepted", "command committed", "reply pending", "sent"} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				f := newTelegramAccountFixture(t)
				b := f.bot(t)
				code, err := f.store.CreateLinkCode(context.Background(), f.b.ID, accounts.PurposeTelegram)
				if err != nil {
					t.Fatal(err)
				}
				text, want := "/unlink", tgUnlinkedDone
				if name == "start" {
					text = "/start " + code
					want = tgLinked
				}
				telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, text))
				j := telegramOnlyJob(t, b)
				switch stage {
				case "command committed":
					f.cfg.Links.(*telegramTestLinks).loseResult = true
					if b.execute(context.Background(), j) {
						t.Fatal("lost response completed")
					}
				case "reply pending":
					if _, err = b.db.Exec(`CREATE TRIGGER stop_send BEFORE UPDATE OF delivery ON telegram_jobs WHEN NEW.delivery='sending' BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
						t.Fatal(err)
					}
					if b.execute(context.Background(), j) {
						t.Fatal("send should be blocked")
					}
					if _, err = b.db.Exec("DROP TRIGGER stop_send"); err != nil {
						t.Fatal(err)
					}
				case "sent":
					if !b.execute(context.Background(), j) {
						t.Fatal("send failed")
					}
				}
				b.Close()
				b = f.bot(t)
				telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, text))
				telegramExecuteKind(t, b, name)
				if got := f.api.sentTexts(); len(got) != 1 || got[0] != want {
					t.Fatalf("reply=%v", got)
				}
				if len(f.cfg.Links.(*telegramTestLinks).receipts) != 1 {
					t.Fatal("command was not deduplicated")
				}
			})
		}
	}
}

func TestTelegramReworkLinkFence(t *testing.T) {
	for _, stage := range []string{"accepted", "commit", "delivery"} {
		for _, change := range []string{"unlink", "same account", "other account", "missing version"} {
			t.Run(stage+"/"+change, func(t *testing.T) {
				f := newTelegramAccountFixture(t)
				b := f.bot(t)
				ctx := context.Background()
				telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
				j := telegramOnlyJob(t, b)
				revoke := func() {
					if change == "missing version" {
						var p = j.principal
						p.LinkVersion = ""
						raw, _ := json.Marshal(p)
						if _, err := b.db.Exec("UPDATE telegram_jobs SET principal=? WHERE id=?", raw, j.id); err != nil {
							t.Fatal(err)
						}
						return
					}
					if err := f.store.UnlinkTelegram(ctx, f.a.ID, tgJoe); err != nil {
						t.Fatal(err)
					}
					if change != "unlink" {
						id := f.a.ID
						if change == "other account" {
							id = f.b.ID
						}
						code, err := f.store.CreateLinkCode(ctx, id, accounts.PurposeTelegram)
						if err != nil {
							t.Fatal(err)
						}
						if _, err = f.store.RedeemTelegramCode(ctx, code, tgJoe); err != nil {
							t.Fatal(err)
						}
					}
				}
				writes := 0
				f.registry.handlers[f.a.ID] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if stage == "commit" {
						revoke()
					}
					err := TelegramAccountCommit(r.Context(), func(context.Context) error { writes++; return nil })
					if err != nil {
						w.WriteHeader(401)
						return
					}
					telegramAnswer(w)
				})
				if stage == "delivery" {
					if err := b.completeWork(ctx, &j, []telegramReply{{Chat: tgJoe, Text: "account A food"}}); err != nil {
						t.Fatal(err)
					}
				}
				// Missing versions represent pre-upgrade rows, before request context exists.
				if stage != "commit" || change == "missing version" {
					revoke()
				}
				if !b.execute(ctx, j) {
					t.Fatal("stale job retried")
				}
				if writes != 0 || len(f.api.sentTexts()) != 0 {
					t.Fatalf("writes=%d replies=%v", writes, f.api.sentTexts())
				}
				if state, _ := telegramState(t, b, j.id); state != "cancelled" {
					t.Fatal(state)
				}
			})
		}
	}
}

func TestTelegramReworkDeliveryRestarts(t *testing.T) {
	for _, stage := range []string{"acceptance", "work receipt failure", "pending reply", "before send", "after send", "sent"} {
		t.Run(stage, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			b := f.bot(t)
			calls, writes := 0, 0
			f.registry.handlers[f.a.ID] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if writes == 0 {
					writes++
				}
				telegramAnswer(w)
			})
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
			j := telegramOnlyJob(t, b)
			switch stage {
			case "work receipt failure":
				_, err := b.db.Exec(`CREATE TRIGGER stop_work BEFORE UPDATE OF work_done ON telegram_jobs BEGIN SELECT RAISE(ABORT,'test'); END`)
				if err != nil {
					t.Fatal(err)
				}
				if b.execute(context.Background(), j) {
					t.Fatal("work receipt should fail")
				}
				if _, err = b.db.Exec("DROP TRIGGER stop_work"); err != nil {
					t.Fatal(err)
				}
			case "pending reply":
				_, err := b.db.Exec(`CREATE TRIGGER stop_send BEFORE UPDATE OF delivery ON telegram_jobs WHEN NEW.delivery='sending' BEGIN SELECT RAISE(ABORT,'test'); END`)
				if err != nil {
					t.Fatal(err)
				}
				if b.execute(context.Background(), j) {
					t.Fatal("send should fail")
				}
				if _, err = b.db.Exec("DROP TRIGGER stop_send"); err != nil {
					t.Fatal(err)
				}
			case "before send":
				if err := b.completeWork(context.Background(), &j, []telegramReply{{Chat: tgJoe, Text: "Logged."}}); err != nil {
					t.Fatal(err)
				}
				if _, err := b.db.Exec("UPDATE telegram_jobs SET delivery='sending' WHERE id=?", j.id); err != nil {
					t.Fatal(err)
				}
			case "after send":
				_, err := b.db.Exec(`CREATE TRIGGER stop_receipt BEFORE UPDATE OF delivery ON telegram_jobs WHEN OLD.delivery='sending' AND NEW.delivery='pending' BEGIN SELECT RAISE(ABORT,'test'); END`)
				if err != nil {
					t.Fatal(err)
				}
				if b.execute(context.Background(), j) {
					t.Fatal("receipt should fail")
				}
				if _, err = b.db.Exec("DROP TRIGGER stop_receipt"); err != nil {
					t.Fatal(err)
				}
			case "sent":
				if !b.execute(context.Background(), j) {
					t.Fatal("send failed")
				}
			}
			b.Close()
			b = f.bot(t)
			telegramExecuteKind(t, b, "food")
			state, done := telegramState(t, b, j.id)
			wantState, wantSends, wantCalls := "sent", 1, 1
			if stage == "work receipt failure" {
				wantCalls = 2
			}
			if stage == "before send" {
				wantState = "uncertain"
				wantSends = 0
				wantCalls = 0
			}
			if stage == "after send" {
				wantState = "uncertain"
			}
			if state != wantState || done != (state == "sent") || len(f.api.sentTexts()) != wantSends || calls != wantCalls {
				t.Fatalf("state=%s done=%v sends=%v calls=%d", state, done, f.api.sentTexts(), calls)
			}
		})
	}
}

type telegramErrorTransport struct{}

func (telegramErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection lost")
}

func TestTelegramReworkDeliveryFailures(t *testing.T) {
	for _, media := range []string{"text", "photo"} {
		for _, tc := range []struct {
			name, body, state string
			tries             int
		}{
			{"rate limited", `{"ok":false,"error_code":429,"parameters":{"retry_after":2}}`, "failed", 3},
			{"blocked", `{"ok":false,"error_code":403}`, "failed", 1},
			{"server error", `{"ok":false,"error_code":500}`, "failed", 3},
			{"bad body", `broken`, "uncertain", 1},
			{"transport", "", "uncertain", 1},
		} {
			t.Run(media+"/"+tc.name, func(t *testing.T) {
				f := newTelegramAccountFixture(t)
				calls := 0
				f.opts.Client = &http.Client{Transport: telegramTestTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; _, _ = w.Write([]byte(tc.body)) })}}
				if tc.name == "transport" {
					f.opts.Client.Transport = telegramErrorTransport{}
				}
				b := f.bot(t)
				telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
				j := telegramOnlyJob(t, b)
				reply := telegramReply{Chat: tgJoe, Text: "food"}
				if media == "photo" {
					reply.Photo = []byte("png")
				}
				if err := b.completeWork(context.Background(), &j, []telegramReply{reply}); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < tc.tries; i++ {
					terminal := b.execute(context.Background(), j)
					if terminal != (i == tc.tries-1) {
						t.Fatalf("attempt=%d terminal=%v", i, terminal)
					}
					if i < tc.tries-1 {
						pending := telegramOnlyJob(t, b)
						if time.Until(pending.retry) < time.Second {
							t.Fatal("Retry-After ignored")
						}
						b.Close()
						b = f.bot(t)
					}
				}
				state, done := telegramState(t, b, j.id)
				if state != tc.state || done {
					t.Fatalf("state=%s done=%v", state, done)
				}
				b.Close()
				b = f.bot(t)
				telegramExecuteKind(t, b, "food")
				if tc.name != "transport" && calls != tc.tries {
					t.Fatalf("calls=%d", calls)
				}
			})
		}
	}
}

func TestTelegramReworkRateAndPrune(t *testing.T) {
	for _, kind := range []string{"notice", "start"} {
		t.Run(kind, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			now := time.Now().UTC()
			f.opts.Now = func() time.Time { return now }
			b := f.bot(t)
			text, want := "food", 1
			if kind == "start" {
				text = "/start INVALID"
				want = 5
			}
			for i := int64(1); i <= 100; i++ {
				telegramAccept(t, b, i, telegramMessage(99, i, text))
			}
			jobs, err := b.pending(context.Background())
			if err != nil || len(jobs) != want {
				t.Fatalf("jobs=%d err=%v", len(jobs), err)
			}
			if len(f.api.sentTexts()) != 0 || len(f.cfg.Links.(*telegramTestLinks).receipts) != 0 {
				t.Fatal("poller performed command or send")
			}
			telegramExecuteKind(t, b, kind)
			b.Close()
			b = f.bot(t)
			telegramAccept(t, b, 101, telegramMessage(99, 101, text))
			if jobs, err = b.pending(context.Background()); err != nil || len(jobs) != 0 {
				t.Fatal("restart reset limit", err)
			}
			now = now.Add(time.Minute)
			telegramAccept(t, b, 102, telegramMessage(99, 102, text))
			if jobs, err = b.pending(context.Background()); err != nil || len(jobs) != 1 {
				t.Fatal("minute did not reset limit", err)
			}
			telegramExecuteKind(t, b, kind)
			now = now.Add(48 * time.Hour)
			if err = b.prune(context.Background()); err != nil {
				t.Fatal(err)
			}
			var n int
			if err = b.db.QueryRow("SELECT count(*) FROM telegram_jobs").Scan(&n); err != nil || n != 0 {
				t.Fatalf("rows=%d err=%v", n, err)
			}
			telegramAccept(t, b, 1, telegramMessage(99, 1, text))
			if jobs, err = b.pending(context.Background()); err != nil || len(jobs) != 0 {
				t.Fatal("old cursor replayed", err)
			}
		})
	}
	for _, state := range []string{"sent", "failed", "uncertain", "cancelled", "pending"} {
		t.Run("retention/"+state, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			now := time.Now().UTC().Truncate(time.Second)
			f.opts.Now = func() time.Time { return now }
			b := f.bot(t)
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
			j := telegramOnlyJob(t, b)
			if state != "pending" && !b.terminal(context.Background(), j, state) {
				t.Fatal("terminal failed")
			}
			now = now.Add(48*time.Hour - time.Second)
			if err := b.prune(context.Background()); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := b.db.QueryRow("SELECT count(*) FROM telegram_jobs").Scan(&n); err != nil || n != 1 {
				t.Fatal("pruned early", err)
			}
			now = now.Add(time.Second)
			if err := b.prune(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := b.db.QueryRow("SELECT count(*) FROM telegram_jobs").Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := 0
			if state == "pending" {
				want = 1
			}
			if n != want {
				t.Fatalf("rows=%d want=%d", n, want)
			}
		})
	}
}

func TestTelegramReworkSlowCommandDoesNotBlockPolling(t *testing.T) {
	f := newTelegramAccountFixture(t)
	blocked := make(chan struct{})
	started := make(chan struct{}, 1)
	var food atomic.Bool
	original := f.opts.Client.Transport
	f.opts.Client = &http.Client{Transport: telegramTestTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			started <- struct{}{}
			select {
			case <-blocked:
			case <-r.Context().Done():
				return
			}
		}
		response, err := original.RoundTrip(r)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		defer response.Body.Close()
		var body any
		_ = json.NewDecoder(response.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(body)
	})}}
	f.registry.handlers[f.b.ID] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { food.Store(true); telegramAnswer(w) })
	b := f.bot(t)
	telegramPush(f.api, 1, telegramMessage(99, 1, "/start INVALID"))
	stop := telegramRun(t, b, false)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("command not started")
	}
	telegramPush(f.api, 2, telegramMessage(tgElse, 2, "food"))
	telegramWait(t, food.Load)
	close(blocked)
	stop()
}

func TestTelegramReworkReplyProgress(t *testing.T) {
	for _, stage := range []string{"between replies", "after last receipt"} {
		t.Run(stage, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			calls := 0
			f.opts.Client = &http.Client{Transport: telegramTestTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
			})}}
			b := f.bot(t)
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
			j := telegramOnlyJob(t, b)
			replies := []telegramReply{{Chat: tgJoe, Text: "food"}, {Chat: tgJoe, Photo: []byte("png"), Text: "chart"}}
			if err := b.completeWork(context.Background(), &j, replies); err != nil {
				t.Fatal(err)
			}
			index := 1
			if stage == "after last receipt" {
				index = 2
			}
			if _, err := b.db.Exec("UPDATE telegram_jobs SET reply_index=? WHERE id=?", index, j.id); err != nil {
				t.Fatal(err)
			}
			b.Close()
			b = f.bot(t)
			telegramExecuteKind(t, b, "food")
			if calls != 2-index {
				t.Fatalf("calls=%d", calls)
			}
			if state, done := telegramState(t, b, j.id); state != "sent" || !done {
				t.Fatalf("state=%s done=%v", state, done)
			}
		})
	}
}

func TestTelegramReworkPendingIndex(t *testing.T) {
	f := newTelegramAccountFixture(t)
	b := f.bot(t)
	rows, err := b.db.Query(`EXPLAIN QUERY PLAN SELECT id FROM telegram_jobs INDEXED BY telegram_jobs_ready WHERE done=0 AND terminal_at=0 ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		found = found || strings.Contains(detail, "telegram_jobs_ready")
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("pending query has no partial index")
	}
}

func TestTelegramReworkDeliveryHoldsLinkLease(t *testing.T) {
	for _, action := range []string{"unlink", "replace"} {
		t.Run(action, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			entered := make(chan struct{})
			release := make(chan struct{})
			f.opts.Client = &http.Client{Transport: telegramTestTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
			})}}
			b := f.bot(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
			j := telegramOnlyJob(t, b)
			if err := b.completeWork(ctx, &j, []telegramReply{{Chat: tgJoe, Text: "food"}}); err != nil {
				t.Fatal(err)
			}
			code, err := f.store.CreateLinkCode(ctx, f.b.ID, accounts.PurposeTelegram)
			if err != nil {
				t.Fatal(err)
			}
			delivered := make(chan bool, 1)
			go func() { delivered <- b.execute(ctx, j) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("send never started")
			}
			revoked := make(chan error, 1)
			go func() {
				if action == "unlink" {
					revoked <- f.store.UnlinkTelegram(ctx, f.a.ID, tgJoe)
				} else {
					_, err := f.store.RedeemTelegramCode(ctx, code, tgJoe)
					revoked <- err
				}
			}()
			select {
			case err := <-revoked:
				close(release)
				t.Fatalf("link changed during delivery: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			close(release)
			select {
			case ok := <-delivered:
				if !ok {
					t.Fatal("delivery failed")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("delivery stuck")
			}
			select {
			case err := <-revoked:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("link change stuck")
			}
		})
	}
}
