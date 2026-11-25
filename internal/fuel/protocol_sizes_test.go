package fuel

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolSizes(t *testing.T) {
	s, _ := turnproto.Schema(turnproto.Minimum, nil)
	p, _ := turnproto.ProviderSchema(turnproto.Minimum, nil)
	a, _ := json.Marshal(s)
	b, _ := json.Marshal(p)
	f, r := protocolFixture()
	c := protocolBuildTest(t, f, r)
	ans, _ := json.Marshal(turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: "cx_example", Operations: []turnproto.Operation{executorAdd(c.Context, executorFood("Oats"), "add")}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)})
	compact, _ := protocolProviderContext(r, c.Context)
	t.Logf("schema=%d provider=%d answer=%d empty_account_provider_context=%d", len(a), len(b), len(ans), len(compact))
}

func TestProtocolCompactContextBudget(t *testing.T) {
	for _, n := range []int{0, 10} {
		f, req := protocolFixture()
		f.goals = ProtocolGoalsData{}
		for day := 0; day < 7; day++ {
			date := dateAdd(req.Turn.Date, -day)
			if req.Turn.Date == "" {
				date = dateAdd("2026-11-25", -day)
			}
			d := ProtocolDay{Date: date, ProtocolCollection: protocolCollection([]ProtocolItem{}), Totals: map[string]float64{"kcal": 0, "protein_g": 0}}
			count := n
			if day > 0 {
				count = 10
			}
			for i := 0; i < count; i++ {
				id := fmt.Sprintf("it_%020x", day*10+i)
				it := protocolTestItem(id, "Oats", date, req.Turn.EffectiveAt.Add(time.Duration(-day)*24*time.Hour))
				it.Version = "v" + strings.Repeat("a", 16)
				it.EntryID = fmt.Sprintf("en_%020x", day*10+i/3)
				it.Nutrients["protein_g"] = protocolFloat(10)
				it.Effective.VolumeML = nil
				d.Items = append(d.Items, it)
				d.Totals["kcal"] += 123
				d.Totals["protein_g"] += 10
			}
			f.days[date] = d
		}
		built := protocolBuildTest(t, f, req)
		raw, err := protocolProviderContext(req, built.Context)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("today=%d normal_week=60 compact_context=%d bytes", n, len(raw))
		if len(raw) >= 8*1024 {
			t.Errorf("context exceeds budget: %d", len(raw))
		}
	}
}

func TestProtocolNormalContextBudget(t *testing.T) {
	for _, todayCount := range []int{0, 10} {
		f, req := protocolFixture()
		f.goals.Raw = []byte(`{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":2000},"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":120}},{"metric":"fat_g","kind":"cap","value":{"abs":70}},{"metric":"fiber_g","kind":"floor","value":{"abs":30}}]}`)
		for _, date := range []string{"2026-11-23", "2026-11-24", "2026-11-25"} {
			f.goals.Inputs.Items = append(f.goals.Inputs.Items, ProtocolGoalInput{Date: date})
		}

		req.Turn.TurnID = "en_12345678901234567890"
		req.Turn.ContextID = "cx_12345678901234567890"
		for day := 0; day < 7; day++ {
			date := dateAdd("2026-11-25", -day)
			d := ProtocolDay{Date: date, ProtocolCollection: protocolCollection([]ProtocolItem{}), Totals: map[string]float64{"kcal": 600, "protein_g": 30, "carbs_g": 70, "fat_g": 20, "fiber_g": 8, "sat_fat_g": 3}}
			n := 3
			if day == 0 {
				n = todayCount
			}
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("it_%020x", day*10+i)
				it := protocolTestItem(id, fmt.Sprintf("Food %d", day*10+i), date, req.Turn.EffectiveAt.Add(time.Duration(-day)*24*time.Hour))
				it.Version = "v" + strings.Repeat("a", 16)
				it.EntryID = fmt.Sprintf("en_%020x", day*10+i/3)
				d.Items = append(d.Items, it)
				if len(f.recent.Items) < 20 {
					f.recent.Items = append(f.recent.Items, ProtocolRecent{Key: it.ItemID, Version: it.Version, SourceItemID: it.ItemID, Item: it, LastUse: it.EatenAt})
				}
			}
			f.days[date] = d
		}
		for i := 0; i < 3; i++ {
			for _, role := range []string{"user", "assistant"} {
				f.history.Items = append(f.history.Items, ProtocolHistoryLine{EntryID: fmt.Sprint("history-", i), Role: role, Text: strings.Repeat("text ", 50), At: req.Turn.EffectiveAt.Add(time.Duration(-3+i) * time.Minute)})
			}
		}
		built := protocolBuildTest(t, f, req)
		raw, err := protocolProviderContext(req, built.Context)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("today=%d previous_week_items=18 usual_foods=%d history_lines=6 bytes=%d", todayCount, len(f.recent.Items), len(raw))
		if len(raw) >= 8192 {
			t.Fatal("normal context exceeds budget", len(raw))
		}
		var roundTrip ProtocolContext
		if err := json.Unmarshal(raw, &roundTrip); err != nil {
			t.Fatal(err)
		}
		for i, r := range roundTrip.Recent.Items {
			if r.Item.ItemID != f.recent.Items[i].Item.ItemID {
				t.Fatal("missing recent item reference")
			}
		}
	}
}
