package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolDuplicateRules(t *testing.T) {
	at := time.Date(2026, 11, 25, 0, 30, 0, 0, time.UTC)
	turn := ProtocolTurn{Date: "2026-11-25", EffectiveAt: at, Via: "app"}
	for _, tc := range []struct {
		name string
		date string
		age  time.Duration
		text string
		want int
	}{
		{"same name", turn.Date, 5 * time.Minute, "rice", 1},
		{"ten minutes inclusive", turn.Date, 10 * time.Minute, "rice", 1},
		{"too old", turn.Date, 10*time.Minute + time.Nanosecond, "rice", 0},
		{"other date", "2026-11-24", time.Minute, "rice", 0},
		{"future", turn.Date, -time.Minute, "rice", 0},
		{"different name", turn.Date, time.Minute, "bread", 0},
		{"shared word", turn.Date, time.Minute, "brown rice", 1},
		{"photo only", turn.Date, time.Minute, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := protocolTestItem("a", "Rice", tc.date, at.Add(-tc.age))
			got, err := BuildProtocolDuplicates([]ProtocolItem{it}, protocolCollection([]ProtocolTelegramTurn{}), tc.text, turn, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Local.Items) != tc.want || got.AdditionsBlocked {
				t.Fatal(got)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		delta time.Duration
		via   string
		want  int
	}{{"minus three", -3 * time.Hour, "app", 1}, {"plus three", 3 * time.Hour, "web", 1}, {"outside", 3*time.Hour + time.Nanosecond, "app", 0}, {"telegram", 0, "telegram", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			turn.Via = tc.via
			tg := ProtocolTelegramTurn{EntryID: "tg", EffectiveAt: at.Add(tc.delta), Outcome: "pending"}
			got, err := BuildProtocolDuplicates(nil, protocolCollection([]ProtocolTelegramTurn{tg}), "", turn, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Telegram.Items) != tc.want {
				t.Fatal(got)
			}
			if tc.want == 1 && got.Telegram.Items[0].Outcome != "pending" {
				t.Fatal("lost pending")
			}
		})
	}
}
func TestProtocolDuplicateLimits(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name               string
		local, tg, padding int
		complete           bool
		blocked            bool
	}{{"24 and 20", 24, 20, 0, true, false}, {"local overflow", 25, 0, 0, true, true}, {"telegram overflow", 0, 21, 0, true, true}, {"bytes", 1, 1, 25 * 1024, true, true}, {"unread local", 0, 0, 0, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			items := []ProtocolItem{}
			for i := 0; i < tc.local; i++ {
				items = append(items, protocolTestItem(fmt.Sprint(i), "rice", "2026-11-25", at.Add(-time.Duration(i)*time.Second)))
			}
			tg := []ProtocolTelegramTurn{}
			for i := 0; i < tc.tg; i++ {
				tg = append(tg, ProtocolTelegramTurn{EntryID: fmt.Sprint(i), EffectiveAt: at, MessageTime: at, Text: strings.Repeat("x", tc.padding)})
			}
			got, err := BuildProtocolDuplicates(items, protocolCollection(tg), "rice", ProtocolTurn{Date: "2026-11-25", EffectiveAt: at, Via: "app"}, tc.complete)
			if err != nil {
				t.Fatal(err)
			}
			if got.AdditionsBlocked != tc.blocked {
				t.Fatal(got)
			}
			if err = protocolSize(got, 24*1024, "duplicates"); err != nil {
				t.Fatal(err)
			}
			if tc.local > 24 && got.Local.OmittedCount != 1 {
				t.Fatal(got)
			}
		})
	}
}

func TestProtocolWriteSummaryOrder(t *testing.T) {
	for _, order := range [][]string{{"a", "b"}, {"b", "a"}} {
		t.Run(strings.Join(order, ""), func(t *testing.T) {
			j := newJournalState()
			at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
			e := Entry{ID: "entry"}
			ops := []Op{}
			for _, id := range order {
				ops = append(ops, Op{ID: id, EntryID: e.ID, State: OpDone, Kind: "original", CreatedAt: at, Data: map[string]any{"item": id}})
			}
			j.apply(journalRec{T: "txn", Entry: &e, Ops: ops})
			for i := 0; i < 20; i++ {
				if got := protocolWriteSummary(&Service{journal: j}, e); got != "original a; original b" {
					t.Fatal(got)
				}
			}
		})
	}
}

type protocolPendingTelegramFake struct {
	turns   ProtocolCollection[ProtocolTelegramTurn]
	account string
	calls   int
	err     error
}

func (f *protocolPendingTelegramFake) ProtocolPendingTelegram(_ context.Context, account string) (ProtocolCollection[ProtocolTelegramTurn], error) {
	f.account = account
	f.calls++
	return f.turns, f.err
}

func TestProtocolPendingTelegramReaderAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name, state, via string
		delta            time.Duration
		journal          bool
		want             bool
	}{
		{"accepted caption", "accepted", "app", 0, false, true},
		{"running caption", "running", "web", 0, false, true},
		{"retry caption", "retry", "app", 0, false, true},
		{"journal pending caption", StatusPending, "app", 0, true, true},
		{"minus three hours", "accepted", "app", -3 * time.Hour, false, true},
		{"plus three hours", "accepted", "app", 3 * time.Hour, false, true},
		{"too old", "accepted", "app", -3*time.Hour - time.Nanosecond, false, false},
		{"too new", "accepted", "app", 3*time.Hour + time.Nanosecond, false, false},
		{"telegram input", "accepted", ViaTelegram, 0, false, false},
		{"finished journal", StatusDone, "app", 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalHarness(t)
			at := time.Date(2026, 11, 25, 0, 30, 0, 0, time.UTC)
			when := at.Add(tc.delta)
			pending := &protocolPendingTelegramFake{turns: protocolCollection([]ProtocolTelegramTurn{})}
			if tc.journal {
				e := Entry{ID: "tg_entry", Via: ViaTelegram, Date: when.Format("2006-01-02"), CreatedAt: when, EatenAt: when, UserText: "rice"}
				if tc.state == StatusPending {
					e.Agent = agentPending
				}
				h.svc.journal.apply(journalRec{T: "txn", Entry: &e})
			} else {
				pending.turns.Items = append(pending.turns.Items, ProtocolTelegramTurn{EntryID: "tg_job_1", MessageTime: when, EffectiveAt: when, Text: "rice", State: tc.state})
			}
			h.svc.o.AccountID = "ac_test"
			r := &ProtocolServiceReader{Service: h.svc, PendingTelegram: pending}
			telegram, err := r.ProtocolTelegram(context.Background(), at)
			if err != nil || pending.account != "ac_test" {
				t.Fatalf("read: %+v %v account=%q", telegram, err, pending.account)
			}
			turn := ProtocolTurn{ContextID: "context", Date: "2026-11-25", ReceivedAt: at, EffectiveAt: at, Via: tc.via, TZ: "UTC", Mode: "auto"}
			dups, err := BuildProtocolDuplicates(nil, telegram, "rice", turn, true)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want {
				if len(dups.Telegram.Items) != 1 {
					t.Fatalf("missing pending turn: %+v", dups)
				}
				tg := dups.Telegram.Items[0]
				if tg.Outcome != "pending" || tg.State != tc.state || tg.Text != "rice" {
					t.Fatalf("lost pending state: %+v", tg)
				}
			}
			c := ProtocolContext{Turn: turn, Message: ProtocolMessage{Text: "rice"}, Duplicates: dups}
			v, err := (&ProtocolExecutor{}).validationContext(context.Background(), ProtocolContextResult{Context: c})
			if err != nil {
				t.Fatal(err)
			}
			v.Dates[turn.Date] = turnproto.DateContext{}
			a := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: v.ID, Operations: []turnproto.Operation{executorAdd(c, executorFood("rice"), "add")}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
			n, issues := turnproto.Validate(a, v)
			if tc.want {
				if n != nil || len(issues) == 0 || issues[0].Code != "duplicate" {
					t.Fatalf("pending allowed an addition or wrong refusal: %+v", issues)
				}
			} else if n == nil {
				t.Fatalf("control addition refused: %+v", issues)
			}
		})
	}
}

func TestProtocolPendingTelegramAvailability(t *testing.T) {
	for _, tc := range []struct {
		name        string
		missing     bool
		unavailable bool
		omitted     int
		err         error
	}{
		{name: "complete"}, {name: "missing", missing: true},
		{name: "unavailable", unavailable: true}, {name: "omitted", omitted: 1},
		{name: "read error", err: errors.New("jobs unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{o: Options{AccountID: "ac_test"}, journal: newJournalState(), feed: &Feed{}}
			pending := &protocolPendingTelegramFake{turns: ProtocolCollection[ProtocolTelegramTurn]{Items: []ProtocolTelegramTurn{}, Complete: tc.omitted == 0, OmittedCount: tc.omitted, Unavailable: tc.unavailable}, err: tc.err}
			r := &ProtocolServiceReader{Service: s, PendingTelegram: pending}
			if tc.missing {
				r.PendingTelegram = nil
			}
			tg, err := r.ProtocolTelegram(context.Background(), time.Now())
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			dups, err := BuildProtocolDuplicates(nil, tg, "rice", ProtocolTurn{Via: "app"}, true)
			if err != nil || dups.AdditionsBlocked != (tc.missing || tc.unavailable || tc.omitted > 0) || dups.OmittedCount != tc.omitted {
				t.Fatalf("availability: %+v %v", dups, err)
			}
		})
	}
}

func TestProtocolPendingTelegramSnapshot(t *testing.T) {
	for _, state := range []string{"accepted", "retry"} {
		t.Run(state, func(t *testing.T) {
			h := newLocalHarness(t)
			at := h.clk.Now()
			pending := &protocolPendingTelegramFake{turns: protocolCollection([]ProtocolTelegramTurn{{EntryID: "tg_job_1", MessageTime: at, Text: "rice", State: state}})}
			r := &ProtocolServiceReader{Service: h.svc, PendingTelegram: pending}
			frozen, close, err := r.protocolSnapshot(context.Background(), r.Readers())
			if err != nil {
				t.Fatal(err)
			}
			defer close()
			pending.turns.Items[0].Text = "changed"
			pending.turns.Items = nil
			for i := 0; i < 2; i++ {
				got, err := frozen.Telegram.ProtocolTelegram(context.Background(), at)
				if err != nil || len(got.Items) != 1 || got.Items[0].Text != "rice" || got.Items[0].Outcome != "pending" || pending.calls != 1 {
					t.Fatalf("unstable jobs: %+v %v calls=%d", got, err, pending.calls)
				}
				got.Items[0].Text = "also changed"
			}
		})
	}
}

func TestProtocolDuplicatePendingOutcomes(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, outcome := range []string{"pending", StatusPending} {
		t.Run(outcome, func(t *testing.T) {
			tg := ProtocolTelegramTurn{EntryID: "tg", Text: "rice", Outcome: outcome, EffectiveAt: at}
			got, err := BuildProtocolDuplicates(nil, protocolCollection([]ProtocolTelegramTurn{tg}), "rice", ProtocolTurn{EffectiveAt: at, Via: "app"}, true)
			if err != nil || len(got.Telegram.Items) != 1 || got.Telegram.Items[0].Outcome != "pending" {
				t.Fatalf("pending normalization: %+v %v", got, err)
			}
			if outcome == StatusPending && got.Telegram.Items[0].State != outcome {
				t.Fatal("lost original state")
			}
		})
	}
}

func TestProtocolRelogServingPhrases(t *testing.T) {
	for _, tc := range []struct {
		text, name string
		valid      bool
	}{
		{"the usual skyr", "Plain low-fat skyr", true},
		{"the usual skyr again", "Plain low-fat skyr", true},
		{"skyr again", "Plain low-fat skyr", true},
		{"a second cappuccino", "Cappuccino", true},
		{"and I had a second cappuccino", "Cappuccino", true},
		{"another cappuccino", "Cappuccino", true},
		{"not another cappuccino", "Cappuccino", false},
		{"never skyr again", "Plain low-fat skyr", false},
		{"a second cappuccino", "Plain low-fat skyr", false},
		{"another licorice", "Rice", false},
	} {
		t.Run(tc.text+"/"+tc.name, func(t *testing.T) {
			span := protocolServingSpan(tc.text, tc.name)
			if (span != "") != tc.valid || span != "" && !strings.Contains(tc.text, span) {
				t.Fatalf("serving span %q", span)
			}
		})
	}
}
