package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Unit is the one immutable serving size of a dish (spec 26).
type Unit struct {
	Label  string   `json:"label"`
	Plural string   `json:"plural"`
	G      *float64 `json:"g"`
	ML     *float64 `json:"ml"`
}
type Dish struct {
	ID         string     `json:"dish_id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	PhotoIndex int        `json:"photo_index"`
	X          *float64   `json:"x"`
	Y          *float64   `json:"y"`
	Unit       Unit       `json:"unit"`
	PerUnit    DishMacros `json:"per_unit"`
	Levers     *Levers    `json:"levers"`
}
type DishMacros struct {
	Kcal     *float64 `json:"kcal"`
	Protein  *float64 `json:"protein_g"`
	Carbs    *float64 `json:"carbs_g"`
	Fat      *float64 `json:"fat_g"`
	SatFat   *float64 `json:"sat_fat_g"`
	NetCarbs *float64 `json:"net_carbs_g"`
	Fiber    *float64 `json:"fiber_g"`
	Caffeine *float64 `json:"caffeine_mg"`
	Alcohol  *float64 `json:"alcohol_g"`
}
type Spread struct {
	ID        string    `json:"spread_id"`
	CreatedAt time.Time `json:"created_at"`
	Title     string    `json:"title"`
	PhotoIDs  []string  `json:"photo_ids"`
	EntryID   *string   `json:"entry_id"`
	Dishes    []Dish    `json:"dishes"`
}

// SpreadItem is persisted on the original food row and journal item. Reads
// replace UnitCount with the effective count; the template never changes.
type SpreadItem struct {
	SpreadID  string   `json:"spread_id,omitempty"`
	DishID    string   `json:"dish_id,omitempty"`
	Unit      *Unit    `json:"unit,omitempty"`
	UnitCount *float64 `json:"unit_count,omitempty"`
}

func (m SpreadItem) putInto(d map[string]any) {
	if m.SpreadID == "" {
		return
	}
	d["spread_id"], d["dish_id"], d["unit"], d["unit_count"] = m.SpreadID, m.DishID, m.Unit, m.UnitCount
}
func (m SpreadItem) scaled(scale float64) SpreadItem {
	if m.UnitCount != nil {
		n := round1(*m.UnitCount * scale)
		m.UnitCount = &n
	}
	return m
}
func spreadItemFromGroup(g *group) SpreadItem {
	var m SpreadItem
	if g != nil {
		b, _ := json.Marshal(g.orig.Data)
		_ = json.Unmarshal(b, &m)
	}
	return spreadItemForRows(m, g)
}
func spreadItemForRows(m SpreadItem, g *group) SpreadItem {
	if m.Unit == nil {
		return m
	}
	n := 0.0
	if g != nil && !g.c.undone {
		base, _, _ := groupBase(g)
		p, v := amountsAfter(g, g.c.effective(), base)
		if m.Unit.G != nil && p != nil {
			n = *p / *m.Unit.G
		}
		if m.Unit.ML != nil && v != nil {
			n = *v / *m.Unit.ML
		}
	}
	n = round1(n)
	m.UnitCount = &n
	return m
}
func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func shortText(s string, max int) bool {
	n := utf8.RuneCountInString(strings.TrimSpace(s))
	return n > 0 && n <= max
}
func (u Unit) validate() error {
	if !shortText(u.Label, 16) || !shortText(u.Plural, 32) || (u.G == nil) == (u.ML == nil) {
		return fmt.Errorf("unit needs label, plural and exactly one of g or ml")
	}
	for _, p := range []*float64{u.G, u.ML} {
		if p != nil && (!finite(*p) || *p <= 0 || *p > 5000) {
			return fmt.Errorf("unit amount must be positive and at most 5000")
		}
	}
	return nil
}
func (d Dish) modelItem() ModelItem {
	m := d.PerUnit
	return ModelItem{Item: d.Name, Kind: d.Kind, PortionG: d.Unit.G, VolumeML: d.Unit.ML, PortionBasis: "stated", Kcal: m.Kcal, ProteinG: m.Protein, CarbsG: m.Carbs, FatG: m.Fat, SatFatG: m.SatFat, NetCarbsG: m.NetCarbs, FiberG: m.Fiber, CaffeineMG: m.Caffeine, AlcoholG: m.Alcohol, Levers: d.Levers}
}
func (sp *Spread) validate() error {
	if !shortText(sp.Title, 60) || len(sp.PhotoIDs) < 1 || len(sp.PhotoIDs) > 4 || len(sp.Dishes) < 1 || len(sp.Dishes) > 20 {
		return fmt.Errorf("title, 1 to 4 photos and 1 to 20 dishes required")
	}
	seen := map[string]bool{}
	for i := range sp.Dishes {
		d := &sp.Dishes[i]
		if d.ID == "" {
			d.ID = fmt.Sprintf("d%d", i+1)
		}
		n, err := strconv.Atoi(strings.TrimPrefix(d.ID, "d"))
		if err != nil || n < 1 || n > 20 || d.ID != fmt.Sprintf("d%d", n) || seen[d.ID] {
			return fmt.Errorf("dish_id must be unique d1 to d20")
		}
		seen[d.ID] = true
		if !shortText(d.Name, 60) || (d.Kind != "food" && d.Kind != "drink" && d.Kind != "supplement") || d.PhotoIndex < 0 || d.PhotoIndex >= len(sp.PhotoIDs) {
			return fmt.Errorf("invalid dish name, kind or photo_index")
		}
		for _, p := range []*float64{d.X, d.Y} {
			if p != nil && (!finite(*p) || *p < 0 || *p > 1) {
				return fmt.Errorf("pins must be between 0 and 1")
			}
		}
		if err := d.Unit.validate(); err != nil {
			return err
		}
		b, err := json.Marshal(map[string]any{"intent": "log", "items": []ModelItem{d.modelItem()}, "text": "", "widgets": []string{}, "clinical_topic": false})
		if err != nil {
			return err
		}
		if _, err = validateOutput(b); err != nil {
			return err
		}
	}
	return nil
}
func (j *Journal) Spread(id string) (Spread, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	sp, ok := j.spreads[id]
	return sp, ok
}
func (j *Journal) Spreads() []Spread {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := []Spread{}
	for _, sp := range j.spreads {
		out = append(out, sp)
	}
	return out
}

func stripSpreadItem(raw json.RawMessage) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("item must be an object")
	}
	// unit is server-owned; accepting it here would allow two competing bases.
	if _, ok := obj["unit"]; ok {
		return nil, fmt.Errorf("unit is copied from the dish; omit it")
	}
	for _, k := range []string{"spread_id", "dish_id", "unit_count"} {
		delete(obj, k)
	}
	return json.Marshal(obj)
}
func (s *Service) bindSpreadItems(t *chatTurn, raw []json.RawMessage, out *ModelOutput) *apiError {
	for i, b := range raw {
		var m SpreadItem
		if err := json.Unmarshal(b, &m); err != nil {
			return errf(400, "bad_input", false, "invalid spread item fields")
		}
		if m.SpreadID == "" && m.DishID == "" && m.UnitCount == nil {
			continue
		}
		sp, ok := s.journal.Spread(m.SpreadID)
		if !ok || t == nil || sp.EntryID == nil || *sp.EntryID != t.entryID {
			return errf(400, "bad_input", false, "item must name a spread made in this turn")
		}
		var dish *Dish
		for j := range sp.Dishes {
			if sp.Dishes[j].ID == m.DishID {
				dish = &sp.Dishes[j]
			}
		}
		if dish == nil || m.UnitCount == nil || !finite(*m.UnitCount) || *m.UnitCount <= 0 {
			return errf(400, "bad_input", false, "dish_id and positive unit_count required")
		}
		mi := &out.Items[i]
		amount, unit := mi.PortionG, dish.Unit.G
		if dish.Unit.ML != nil {
			amount, unit = mi.VolumeML, dish.Unit.ML
		}
		want := *unit * *m.UnitCount
		if amount == nil || !finite(want) || math.Abs(*amount-want) > want*0.01 || mi.StapleKey != nil {
			return errf(400, "bad_input", false, "portion must equal unit amount times unit_count within 1 percent; no staple override")
		}
		m.Unit = &dish.Unit
		mi.spread = m
	}
	return nil
}
func (s *Service) handleSpreadCreate(w http.ResponseWriter, r *http.Request) {
	t := turnOf(r)
	if s.tokenRole(r) != "agent" || t == nil {
		writeErr(w, errf(403, "agent_scope", false, "spreads require an agent token and open turn"))
		return
	}
	var body struct {
		ClientID string   `json:"client_id"`
		Title    string   `json:"title"`
		PhotoIDs []string `json:"photo_ids"`
		Dishes   []Dish   `json:"dishes"`
	}
	if !s.readJSONBody(w, r, &body) {
		return
	}
	if !clientIDRe.MatchString(body.ClientID) {
		writeErr(w, errf(400, "bad_input", false, "client_id required"))
		return
	}
	hash := hashOf("spread", body)
	if c := t.calls[body.ClientID]; c != nil {
		if c.hash != hash {
			writeErr(w, errf(409, "idempotency_conflict", false, "client_id already used"))
			return
		}
		if c.uncertain {
			writeErr(w, errTurnUncertain)
			return
		}
		e, _ := s.turnEntry(t)
		sp, _ := s.journal.Spread(e.SpreadID)
		writeJSON(w, 200, map[string]any{"spread": sp})
		return
	}
	e, ae := s.turnEntry(t)
	if ae != nil {
		writeErr(w, ae)
		return
	}
	if e.SpreadID != "" {
		writeErr(w, errf(409, "turn_spread_exists", false, "one spread per turn"))
		return
	}
	if body.PhotoIDs == nil {
		body.PhotoIDs = append([]string{}, e.PhotoIDs...)
	}
	owned := map[string]bool{}
	for _, id := range e.PhotoIDs {
		owned[id] = true
	}
	seen := map[string]bool{}
	for _, id := range body.PhotoIDs {
		if !owned[id] || seen[id] || s.photos.path(id) == "" {
			writeErr(w, errf(400, "bad_input", false, "photos must be distinct stored photos of this turn"))
			return
		}
		seen[id] = true
	}
	sp := Spread{ID: "sp_" + randHex(8), CreatedAt: s.o.Now(), Title: body.Title, PhotoIDs: body.PhotoIDs, EntryID: &e.ID, Dishes: body.Dishes}
	if err := sp.validate(); err != nil {
		writeErr(w, errf(400, "bad_input", false, "%v", err))
		return
	}
	e.SpreadID = sp.ID
	t.admit(body.ClientID, hash)
	s.stateMu.Lock()
	err := s.journal.AppendCtx(r.Context(), journalRec{T: "txn", Entry: &e, Spread: &sp})
	s.stateMu.Unlock()
	if err != nil {
		turnPersistErr(w, t, body.ClientID, err)
		return
	}
	writeJSON(w, 200, map[string]any{"spread": sp})
}
func (s *Service) spreadCounts(sp Spread, date string) map[string]float64 {
	counts := map[string]float64{}
	for _, d := range sp.Dishes {
		counts[d.ID] = 0
	}
	for _, it := range s.dayItems(date) {
		if it.SpreadID == sp.ID && it.UnitCount != nil {
			counts[it.DishID] = round1(counts[it.DishID] + *it.UnitCount)
		}
	}
	return counts
}
func (s *Service) spreadReadDate(w http.ResponseWriter, r *http.Request) (string, bool) {
	date := r.URL.Query().Get("date")
	if date == "" {
		date = s.today()
	}
	if _, err := time.Parse("2006-01-02", date); err != nil || date > s.today() || date < dateAdd(s.today(), -34) {
		writeErr(w, errf(400, "bad_input", false, "date must be today or one of the 34 preceding days"))
		return "", false
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.o.Budget)
	defer cancel()
	if !s.freshen(ctx, date) {
		writeErr(w, errf(502, "upstream_failed", true, "could not read food rows"))
		return "", false
	}
	return date, true
}
func (s *Service) handleSpread(w http.ResponseWriter, r *http.Request) {
	sp, ok := s.journal.Spread(r.PathValue("id"))
	if !ok {
		writeErr(w, errf(404, "not_found", false, "unknown spread"))
		return
	}
	date, ok := s.spreadReadDate(w, r)
	if !ok {
		return
	}
	s.stateMu.RLock()
	counts := s.spreadCounts(sp, date)
	s.stateMu.RUnlock()
	writeJSON(w, 200, map[string]any{"spread": sp, "counts": counts})
}
func (s *Service) handleSpreads(w http.ResponseWriter, r *http.Request) {
	days := 7
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 30 {
			writeErr(w, errf(400, "bad_input", false, "days must be 1 to 30"))
			return
		}
		days = n
	}
	date, ok := s.spreadReadDate(w, r)
	if !ok {
		return
	}
	all := s.journal.Spreads()
	sort.Slice(all, func(i, j int) bool {
		if all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].ID > all[j].ID
		}
		return all[i].CreatedAt.After(all[j].CreatedAt)
	})
	out := []any{}
	cutoff := s.o.Now().AddDate(0, 0, -days)
	s.stateMu.RLock()
	for _, sp := range all {
		if !sp.CreatedAt.Before(cutoff) {
			out = append(out, map[string]any{"spread": sp, "counts": s.spreadCounts(sp, date)})
		}
	}
	s.stateMu.RUnlock()
	writeJSON(w, 200, map[string]any{"spreads": out})
}

// A tap owns its client claim before selection, then the dish/day lock and
// (for a decrement) the selected item lock. Selection and writes share the
// normal food journal transaction, including the request's durable identity.
func (s *Service) handleSpreadTap(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID  string `json:"client_id"`
		DishID    string `json:"dish_id"`
		Delta     int    `json:"delta"`
		LocalTime string `json:"local_time"`
	}
	if !s.readJSONBody(w, r, &body) {
		return
	}
	if !clientIDRe.MatchString(body.ClientID) || (body.Delta != 1 && body.Delta != -1) {
		writeErr(w, errf(400, "bad_input", false, "client_id and delta 1 or -1 required"))
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.o.Budget)
	defer cancel()
	hash := hashOf("spread-tap", r.PathValue("id"), body)
	claim, ae := s.claim(ctx, body.ClientID, "log", hash)
	if ae != nil {
		writeErr(w, ae)
		return
	}
	if claim.replay != nil {
		e, ok := s.journal.Entry(claim.replay.EntryID)
		if !ok {
			writeErr(w, errf(500, "internal", false, "tap entry missing"))
			return
		}
		s.answerTap(ctx, w, e)
		return
	}
	defer claim.release()
	sp, ok := s.journal.Spread(r.PathValue("id"))
	if !ok {
		writeErr(w, errf(404, "not_found", false, "unknown spread"))
		return
	}
	var dish *Dish
	for i := range sp.Dishes {
		if sp.Dishes[i].ID == body.DishID {
			dish = &sp.Dishes[i]
		}
	}
	if dish == nil {
		writeErr(w, errf(400, "bad_input", false, "unknown dish"))
		return
	}
	now := s.o.Now()
	at := now
	if body.LocalTime != "" {
		var err error
		at, err = time.Parse(time.RFC3339, body.LocalTime)
		if err != nil || now.Sub(at) > 48*time.Hour || at.Sub(now) > 5*time.Minute {
			writeErr(w, errf(400, "bad_input", false, "local_time must be RFC3339, within 48 hours past and 5 minutes future"))
			return
		}
	}
	targets, err := s.loadTargets()
	if err != nil {
		writeErr(w, errf(503, "targets_invalid", false, "targets invalid"))
		return
	}
	date := at.In(targets.loc).Format("2006-01-02")
	lock := s.itemLock("spread:" + sp.ID + ":" + dish.ID + ":" + date)
	if !lock.LockCtx(ctx) {
		writeErr(w, errf(503, "busy", true, "tap busy"))
		return
	}
	defer lock.Unlock()
	if !s.freshen(ctx, date) {
		writeErr(w, errf(502, "upstream_failed", true, "could not read food rows"))
		return
	}
	e := Entry{ID: newID("en_"), ClientID: body.ClientID, ReqHash: hash, Date: date, EatenAt: at, CreatedAt: now, Intent: "log", PhotoIDs: sp.PhotoIDs, SpreadTap: true, SpreadID: sp.ID, UserText: fmt.Sprintf("%+d %s %s", body.Delta, dish.Unit.Label, dish.Name)}
	var its []Item
	var ops []Op
	if body.Delta == 1 {
		mi := dish.modelItem()
		n := 1.0
		mi.spread = SpreadItem{SpreadID: sp.ID, DishID: dish.ID, Unit: &dish.Unit, UnitCount: &n}
		its = s.buildItems(&ModelOutput{Items: []ModelItem{mi}}, e)
		its[0].Basis = "spread"
		it := its[0]
		e.ItemIDs = []string{it.ID}
		id := newID("op_")
		ops = []Op{{ID: id, Kind: "original", EntryID: e.ID, ItemID: it.ID, RowItemID: it.ID, Date: date, Data: originalRowData(it, id, strings.Join(sp.PhotoIDs, ",")), Macros: it.Orig, CreatedAt: now, State: OpPending, Attempts: 1, LastTry: now}}
	} else {
		// Re-select after acquiring the item lock if a concurrent chat undo or
		// move removed it. No stale selection can change another day's item.
		for {
			s.stateMu.RLock()
			candidates := s.dayItems(date)
			s.stateMu.RUnlock()
			var chosen *DayItem
			for i := range candidates {
				d := &candidates[i]
				// dayItems contains active rows, including fractions whose display
				// count rounds to zero.
				if d.SpreadID == sp.ID && d.DishID == dish.ID {
					if chosen == nil || s.newerSpreadItem(d.RowKey, chosen.RowKey) {
						chosen = d
					}
				}
			}
			if chosen == nil {
				writeErr(w, errf(409, "nothing_to_remove", false, "no active item of this dish on this day"))
				return
			}
			il := s.itemLock(chosen.RowKey)
			if !il.LockCtx(ctx) {
				writeErr(w, errf(503, "busy", true, "item busy"))
				return
			}
			if err := s.cache.RefreshDay(ctx, date); err != nil {
				il.Unlock()
				writeErr(w, errf(502, "upstream_failed", true, "could not read food rows"))
				return
			}
			it, exists := s.journal.Item(chosen.RowKey)
			rows, _, _ := s.cache.Rows(date)
			g := itemGroup(rows, chosen.RowKey)
			if !exists || g == nil || g.c.undone {
				il.Unlock()
				continue
			}
			v := s.viewItem(it)
			if v.pending || v.failed || !v.origDone {
				il.Unlock()
				writeErr(w, errf(409, "pending", true, "item is not ready"))
				return
			}
			m := spreadItemForRows(it.SpreadItem, g)
			count := *m.UnitCount
			var op *Op
			if count <= 1 {
				o := s.newCorrectionOp(it, requiredKnown(g.c.cancel()), "undo", nil)
				leverCancel(reduceLevers(g)).putInto(o.Data)
				op = &o
				e.Intent = "undo"
			} else {
				base, _, _ := groupBase(g)
				p, vol := amountsAfter(g, g.c.effective(), base)
				tgt := FixTarget{}
				// Reduce the current amount by one unit, using the current revised
				// nutrient base. absoluteCorrection takes an absolute target.
				if dish.Unit.G != nil {
					n := *p - *dish.Unit.G
					tgt.PortionG = &n
				} else {
					n := *vol - *dish.Unit.ML
					tgt.VolumeML = &n
				}
				op, ae = s.absoluteCorrection(it, rows, tgt, "fix", nil)
				e.Intent = "correct"
				if ae != nil {
					il.Unlock()
					writeErr(w, ae)
					return
				}
			}
			defer il.Unlock()
			e.ItemIDs = []string{it.ID}
			if op != nil {
				op.Attempts, op.LastTry = 1, now
				ops = []Op{*op}
				e.FixOps = []string{op.ID}
				e.FixLines = []FixLine{{OpID: op.ID, ItemID: it.ID, Text: e.UserText}}
			}
			break
		}
	}
	s.stateMu.Lock()
	err = s.journal.AppendCtx(ctx, journalRec{T: "txn", Entry: &e, Items: its, Ops: ops})
	s.stateMu.Unlock()
	if err != nil {
		writeErr(w, errf(500, "internal", true, "could not persist tap"))
		return
	}
	_ = s.idem.Put(idemRec{ClientID: body.ClientID, Hash: hash, Kind: "log", At: now, EntryID: e.ID, ItemIDs: e.ItemIDs})
	s.runOps(ctx, ops)
	s.answerTap(ctx, w, e)
}
func (s *Service) newerSpreadItem(a, b string) bool {
	createdAt := func(id string) time.Time {
		for _, op := range s.journal.ItemOps(id) {
			if op.Kind == "original" {
				return op.CreatedAt
			}
		}
		it, _ := s.journal.Item(id)
		e, _ := s.journal.Entry(it.EntryID)
		return e.CreatedAt
	}
	// A chat entry can predate an app tap while creating its item after it.
	at, bt := createdAt(a), createdAt(b)
	if !at.Equal(bt) {
		return at.After(bt)
	}
	return a > b
}
func (s *Service) answerTap(ctx context.Context, w http.ResponseWriter, e Entry) {
	if !s.renderReady(ctx, e.Date) {
		writeErr(w, errf(502, "upstream_failed", true, "tap saved; retry to read it"))
		return
	}
	sp, _ := s.journal.Spread(e.SpreadID)
	s.stateMu.RLock()
	resp, status := s.buildLogResponseLocked(e)
	counts := s.spreadCounts(sp, e.Date)
	s.stateMu.RUnlock()
	if resp.renderErr != nil {
		writeErr(w, errf(503, "targets_invalid", false, "tap saved; targets invalid"))
		return
	}
	if status == StatusFailed {
		writeErr(w, errf(502, "upstream_failed", false, "the food log rejected the tap"))
		return
	}
	s.appendEntryFeed(e, resp.Blocks)
	code := http.StatusOK
	if status == StatusPending {
		code = http.StatusAccepted
	}
	writeJSON(w, code, struct {
		LogResponse
		Counts map[string]float64 `json:"counts"`
	}{resp, counts})
}
