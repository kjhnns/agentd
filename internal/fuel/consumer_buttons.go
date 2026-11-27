package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

type consumerButtonView struct {
	Key        string     `json:"key"`
	Item       string     `json:"item"`
	Kind       string     `json:"kind"`
	Label      string     `json:"label"`
	PortionG   *float64   `json:"portion_g"`
	VolumeML   *float64   `json:"volume_ml"`
	Scale      float64    `json:"scale"`
	Kcal       *float64   `json:"kcal"`
	ProteinG   *float64   `json:"protein_g"`
	Pinned     bool       `json:"pinned"`
	LastUsedAt *time.Time `json:"last_used_at"`
	PinRank    *int       `json:"pin_rank"`
	Score      float64    `json:"score"`
}

type consumerWorkoutButtonView struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	Kcal      float64   `json:"kcal"`
	Minutes   int       `json:"minutes"`
	CreatedAt time.Time `json:"created_at"`
	PinRank   *int      `json:"pin_rank"`
}

func consumerWorkoutButton(b sqlstore.WorkoutButton) consumerWorkoutButtonView {
	return consumerWorkoutButtonView{ID: b.ID, Label: b.Label, Kcal: b.Kcal, Minutes: b.Minutes, CreatedAt: b.CreatedAt}
}

func buttonMatchesQuery(item, label, q string) bool {
	item, label = strings.ToLower(item), strings.ToLower(label)
	for _, word := range strings.Fields(strings.ToLower(q)) {
		if !strings.Contains(item, word) && !strings.Contains(label, word) {
			return false
		}
	}
	return true
}

func (s *Service) consumerGetButtons(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	limit, err := consumerLimit(r, "limit", 12, 40)
	if err != nil {
		return nil, err
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if utf8.RuneCountInString(q) > 60 {
		return nil, errf(400, "bad_input", false, "q must be at most 60 characters")
	}
	uses, err := s.consumerButtonUses(r, db)
	if err != nil {
		return nil, err
	}
	stored, err := db.ListButtons(r.Context())
	if err != nil {
		return nil, err
	}
	prefs := []ButtonPreference{}
	workoutPrefs := map[string]sqlstore.ButtonPreference{}
	for _, p := range stored {
		if strings.HasPrefix(p.Key, "workout:") {
			workoutPrefs[strings.TrimPrefix(p.Key, "workout:")] = p
			continue
		}
		prefs = append(prefs, ButtonPreference{Key: p.Key, PinRank: p.PinRank, Hidden: p.Hidden, Label: p.Label, Scale: p.Scale})
	}
	pinned, suggested := []consumerButtonView{}, []consumerButtonView{}
	var ranked []RankedButton
	var searchLabels map[string]string
	if q != "" {
		ranked = rankSearchButtons(uses, prefs, s.o.Now())
		searchLabels = make(map[string]string, len(prefs))
		for _, p := range prefs {
			if p.Label != nil {
				searchLabels[p.Key] = *p.Label
			}
		}
	} else {
		ranked = RankButtons(uses, prefs, s.o.Now(), limit)
	}
	for _, b := range ranked {
		if q != "" && (!buttonMatchesQuery(b.Item, searchLabels[b.Key], q) || (b.PinRank == nil && len(suggested) >= limit)) {
			continue
		}
		view := consumerButtonView{Key: b.Key, Item: b.Item, Kind: b.Kind, Label: b.Label,
			PortionG: b.PortionG, VolumeML: b.VolumeML, Scale: b.Scale, Kcal: b.Kcal, ProteinG: b.ProteinG,
			Pinned: b.Pinned, PinRank: b.PinRank, Score: b.Score}
		if !b.LastUsedAt.IsZero() {
			at := b.LastUsedAt
			view.LastUsedAt = &at
		}
		if b.PinRank != nil {
			pinned = append(pinned, view)
		} else {
			suggested = append(suggested, view)
		}
	}
	buttons, err := db.ListWorkoutButtons(r.Context())
	if err != nil {
		return nil, err
	}
	workouts := []consumerWorkoutButtonView{}
	for _, b := range buttons {
		pref := workoutPrefs[b.ID]
		if pref.Hidden {
			continue
		}
		view := consumerWorkoutButton(b)
		view.PinRank = pref.PinRank
		if pref.Label != nil {
			view.Label = *pref.Label
		}
		// Workout energy and minutes stay the saved values.
		workouts = append(workouts, view)
	}
	sort.SliceStable(workouts, func(i, j int) bool {
		a, b := workouts[i].PinRank, workouts[j].PinRank
		if (a == nil) != (b == nil) {
			return a != nil
		}
		return a != nil && *a < *b
	})
	return map[string]any{"pinned": pinned, "suggested": suggested, "workouts": workouts}, nil
}

func (s *Service) consumerPutButton(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
	fields, err := consumerObject(raw, "pin_rank", "hidden", "label", "scale")
	if err != nil {
		return nil, err
	}
	key := r.PathValue("key")
	if strings.TrimSpace(key) == "" {
		return nil, consumerInvalid("key", "required")
	}
	prefs, err := db.ListButtons(r.Context())
	if err != nil {
		return nil, err
	}
	p := sqlstore.ButtonPreference{Key: key}
	existing := false
	for _, old := range prefs {
		if old.Key == key {
			p = old
			existing = true
			break
		}
	}
	for field, raw := range fields {
		var out any
		switch field {
		case "pin_rank":
			out = &p.PinRank
		case "hidden":
			p.Hidden = false
			out = &p.Hidden
		case "label":
			out = &p.Label
		case "scale":
			out = &p.Scale
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, consumerInvalid(field, "invalid field type")
		}
	}
	if p.PinRank != nil && *p.PinRank < 0 {
		return nil, consumerInvalid("pin_rank", "must be nonnegative")
	}
	if p.Scale != nil && *p.Scale <= 0 {
		return nil, consumerInvalid("scale", "must be positive")
	}
	if !existing {
		known := false
		if strings.HasPrefix(key, "workout:") {
			buttons, err := db.ListWorkoutButtons(r.Context())
			if err != nil {
				return nil, err
			}
			for _, b := range buttons {
				known = known || key == "workout:"+b.ID
			}
		} else {
			known, err = db.HasLoggedButtonKey(r.Context(), key)
			if err != nil {
				return nil, err
			}
		}
		if !known {
			return nil, consumerInvalid("key", "must belong to a logged item or an existing workout button")
		}
	}
	p.UpdatedAt = s.o.Now()
	if err := db.UpsertButton(r.Context(), p); err != nil {
		return nil, err
	}
	return map[string]any{"key": p.Key, "pin_rank": p.PinRank, "hidden": p.Hidden, "label": p.Label, "scale": p.Scale}, nil
}

func (s *Service) consumerPostWorkoutButton(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
	var in struct {
		Label   *string  `json:"label"`
		Kcal    *float64 `json:"kcal"`
		Minutes *int     `json:"minutes"`
	}
	if err := consumerDecode(raw, &in); err != nil {
		return nil, err
	}
	if err := consumerWorkoutValues(in.Label, in.Kcal, in.Minutes); err != nil {
		return nil, err
	}
	out, err := db.UpsertWorkoutButton(r.Context(), sqlstore.WorkoutButton{ID: newID("wb_"), Label: *in.Label, Kcal: *in.Kcal, Minutes: *in.Minutes, CreatedAt: s.o.Now()})
	return consumerWorkoutButton(out), err
}
func (s *Service) consumerDeleteWorkoutButton(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	err := db.DeleteWorkoutButton(r.Context(), r.PathValue("id"), s.o.Now())
	return map[string]any{"deleted": true}, err
}

// consumerButtonUses reads the same effective item data as recentScan.
func (s *Service) consumerButtonUses(r *http.Request, db *sqlstore.Store) ([]ButtonUse, error) {
	today, err := s.consumerToday(r.Context(), db)
	if err != nil {
		return nil, err
	}
	for i := 0; i <= 400; i++ {
		date := dateAdd(today, -i)
		maxAge := time.Hour
		if i < 2 {
			maxAge = time.Minute
		}
		if s.cache.Age(date) >= maxAge {
			if err := s.cache.RefreshDay(r.Context(), date); err != nil {
				return nil, errWindow
			}
		}
	}
	var dayRows [][]Value
	s.cache.View(func() {
		for i := 0; i <= 400; i++ {
			rows, _, _ := s.cache.rowsLocked(dateAdd(today, -i))
			dayRows = append(dayRows, rows)
		}
	})
	uses := []ButtonUse{}
	for _, rows := range dayRows {
		for _, g := range groupRows(rows) {
			if g.orig.Data == nil || g.c.undone {
				continue
			}
			d := g.orig.Data
			name, _ := d["item"].(string)
			if strings.TrimSpace(name) == "" {
				continue
			}
			if n := baseName(g); n != "" {
				name = n
			}
			orig := macrosFromData(d)
			orig.normalizeNetCarbs()
			portion, volume := amountsAfter(g, g.c.effective(), orig)
			kind := "food"
			if k, _ := d["kind"].(string); k == "drink" || k == "supplement" {
				kind = k
			}
			at := g.orig.CreatedAt
			if ts, _ := d["eaten_at"].(string); ts != "" {
				if t, err := time.Parse(time.RFC3339, ts); err == nil {
					at = t
				}
			}
			if at.Before(s.o.Now().Add(-400 * 24 * time.Hour)) {
				continue
			}
			eff := g.c.effective()
			ls := reduceLevers(g)
			src := &RecentItem{ItemMetrics: itemMetricsForGroup(g), SpreadItem: spreadItemFromGroup(g),
				Item: strings.TrimSpace(name), Kind: kind, PortionG: portion, VolumeML: volume,
				Macros: eff, LastEatenAt: at, levers: ls.amount, brew: ls.brew}
			uses = append(uses, ButtonUse{Key: recentKey(kind, name, portion, volume), Item: src.Item, Kind: kind,
				PortionG: portion, VolumeML: volume, Kcal: eff.Kcal.ptr(), ProteinG: eff.Protein.ptr(), At: at, source: src})
		}
	}
	return uses, nil
}

// handleButtonLog uses the repeat journal, row writer, feed and response pipeline.
func (s *Service) handleButtonLog(w http.ResponseWriter, r *http.Request) {
	if p, ok := PrincipalFromContext(r.Context()); ok && p.Scope == "read" {
		writeErr(w, errf(403, "forbidden", false, "insufficient scope"))
		return
	}
	t0 := time.Now()
	if e := s.acquireSlot(r.Context()); e != nil {
		writeErr(w, e)
		return
	}
	defer func() { <-s.slots }()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(s.o.ReadDeadline))
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		ClientID  string `json:"client_id"`
		LocalTime string `json:"local_time"`
	}
	err := decodeStrict(r.Body, &body)
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		if maxBytesErr(err) {
			writeErr(w, errf(http.StatusRequestEntityTooLarge, "too_large", false, "body too large"))
			return
		}
		writeErr(w, errf(http.StatusBadRequest, "bad_input", false, "bad JSON body"))
		return
	}
	if !clientIDRe.MatchString(body.ClientID) {
		writeErr(w, errf(http.StatusBadRequest, "bad_input", false, "client_id is required"))
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.o.Budget)
	defer cancel()
	now := s.o.Now()
	key := r.PathValue("key")
	// Hash the tap, not mutable preferences or the newest use.
	hash := fmt.Sprintf("button|%s|%s", key, strings.TrimSpace(body.LocalTime))
	claim, ce := s.claim(ctx, body.ClientID, "log", hash)
	if ce != nil {
		writeErr(w, ce)
		return
	}
	if claim.replay != nil {
		if err := s.replayRequestCalendar(ctx, body.LocalTime); err != nil {
			consumerError(w, err)
			return
		}
		s.replayLog(ctx, w, *claim.replay)
		return
	}
	defer claim.release()

	targets, terr := s.loadTargets()
	if terr != nil {
		writeErr(w, errf(http.StatusServiceUnavailable, "targets_invalid", false, "targets invalid"))
		return
	}
	eatenAt := now
	if body.LocalTime != "" {
		t, err := time.Parse(time.RFC3339, body.LocalTime)
		if err != nil {
			writeErr(w, errf(http.StatusBadRequest, "bad_input", false, "local_time must be RFC3339 with an offset"))
			return
		}
		if now.Sub(t) > 48*time.Hour || t.Sub(now) > 5*time.Minute {
			writeErr(w, errf(http.StatusBadRequest, "bad_input", false, "local_time more than 48 h in the past or 5 min in the future"))
			return
		}
		eatenAt = t
	}

	if s.o.Consumer && s.o.AccountID != "" {
		if _, err := s.protocolRequestLocation(ctx, body.LocalTime); err != nil {
			consumerError(w, err)
			return
		}
	}
	var src *RecentItem
	var scale float64
	err = s.consumerWrite(ctx, func() error {
		var err error
		src, scale, err = s.consumerButtonSource(r.WithContext(ctx), key, now)
		return err
	})
	if err != nil {
		consumerError(w, err)
		return
	}
	for _, k := range []string{"kcal", "protein_g", "carbs_g", "fat_g", "sat_fat_g"} {
		if !src.Macros.Get(k).OK {
			writeErr(w, errf(http.StatusBadRequest, "bad_input", false, "this item has unknown macros and cannot be logged again; describe it instead"))
			return
		}
	}
	if e := s.rateCheck(now); e != nil {
		writeErr(w, e)
		return
	}
	loc := targets.loc
	if s.o.Consumer {
		loc, err = s.protocolRequestLocation(ctx, body.LocalTime)
		if err != nil {
			consumerError(w, err)
			return
		}
	}
	if body.LocalTime != "" {
		_, offset := eatenAt.Zone()
		if err = s.consumerWrite(ctx, func() error { return s.protocolRememberOffset(ctx, &offset) }); err != nil {
			consumerError(w, err)
			return
		}
	}
	date := eatenAt.In(loc).Format("2006-01-02")

	entry := Entry{ID: newID("en_"), ClientID: body.ClientID, Date: date, EatenAt: eatenAt, CreatedAt: now,
		Intent: "log", PhotoIDs: []string{}, ReqHash: hash, UserText: "again: " + src.Item}
	m := src.Macros.Scale(scale) // required macros are known (checked above)
	it := Item{ItemMetrics: src.ItemMetrics.scale(scale), SpreadItem: src.SpreadItem.scaled(scale), ID: newID("it_"), EntryID: entry.ID, Date: date, Name: src.Item, Basis: "repeat", Orig: m, EatenAt: eatenAt, Kind: src.Kind,
		levers: src.levers.scale(scale), brew: src.brew}
	if src.VolumeML != nil {
		m.VolumeML = known(toTenth(*src.VolumeML * scale)) // the current volume, scaled
		it.Orig = m
	}
	if src.PortionG != nil {
		p := round1(*src.PortionG * scale)
		it.PortionG = &p
	}
	entry.ItemIDs = []string{it.ID}
	opID := newID("op_")
	op := Op{ID: opID, Kind: "original", EntryID: entry.ID, ItemID: it.ID, RowItemID: it.ID, Date: date,
		Data: originalRowData(it, opID, ""), Macros: m, CreatedAt: now, State: OpPending,
		Attempts: 1, LastTry: s.o.Now()}

	tWrite := time.Now()
	s.stateMu.Lock()
	persistErr := s.journal.AppendCtx(ctx, journalRec{T: "txn", Entry: &entry, Items: []Item{it}, Ops: []Op{op}})
	s.stateMu.Unlock()
	if err := persistErr; err != nil {
		switch {
		case err == ErrDeadline:
			writeErr(w, errf(http.StatusGatewayTimeout, "timeout", true, "took too long; nothing was written, retry"))
		default:
			writeErr(w, errf(http.StatusInternalServerError, "internal", true, "could not persist the request"))
		}
		return
	}
	if err := s.idem.Put(idemRec{ClientID: body.ClientID, Hash: hash, Kind: "log", At: now, EntryID: entry.ID, ItemIDs: entry.ItemIDs}); err != nil {
		log.Printf("fuel: idem reservation for %s failed (the journal identity still holds)", entry.ID)
	}
	s.runOps(ctx, []Op{op})
	writeD := time.Since(tWrite)

	ready := s.renderReady(ctx, date)
	resp, status := s.buildLogResponse(entry)
	if resp.renderErr != nil {
		writeErr(w, errf(http.StatusServiceUnavailable, "targets_invalid", false, "targets invalid; the request itself was saved, retry to see it"))
		return
	}
	resp.LatencyMs = map[string]int{"upload": 0, "asr": 0, "model": 0, "write": ms(writeD), "total": ms(time.Since(t0))}
	if ready {
		s.appendEntryFeed(entry, resp.Blocks)
	}
	code := http.StatusOK
	switch status {
	case StatusPending:
		code = http.StatusAccepted
	case StatusFailed:
		writeErr(w, errf(http.StatusBadGateway, "upstream_failed", false, "Variables rejected the row; nothing more is written"))
		return
	}
	b, _ := jsonMarshal(resp)
	if status == StatusDone && ready {
		s.coachEvent(entry, resp.Items, resp.Snapshot)
		_ = s.idem.Put(idemRec{ClientID: body.ClientID, Hash: hash, Kind: "log", At: now, EntryID: entry.ID, ItemIDs: entry.ItemIDs, Status: code, Response: b})
	}
	s.logLine("relog", entry.ID, 1, resp.LatencyMs, status)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(b, '\n'))
}

func (s *Service) consumerButtonSource(r *http.Request, key string, now time.Time) (*RecentItem, float64, error) {
	lock, _ := s.itemLocks.LoadOrStore("consumer:routes", &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if s.local == nil {
		return nil, 0, errf(503, "busy", true, "consumer store unavailable")
	}
	uses, err := s.consumerButtonUses(r, s.local.db)
	if err != nil {
		return nil, 0, err
	}
	stored, err := s.local.db.ListButtons(r.Context())
	if err != nil {
		return nil, 0, err
	}
	prefs := make([]ButtonPreference, 0, len(stored))
	for _, p := range stored {
		if !strings.HasPrefix(p.Key, "workout:") {
			prefs = append(prefs, ButtonPreference{Key: p.Key, PinRank: p.PinRank, Hidden: p.Hidden, Label: p.Label, Scale: p.Scale})
		}
	}
	var src *RecentItem
	scale := 1.0
	for _, b := range RankButtons(uses, prefs, now, len(uses)+len(prefs)) {
		if b.Key == key {
			src, scale = b.source, b.Scale
			break
		}
	}
	if src == nil {
		return nil, 0, errf(http.StatusNotFound, "not_found", false, "unknown button")
	}
	return src, scale, nil
}
