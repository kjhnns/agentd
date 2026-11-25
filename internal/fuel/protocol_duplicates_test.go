package fuel

import (
	"fmt"
	"strings"
	"testing"
	"time"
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
