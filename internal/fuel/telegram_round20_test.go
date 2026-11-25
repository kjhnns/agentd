package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func round20Telegram(t *testing.T, tr Transport) (*accountFixture, *TelegramAccountsBot, *fakeTG, func(int64, int64, string)) {
	t.Helper()
	ctx := context.Background()
	f := newAccountFixture(t, func(o *Options) {
		o.Consumer = true
		o.TurnProtocolEnabled = true
		o.Commit = TelegramAccountCommit
		o.ProtocolProvider = "test"
		o.ProtocolModel = "test"
		o.ProtocolTransport = tr
	})
	for _, user := range []int64{tgJoe, tgJoe + 1} {
		code, err := f.store.CreateLinkCode(ctx, f.a.ID, accounts.PurposeTelegram)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.store.RedeemTelegramCode(ctx, code, user); err != nil {
			t.Fatal(err)
		}
	}
	api := newFakeTG(t)
	now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	cfg := f.h.TelegramOptions()
	cfg.LinkCommits = true
	var err error
	cfg.Links, err = f.h.TelegramLinks()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewTelegramAccountsBot(TelegramOptions{Token: tgTok, StateDir: f.cfg.AccountsRoot, API: "http://telegram.test", Client: api.client, DisableGauges: true, Now: func() time.Time { return now }}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	send := func(user, n int64, text string) {
		t.Helper()
		m := telegramMessage(user, n, text)
		m.Date = now.Unix()
		telegramAccept(t, b, n, m)
		if !b.execute(ctx, telegramOnlyJob(t, b)) {
			t.Fatalf("job %d failed", n)
		}
	}
	return f, b, api, send
}

func TestTelegramRound20FoodActions(t *testing.T) {
	for _, command := range []string{"/yes", "/no", "/undo"} {
		t.Run(command, func(t *testing.T) {
			calls := 0
			tr := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Rice"), "add")}
			}, &calls)
			f, b, api, send := round20Telegram(t, tr)
			send(tgJoe, 1, "ate rice")
			texts := api.sentTexts()
			if !strings.HasSuffix(texts[len(texts)-1], "Undo: /undo") {
				t.Fatal(texts)
			}
			if command != "/undo" {
				send(tgJoe, 2, "ate rice")
				texts = api.sentTexts()
				if !strings.Contains(texts[len(texts)-1], "/yes") || !strings.Contains(texts[len(texts)-1], "/no") {
					t.Fatal(texts)
				}
			} else {
				send(tgJoe+1, 2, "another chat ate rice")
			}
			before := calls
			send(tgJoe, 3, command)
			if calls != before {
				t.Fatal("command called model")
			}
			texts = api.sentTexts()
			last := texts[len(texts)-1]
			if command == "/undo" && !strings.Contains(last, "Removed") {
				t.Fatal(last)
			}
			svc, release := f.service(t, f.a.ID)
			defer release()
			rows, err := (&ProtocolExecutor{Service: svc}).protocolRows(context.Background(), "2026-10-01")
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if command == "/yes" {
				want = 2
			}
			if len(groupRows(rows)) != want {
				t.Fatalf("groups=%d want=%d: %s", len(groupRows(rows)), want, last)
			}
			// Queue replay never selects another pending action or turn.
			m := telegramMessage(tgJoe, 3, command)
			m.Date = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).Unix()
			telegramAccept(t, b, 3, m)
			jobs, err := b.pending(context.Background())
			if err != nil || len(jobs) != 0 {
				t.Fatal("replayed job", jobs, err)
			}
			if calls != before {
				t.Fatal("replay called model")
			}
		})
	}
}

func TestTelegramRound20FailedGoalsDone(t *testing.T) {
	for _, kind := range []string{"transport", "invalid", "quota"} {
		t.Run(kind, func(t *testing.T) {
			tr := protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				if kind == "transport" {
					return nil, TransportUsage{}, errors.New("failed")
				}
				return []byte(`{}`), TransportUsage{}, nil
			})
			f, _, api, send := round20Telegram(t, tr)
			send(tgJoe, 1, "/goals")
			if kind == "quota" {
				f.h.cfg.QuotaTurnsDay = 1
				send(tgJoe, 2, "first failure")
			}
			send(tgJoe, 3, "another goal")
			send(tgJoe, 4, "/done")
			id, version, err := f.h.lifecycle.LinkVersion(context.Background(), tgJoe)
			if err != nil {
				t.Fatal(err)
			}
			active, err := f.h.lifecycle.TelegramGoalsMode(context.Background(), tgJoe, id, version)
			if err != nil || active {
				t.Fatal("stuck", active, err)
			}
			if kind == "quota" && !strings.Contains(strings.Join(api.sentTexts(), " "), "Daily account quota") {
				t.Fatal(api.sentTexts())
			}
		})
	}
}

func TestTelegramRound20RetryClasses(t *testing.T) {
	for _, tc := range []struct {
		code    int
		message string
		retry   bool
	}{{429, "daily account quota exhausted", false}, {429, "slow down", true}, {503, "busy", true}, {400, "bad input", false}} {
		t.Run(fmt.Sprint(tc.code)+tc.message, func(t *testing.T) {
			var replies []telegramReply
			bot := NewTelegramBot(TelegramOptions{Now: time.Now, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeErr(w, errf(tc.code, "rate_limited", tc.retry, tc.message))
			}), Client: &http.Client{Transport: round20NoopHTTP{}}})
			bot.accountMode = true
			bot.outbox = &replies
			m := telegramMessage(tgJoe, 1, "goal")
			m.Date = time.Now().Unix()
			done := bot.handle(context.Background(), []*tgMessage{m})
			if done == tc.retry {
				t.Fatalf("done=%v retry=%v", done, tc.retry)
			}
		})
	}
}

type round20NoopHTTP struct{}

func (round20NoopHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	w.WriteString(`{"ok":true,"result":true}`)
	return w.Result(), nil
}

func TestTelegramRound20ActionFooters(t *testing.T) {
	for _, tc := range []struct {
		block  Block
		footer string
	}{{Block{Type: "undo"}, "Undo: /undo"}, {Block{Type: "confirm", Question: "Apply these changes?"}, "Apply: /yes\nCancel: /no"}} {
		for _, size := range []int{20, 6000} {
			t.Run(fmt.Sprint(tc.block.Type, size), func(t *testing.T) {
				text := renderTelegram([]Block{{Type: "text", Text: strings.Repeat("é", size)}, tc.block})
				text = telegramAccountText(text)
				if len([]rune(text)) > tgMaxText || !strings.HasSuffix(text, tc.footer) {
					t.Fatal("lost action footer")
				}
			})
		}
	}
}

func TestTelegramRound20MinorSave(t *testing.T) {
	for _, energy := range []bool{false, true} {
		t.Run(fmt.Sprint(energy), func(t *testing.T) {
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(17)}})}}
			})
			f, _, api, send := round20Telegram(t, tr)
			send(tgJoe, 1, "/goals")
			send(tgJoe, 2, "I am 17")
			svc, release := f.service(t, f.a.ID)
			defer release()
			ctx := context.Background()
			before, _ := svc.local.db.LocalMeta(ctx, goalSafetyKey)
			requireCode(t, f.do("PUT", "/fuel/goals", f.at, map[string]any{"base_revision": nil, "goals": goals.Doc{Schema: goals.Schema}}), 200)
			stored, _ := svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			requireCode(t, f.do("DELETE", "/fuel/goals", f.at, map[string]any{"base_revision": consumerRevision(stored)}), 200)
			doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "protein_g", Kind: "floor", Value: goals.Value{Abs: gp(80.0)}}}}
			if energy {
				doc.Targets = []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: gp(2000.0)}}}
			}
			raw, _ := json.Marshal(doc)
			send(tgJoe, 3, string(raw))
			send(tgJoe, 4, "/save")
			texts := api.sentTexts()
			last := texts[len(texts)-1]
			if energy {
				if last != goalMinorReply {
					t.Fatal(last)
				}
			} else if !strings.Contains(last, "Goals saved.") {
				t.Fatal(last)
			}
			after, _ := svc.local.db.LocalMeta(ctx, goalSafetyKey)
			if before != after {
				t.Fatal("save or clear changed eligibility")
			}
		})
	}
}
