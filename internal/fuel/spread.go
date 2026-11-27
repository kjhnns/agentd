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

type spreadChange struct {
	DishID string `json:"dish_id"`
	Delta  int    `json:"delta"`
}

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
	s.applySpread(w, r, body.ClientID, body.LocalTime, hashOf("spread-tap", r.PathValue("id"), body), []spreadChange{{body.DishID, body.Delta}}, false)
}

func (s *Service) handleSpreadApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID  string         `json:"client_id"`
		Changes   []spreadChange `json:"changes"`
		LocalTime string         `json:"local_time"`
	}
	if !s.readJSONBody(w, r, &body) {
		return
	}
	if !clientIDRe.MatchString(body.ClientID) || len(body.Changes) < 1 || len(body.Changes) > 20 {
		writeErr(w, errf(400, "bad_input", false, "client_id and 1 to 20 changes required"))
		return
	}
	seen := map[string]bool{}
	for _, c := range body.Changes {
		if seen[c.DishID] || c.Delta == 0 || c.Delta < -50 || c.Delta > 50 {
			writeErr(w, errf(400, "bad_input", false, "changes need unique dishes and non-zero integer deltas from -50 to 50"))
			return
		}
		seen[c.DishID] = true
	}
	s.applySpread(w, r, body.ClientID, body.LocalTime, hashOf("spread-apply", r.PathValue("id"), body), body.Changes, true)
}

// Both routes claim the request before selection, lock dishes then items in
// stable key order, and plan every operation before the single journal commit.
func (s *Service) applySpread(w http.ResponseWriter, r *http.Request, clientID, localTime, hash string, changes []spreadChange, batch bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.o.Budget)
	defer cancel()
	claim, ae := s.claim(ctx, clientID, "log", hash)
	if ae != nil {
		writeErr(w, ae)
		return
	}
	if claim.replay != nil {
		if err := s.replayRequestCalendar(ctx, localTime); err != nil {
			consumerError(w, err)
			return
		}
		e, ok := s.journal.Entry(claim.replay.EntryID)
		if !ok {
			writeErr(w, errf(500, "internal", false, "spread entry missing"))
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
	dishes := map[string]Dish{}
	for _, d := range sp.Dishes {
		dishes[d.ID] = d
	}
	var dishIDs, descriptions []string
	negative := map[string]bool{}
	for _, c := range changes {
		d, ok := dishes[c.DishID]
		if !ok {
			writeErr(w, errf(400, "bad_input", false, "unknown dish"))
			return
		}
		dishIDs = append(dishIDs, d.ID)
		negative[d.ID] = c.Delta < 0
		unit := d.Unit.Plural
		if c.Delta == 1 || c.Delta == -1 {
			unit = d.Unit.Label
		}
		descriptions = append(descriptions, fmt.Sprintf("%s %+d %s", d.Name, c.Delta, unit))
	}
	now := s.o.Now()
	at := now
	if localTime != "" {
		var err error
		at, err = time.Parse(time.RFC3339, localTime)
		if err != nil || now.Sub(at) > 48*time.Hour || at.Sub(now) > 5*time.Minute {
			writeErr(w, errf(400, "bad_input", false, "local_time must be RFC3339, within 48 hours past and 5 minutes future"))
			return
		}
	}
	targets, err := s.requestTargets(ctx, localTime)
	if err != nil {
		consumerError(w, err)
		return
	}
	date := at.In(targets.loc).Format("2006-01-02")
	sort.Strings(dishIDs)
	for _, id := range dishIDs {
		lock := s.itemLock("spread:" + sp.ID + ":" + id + ":" + date)
		if !lock.LockCtx(ctx) {
			writeErr(w, errf(503, "busy", true, "spread busy"))
			return
		}
		defer lock.Unlock()
	}
	if !s.freshen(ctx, date) {
		writeErr(w, errf(502, "upstream_failed", true, "could not read food rows"))
		return
	}
	candidates, unlock, ae := s.lockSpreadItems(ctx, sp.ID, date, negative)
	if ae != nil {
		writeErr(w, ae)
		return
	}
	defer unlock()
	sort.Slice(candidates, func(i, j int) bool { return s.newerSpreadItem(candidates[i].RowKey, candidates[j].RowKey) })
	rows, _, _ := s.cache.Rows(date)
	e := Entry{ID: newID("en_"), ClientID: clientID, ReqHash: hash, Date: date, EatenAt: at, CreatedAt: now, Intent: "log", PhotoIDs: sp.PhotoIDs, SpreadTap: true, SpreadID: sp.ID, UserText: "Saved photo: " + strings.Join(descriptions, ", ")}
	if !batch {
		c := changes[0]
		e.UserText = fmt.Sprintf("%+d %s %s", c.Delta, dishes[c.DishID].Unit.Label, dishes[c.DishID].Name)
	}
	var its []Item
	var ops []Op
	for ci, c := range changes {
		dish := dishes[c.DishID]
		if c.Delta > 0 {
			it, op := s.spreadAddition(sp, dish, c.Delta, e)
			its = append(its, it)
			ops = append(ops, op)
			e.ItemIDs = append(e.ItemIDs, it.ID)
			e.FixLines = append(e.FixLines, FixLine{OpID: op.ID, ItemID: it.ID, Text: descriptions[ci]})
			continue
		}
		remaining := float64(-c.Delta)
		for _, d := range candidates {
			if d.DishID != c.DishID || remaining <= 0 {
				continue
			}
			it, exists := s.journal.Item(d.RowKey)
			g := itemGroup(rows, d.RowKey)
			if !exists || g == nil || g.c.undone {
				continue
			}
			v := s.viewItem(it)
			if v.pending || v.failed || !v.origDone {
				writeErr(w, errf(409, "pending", true, "item is not ready"))
				return
			}
			count := *spreadItemForRows(it.SpreadItem, g).UnitCount
			op, ae := s.spreadRemoval(it, dish, rows, remaining)
			if ae != nil {
				writeErr(w, ae)
				return
			}
			e.ItemIDs = append(e.ItemIDs, it.ID)
			if op != nil {
				op.Attempts, op.LastTry = 1, now
				ops = append(ops, *op)
				text := describeFix(it, op)
				if op.Reason == "undo" {
					text = "Removed " + it.Name + "."
				}
				if !batch {
					text = e.UserText
				}
				e.FixLines = append(e.FixLines, FixLine{OpID: op.ID, ItemID: it.ID, Text: text})
			}
			if !batch {
				// Legacy -1 also removes a fractional item smaller than one unit.
				remaining = 0
				e.Intent = "correct"
				if count <= 1 {
					e.Intent = "undo"
				}
			} else {
				remaining = round1(remaining - count)
				e.Intent = "correct"
			}
		}
		if remaining > 0 {
			writeErr(w, errf(409, "nothing_to_remove", false, "not enough active units of this dish on this day"))
			return
		}
	}
	if isChatFix(e) {
		// Mixed batches include originals here so status and the reply's
		// macro delta account for every operation of this entry.
		for _, op := range ops {
			e.FixOps = append(e.FixOps, op.ID)
		}
	} else {
		e.FixLines = nil
	}
	if len(its) > 0 {
		// New items make this a meal even when the batch also corrects
		// earlier items. Keep those corrections in FixOps/FixLines.
		e.Intent = "log"
	}
	if err := s.rememberRequestOffset(ctx, localTime); err != nil {
		consumerError(w, err)
		return
	}
	s.stateMu.Lock()
	err = s.journal.AppendCtx(ctx, journalRec{T: "txn", Entry: &e, Items: its, Ops: ops})
	s.stateMu.Unlock()
	if err != nil {
		writeErr(w, errf(500, "internal", true, "could not persist spread changes"))
		return
	}
	_ = s.idem.Put(idemRec{ClientID: clientID, Hash: hash, Kind: "log", At: now, EntryID: e.ID, ItemIDs: e.ItemIDs})
	s.runOps(ctx, ops)
	s.answerTap(ctx, w, e)
}

// Keep locks in the same order as chat fixes/moves. Re-select after refreshing
// under those locks; a concurrent move may have introduced a new candidate.
func (s *Service) lockSpreadItems(ctx context.Context, spreadID, date string, negative map[string]bool) ([]DayItem, func(), *apiError) {
	selectItems := func() []DayItem {
		s.stateMu.RLock()
		defer s.stateMu.RUnlock()
		var out []DayItem
		for _, d := range s.dayItems(date) {
			if d.SpreadID == spreadID && negative[d.DishID] {
				out = append(out, d)
			}
		}
		return out
	}
	for {
		items := selectItems()
		sort.Slice(items, func(i, j int) bool { return items[i].RowKey < items[j].RowKey })
		var locks []*itemMutex
		unlock := func() {
			for _, l := range locks {
				l.Unlock()
			}
		}
		locked := map[string]bool{}
		for _, d := range items {
			l := s.itemLock(d.RowKey)
			if !l.LockCtx(ctx) {
				unlock()
				return nil, nil, errf(503, "busy", true, "item busy")
			}
			locks = append(locks, l)
			locked[d.RowKey] = true
		}
		if len(items) > 0 {
			if err := s.cache.RefreshDay(ctx, date); err != nil {
				unlock()
				return nil, nil, errf(502, "upstream_failed", true, "could not read food rows")
			}
		}
		current := selectItems()
		retry := false
		for _, d := range current {
			retry = retry || !locked[d.RowKey]
		}
		if !retry {
			return current, unlock, nil
		}
		unlock()
		if ctx.Err() != nil {
			return nil, nil, errf(503, "busy", true, "item busy")
		}
	}
}

func (s *Service) spreadAddition(sp Spread, dish Dish, count int, e Entry) (Item, Op) {
	mi := dish.modelItem()
	n := float64(count)
	for _, p := range []**float64{&mi.PortionG, &mi.VolumeML, &mi.Kcal, &mi.ProteinG, &mi.CarbsG, &mi.FatG, &mi.SatFatG, &mi.NetCarbsG, &mi.FiberG, &mi.CaffeineMG, &mi.AlcoholG} {
		if *p != nil {
			v := **p * n
			*p = &v
		}
	}
	if mi.Levers != nil {
		lev := *mi.Levers
		for _, p := range lev.ptrs() {
			if *p != nil {
				v := **p * n
				*p = &v
			}
		}
		mi.Levers = &lev
	}
	mi.spread = SpreadItem{SpreadID: sp.ID, DishID: dish.ID, Unit: &dish.Unit, UnitCount: &n}
	it := s.buildItems(&ModelOutput{Items: []ModelItem{mi}}, e)[0]
	it.Basis = "spread"
	id := newID("op_")
	return it, Op{ID: id, Kind: "original", EntryID: e.ID, ItemID: it.ID, RowItemID: it.ID, Date: e.Date, Data: originalRowData(it, id, strings.Join(sp.PhotoIDs, ",")), Macros: it.Orig, CreatedAt: e.CreatedAt, State: OpPending, Attempts: 1, LastTry: e.CreatedAt}
}

func (s *Service) spreadRemoval(it Item, dish Dish, rows []Value, count float64) (*Op, *apiError) {
	g := itemGroup(rows, it.ID)
	if *spreadItemForRows(it.SpreadItem, g).UnitCount <= count {
		op := s.newCorrectionOp(it, requiredKnown(g.c.cancel()), "undo", nil)
		leverCancel(reduceLevers(g)).putInto(op.Data)
		return &op, nil
	}
	base, _, _ := groupBase(g)
	p, vol := amountsAfter(g, g.c.effective(), base)
	tgt := FixTarget{}
	// Absolute amount against the latest revised base, just like tap -1.
	if dish.Unit.G != nil {
		n := *p - count**dish.Unit.G
		tgt.PortionG = &n
	} else {
		n := *vol - count**dish.Unit.ML
		tgt.VolumeML = &n
	}
	return s.absoluteCorrection(it, rows, tgt, "fix", nil)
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
