package fuel

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

type consumerButtonView struct {
	Key        string    `json:"key"`
	Item       string    `json:"item"`
	Kind       string    `json:"kind"`
	Label      string    `json:"label"`
	PortionG   *float64  `json:"portion_g"`
	VolumeML   *float64  `json:"volume_ml"`
	LastUsedAt time.Time `json:"last_used_at"`
	PinRank    *int      `json:"pin_rank"`
	Score      float64   `json:"score"`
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

func (s *Service) consumerGetButtons(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	limit, err := consumerLimit(r, "limit", 12, 40)
	if err != nil {
		return nil, err
	}
	today, err := s.consumerToday(r.Context(), db)
	if err != nil {
		return nil, err
	}
	for i := 0; i < 400; i++ {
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
		for i := 0; i < 400; i++ {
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
			uses = append(uses, ButtonUse{Key: recentKey(kind, name, portion, volume), Item: name, Kind: kind, PortionG: portion, VolumeML: volume, At: at})
		}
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
	for _, b := range RankButtons(uses, prefs, s.o.Now(), limit) {
		view := consumerButtonView{b.Key, b.Item, b.Kind, b.Label, b.PortionG, b.VolumeML, b.LastUsedAt, b.PinRank, b.Score}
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
