package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestTelegramGoalsLifecycle(t *testing.T) {
	for _, ending := range []string{"save", "words", "done", "expired", "revision", "unsafe", "restart save", "busy save"} {
		t.Run(ending, func(t *testing.T) {
			ctx := context.Background()
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer = true
				o.Commit = TelegramAccountCommit
				o.ProtocolProvider = "test"
				o.ProtocolModel = "test"
				o.ProtocolTransport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					calls++
					if c.Message == "yes" {
						return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: c.Proposal.ID})}}
					}
					if len([]rune(c.Message)) != 3000 {
						t.Errorf("goals text length=%d", len([]rune(c.Message)))
					}
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk("aim")}}
				})
			})
			code, err := f.store.CreateLinkCode(ctx, f.a.ID, accounts.PurposeTelegram)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.store.RedeemTelegramCode(ctx, code, tgJoe); err != nil {
				t.Fatal(err)
			}
			api := newFakeTG(t)
			now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
			opts := TelegramOptions{Token: tgTok, StateDir: f.cfg.AccountsRoot, API: "http://telegram.test", Client: api.client, DisableGauges: true, Now: func() time.Time { return now }}
			cfg := f.h.TelegramOptions()
			cfg.LinkCommits = true
			cfg.Links, err = f.h.TelegramLinks()
			if err != nil {
				t.Fatal(err)
			}
			b, err := NewTelegramAccountsBot(opts, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { b.Close() }()
			send := func(n int64, text string) {
				m := telegramMessage(tgJoe, n, text)
				m.Date = now.Unix()
				telegramAccept(t, b, n, m)
				if !b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatalf("job %d failed", n)
				}
			}
			mode := func() bool {
				id, v, err := f.h.lifecycle.LinkVersion(ctx, tgJoe)
				if err != nil {
					t.Fatal(err)
				}
				active, err := f.h.lifecycle.TelegramGoalsMode(ctx, tgJoe, id, v)
				if err != nil {
					t.Fatal(err)
				}
				return active
			}
			// Accept the next text before the mode command executes.
			for n, text := range []string{"/goals", strings.Repeat("x", 3000)} {
				m := telegramMessage(tgJoe, int64(n+1), text)
				m.Date = now.Unix()
				telegramAccept(t, b, int64(n+1), m)
			}
			jobs, err := b.pending(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, j := range jobs {
				if !b.execute(ctx, j) {
					t.Fatal("queued job failed")
				}
			}
			if !mode() || calls != 1 {
				t.Fatal("mode or text dispatch failed", mode(), calls, api.sentTexts())
			}
			b.Close()
			b, err = NewTelegramAccountsBot(opts, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if !mode() {
				t.Fatal("mode lost on restart")
			}
			send(3, `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":100}}]}`)
			texts := api.sentTexts()
			if !strings.Contains(texts[len(texts)-1], "/save") || !strings.Contains(texts[len(texts)-1], "/done") || !strings.Contains(texts[len(texts)-1], "100") {
				t.Fatalf("proposal: %v", texts)
			}
			svc, release := f.service(t, f.a.ID)
			defer release()
			if len(svc.journal.Entries()) != 0 {
				t.Fatal("goals appeared in food journal")
			}
			before, err := f.store.GetUsage(ctx, f.a.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil {
				t.Fatal(err)
			}
			if before.Turns != 2 {
				t.Fatalf("quota=%+v", before)
			}
			if ending == "unsafe" {
				f.ownerWrite(t, svc, func() error {
					raw, err := svc.local.db.LocalMeta(ctx, goalProposalKey)
					if err != nil {
						return err
					}
					var proposal ProtocolGoalsProposal
					if err = json.Unmarshal([]byte(raw), &proposal); err != nil {
						return err
					}
					proposal.Document = json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":500}}]}`)
					rawBytes, err := json.Marshal(proposal)
					if err != nil {
						return err
					}
					return svc.local.db.SetLocalMeta(ctx, goalProposalKey, string(rawBytes))
				})
			}
			f.h.cfg.QuotaTurnsDay = 3
			if ending == "expired" {
				svc.o.Now = func() time.Time { return now.Add(25 * time.Hour) }
				now = now.Add(25 * time.Hour)
			}
			if ending == "revision" {
				requireCode(t, f.do(http.MethodPut, "/fuel/goals", f.at, map[string]any{"base_revision": nil, "goals": map[string]any{"schema": "fuel.goals/1"}}), 200)
			}
			command := "/save"
			if ending == "words" {
				command = "yes"
			}
			if ending == "done" {
				command = "/done"
			}
			if ending == "busy save" {
				svc.o.BusyWait = time.Millisecond
				for i := 0; i < cap(svc.slots); i++ {
					svc.slots <- struct{}{}
				}
				m := telegramMessage(tgJoe, 4, command)
				m.Date = now.Unix()
				telegramAccept(t, b, 4, m)
				if b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("save bypassed account concurrency limit")
				}
				usage, err := f.store.GetUsage(ctx, f.a.ID, time.Now().UTC().Format("2006-01-02"))
				if err != nil || usage.Turns != 2 {
					t.Fatal("busy save consumed quota", usage, err)
				}
				for len(svc.slots) > 0 {
					<-svc.slots
				}
				if !b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("save failed after slot release")
				}
			} else if ending == "restart save" {
				if _, err = b.db.Exec(`CREATE TRIGGER lose_work BEFORE UPDATE OF work_done ON telegram_jobs BEGIN SELECT RAISE(ABORT,'lost work'); END`); err != nil {
					t.Fatal(err)
				}
				m := telegramMessage(tgJoe, 4, command)
				m.Date = now.Unix()
				telegramAccept(t, b, 4, m)
				if b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("work receipt should fail")
				}
				if mode() {
					t.Fatal("successful save did not leave mode")
				}
				if _, err = b.db.Exec("DROP TRIGGER lose_work"); err != nil {
					t.Fatal(err)
				}
				b.Close()
				b, err = NewTelegramAccountsBot(opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if !b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("save replay failed")
				}
			} else {
				send(4, command)
			}
			wantMode := ending == "expired" || ending == "revision" || ending == "unsafe"
			if mode() != wantMode {
				t.Fatalf("mode=%v want=%v replies=%v", mode(), wantMode, api.sentTexts())
			}
			doc, _, err := svc.consumerGoals(ctx)
			if err != nil {
				t.Fatal(err)
			}
			saved := ending == "save" || ending == "words" || ending == "restart save" || ending == "busy save"
			if saved && (doc == nil || len(doc.Targets) != 1) {
				t.Fatalf("goals not saved: %+v, replies=%v", doc, api.sentTexts())
			}
			after, err := f.store.GetUsage(ctx, f.a.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil {
				t.Fatal(err)
			}
			wantTurns := 3
			if ending == "done" {
				wantTurns = 2
			}
			if after.Turns != wantTurns {
				t.Fatalf("quota after ending=%+v want=%d", after, wantTurns)
			}
			if saved {
				// The next goals turn cannot exceed the shared quota.
				send(5, "/goals")
				m := telegramMessage(tgJoe, 6, "another goal")
				m.Date = now.Unix()
				telegramAccept(t, b, 6, m)
				if !b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("over-quota refusal did not complete")
				}
				send(7, "/done")
				if mode() {
					t.Fatal("quota refusal trapped goals mode")
				}
			}
			if (ending == "done" || ending == "unsafe") && doc != nil {
				t.Fatal("done saved proposal")
			}
		})
	}
}

func TestTelegramGoalsMediaAndLimits(t *testing.T) {
	for _, kind := range []string{"photo", "document", "voice", "oversize", "text"} {
		t.Run(kind, func(t *testing.T) {
			api := newFakeTG(t)
			calls := 0
			b := NewTelegramBot(TelegramOptions{Token: tgTok, API: "http://telegram.test", Client: api.client, DisableGauges: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Fatal(err)
				}
				if r.FormValue("mode") != "goals" || len([]rune(r.FormValue("text"))) != 16000 {
					t.Fatal("wrong goals payload")
				}
				writeJSON(w, 200, LogResponse{Status: StatusDone, Blocks: []Block{textBlock("Question?")}})
			})})
			b.accountMode = true
			b.goalsMode = true
			m := telegramMessage(tgJoe, 1, strings.Repeat("x", 16000))
			switch kind {
			case "photo":
				_ = json.Unmarshal([]byte(`{"photo":[{"file_id":"private"}]}`), m)
			case "document":
				_ = json.Unmarshal([]byte(`{"document":{"file_id":"private","mime_type":"image/jpeg"}}`), m)
			case "voice":
				m.Voice = &tgFile{FileID: "private"}
			case "oversize":
				m.Text += "x"
			}
			if !b.handle(context.Background(), []*tgMessage{m}) {
				t.Fatal("message retried")
			}
			want := 0
			if kind == "text" {
				want = 1
			}
			if calls != want {
				t.Fatalf("HTTP calls=%d want=%d", calls, want)
			}
			if kind == "photo" || kind == "document" {
				if got := api.sentTexts(); len(got) != 1 || got[0] != "Goals mode accepts text only; send /done to log a photo." {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestTelegramGoalsSaveCommand(t *testing.T) {
	for _, proposal := range []string{"current", "stale", "missing"} {
		t.Run(proposal, func(t *testing.T) {
			c := ProtocolGoalsContext{ContextID: "ctx"}
			want := "missing-proposal"
			if proposal == "current" {
				c.Proposal = &ProtocolGoalsProposal{ID: "current"}
				want = "current"
			}
			if proposal == "stale" {
				c.StaleProposalID = "stale"
				want = "missing-proposal"
			}
			raw, _ := json.Marshal(c)
			answer, _, err := (telegramSaveTransport{}).Call(context.Background(), TransportRequest{Context: raw})
			if err != nil {
				t.Fatal(err)
			}
			a, err := turnproto.DecodeGoals(answer)
			if err != nil || len(a.Operations) != 1 || a.Operations[0].Kind != "accept_proposal" || a.Operations[0].Payload.ProposalID != want {
				t.Fatal(fmt.Sprint(a), err)
			}
		})
	}
}

func TestTelegramGoalsLinkFence(t *testing.T) {
	for _, change := range []string{"disabled", "relinked", "consumer off", "consumer off done", "during turn"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			var alter func()
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer = change != "consumer off"
				o.Commit = TelegramAccountCommit
				o.ProtocolProvider = "test"
				o.ProtocolModel = "test"
				o.ProtocolTransport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					calls++
					if alter != nil {
						alter()
					}
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk("aim")}}
				})
			})
			link := func(id string) {
				code, err := f.store.CreateLinkCode(ctx, id, accounts.PurposeTelegram)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.store.RedeemTelegramCode(ctx, code, tgJoe); err != nil {
					t.Fatal(err)
				}
			}
			link(f.a.ID)
			cfg := f.h.TelegramOptions()
			cfg.LinkCommits = true
			var err error
			cfg.Links, err = f.h.TelegramLinks()
			if err != nil {
				t.Fatal(err)
			}
			api := newFakeTG(t)
			now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
			b, err := NewTelegramAccountsBot(TelegramOptions{Token: tgTok, StateDir: f.cfg.AccountsRoot, API: "http://telegram.test", Client: api.client, DisableGauges: true, Now: func() time.Time { return now }}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			accept := func(n int64, text string) {
				m := telegramMessage(tgJoe, n, text)
				m.Date = now.Unix()
				telegramAccept(t, b, n, m)
			}
			accept(1, "/goals")
			if change == "disabled" {
				if err := f.h.lifecycle.Disable(ctx, f.a.ID); err != nil {
					t.Fatal(err)
				}
			}
			if change == "relinked" {
				link(f.b.ID)
			}
			if !b.execute(ctx, telegramOnlyJob(t, b)) {
				t.Fatal("command failed")
			}
			if change == "consumer off done" {
				svc, release := f.service(t, f.a.ID)
				svc.o.Consumer = false
				release()
				accept(2, "/done")
				if !b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("done could not clear disabled goals mode")
				}
			}
			if change == "during turn" {
				accept(2, "set goals")
				alter = func() { link(f.b.ID) }
				if !b.execute(ctx, telegramOnlyJob(t, b)) {
					t.Fatal("stale turn did not terminate")
				}
				svc, release := f.service(t, f.a.ID)
				defer release()
				raw, err := svc.local.db.LocalMeta(ctx, goalDraftKey)
				if err != nil || raw != "" {
					t.Fatal("stale link wrote draft", raw, err)
				}
			}
			wantCalls := 0
			if change == "during turn" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatal("unexpected model calls", calls)
			}
			if change != "disabled" {
				id, v, err := f.h.lifecycle.LinkVersion(ctx, tgJoe)
				if err != nil {
					t.Fatal(err)
				}
				active, err := f.h.lifecycle.TelegramGoalsMode(ctx, tgJoe, id, v)
				if err != nil || active {
					t.Fatal("mode followed stale or disabled identity", active, err)
				}
			}
		})
	}
}
