package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func spreadNumber(n float64) *float64 { return &n }
func testSpread() Spread {
	return Spread{Title: "Lunch", PhotoIDs: []string{"photo"}, Dishes: []Dish{{Name: "Croquette", Kind: "food", Unit: Unit{Label: "piece", Plural: "pieces", G: spreadNumber(25)}, PerUnit: DishMacros{Kcal: spreadNumber(50), Protein: spreadNumber(2), Carbs: spreadNumber(6), Fat: spreadNumber(2), SatFat: spreadNumber(0.5)}}}}
}
func TestSpreadValidation(t *testing.T) {
	sp := testSpread()
	if err := sp.validate(); err != nil {
		t.Fatal(err)
	}
	if sp.Dishes[0].ID != "d1" {
		t.Fatal("missing assigned dish id")
	}
	for name, change := range map[string]func(*Spread){
		"empty": func(s *Spread) { s.Dishes = nil }, "no photos": func(s *Spread) { s.PhotoIDs = nil },
		"two units": func(s *Spread) { s.Dishes[0].Unit.ML = spreadNumber(20) },
		"zero":      func(s *Spread) { s.Dishes[0].Unit.G = spreadNumber(0) },
		"name":      func(s *Spread) { s.Dishes[0].Name = strings.Repeat("x", 61) },
		"pin":       func(s *Spread) { s.Dishes[0].X = spreadNumber(1.1) },
		"photo":     func(s *Spread) { s.Dishes[0].PhotoIndex = 1 },
		"macros":    func(s *Spread) { s.Dishes[0].PerUnit.SatFat = nil },
		"intake":    func(s *Spread) { s.Dishes[0].PerUnit.Alcohol = spreadNumber(-1) },
		"id":        func(s *Spread) { s.Dishes[0].ID = "d21" },
		"duplicate": func(s *Spread) { s.Dishes[0].ID = "d1"; s.Dishes = append(s.Dishes, s.Dishes[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			s := testSpread()
			change(&s)
			if s.validate() == nil {
				t.Fatal("accepted invalid spread")
			}
		})
	}
}
func spreadHarness(t *testing.T, local bool) *harness {
	h := newHarnessMode(t, true, func(o *Options) {
		o.Chat.OpToken = opTok
		if local {
			o.StoreMode = "local"
		}
	})
	h.svc.Stop()
	h.model.fn = func(ModelInput) string { t.Error("tap called model"); return "" }
	return h
}
func spreadAgent(h *harness, t *chatTurn, path string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", path, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+opTok)
	r.Header.Set("Content-Type", "application/json")
	if t != nil {
		r.Header.Set(turnHeader, t.cap)
	}
	w := httptest.NewRecorder()
	h.h.ServeHTTP(w, r)
	return w
}
func seedSpread(t *testing.T, h *harness, intent string, dishes ...Dish) (Spread, *chatTurn) {
	t.Helper()
	photo, err := h.svc.photos.save([]byte("test photo"))
	if err != nil {
		t.Fatal(err)
	}
	now := h.clk.Now()
	e := Entry{ID: newID("en_"), Date: h.svc.today(), EatenAt: now, CreatedAt: now, Intent: "question", IntentHint: intent, Chat: chatAgent, Agent: agentDone, AgentText: "Saved.", PhotoIDs: []string{photo}}
	if err := h.svc.journal.Append(journalRec{T: "txn", Entry: &e}); err != nil {
		t.Fatal(err)
	}
	turn := h.svc.turnOpen(e, now)
	if len(dishes) == 0 {
		dishes = testSpread().Dishes
	}
	body := map[string]any{"client_id": "spread-create-001", "title": "Lunch", "dishes": dishes}
	w := spreadAgent(h, turn, "/fuel/spreads", body)
	localCheck(t, w)
	var v struct {
		Spread Spread `json:"spread"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	localCheck(t, spreadAgent(h, turn, "/fuel/spreads", body))
	body["client_id"] = "spread-create-002"
	if w := spreadAgent(h, turn, "/fuel/spreads", body); w.Code != 409 || !strings.Contains(w.Body.String(), "turn_spread_exists") {
		t.Fatalf("second spread: %d %s", w.Code, w.Body)
	}
	return v.Spread, turn
}

type tapResult struct {
	LogResponse
	Counts map[string]float64 `json:"counts"`
}

func tapSpread(t *testing.T, h *harness, sp Spread, id string, delta int, local string) tapResult {
	t.Helper()
	body := map[string]any{"client_id": id, "dish_id": "d1", "delta": delta}
	if local != "" {
		body["local_time"] = local
	}
	w := h.post("/fuel/spread/"+sp.ID+"/tap", body)
	localCheck(t, w)
	return decode[tapResult](t, w)
}
func TestSpreadTapsReplayCountsAndReads(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprint(local), func(t *testing.T) {
			h := spreadHarness(t, local)
			sp, turn := seedSpread(t, h, "")
			h.svc.turnClose(turn)
			for i := 1; i <= 3; i++ {
				h.clk.Add(time.Second)
				r := tapSpread(t, h, sp, fmt.Sprintf("spread-plus-%03d", i), 1, "")
				if r.Counts["d1"] != float64(i) || len(r.Items) != 1 || r.Items[0].UnitCount == nil || *r.Items[0].UnitCount != 1 {
					t.Fatalf("tap %+v", r)
				}
			}
			n := len(h.svc.journal.Ops())
			r := tapSpread(t, h, sp, "spread-plus-003", 1, "")
			if len(h.svc.journal.Ops()) != n || r.Counts["d1"] != 3 {
				t.Fatal("duplicate tap")
			}
			if w := h.post("/fuel/spread/"+sp.ID+"/tap", map[string]any{"client_id": "spread-plus-003", "dish_id": "d1", "delta": -1}); w.Code != 409 {
				t.Fatalf("conflict %d", w.Code)
			}
			latest := r.Items[0].ItemID
			h.clk.Add(time.Second)
			r = tapSpread(t, h, sp, "spread-minus-001", -1, "")
			if r.Counts["d1"] != 2 || r.Items[0].ItemID != latest || !r.Items[0].Undone {
				t.Fatalf("decrement %+v", r)
			}
			// Current counts are derived after chat fixes, and the unit is retained in all reads.
			day := h.day("")
			id := day.Items[0]["row_key"].(string)
			e := Entry{ID: newID("en_"), Date: h.svc.today(), CreatedAt: h.clk.Now(), EatenAt: h.clk.Now(), Chat: chatAgent}
			if err := h.svc.journal.Append(journalRec{T: "txn", Entry: &e}); err != nil {
				t.Fatal(err)
			}
			fixTurn := h.svc.turnOpen(e, h.clk.Now())
			localCheck(t, spreadAgent(h, fixTurn, "/fuel/fix", map[string]any{"client_id": "spread-chat-fix", "item_id": id, "share": 1.5}))
			h.svc.turnClose(fixTurn)
			got := h.get("/fuel/spread/" + sp.ID)
			localCheck(t, got)
			if decode[struct {
				Counts map[string]float64 `json:"counts"`
			}](t, got).Counts["d1"] != 2.5 {
				t.Fatal(got.Body.String())
			}
			for _, path := range []string{"/fuel/day", "/fuel/recent", "/fuel/feed", "/fuel/entry/" + r.EntryID} {
				w := h.get(path)
				localCheck(t, w)
				if !strings.Contains(w.Body.String(), `"spread_id":"`+sp.ID+`"`) || !strings.Contains(w.Body.String(), `"unit_count":`) {
					t.Fatalf("missing metadata %s: %s", path, w.Body)
				}
			}
			h.restart()
			h.svc.Stop()
			w := h.get("/fuel/spreads?days=7")
			localCheck(t, w)
			if !strings.Contains(w.Body.String(), sp.ID) {
				t.Fatal("spread lost on restart")
			}
			n = len(h.svc.journal.Ops())
			r = tapSpread(t, h, sp, "spread-minus-001", -1, "")
			if len(h.svc.journal.Ops()) != n || r.Counts["d1"] != 2.5 {
				t.Fatalf("replay after restart %+v", r)
			}
			// Repeating a decrement does not select a new item even after a day change.
			h.clk.Add(24 * time.Hour)
			r = tapSpread(t, h, sp, "spread-minus-001", -1, "")
			if r.Snapshot.Date != "2026-10-01" || r.Counts["d1"] != 2.5 {
				t.Fatalf("midnight replay %+v", r)
			}
		})
	}
}
func TestSpreadDecrementUsesOriginalOperationTime(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprint(local), func(t *testing.T) {
			h := spreadHarness(t, local)
			// The chat starts before the app tap, but relogs its item later.
			sp, turn := seedSpread(t, h, "")
			h.clk.Add(time.Minute)
			app := tapSpread(t, h, sp, "spread-order-plus", 1, "")
			w := h.get("/fuel/recent")
			localCheck(t, w)
			var key string
			for _, it := range decode[struct {
				Items []RecentItem `json:"items"`
			}](t, w).Items {
				if it.SpreadID == sp.ID {
					key = it.Key
				}
			}
			if key == "" {
				t.Fatal("missing recent spread item")
			}
			h.clk.Add(time.Minute)
			w = spreadAgent(h, turn, "/fuel/relog", map[string]any{"client_id": "spread-order-relog", "key": key, "new": true})
			localCheck(t, w)
			relogged := decode[turnWriteResponse](t, w)
			h.svc.turnClose(turn)
			if len(relogged.Items) != 1 || relogged.EntryID != turn.entryID {
				t.Fatalf("relog did not use the older chat entry: %+v", relogged)
			}
			// A later correction must not make the older item the newest original.
			h.clk.Add(time.Minute)
			localCheck(t, h.fix("spread-order-fix", app.Items[0].ItemID, map[string]any{"portion_g": 50}))
			r := tapSpread(t, h, sp, "spread-order-minus", -1, "")
			if len(r.Items) != 1 || r.Items[0].ItemID != relogged.Items[0].ItemID || !r.Items[0].Undone || r.Counts["d1"] != 2 {
				t.Fatalf("decrement did not undo the newest original: %+v", r)
			}
		})
	}
}

func TestSpreadDecrementRemovesFractionRoundedToZero(t *testing.T) {
	for _, local := range []bool{false, true} {
		for _, older := range []bool{false, true} {
			t.Run(fmt.Sprintf("local=%t/older=%t", local, older), func(t *testing.T) {
				h := spreadHarness(t, local)
				sp, turn := seedSpread(t, h, "")
				defer h.svc.turnClose(turn)
				wantCount := 0.0
				if older {
					tapSpread(t, h, sp, "spread-fraction-older", 1, "")
					wantCount = 1
				}
				h.clk.Add(time.Minute)
				added := tapSpread(t, h, sp, "spread-fraction-plus", 1, "")
				id := added.Items[0].ItemID
				localCheck(t, spreadAgent(h, turn, "/fuel/fix", map[string]any{"client_id": "spread-fraction-fix", "item_id": id, "portion_g": 1}))
				w := h.get("/fuel/day")
				localCheck(t, w)
				found := false
				for _, it := range decode[struct {
					Items []DayItem `json:"items"`
				}](t, w).Items {
					if it.RowKey == id {
						found = true
						if it.UnitCount == nil || *it.UnitCount != 0 || it.PortionG == nil || *it.PortionG != 1 || it.Macros.Kcal.float() <= 0 {
							t.Fatalf("expected active 1 g fraction displayed as zero: %+v", it)
						}
					}
				}
				if !found {
					t.Fatal("fraction missing from active rows")
				}
				r := tapSpread(t, h, sp, "spread-fraction-minus", -1, "")
				if len(r.Items) != 1 || r.Items[0].ItemID != id || !r.Items[0].Undone || r.Items[0].Effective.Kcal.float() != 0 || r.Counts["d1"] != wantCount {
					t.Fatalf("decrement did not undo the fraction: %+v", r)
				}
			})
		}
	}
}
func TestSpreadOriginalCountAndDay(t *testing.T) {
	h := spreadHarness(t, true)
	sp, turn := seedSpread(t, h, "")
	mi := sp.Dishes[0].modelItem()
	mi.PortionG = spreadNumber(50)
	mi.Kcal = spreadNumber(100)
	b, _ := json.Marshal(mi)
	var item map[string]any
	_ = json.Unmarshal(b, &item)
	item["spread_id"], item["dish_id"], item["unit_count"] = sp.ID, "d1", 2
	item["portion_g"] = 49.0
	body := map[string]any{"client_id": "spread-original-001", "items": []any{item}}
	if w := spreadAgent(h, turn, "/fuel/items", body); w.Code != 400 {
		t.Fatalf("portion mismatch %d %s", w.Code, w.Body)
	}
	item["portion_g"] = 50.0
	localCheck(t, spreadAgent(h, turn, "/fuel/items", body))
	h.svc.turnClose(turn)
	r := tapSpread(t, h, sp, "spread-decrease-001", -1, "")
	if r.Counts["d1"] != 1 || r.Items[0].UnitCount == nil || *r.Items[0].UnitCount != 1 || r.Intent != "correct" {
		t.Fatalf("original decrement %+v", r)
	}
	r = tapSpread(t, h, sp, "spread-decrease-002", -1, "")
	if r.Counts["d1"] != 0 {
		t.Fatal(r.Counts)
	}
	before := len(h.svc.journal.Ops())
	if w := h.post("/fuel/spread/"+sp.ID+"/tap", map[string]any{"client_id": "spread-empty-001", "dish_id": "d1", "delta": -1}); w.Code != 409 || !strings.Contains(w.Body.String(), "nothing_to_remove") {
		t.Fatalf("empty %d %s", w.Code, w.Body)
	}
	if len(h.svc.journal.Ops()) != before {
		t.Fatal("empty decrement wrote")
	}
	r = tapSpread(t, h, sp, "spread-yesterday-001", 1, "2026-09-30T23:30:00+02:00")
	if r.Snapshot.Date != "2026-09-30" || r.Counts["d1"] != 1 {
		t.Fatalf("day %+v", r)
	}
	// The offset is an instant; targets.tz decides the date, not the supplied offset.
	r = tapSpread(t, h, sp, "spread-timezone-001", 1, "2026-09-30T23:30:00Z")
	if r.Snapshot.Date != "2026-10-01" {
		t.Fatal(r.Snapshot.Date)
	}
	localCheck(t, h.post("/fuel/move", map[string]any{"client_id": "spread-move-001", "item_id": r.Items[0].ItemID, "day": "yesterday"}))
	w := h.get("/fuel/spread/" + sp.ID + "?date=2026-09-30")
	localCheck(t, w)
	if !strings.Contains(w.Body.String(), `"d1":2`) {
		t.Fatal(w.Body.String())
	}
}
func TestSpreadLaterScopePhotosAndClosedTurn(t *testing.T) {
	h := spreadHarness(t, true)
	sp, turn := seedSpread(t, h, intentLater)
	mi := testSpread().Dishes[0].modelItem()
	for _, path := range []string{"/fuel/items", "/fuel/relog", "/fuel/move", "/fuel/fix", "/fuel/undo"} {
		w := spreadAgent(h, turn, path, map[string]any{"client_id": "spread-later-001", "items": []ModelItem{mi}})
		if w.Code != 409 || !strings.Contains(w.Body.String(), "later_logs_nothing") {
			t.Fatalf("later %s: %d %s", path, w.Code, w.Body)
		}
	}
	w := h.post("/fuel/spreads", map[string]any{})
	if w.Code != 403 {
		t.Fatalf("app create %d %s", w.Code, w.Body)
	}
	w = spreadAgent(h, turn, "/fuel/spread/"+sp.ID+"/tap", map[string]any{})
	if w.Code != 403 {
		t.Fatalf("agent tap %d", w.Code)
	}
	e, _ := h.svc.journal.Entry(turn.entryID)
	tg, _ := h.svc.loadTargets()
	msg := h.svc.chatMessage(e, turn.cap, "mark", nil, h.clk.Now(), tg.loc)
	if !strings.Contains(msg, "INTENT: later -> save dish buttons only, log nothing") {
		t.Fatal("missing intent header")
	}
	resp, _ := h.svc.buildLogResponse(e)
	found := false
	for _, b := range resp.Blocks {
		found = found || b.Type == "spread" && b.Spread != nil && b.Spread.ID == sp.ID
	}
	if !found {
		t.Fatal("missing embedded spread")
	}
	h.svc.appendEntryFeed(e, resp.Blocks)
	h.restart()
	h.svc.Stop()
	if !strings.Contains(h.get("/fuel/feed").Body.String(), `"type":"spread"`) {
		t.Fatal("card lost after replay")
	}
	if w := spreadAgent(h, turn, "/fuel/spreads", map[string]any{}); w.Code != 409 {
		t.Fatalf("old turn %d", w.Code)
	}
	// Only photos of the accepted turn, even if another photo belongs to this instance.
	other, err := h.svc.photos.save([]byte("other"))
	if err != nil {
		t.Fatal(err)
	}
	e.ID = newID("en_")
	e.SpreadID = ""
	_ = h.svc.journal.Append(journalRec{T: "txn", Entry: &e})
	turn = h.svc.turnOpen(e, h.clk.Now())
	w = spreadAgent(h, turn, "/fuel/spreads", map[string]any{"client_id": "spread-photo-001", "title": "Lunch", "photo_ids": []string{other}, "dishes": testSpread().Dishes})
	if w.Code != 400 {
		t.Fatal(w.Code, w.Body)
	}
	if h.svc.photos.path(other) == "" {
		t.Fatal("rejected request deleted reused photo")
	}
	for _, raw := range []string{`{"client_id":"spread-intent-001","text":"lunch","intent":"later"}`, `{"client_id":"spread-intent-001","text":"lunch","intent_hint":"later"}`} {
		req := httptest.NewRequest("POST", "/fuel/log", strings.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		in, ae := h.svc.readLogInput(httptest.NewRecorder(), req)
		if ae != nil || in.Intent != intentLater {
			t.Fatalf("intent %+v %v", in, ae)
		}
	}
}
func TestSpreadConcurrentTaps(t *testing.T) {
	h := spreadHarness(t, true)
	sp, turn := seedSpread(t, h, "")
	h.svc.turnClose(turn)
	var wg sync.WaitGroup
	answers := make(chan *httptest.ResponseRecorder, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			answers <- h.post("/fuel/spread/"+sp.ID+"/tap", map[string]any{"client_id": fmt.Sprintf("spread-parallel-%03d", i/2), "dish_id": "d1", "delta": 1})
		}(i)
	}
	wg.Wait()
	close(answers)
	for w := range answers {
		localCheck(t, w)
	}
	if len(h.svc.journal.Ops()) != 4 {
		t.Fatal("concurrent replay duplicated items")
	}
	// Ensure no recal job is queued even with the feature enabled.
	h.svc.o.Recal.Enabled = true
	h.svc.o.Recal.Agent = &AgentdClient{}
	for _, e := range h.svc.journal.Entries() {
		if e.SpreadTap {
			h.svc.recalEnqueue(e)
			if h.svc.recal != nil {
				if _, ok := h.svc.recal.get(e.ID); ok {
					t.Fatal("tap recalibration")
				}
			}
		}
	}
}

// The real log broker, with an in-process agent: structured later reaches the
// agent, admits only a spread, and publishes the card without any food write.
type spreadChatAgent struct{ run func(string) string }

func (a *spreadChatAgent) NewSessionIn(context.Context, string, string, string) (string, error) {
	return "spread-session", nil
}
func (a *spreadChatAgent) Turn(_ context.Context, _ string, msg string) (string, error) {
	return a.run(msg), nil
}
func (a *spreadChatAgent) Media(context.Context, string, []byte, string, string) (string, error) {
	return "/test/photo.jpg", nil
}
func (a *spreadChatAgent) Interrupt(context.Context, string) {}
func TestSpreadLaterLogBroker(t *testing.T) {
	agent := &spreadChatAgent{}
	h := newHarnessMode(t, true, func(o *Options) {
		o.StoreMode = "local"
		o.Chat = ChatOptions{Backend: "agent", Agent: agent, OpToken: opTok, SyncWait: time.Second, Timeout: 3 * time.Second}
	})
	h.model.fn = func(ModelInput) string { t.Error("estimator called for later"); return "" }
	agent.run = func(msg string) string {
		if !strings.Contains(msg, "INTENT: later -> save dish buttons only, log nothing") {
			t.Error("missing later header")
		}
		turn := &chatTurn{cap: capOf(msg)}
		w := spreadAgent(h, turn, "/fuel/items", map[string]any{"client_id": "spread-broker-food", "items": []ModelItem{testSpread().Dishes[0].modelItem()}})
		if w.Code != 409 {
			t.Errorf("later item write: %d %s", w.Code, w.Body)
		}
		w = spreadAgent(h, turn, "/fuel/spreads", map[string]any{"client_id": "spread-broker-save", "title": "Lunch", "dishes": testSpread().Dishes})
		if w.Code != 200 {
			t.Errorf("spread write: %d %s", w.Code, w.Body)
		}
		return end(msg, "Saved one dish. Tap what you eat.")
	}
	body, ct := multipartBody(t, map[string]string{"client_id": "spread-broker-log", "intent": "later"}, []filePart{{"image", "meal.jpg", "image/jpeg", testJPEG(20, 20)}})
	w := h.do("POST", "/fuel/log", body, ct)
	localCheck(t, w)
	r := decode[LogResponse](t, w)
	if len(r.Items) != 0 || len(h.svc.journal.Ops()) != 0 || !strings.Contains(w.Body.String(), `"type":"spread"`) {
		t.Fatalf("later response %s", w.Body)
	}
	if !strings.Contains(h.get("/fuel/feed").Body.String(), `"type":"spread"`) {
		t.Fatal("missing card in broker feed")
	}
	// Conflicting multipart intent fields cannot turn a marked ask into a write.
	body, ct = multipartBody(t, map[string]string{"client_id": "spread-broker-conflict", "text": "lunch", "intent": "later", "intent_hint": "ask"}, nil)
	if w := h.do("POST", "/fuel/log", body, ct); w.Code != 400 {
		t.Fatalf("conflicting intents: %d %s", w.Code, w.Body)
	}
}
func TestSpreadDrinkRelogAndTemplate(t *testing.T) {
	h := spreadHarness(t, true)
	sp, turn := seedSpread(t, h, "")
	h.svc.turnClose(turn)
	// A second template with ml, intake and brew metadata.
	sp.ID = "sp_0000000000000001"
	d := &sp.Dishes[0]
	d.Name = "Coffee"
	d.Kind = "drink"
	d.Unit = Unit{Label: "cup", Plural: "cups", ML: spreadNumber(200)}
	brew := "filtered"
	d.Levers = &Levers{BrewMethod: &brew}
	d.PerUnit = DishMacros{Kcal: spreadNumber(0), Protein: spreadNumber(0), Carbs: spreadNumber(0), Fat: spreadNumber(0), SatFat: spreadNumber(0), Caffeine: spreadNumber(95), Alcohol: spreadNumber(0)}
	if err := sp.validate(); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.journal.Append(journalRec{T: "txn", Spread: &sp}); err != nil {
		t.Fatal(err)
	}
	r := tapSpread(t, h, sp, "spread-drink-001", 1, "")
	if r.Items[0].Effective.CaffeineMG.float() != 95 || r.Items[0].Unit.ML == nil || r.Items[0].Levers.BrewMethod == nil || *r.Items[0].Levers.BrewMethod != brew {
		t.Fatalf("intake lost %+v", r.Items[0])
	}
	localCheck(t, h.fix("spread-drink-fix", r.Items[0].ItemID, map[string]any{"volume_ml": 500}))
	r = tapSpread(t, h, sp, "spread-drink-002", 1, "")
	if r.Counts["d1"] != 3.5 || r.Items[0].Effective.CaffeineMG.float() != 95 {
		t.Fatalf("template changed %+v", r)
	}
	localCheck(t, h.get("/fuel/recent"))
	var src RecentItem
	for _, it := range h.svc.recentAll() {
		if it.SpreadID == sp.ID && it.UnitCount != nil && *it.UnitCount == 2.5 {
			src = it
		}
	}
	if src.Key == "" {
		t.Fatal("missing recent association")
	}
	w := h.post("/fuel/relog", map[string]any{"client_id": "spread-drink-relog", "key": src.Key, "scale": 2})
	localCheck(t, w)
	relog := decode[LogResponse](t, w)
	if relog.Items[0].UnitCount == nil || *relog.Items[0].UnitCount != 5 || relog.Items[0].SpreadID != sp.ID || relog.Items[0].Effective.CaffeineMG.float() != 475 {
		t.Fatalf("relog lost intake/unit %+v", relog.Items)
	}
}

func applySpread(t *testing.T, h *harness, sp Spread, id string, changes ...spreadChange) tapResult {
	t.Helper()
	w := h.post("/fuel/spread/"+sp.ID+"/apply", map[string]any{"client_id": id, "changes": changes})
	localCheck(t, w)
	return decode[tapResult](t, w)
}

func checkApplyFeed(t *testing.T, h *harness, entryID, text string) {
	t.Helper()
	w := h.get("/fuel/feed")
	localCheck(t, w)
	feed := decode[struct {
		Items []feedOut `json:"items"`
	}](t, w)
	users, replies := 0, 0
	for _, f := range feed.Items {
		if f.EntryID == nil || *f.EntryID != entryID {
			continue
		}
		switch f.Role {
		case "user":
			users++
			if f.Text == nil || *f.Text != text {
				t.Fatalf("apply user text: %+v", f.Text)
			}
		case "fuel":
			replies++
		}
	}
	if users != 1 || replies != 1 {
		t.Fatalf("apply feed: %d user turns, %d replies", users, replies)
	}
}

func TestSpreadApplyAdditionAndReplay(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprint(local), func(t *testing.T) {
			h := spreadHarness(t, local)
			d := testSpread().Dishes[0]
			d.PerUnit.Fiber = spreadNumber(1)
			d.Levers = &Levers{Pulses: spreadNumber(5)}
			sp, turn := seedSpread(t, h, "", d)
			h.svc.turnClose(turn)
			before := len(h.svc.journal.Entries())
			r := applySpread(t, h, sp, "apply-plus-three", spreadChange{"d1", 3})
			if r.Counts["d1"] != 3 || len(r.Items) != 1 || r.Items[0].UnitCount == nil || *r.Items[0].UnitCount != 3 {
				t.Fatalf("+3: %+v", r)
			}
			it := r.Items[0]
			if it.PortionG == nil || *it.PortionG != 75 || it.PortionBasis != "spread" || it.Effective.Kcal.float() != 150 || it.Effective.Protein.float() != 6 || it.Effective.NetCarbs.float() != 15 || it.Levers.Pulses == nil || *it.Levers.Pulses != 15 {
				t.Fatalf("scaled item: %+v", it)
			}
			if len(h.svc.journal.Ops()) != 1 || len(h.svc.journal.Entries()) != before+1 {
				t.Fatal("+3 must make one item and one entry")
			}
			for i := 0; i < 2; i++ {
				if i == 1 {
					h.restart()
					h.svc.Stop()
				}
				repeat := applySpread(t, h, sp, "apply-plus-three", spreadChange{"d1", 3})
				if repeat.EntryID != r.EntryID || repeat.Items[0].ItemID != it.ItemID || repeat.Counts["d1"] != 3 || len(h.svc.journal.Ops()) != 1 || len(h.svc.journal.Entries()) != before+1 {
					t.Fatalf("apply repeated: %+v", repeat)
				}
				checkApplyFeed(t, h, r.EntryID, "Saved photo: Croquette +3 pieces")
			}
			w := h.post("/fuel/spread/"+sp.ID+"/apply", map[string]any{"client_id": "apply-plus-three", "changes": []spreadChange{{"d1", 2}}})
			if w.Code != 409 || !strings.Contains(w.Body.String(), "idempotency_conflict") {
				t.Fatalf("changed body: %d %s", w.Code, w.Body)
			}
			if w := h.post("/fuel/spread/"+sp.ID+"/tap", map[string]any{"client_id": "apply-plus-three", "dish_id": "d1", "delta": 1}); w.Code != 409 {
				t.Fatalf("changed route: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestSpreadApplyRemoveAcrossItems(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprint(local), func(t *testing.T) {
			h := spreadHarness(t, local)
			sp, turn := seedSpread(t, h, "")
			h.svc.turnClose(turn)
			old := applySpread(t, h, sp, "apply-oldest-two", spreadChange{"d1", 2})
			ids := []string{old.Items[0].ItemID}
			for i := 0; i < 3; i++ {
				h.clk.Add(time.Second)
				r := tapSpread(t, h, sp, fmt.Sprintf("apply-newer-%03d", i), 1, "")
				ids = append(ids, r.Items[0].ItemID)
			}
			before := len(h.svc.journal.Entries())
			r := applySpread(t, h, sp, "apply-minus-four", spreadChange{"d1", -4})
			if r.Counts["d1"] != 1 || len(r.Items) != 4 || len(h.svc.journal.Entries()) != before+1 {
				t.Fatalf("-4: %+v", r)
			}
			e, _ := h.svc.journal.Entry(r.EntryID)
			if len(e.FixOps) != 4 {
				t.Fatalf("expected three undos and one fix: %+v", e)
			}
			for i, state := range r.Items {
				if state.ItemID != ids[3-i] {
					t.Fatalf("not newest first: %+v", r.Items)
				}
				op, _ := h.svc.journal.Op(e.FixOps[i])
				if i < 3 {
					if !state.Undone || op.Reason != "undo" || op.Macros.Kcal.float() != -50 {
						t.Fatalf("whole item: %+v, %+v", state, op)
					}
				} else if state.Undone || state.UnitCount == nil || *state.UnitCount != 1 || state.Effective.Kcal.float() != 50 || op.Reason != "fix" || op.Data["portion_g_after"] != float64(25) || op.Macros.Kcal.float() != -50 {
					t.Fatalf("partial item: %+v, %+v", state, op)
				}
			}
			repeat := applySpread(t, h, sp, "apply-minus-four", spreadChange{"d1", -4})
			if repeat.EntryID != r.EntryID || repeat.Counts["d1"] != 1 || len(h.svc.journal.Ops()) != 8 {
				t.Fatalf("decrement replay: %+v", repeat)
			}
			checkApplyFeed(t, h, r.EntryID, "Saved photo: Croquette -4 pieces")
		})
	}
}

func TestSpreadApplyMixedAndRejectBeforeWrites(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprint(local), func(t *testing.T) {
			h := spreadHarness(t, local)
			dishes := testSpread().Dishes
			soup := dishes[0]
			soup.Name = "Soup"
			soup.Unit = Unit{Label: "tbsp", Plural: "tbsp", G: spreadNumber(15)}
			sp, turn := seedSpread(t, h, "", append(dishes, soup)...)
			h.svc.turnClose(turn)
			applySpread(t, h, sp, "apply-soup-three", spreadChange{"d2", 3})
			ops, entries := len(h.svc.journal.Ops()), len(h.svc.journal.Entries())
			feed, _ := h.svc.feed.Page(0, 100)
			// The addition is planned first; the later invalid removal must
			// reject the entire request without persisting even its entry/feed.
			w := h.post("/fuel/spread/"+sp.ID+"/apply", map[string]any{"client_id": "apply-too-large", "changes": []spreadChange{{"d1", 3}, {"d2", -4}}})
			if w.Code != 409 || !strings.Contains(w.Body.String(), "nothing_to_remove") {
				t.Fatalf("over-removal: %d %s", w.Code, w.Body)
			}
			afterFeed, _ := h.svc.feed.Page(0, 100)
			if len(h.svc.journal.Ops()) != ops || len(h.svc.journal.Entries()) != entries || len(afterFeed) != len(feed) {
				t.Fatal("rejected batch wrote operations, entry or feed")
			}
			counts := h.svc.spreadCounts(sp, h.svc.today())
			if counts["d1"] != 0 || counts["d2"] != 3 {
				t.Fatal(counts)
			}
			r := applySpread(t, h, sp, "apply-mixed-batch", spreadChange{"d1", 3}, spreadChange{"d2", -1})
			if r.Counts["d1"] != 3 || r.Counts["d2"] != 2 || len(r.Items) != 2 || len(h.svc.journal.Entries()) != entries+1 || len(h.svc.journal.Ops()) != ops+2 {
				t.Fatalf("mixed batch: %+v", r)
			}
			if *r.Items[0].UnitCount != 3 || *r.Items[1].UnitCount != 2 || r.Items[1].Effective.Kcal.float() != 100 {
				t.Fatalf("mixed items: %+v", r.Items)
			}
			checkApplyFeed(t, h, r.EntryID, "Saved photo: Croquette +3 pieces, Soup -1 tbsp")
			// The reverse order must preserve both changes too.
			h.clk.Add(time.Second)
			r = applySpread(t, h, sp, "apply-mixed-reverse", spreadChange{"d2", -1}, spreadChange{"d1", 2})
			if r.Counts["d1"] != 5 || r.Counts["d2"] != 1 || len(r.Items) != 2 {
				t.Fatalf("reversed mixed batch: %+v", r)
			}
		})
	}
}

func TestSpreadApplyValidation(t *testing.T) {
	h := spreadHarness(t, true)
	sp, turn := seedSpread(t, h, "")
	h.svc.turnClose(turn)
	for _, changes := range []any{
		nil, []spreadChange{}, []spreadChange{{"d1", 0}}, []spreadChange{{"d1", 51}}, []spreadChange{{"d1", -51}},
		[]spreadChange{{"d1", 1}, {"d1", -1}}, []spreadChange{{"d1", 1}, {"d20", 1}},
		[]map[string]any{{"dish_id": "d1", "delta": 1.5}}, make([]spreadChange, 21),
	} {
		w := h.post("/fuel/spread/"+sp.ID+"/apply", map[string]any{"client_id": "apply-bad-input", "changes": changes})
		if w.Code != 400 {
			t.Fatalf("invalid changes %v: %d %s", changes, w.Code, w.Body)
		}
	}
	if w := spreadAgent(h, nil, "/fuel/spread/"+sp.ID+"/apply", map[string]any{}); w.Code != 403 {
		t.Fatalf("agent scope: %d %s", w.Code, w.Body)
	}
	if len(h.svc.journal.Ops()) != 0 || len(h.svc.journal.Entries()) != 1 {
		t.Fatal("invalid apply wrote")
	}
}

func TestSpreadApplyConcurrentWithTap(t *testing.T) {
	h := spreadHarness(t, true)
	d := testSpread().Dishes[0]
	sp, turn := seedSpread(t, h, "", d, d)
	h.svc.turnClose(turn)
	for i := 0; i < 3; i++ {
		applySpread(t, h, sp, fmt.Sprintf("apply-concurrent-seed-%d", i), spreadChange{"d1", 1}, spreadChange{"d2", 1})
	}
	var wg sync.WaitGroup
	answers := make(chan *httptest.ResponseRecorder, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i/2 == 2 {
				answers <- h.post("/fuel/spread/"+sp.ID+"/tap", map[string]any{"client_id": "apply-concurrent-tap", "dish_id": "d1", "delta": -1})
				return
			}
			changes := []spreadChange{{"d1", -1}, {"d2", -1}}
			if i/2 == 1 {
				changes[0], changes[1] = changes[1], changes[0]
			}
			answers <- h.post("/fuel/spread/"+sp.ID+"/apply", map[string]any{"client_id": fmt.Sprintf("apply-concurrent-%d", i/2), "changes": changes})
		}(i)
	}
	wg.Wait()
	close(answers)
	for w := range answers {
		localCheck(t, w)
	}
	counts := h.svc.spreadCounts(sp, h.svc.today())
	if counts["d1"] != 0 || counts["d2"] != 1 || len(h.svc.journal.Ops()) != 11 || len(h.svc.journal.Entries()) != 7 {
		t.Fatalf("concurrent changes: counts=%v ops=%d entries=%d", counts, len(h.svc.journal.Ops()), len(h.svc.journal.Entries()))
	}
}

func TestSpreadApplyFailedAdditionPreservesEarlierItems(t *testing.T) {
	h := spreadHarness(t, false)
	d := testSpread().Dishes[0]
	soup := d
	soup.Name = "Soup"
	sp, turn := seedSpread(t, h, "", d, soup)
	h.svc.turnClose(turn)
	old := applySpread(t, h, sp, "apply-recovery-seed", spreadChange{"d2", 3})
	h.clk.Add(time.Second)
	h.vars.onPost = func(_ int, data map[string]any) (bool, int) {
		if data["item"] == "Croquette" {
			return false, 400
		}
		return true, 201
	}
	w := h.post("/fuel/spread/"+sp.ID+"/apply", map[string]any{"client_id": "apply-recovery-failed", "changes": []spreadChange{{"d1", 3}, {"d2", -1}}})
	if w.Code != 502 {
		t.Fatalf("failed addition: %d %s", w.Code, w.Body)
	}
	h.svc.compensate(context.Background(), map[string]bool{})
	counts := h.svc.spreadCounts(sp, h.svc.today())
	if counts["d1"] != 0 || counts["d2"] != 2 {
		t.Fatalf("recovery changed earlier items: %v", counts)
	}
	for _, op := range h.svc.journal.ItemOps(old.Items[0].ItemID) {
		if op.Reason == "compensation" {
			t.Fatal("failed new item compensated an earlier item")
		}
	}
}

func TestSpreadApplyMixedLastMeal(t *testing.T) {
	for _, local := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("local=%v/reverse=%v", local, reverse), func(t *testing.T) {
				h := spreadHarness(t, local)
				d := testSpread().Dishes[0]
				soup := d
				soup.Name = "Soup"
				sp, turn := seedSpread(t, h, "", d, soup)
				h.svc.turnClose(turn)
				old := applySpread(t, h, sp, "apply-last-seed", spreadChange{"d2", 3})
				h.clk.Add(time.Second)
				changes := []spreadChange{{"d1", 3}, {"d2", -1}}
				if reverse {
					changes[0], changes[1] = changes[1], changes[0]
				}
				r := applySpread(t, h, sp, "apply-last-mixed", changes...)
				e, ok := h.svc.newestLogEntry()
				if !ok || e.ID != r.EntryID || r.Intent != "log" || len(e.FixOps) != 2 {
					t.Fatalf("mixed batch is not the latest meal with corrections: %+v", e)
				}
				items := h.svc.todaysActiveItems()
				if len(items) != 2 || items[0].Name != "Croquette" || items[1].ID != old.Items[0].ItemID {
					t.Fatalf("recent items include correction targets as new items: %+v", items)
				}
				for _, ref := range []string{"last", "Croquette", items[0].ID} {
					it, ok := h.svc.resolveRef(ref, unitShare)
					if !ok || it.ID != items[0].ID {
						t.Fatalf("%q resolved to %+v", ref, it)
					}
				}
				h.model.fn = func(in ModelInput) string {
					if len(in.LastItems) != 2 {
						t.Errorf("model items: %+v", in.LastItems)
					}
					for _, it := range in.LastItems {
						if it.NewestEntry != (it.ItemID == items[0].ID) {
							t.Errorf("incorrect newest meal flag: %+v", it)
						}
					}
					return corr(corrForm("last", `"share":0.5`))
				}
				fixed := h.tell("apply-last-half", "only half of the last meal")
				if len(fixed.Items) != 1 || fixed.Items[0].ItemID != items[0].ID {
					t.Fatalf("corrected the wrong meal: %+v", fixed)
				}
				counts := h.svc.spreadCounts(sp, h.svc.today())
				if counts["d1"] != 1.5 || counts["d2"] != 2 {
					t.Fatalf("last meal correction counts: %v", counts)
				}
			})
		}
	}
}

func TestSpreadApplyMixedRecoveryReply(t *testing.T) {
	h := spreadHarness(t, false)
	d := testSpread().Dishes[0]
	b, c := d, d
	b.Name, c.Name = "Bread", "Soup"
	sp, turn := seedSpread(t, h, "", d, b, c)
	h.svc.turnClose(turn)
	applySpread(t, h, sp, "apply-reply-seed", spreadChange{"d3", 3})
	h.clk.Add(time.Second)
	h.vars.onPost = func(_ int, data map[string]any) (bool, int) {
		if data["item"] == "Bread" {
			return false, 400
		}
		return true, 201
	}
	body := map[string]any{"client_id": "apply-reply-failed", "changes": []spreadChange{{"d1", 1}, {"d2", 1}, {"d3", -1}}}
	path := "/fuel/spread/" + sp.ID + "/apply"
	if w := h.post(path, body); w.Code != 502 {
		t.Fatalf("failed batch: %d %s", w.Code, w.Body)
	}
	rec, ok := h.svc.idem.Get("apply-reply-failed")
	if !ok {
		t.Fatal("missing batch")
	}
	// Persist a reply before compensation, as recovery can do on startup.
	h.svc.materializeFeed(context.Background(), 0)
	h.svc.reconcileOnce(context.Background())
	for i := 0; i < 2; i++ {
		if i == 1 {
			h.restart()
			h.svc.Stop()
		}
		w := h.get("/fuel/entry/" + rec.EntryID)
		localCheck(t, w)
		r := decode[LogResponse](t, w)
		text := texts(r)
		if r.Status != StatusFailed || !strings.Contains(text, "Croquette is not logged.") || !strings.Contains(text, "Bread is not logged.") || !strings.Contains(text, "Corrected Soup") || strings.Contains(text, "+1") {
			t.Fatalf("recovered summary: %s", w.Body)
		}
		found := false
		for _, block := range r.Blocks {
			if block.Widget == "macros_today" {
				found = true
				added := block.Data.(map[string]any)["added"].(map[string]any)
				if added["kcal"] != float64(-50) || added["protein_g"] != float64(-2) {
					t.Fatalf("compensated addition still counted: %v", added)
				}
			}
		}
		if !found || len(r.Items) != 3 || !r.Items[0].Undone || r.Items[0].Effective.Kcal.float() != 0 {
			t.Fatalf("recovered state: %+v", r)
		}
		feed := decode[struct {
			Items []feedOut `json:"items"`
		}](t, h.get("/fuel/feed"))
		found = false
		for _, f := range feed.Items {
			if f.Role != "fuel" || f.EntryID == nil || *f.EntryID != rec.EntryID || len(f.Blocks) == 0 {
				continue
			}
			found = true
			if texts(LogResponse{Blocks: f.Blocks}) != text {
				t.Fatalf("stale feed summary: %+v", f.Blocks)
			}
			for _, block := range f.Blocks {
				if block.Widget == "macros_today" {
					added := block.Data.(map[string]any)["added"].(map[string]any)
					if added["kcal"] != float64(-50) {
						t.Fatalf("stale feed additions: %v", added)
					}
				}
			}
		}
		if !found {
			t.Fatal("missing recovered feed reply")
		}
		counts := h.svc.spreadCounts(sp, h.svc.today())
		if counts["d1"] != 0 || counts["d2"] != 0 || counts["d3"] != 2 {
			t.Fatalf("recovered counts: %v", counts)
		}
		n := len(h.svc.journal.Ops())
		if w := h.post(path, body); w.Code != 502 || len(h.svc.journal.Ops()) != n {
			t.Fatalf("failed replay: %d %s", w.Code, w.Body)
		}
	}
}
