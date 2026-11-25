package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type protocolFake struct {
	days     map[string]ProtocolDay
	recent   ProtocolCollection[ProtocolRecent]
	staples  ProtocolCollection[ProtocolStaple]
	history  ProtocolCollection[ProtocolHistoryLine]
	plans    ProtocolCollection[ProtocolPlan]
	goals    ProtocolGoalsData
	telegram ProtocolCollection[ProtocolTelegramTurn]
	sets     map[string][]string
	images   map[string][]byte
	reads    []string
	fail     string
}

func (f *protocolFake) ProtocolDay(_ context.Context, d string) (ProtocolDay, error) {
	if f.fail == d {
		return ProtocolDay{}, errors.New("unread")
	}
	if day, ok := f.days[d]; ok {
		return day, nil
	}
	return ProtocolDay{Date: d, ProtocolCollection: protocolCollection([]ProtocolItem{}), Totals: map[string]float64{}, Unknown: map[string]int{}}, nil
}
func (f *protocolFake) ProtocolRecent(context.Context) (ProtocolCollection[ProtocolRecent], error) {
	return f.recent, nil
}
func (f *protocolFake) ProtocolStaples(context.Context) (ProtocolCollection[ProtocolStaple], error) {
	return f.staples, nil
}
func (f *protocolFake) ProtocolHistory(context.Context, time.Time) (ProtocolCollection[ProtocolHistoryLine], error) {
	return f.history, nil
}
func (f *protocolFake) ProtocolPlans(context.Context) (ProtocolCollection[ProtocolPlan], error) {
	return f.plans, nil
}
func (f *protocolFake) ProtocolGoals(context.Context, string) (ProtocolGoalsData, error) {
	return f.goals, nil
}
func (f *protocolFake) ProtocolTelegram(context.Context, time.Time) (ProtocolCollection[ProtocolTelegramTurn], error) {
	return f.telegram, nil
}
func (f *protocolFake) ProtocolPhotoSet(_ context.Context, e string) ([]string, error) {
	if f.fail == e {
		return nil, errors.New("missing set")
	}
	return f.sets[e], nil
}
func (f *protocolFake) ProtocolPhoto(_ context.Context, id string) ([]byte, error) {
	f.reads = append(f.reads, id)
	return f.images[id], nil
}
func (f *protocolFake) readers() ProtocolReaders {
	return ProtocolReaders{Days: f, Recent: f, Staples: f, History: f, Plans: f, Goals: f, Telegram: f, Photos: f}
}
func protocolFixture() (*protocolFake, ProtocolContextRequest) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	f := &protocolFake{days: map[string]ProtocolDay{}, recent: protocolCollection([]ProtocolRecent{}), staples: protocolCollection([]ProtocolStaple{}), history: protocolCollection([]ProtocolHistoryLine{}), plans: protocolCollection([]ProtocolPlan{}), telegram: protocolCollection([]ProtocolTelegramTurn{}), sets: map[string][]string{}, images: map[string][]byte{}}
	f.goals = ProtocolGoalsData{Revision: "g1", Legacy: &ProtocolLegacyGoals{Date: "2026-11-25", Macros: []MacroState{{Key: "protein_g", Target: protocolNumber(160)}}}, Inputs: protocolCollection([]ProtocolGoalInput{})}
	req := ProtocolContextRequest{Turn: ProtocolTurn{TurnID: "turn", ContextID: "ctx", StateRevision: "rev", ReceivedAt: at, EffectiveAt: at, TZ: "Europe/Zurich", Mode: "auto", Via: "app", Provider: "openai", Model: "test"}, Message: ProtocolMessage{Text: "hello"}}
	return f, req
}
func protocolBuildTest(t *testing.T, f *protocolFake, req ProtocolContextRequest) ProtocolContextResult {
	t.Helper()
	out, err := BuildProtocolContext(context.Background(), f.readers(), req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func TestProtocolContextBlocks(t *testing.T) {
	f, req := protocolFixture()
	item := protocolTestItem("a", "Rice", "2026-11-25", req.Turn.EffectiveAt.Add(-time.Minute))
	item.Changes = protocolCollection([]string{"1", "2", "3", "4", "5"})
	f.days[item.RecordDate] = ProtocolDay{Date: item.RecordDate, ProtocolCollection: protocolCollection([]ProtocolItem{item}), Totals: map[string]float64{"kcal": 123}, Unknown: map[string]int{"sugar_g": 1}}
	f.recent.Items = []ProtocolRecent{{Key: "rice", Version: "pinned", SourceItemID: "a", Item: item, LastUse: item.EatenAt}}
	f.staples.Items = []ProtocolStaple{{Staple: Staple{Key: "rice", Aliases: []string{"rice"}, DefaultG: 100}}}
	f.history.Items = []ProtocolHistoryLine{{EntryID: "a", Role: "user", Text: "rice", At: item.CreatedAt}}
	f.plans.Items = []ProtocolPlan{{ID: "plan", Version: "pv", CreatedAt: item.CreatedAt, Consumable: true, Items: []turnproto.Food{{Item: "rice", Custom: map[string]*float64{"x_servings": protocolNumber(.04)}}}}}
	req.Message.Text = "rice"
	req.PlanReference = true
	out := protocolBuildTest(t, f, req)
	c := out.Context
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"schema", c.Schema == ProtocolContextSchema},
		{"turn", c.Turn.Profile == "minimum" && c.Turn.GoalsRevision == "g1" && c.Turn.Date == "2026-11-25"},
		{"message", c.Message.Text == "rice"},
		{"legacy", c.Goals.Legacy && c.Goals.RequiresSetup && *c.Goals.LegacyTargets.Macros[0].Target == 160},
		{"days", len(c.Days.Items) == 2 && c.Days.Items[0].Totals["kcal"] == 123},
		{"changes", len(c.Days.Items[0].Items[0].Changes.Items) == 4 && c.Days.Items[0].Items[0].Changes.OmittedCount == 1},
		{"selector", len(c.Selectors.Items) == 1 && c.Selectors.Items[0].CandidateItemIDs[0] == "a"},
		{"recent", c.Recent.Items[0].Version == "pinned" && *c.Recent.Items[0].Item.Custom["x_servings"] == .04},
		{"staples", len(c.Staples.Items) == 1},
		{"history", len(c.History.Items) == 1},
		{"plans", c.Plans.DefaultPlanID == "plan" && *c.Plans.Items[0].Items[0].Custom["x_servings"] == .04},
		{"duplicates", len(c.Duplicates.Local.Items) == 1},
		{"sources", c.Sources.Unavailable && !c.Sources.Complete && len(c.Sources.Items) == 0},
		{"photos", len(c.Photos.Items) == 0 && len(c.Photos.Sets.Items) == 1 && c.Photos.Sets.Items[0].Availability == "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ok {
				t.Fatalf("block failed: %+v", c)
			}
		})
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(out.JSON, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire) != 13 {
		t.Fatalf("wire block count: %d", len(wire))
	}
}
func TestProtocolContextGoals(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*protocolFake, *ProtocolContextRequest)
		bad  bool
	}{
		{"evaluated", func(f *protocolFake, r *ProtocolContextRequest) {
			doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "protein_g", Kind: "floor", Value: goals.Value{Abs: protocolNumber(100)}}}}
			f.goals.Raw, _ = json.Marshal(doc)
			f.goals.Inputs = protocolCollection([]ProtocolGoalInput{{Date: "2026-11-23"}, {Date: "2026-11-24"}, {Date: "2026-11-25", Intake: map[string]float64{"protein_g": 25}}})
		}, false},
		{"invalid", func(f *protocolFake, r *ProtocolContextRequest) { f.goals.Raw = []byte(`{"schema":"wrong"}`) }, true},
		{"oversize before parse", func(f *protocolFake, r *ProtocolContextRequest) { f.goals.Raw = []byte(strings.Repeat(" ", 64*1024+1)) }, true},
		{"revision changed", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.GoalsRevision = "g2" }, true},
		{"no inputs", func(f *protocolFake, r *ProtocolContextRequest) { f.goals.Raw = []byte(`{"schema":"fuel.goals/1"}`) }, true},
		{"no targets", func(f *protocolFake, r *ProtocolContextRequest) { f.goals.Legacy = nil; f.goals.Revision = "" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			tc.mut(f, &req)
			out, err := BuildProtocolContext(context.Background(), f.readers(), req)
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
			if tc.name == "evaluated" {
				g := out.Context.Goals
				if g.Legacy || g.Result.States[0].Consumed != 25 || *g.Result.States[0].Target != 100 {
					t.Fatal(g)
				}
			}
		})
	}
}
func TestProtocolRequiredLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*protocolFake, *ProtocolContextRequest)
		bad  bool
	}{
		{"2000 text", func(f *protocolFake, r *ProtocolContextRequest) { r.Message.Text = strings.Repeat("é", 2000) }, false},
		{"2001 text", func(f *protocolFake, r *ProtocolContextRequest) { r.Message.Text = strings.Repeat("é", 2001) }, true},
		{"12000 transcript", func(f *protocolFake, r *ProtocolContextRequest) { r.Message.Transcript = strings.Repeat("é", 12000) }, false},
		{"12001 transcript", func(f *protocolFake, r *ProtocolContextRequest) { r.Message.Transcript = strings.Repeat("é", 12001) }, true},
		{"message bytes", func(f *protocolFake, r *ProtocolContextRequest) { r.Message.Transcript = strings.Repeat("\x01", 12000) }, true},
		{"turn bytes", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.Model = strings.Repeat("x", 2048) }, true},
		{"instructions edge", func(f *protocolFake, r *ProtocolContextRequest) { r.TrustedInstructions = strings.Repeat("x", 12*1024) }, false},
		{"instructions overflow", func(f *protocolFake, r *ProtocolContextRequest) {
			r.TrustedInstructions = strings.Repeat("x", 12*1024+1)
		}, true},
		{"goals block", func(f *protocolFake, r *ProtocolContextRequest) {
			f.goals.Legacy.Macros[0].Label = strings.Repeat("x", 80*1024)
		}, true},
		{"profile", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.Profile = "full" }, true},
		{"invalid zone", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.TZ = "bad" }, true},
		{"wrong day", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.Date = "2026-11-24" }, true},
		{"bad mode", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.Mode = "ask" }, true},
		{"bad via", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.Via = "unknown" }, true},
		{"no identity", func(f *protocolFake, r *ProtocolContextRequest) { r.Turn.ContextID = "" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			tc.mut(f, &req)
			_, err := BuildProtocolContext(context.Background(), f.readers(), req)
			if (err != nil) != tc.bad {
				t.Fatalf("bad=%v err=%v", tc.bad, err)
			}
		})
	}
}
func TestProtocolDayBounds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		n        int
		padding  int
		selected bool
		bad      bool
	}{{"60", 60, 0, false, false}, {"61", 61, 0, false, false}, {"bytes", 4, 30 * 1024, false, false}, {"selected too big", 1, 100 * 1024, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			items := []ProtocolItem{}
			for i := 0; i < tc.n; i++ {
				it := protocolTestItem(fmt.Sprintf("i%03d", i), "food"+strings.Repeat("x", tc.padding), "2026-11-25", req.Turn.EffectiveAt.Add(time.Duration(i)*time.Second))
				items = append(items, it)
			}
			f.days["2026-11-25"] = ProtocolDay{Date: "2026-11-25", ProtocolCollection: protocolCollection(items), Totals: map[string]float64{"kcal": 99999}}
			if tc.selected {
				req.SelectedItemIDs = []string{items[0].ItemID}
			}
			out, err := BuildProtocolContext(context.Background(), f.readers(), req)
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
			if tc.bad {
				return
			}
			d := out.Context.Days.Items[0]
			if d.Totals["kcal"] != 99999 {
				t.Fatal("truncated totals")
			}
			if len(d.Items) > 60 {
				t.Fatal(len(d.Items))
			}
			if tc.n == 61 && d.Items[0].ItemID != "i001" {
				t.Fatal("did not drop oldest")
			}
			if tc.padding > 0 && d.Complete {
				t.Fatal("missing truncation marker")
			}
		})
	}
	for _, tc := range []struct {
		name        string
		dates       []string
		fail        string
		unavailable bool
		omitted     int
	}{{"extra dates", []string{"2026-11-23", "2026-11-22", "2026-11-21"}, "", false, 1}, {"failed read", nil, "2026-11-25", true, 0}, {"old", []string{"2026-01-01"}, "", true, 0}, {"future", []string{"2026-11-26"}, "", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			req.Dates = tc.dates
			f.fail = tc.fail
			out := protocolBuildTest(t, f, req)
			unavailable := false
			for _, d := range out.Context.Days.Items {
				unavailable = unavailable || d.Unavailable
				if d.Unavailable && d.Totals != nil {
					t.Fatal("unavailable zero total")
				}
			}
			if unavailable != tc.unavailable || out.Context.Days.OmittedCount != tc.omitted {
				t.Fatal(out.Context.Days)
			}
		})
	}
}
func TestProtocolCollectionLimits(t *testing.T) {
	for _, tc := range []struct {
		name           string
		count, padding int
		wantOmitted    bool
	}{{"count", 45, 0, true}, {"bytes", 5, 10 * 1024, true}, {"within", 1, 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			for i := 0; i < tc.count; i++ {
				id := fmt.Sprint(i)
				it := protocolTestItem(id, "n"+strings.Repeat("x", tc.padding), "2026-11-25", req.Turn.EffectiveAt.Add(time.Duration(i)*time.Second))
				f.recent.Items = append(f.recent.Items, ProtocolRecent{Key: id, Version: "v", SourceItemID: id, Item: it, LastUse: it.EatenAt})
				f.staples.Items = append(f.staples.Items, ProtocolStaple{Staple: Staple{Key: id, Aliases: []string{strings.Repeat("x", tc.padding)}}})
				f.history.Items = append(f.history.Items, ProtocolHistoryLine{EntryID: id + strings.Repeat("x", tc.padding), Text: strings.Repeat("界", 401), Writes: strings.Repeat("x", tc.padding), At: it.EatenAt})
			}
			out := protocolBuildTest(t, f, req)
			c := out.Context
			for _, v := range []struct {
				name     string
				complete bool
				n, max   int
			}{{"recent", c.Recent.Complete, len(c.Recent.Items), 25}, {"staples", c.Staples.Complete, len(c.Staples.Items), 40}, {"history", c.History.Complete, len(c.History.Items), 16}} {
				if v.complete == tc.wantOmitted || v.n > v.max {
					t.Fatalf("%s: %+v", v.name, v)
				}
			}
			for _, l := range c.History.Items {
				if len([]rune(l.Text)) > 400 || !l.Truncated {
					t.Fatal(l)
				}
			}
		})
	}
}
func TestProtocolHistoryClinicalAndStaplesPriority(t *testing.T) {
	f, req := protocolFixture()
	req.Message.Text = "special"
	f.history.Items = []ProtocolHistoryLine{{EntryID: "clinical", Role: "user", Text: "secret"}, {EntryID: "clinical", Role: "fuel", Clinical: true}, {EntryID: "safe", Role: "user", Text: "rice"}}
	for i := 0; i < 41; i++ {
		f.staples.Items = append(f.staples.Items, ProtocolStaple{Staple: Staple{Key: fmt.Sprintf("s%02d", i)}})
	}
	f.staples.Items[40].Aliases = []string{"special"}
	out := protocolBuildTest(t, f, req)
	if len(out.Context.History.Items) != 1 || out.Context.History.Items[0].EntryID != "safe" {
		t.Fatal(out.Context.History)
	}
	if out.Context.Staples.Items[0].Key != "s40" {
		t.Fatal(out.Context.Staples.Items)
	}
}
func TestProtocolPlans(t *testing.T) {
	for _, tc := range []struct {
		name       string
		n          int
		selected   string
		reference  bool
		want       string
		incomplete bool
		huge       bool
		bad        bool
	}{{"unique", 1, "", true, "p0", false, false, false}, {"no reference", 1, "", false, "", false, false, false}, {"ambiguous", 2, "", true, "", false, false, false}, {"selected", 5, "p0", true, "p0", false, false, false}, {"incomplete", 1, "", true, "", true, false, false}, {"oversize selected", 1, "p0", true, "", false, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			req.SelectedPlanID = tc.selected
			req.PlanReference = tc.reference
			for i := 0; i < tc.n; i++ {
				f.plans.Items = append(f.plans.Items, ProtocolPlan{ID: fmt.Sprintf("p%d", i), Version: "v", Consumable: true, CreatedAt: req.Turn.EffectiveAt.Add(time.Duration(i) * time.Second)})
			}
			f.plans.Complete = !tc.incomplete
			if tc.huge {
				f.plans.Items[0].SourceMessage = strings.Repeat("x", 24*1024)
			}
			out, err := BuildProtocolContext(context.Background(), f.readers(), req)
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
			if tc.bad {
				return
			}
			p := out.Context.Plans
			if p.DefaultPlanID != tc.want || len(p.Items) > 3 {
				t.Fatal(p)
			}
			if tc.n > 3 && p.OmittedCount != 2 {
				t.Fatal(p)
			}
		})
	}
}
func TestProtocolWholeContextLimit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		history, recent bool
		fail            bool
	}{{"history then recent", true, true, false}, {"required too large", false, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			c := protocolBuildTest(t, f, req).Context
			c.Goals.LegacyTargets.Macros[0].Label = strings.Repeat("g", 79*1024)
			c.Days.Items[0].Items = []ProtocolItem{{Name: strings.Repeat("d", 94*1024)}}
			c.Staples.Items = []ProtocolStaple{{Staple: Staple{Key: strings.Repeat("s", 15*1024)}}}
			c.Plans.Items = []ProtocolPlan{{ID: "p", SourceMessage: strings.Repeat("p", 23*1024)}}
			c.Duplicates.Telegram.Items = []ProtocolTelegramTurn{{Text: strings.Repeat("t", 23*1024)}}
			if tc.history {
				c.History.Items = []ProtocolHistoryLine{{Text: strings.Repeat("h", 15*1024)}}
			}
			if tc.recent {
				c.Recent.Items = []ProtocolRecent{{Item: ProtocolItem{Name: strings.Repeat("r", 23*1024)}}}
			}
			if tc.fail {
				c.Message.Transcript = strings.Repeat("m", 30*1024)
			}
			err := protocolFitContext(&c)
			if (err != nil) != tc.fail {
				t.Fatal(err)
			}
			if !tc.fail && (len(c.History.Items) != 0 || len(c.Recent.Items) != 0) {
				t.Fatal("wrong whole-context truncation order")
			}
		})
	}
}
func TestProtocolRealService(t *testing.T) {
	for _, mode := range []string{"legacy", "local"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarnessMode(t, true, func(o *Options) {
				if mode == "local" {
					o.StoreMode = "local"
				}
				if err := os.WriteFile(o.TargetsFile, []byte(v2()), 0600); err != nil {
					t.Fatal(err)
				}
			})
			h.svc.Stop()
			for i := 0; i < 2; i++ {
				rec := h.logText(fmt.Sprintf("protocol-fixture-%d", i), "skyr and walnuts")
				if rec.Code != 200 {
					t.Fatalf("%d %s", rec.Code, rec.Body)
				}
			}
			_, req := protocolFixture()
			req.Turn.ReceivedAt = h.clk.Now()
			req.Turn.EffectiveAt = h.clk.Now()
			req.Message.Text = "hello"
			r := &ProtocolServiceReader{Service: h.svc}
			before := len(h.svc.journal.Ops())
			out, err := BuildProtocolContext(context.Background(), r.Readers(), req)
			if mode != "local" {
				if err == nil {
					t.Fatal("remote reads cannot supply one snapshot")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Context.Days.Items[0].Items) != 4 || !out.Context.Goals.Legacy || len(out.Context.Recent.Items) != 2 {
				t.Fatalf("days=%+v recent=%+v", out.Context.Days, out.Context.Recent)
			}
			if len(h.svc.journal.Ops()) != before {
				t.Fatal("context wrote journal")
			}
			for _, it := range out.Context.Days.Items[0].Items {
				if it.Version == "" || it.EntryID == "" || it.Base.PortionG == nil {
					t.Fatalf("missing data: %+v", it)
				}
			}
		})
	}
}

func TestProtocolUploadLimits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		bytes, audio int64
		duration     time.Duration
		bad          bool
	}{
		{"body edge", 24 << 20, 0, 0, false}, {"body over", 24<<20 + 1, 0, 0, true},
		{"audio edge", 10 << 20, 10 << 20, 120 * time.Second, false}, {"audio bytes over", 0, 10<<20 + 1, 0, true},
		{"audio duration over", 0, 0, 120*time.Second + 1, true}, {"negative size", -1, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			req.UploadBytes = tc.bytes
			req.AudioBytes = tc.audio
			req.AudioDuration = tc.duration
			_, err := BuildProtocolContext(context.Background(), f.readers(), req)
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
		})
	}
}

func TestProtocolReaderDoesNotMutateSources(t *testing.T) {
	f, req := protocolFixture()
	req.Message.Text = "rice"
	a := protocolTestItem("v:imported", "rice", "2026-11-25", req.Turn.EffectiveAt)
	a.EntryID = "imported_entry"
	a.PhotoEntryID = "imported_entry"
	b := protocolTestItem("b", "beans", "2026-11-25", req.Turn.EffectiveAt.Add(-time.Hour))
	f.days[a.RecordDate] = ProtocolDay{Date: a.RecordDate, ProtocolCollection: protocolCollection([]ProtocolItem{a, b})}
	f.recent.Items = []ProtocolRecent{{Key: "b", Version: "v", SourceItemID: "b", Item: b, LastUse: a.EatenAt}, {Key: "a", Version: "v", SourceItemID: "a", Item: a, LastUse: b.EatenAt}}
	f.staples.Items = []ProtocolStaple{{Staple: Staple{Key: "b"}}, {Staple: Staple{Key: "a"}}}
	req.SelectedItemIDs = []string{"v:imported"}
	before, _ := json.Marshal(f.days)
	out := protocolBuildTest(t, f, req)
	after, _ := json.Marshal(f.days)
	if string(before) != string(after) || f.recent.Items[0].Key != "b" || f.staples.Items[0].Key != "b" {
		t.Fatal("mutated reader data")
	}
	if out.ItemKeys[out.Context.Selectors.Items[0].CandidateItemIDs[0]] != "v:imported" {
		t.Fatal("missing external identity mapping")
	}
	// The fake recent item intentionally carries an external ID; the day never does.
	dayJSON, _ := json.Marshal(out.Context.Days)
	if strings.Contains(string(dayJSON), "v:imported") {
		t.Fatal("leaked legacy row key")
	}
}

func TestProtocolRequiredCandidatesNeverTruncate(t *testing.T) {
	f, req := protocolFixture()
	req.Message.Text = "rice"
	day := ProtocolDay{Date: "2026-11-25", ProtocolCollection: protocolCollection([]ProtocolItem{})}
	for i := 0; i < 61; i++ {
		day.Items = append(day.Items, protocolTestItem(fmt.Sprint(i), "rice", day.Date, req.Turn.EffectiveAt))
	}
	f.days[day.Date] = day
	if _, err := BuildProtocolContext(context.Background(), f.readers(), req); err == nil {
		t.Fatal("partial candidate set accepted")
	}
}

func TestProtocolMissingReaders(t *testing.T) {
	for _, name := range []string{"days", "goals", "optional"} {
		t.Run(name, func(t *testing.T) {
			f, req := protocolFixture()
			r := f.readers()
			switch name {
			case "days":
				r.Days = nil
			case "goals":
				r.Goals = nil
			case "optional":
				r = ProtocolReaders{Days: f, Goals: f}
			}
			out, err := BuildProtocolContext(context.Background(), r, req)
			if name != "optional" {
				if err == nil {
					t.Fatal("required reader missing")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if out.Context.Recent.Complete || out.Context.Staples.Complete || out.Context.History.Complete || out.Context.Plans.Complete || !out.Context.Duplicates.AdditionsBlocked {
				t.Fatal("unread data claimed complete")
			}
		})
	}
}

func TestProtocolServiceGoalsAndReads(t *testing.T) {
	h := newHarnessMode(t, true, func(o *Options) {
		o.StoreMode = "local"
		o.Consumer = true
		if err := os.WriteFile(o.TargetsFile, []byte(v2()), 0600); err != nil {
			t.Fatal(err)
		}
	})
	h.svc.Stop()
	if rec := h.logText("protocol-goals-food", "skyr and walnuts"); rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	ctx := context.Background()
	// Service wiring has not enabled the consumer handle yet.
	if err := h.svc.local.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sqlstore.Open(h.svc.o.StorePath, sqlstore.WithConsumerSchema())
	if err != nil {
		t.Fatal(err)
	}
	h.svc.local.db = db
	_, err = h.svc.local.db.UpsertWeight(ctx, sqlstore.Weight{ID: "weight", RecordDate: "2026-10-01", Kg: 80, Source: "api", CreatedAt: h.clk.Now()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.local.db.UpsertWorkout(ctx, sqlstore.Workout{ID: "workout", RecordDate: "2026-10-01", Kcal: 400, Minutes: 60, Source: "api", CreatedAt: h.clk.Now()})
	if err != nil {
		t.Fatal(err)
	}
	doc := goals.Doc{Schema: goals.Schema, TZ: "Europe/Zurich", Energy: &goals.Energy{Mode: "baseline_plus_workouts", BaselineKcal: protocolNumber(2000)}, Metrics: []goals.Metric{{ID: "x_servings", Label: "Servings", Unit: "servings", Describe: "Servings"}}, Targets: []goals.Target{{Metric: "protein_g", Kind: "floor", Value: goals.Value{PerKg: protocolNumber(2)}}, {Metric: "x_servings", Kind: "cap", Value: goals.Value{Abs: protocolNumber(10)}}}}
	raw, _ := json.Marshal(doc)
	if _, err = h.svc.consumerPutGoals(httptest.NewRequest("PUT", "/fuel/goals", nil), db, append(append([]byte(`{"base_revision":null,"goals":`), raw...), '}')); err != nil {
		t.Fatal(err)
	}
	_, req := protocolFixture()
	req.Turn.EffectiveAt = h.clk.Now()
	req.Turn.ReceivedAt = h.clk.Now()
	r := &ProtocolServiceReader{Service: h.svc}
	out, err := BuildProtocolContext(ctx, r.Readers(), req)
	if err != nil {
		t.Fatal(err)
	}
	g := out.Context.Goals
	if g.Legacy || g.Result == nil || *g.Result.EnergyKcal != 2400 || *g.Result.States[0].Target != 160 || g.Result.States[1].UnknownItems != 2 {
		t.Fatalf("%+v", g)
	}
	if len(g.Inputs.Items) != 4 || g.Inputs.Items[0].WeightKg != nil || *g.Inputs.Items[3].WeightKg != 80 {
		t.Fatal(g.Inputs)
	}
	h.model.mu.Lock()
	calls := h.model.calls
	h.model.mu.Unlock()
	if calls != 1 {
		t.Fatal("builder called model")
	}
	history, err := r.ProtocolHistory(ctx, h.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range history.Items {
		if line.Role == "fuel" && strings.Contains(line.Writes, "original") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no code write summary: %+v", history)
	}
}

func TestProtocolPlansRetainInactiveAndComparisons(t *testing.T) {
	f, req := protocolFixture()
	req.PlanReference = true
	f.plans.Items = []ProtocolPlan{
		{ID: "used", Version: "v", Consumable: true, Consumed: true},
		{ID: "comparison", Version: "v", Consumable: false},
		{ID: "old", Version: "v", Consumable: true, CreatedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Items: []turnproto.Food{{Custom: map[string]*float64{"x_old": protocolNumber(.04)}}}, InactiveMetrics: []goals.Metric{{ID: "x_old", Unit: "servings", Describe: "Old servings"}}},
	}
	out := protocolBuildTest(t, f, req)
	if out.Context.Plans.DefaultPlanID != "old" || len(out.Context.Plans.Items) != 2 {
		t.Fatal(out.Context.Plans)
	}
	for _, p := range out.Context.Plans.Items {
		if p.ID == "old" && (*p.Items[0].Custom["x_old"] != .04 || len(p.InactiveMetrics) != 1) {
			t.Fatal(p)
		}
	}
}

func TestProtocolPinnedRecentLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selected int
		bad      bool
	}{{"keep oldest selected", 1, false}, {"too many required", 26, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			for i := 0; i < 26; i++ {
				id := fmt.Sprintf("r%02d", i)
				it := protocolTestItem(id, "rice", "2026-11-25", req.Turn.EffectiveAt.Add(time.Duration(i)*time.Second))
				f.recent.Items = append(f.recent.Items, ProtocolRecent{Key: id, Version: "v", SourceItemID: id, Item: it, LastUse: it.EatenAt})
				if i < tc.selected {
					req.SelectedRecentKeys = append(req.SelectedRecentKeys, id)
				}
			}
			out, err := BuildProtocolContext(context.Background(), f.readers(), req)
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
			if !tc.bad && out.Context.Recent.Items[0].Key != "r00" {
				t.Fatal("dropped selected recent")
			}
		})
	}
}

func TestProtocolTargetsReloadHasNoServiceSideEffects(t *testing.T) {
	h := newHarnessMode(t, true, func(o *Options) {
		if err := os.WriteFile(o.TargetsFile, []byte(v2()), 0600); err != nil {
			t.Fatal(err)
		}
	})
	h.svc.Stop()
	h.svc.targetsMu.Lock()
	before := h.svc.targetsMod
	h.svc.targetsMu.Unlock()
	dirty := h.svc.calibDirty.Load()
	h.setTargets(v2("protein_g.value", 190))
	r := &ProtocolServiceReader{Service: h.svc}
	got, err := r.ProtocolGoals(context.Background(), "2026-10-01")
	if err != nil {
		t.Fatal(err)
	}
	h.svc.targetsMu.Lock()
	after := h.svc.targetsMod
	h.svc.targetsMu.Unlock()
	if !after.Equal(before) || h.svc.calibDirty.Load() != dirty {
		t.Fatal("read scheduled a targets reload")
	}
	found := false
	for _, m := range got.Legacy.Macros {
		if m.Key == "protein_g" && m.Target != nil && *m.Target == 190 {
			found = true
		}
	}
	if !found {
		t.Fatal("did not read changed targets")
	}
}

func TestProtocolConsumerGoalsAuthority(t *testing.T) {
	for _, phase := range []string{"missing", "active", "omitted", "deleted", "restart", "legacy"} {
		t.Run(phase, func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Consumer = phase != "legacy" })
			if err := os.WriteFile(h.svc.o.StateDir+"/goals.json", []byte(`{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":1}}]}`), 0600); err != nil {
				t.Fatal(err)
			}
			var rev *string
			if phase != "missing" && phase != "legacy" {
				put := c7PutGoals(t, h, `{ "schema":"fuel.goals/1", "metrics":[{"id":"x_nuts","label":"Nuts","unit":"g","describe":"All nuts"}], "targets":[{"metric":"x_nuts","kind":"floor","value":{"abs":10}}] }`, nil, 200)
				rev = put.Revision
				if phase == "omitted" || phase == "restart" {
					rev = c7PutGoals(t, h, `{"schema":"fuel.goals/1"}`, rev, 200).Revision
				}
				if phase == "deleted" {
					b, _ := json.Marshal(rev)
					c7Request(t, h, "DELETE", "/fuel/goals", `{"base_revision":`+string(b)+`}`, 200)
					rev = nil
				}
				if phase == "restart" {
					h.restart()
					h.svc.Stop()
				}
			}
			r := &ProtocolServiceReader{Service: h.svc}
			_, req := protocolFixture()
			req.Turn.EffectiveAt, req.Turn.ReceivedAt = h.clk.Now(), h.clk.Now()
			out, err := BuildProtocolContext(context.Background(), r.Readers(), req)
			if err != nil {
				t.Fatal(err)
			}
			g := out.Context.Goals
			if phase == "legacy" {
				if !g.Legacy || g.LegacyTargets == nil || g.Document != nil {
					t.Fatal(g)
				}
				return
			}
			get := decode[c7GoalsResponse](t, c7Request(t, h, "GET", "/fuel/goals", "", 200))
			if g.Legacy || g.LegacyTargets != nil {
				t.Fatal("consumer inherited legacy targets")
			}
			if rev == nil {
				if g.Revision != "" || out.Context.Turn.GoalsRevision != "" || g.Document != nil || g.Result != nil || !g.RequiresSetup || get.Revision != nil {
					t.Fatalf("targets survived deletion: %+v", g)
				}
			} else if g.Revision != *rev || get.Revision == nil || g.Revision != *get.Revision {
				t.Fatalf("revision mismatch %+v", g)
			}
			if phase == "missing" {
				if len(g.Metrics) != 0 {
					t.Fatal(g.Metrics)
				}
			} else {
				if len(g.Metrics) != 1 || g.Metrics[0].ID != "x_nuts" || g.Metrics[0].Unit != "g" || g.Metrics[0].Describe != "All nuts" || g.Metrics[0].Active != (phase == "active") {
					t.Fatal(g.Metrics)
				}
				if phase == "active" && g.Metrics[0].Label != "Nuts" {
					t.Fatal(g.Metrics)
				}
			}
		})
	}
}

type protocolGoalsBetweenReads struct {
	ProtocolGoalsReader
	write func()
}

func (r protocolGoalsBetweenReads) ProtocolGoals(ctx context.Context, date string) (ProtocolGoalsData, error) {
	data, err := r.ProtocolGoalsReader.ProtocolGoals(ctx, date)
	if err == nil {
		r.write()
	}
	return data, err
}

func TestProtocolOneSnapshot(t *testing.T) {
	for _, mutation := range []string{"food", "goals", "weight", "workout", "staples", "photos", "plans"} {
		t.Run(mutation, func(t *testing.T) {
			h := newConsumerHarness(t)
			rev := c7PutGoals(t, h, `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":100}}]}`, nil, 200).Revision
			_, req := protocolFixture()
			req.Turn.EffectiveAt, req.Turn.ReceivedAt = h.clk.Now(), h.clk.Now()
			var photoID string
			if mutation == "photos" {
				body, contentType := multipartBody(t, map[string]string{"client_id": "snapshot-photo-001"}, []filePart{{"image", "rice.jpg", "image/jpeg", testJPEG(4, 4)}})
				response := h.do("POST", "/fuel/log", body, contentType)
				localCheck(t, response)
				entry := decode[LogResponse](t, response)
				stored, ok := h.svc.journal.Entry(entry.EntryID)
				if !ok || len(stored.PhotoIDs) != 1 {
					t.Fatal(entry)
				}
				photoID = stored.PhotoIDs[0]
				req.Message.Text = "skyr"
			}
			r := (&ProtocolServiceReader{Service: h.svc, Plans: ProtocolPlanStore{Store: h.svc.local.db}}).Readers()
			base, err := BuildProtocolContext(context.Background(), r, req)
			if err != nil {
				t.Fatal(err)
			}
			capture := r.Snapshot
			r.Snapshot = func(ctx context.Context, requested ProtocolReaders) (ProtocolReaders, func(), error) {
				frozen, close, err := capture(ctx, requested)
				if err == nil {
					frozen.Goals = protocolGoalsBetweenReads{frozen.Goals, func() {
						done := make(chan error, 1)
						go func() {
							var e error
							switch mutation {
							case "food":
								rec := h.logText("snapshot-write-001", "skyr and walnuts")
								if rec.Code != 200 {
									e = fmt.Errorf("food: %s", rec.Body)
								}
							case "goals":
								e = h.svc.local.db.SetLocalMeta(ctx, consumerGoalsKey, `{"schema":"fuel.goals/1"}`)
							case "staples":
								h.svc.mu.Lock()
								h.svc.staples = append(h.svc.staples, Staple{Key: "snapshot-staple", DefaultG: 100})
								h.svc.mu.Unlock()
							case "photos":
								h.svc.photos.remove([]string{photoID})
							case "plans":
								items, _ := json.Marshal([]turnproto.Food{executorFood("snapshot-food")})
								e = h.svc.local.db.CreatePlan(ctx, sqlstore.Plan{ID: "snapshot-plan", Version: protocolHash(json.RawMessage(items)), Items: items, Metadata: json.RawMessage(`{"schema":"fuel.turn.plan/1","source_message":"a meal"}`), Consumable: true, CreatedAt: h.clk.Now()})
							case "weight":
								_, e = h.svc.local.db.UpsertWeight(ctx, sqlstore.Weight{ID: "snapshot-weight", RecordDate: h.svc.today(), Kg: 80, Source: "api", CreatedAt: h.clk.Now()})
							case "workout":
								_, e = h.svc.local.db.UpsertWorkout(ctx, sqlstore.Workout{ID: "snapshot-workout", RecordDate: h.svc.today(), Kcal: 300, Minutes: 40, Source: "api", CreatedAt: h.clk.Now()})
							}
							done <- e
						}()
						if e := <-done; e != nil {
							t.Fatal(e)
						}
					}}
				}
				return frozen, close, err
			}
			out, err := BuildProtocolContext(context.Background(), r, req)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(base.JSON, out.JSON) || out.Context.Goals.Revision != *rev || !reflect.DeepEqual(base.Images, out.Images) {
				t.Fatalf("mixed snapshot after %s", mutation)
			}
			r.Snapshot = capture
			next, err := BuildProtocolContext(context.Background(), r, req)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(base.JSON, next.JSON) {
				t.Fatalf("writer had no visible effect: %s", mutation)
			}
		})
	}
}

func TestProtocolRegistryMustAgreeWithGoals(t *testing.T) {
	for _, state := range []string{"missing", "unit conflict", "meaning conflict", "matching"} {
		t.Run(state, func(t *testing.T) {
			h := newConsumerHarness(t)
			ctx := context.Background()
			if state != "missing" {
				unit, meaning := "g", "Nuts"
				if state == "unit conflict" {
					unit = "mg"
				}
				if state == "meaning conflict" {
					meaning = "Seeds"
				}
				_, err := h.svc.local.db.RegisterMetric(ctx, sqlstore.MetricDefinition{ID: "x_nuts", Unit: unit, Describe: meaning, FirstSeen: h.clk.Now()})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := h.svc.local.db.SetLocalMeta(ctx, consumerGoalsKey, `{"schema":"fuel.goals/1","metrics":[{"id":"x_nuts","label":"Nuts","unit":"g","describe":"Nuts"}]}`); err != nil {
				t.Fatal(err)
			}
			_, err := (&ProtocolServiceReader{Service: h.svc}).ProtocolGoals(ctx, h.svc.today())
			if (err == nil) != (state == "matching") {
				t.Fatalf("%s: %v", state, err)
			}
		})
	}
}

func TestProtocolRecentUsesAcceptedTimezone(t *testing.T) {
	for _, raw := range []string{"", `{"schema":"fuel.goals/1"}`, `{"schema":"fuel.goals/1","tz":"Europe/Zurich"}`} {
		t.Run(raw, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 10, 1, 23, 30, 0, 0, time.UTC))
			if raw != "" {
				c7PutGoals(t, h, raw, nil, 200)
			}
			localCheck(t, h.logText("snapshot-midnight-001", "skyr and walnuts"))
			_, req := protocolFixture()
			req.Turn.ReceivedAt, req.Turn.EffectiveAt = h.clk.Now(), h.clk.Now()
			out, err := BuildProtocolContext(context.Background(), (&ProtocolServiceReader{Service: h.svc}).Readers(), req)
			if err != nil {
				t.Fatal(err)
			}
			if out.Context.Turn.Date != "2026-10-02" || len(out.Context.Recent.Items) != 2 {
				t.Fatalf("date=%s recent=%+v", out.Context.Turn.Date, out.Context.Recent)
			}
		})
	}
}
