package fuel

import (
	"math"
	"sort"
	"strings"
	"time"
)

// ButtonUse is one logged item, including its effective portion at that use.
// Key is its recent key or workout:<id>. At is its consumption time.
type ButtonUse struct {
	Key      string
	Item     string
	Kind     string
	PortionG *float64
	VolumeML *float64
	Kcal     *float64
	ProteinG *float64
	source   *RecentItem
	At       time.Time
}

// ButtonPreference applies to all variants in the slot containing Key.
type ButtonPreference struct {
	Key     string
	PinRank *int
	Hidden  bool
	Label   *string
	Scale   *float64
}

// RankedButton keeps the logged name separate from its display label.
// A pin without a known use has no portion and a zero LastUsedAt.
type RankedButton struct {
	Key        string
	Item       string
	Kind       string
	Label      string
	PortionG   *float64
	VolumeML   *float64
	Scale      float64
	Kcal       *float64
	ProteinG   *float64
	Pinned     bool
	source     *RecentItem
	LastUsedAt time.Time
	PinRank    *int
	Score      float64
}

type buttonCandidate struct {
	signature string
	uses      []ButtonUse
	count     int
	newest    ButtonUse
}

type buttonSlot struct {
	tokens  map[string]bool
	workout bool
	uses    []ButtonUse
	newest  ButtonUse
	score   float64
}

func newerButtonUse(a, b ButtonUse) bool {
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	return a.Key < b.Key
}

// RankButtons uses elapsed 24-hour days and includes the exact 60-day boundary.
// Future uses are ignored. Older uses supply pinned portions but no score.
// Family candidates follow frequentMeals: count, newest use, then family name.
// Any hidden variant hides its slot. The lowest pin rank wins among variants.
// Otherwise the smallest preference key wins. Final ties use the slot key.
// Preferences have unique keys. Nonpositive limits return an empty list.
func RankButtons(uses []ButtonUse, prefs []ButtonPreference, now time.Time, limit int) []RankedButton {
	return rankButtons(uses, prefs, now, limit, false)
}

// rankSearchButtons includes zero-score slots and returns all candidates.
// The caller supplies uses from the 400-day window.
func rankSearchButtons(uses []ButtonUse, prefs []ButtonPreference, now time.Time) []RankedButton {
	return rankButtons(uses, prefs, now, len(uses)+len(prefs), true)
}

func rankButtons(uses []ButtonUse, prefs []ButtonPreference, now time.Time, limit int, includeZeroScore bool) []RankedButton {
	out := []RankedButton{}
	if limit <= 0 {
		return out
	}
	cutoff := now.Add(-60 * 24 * time.Hour)
	bySignature := map[string]*buttonCandidate{}
	ordered := append([]ButtonUse(nil), uses...)
	sort.SliceStable(ordered, func(i, j int) bool { return newerButtonUse(ordered[i], ordered[j]) })
	for _, u := range ordered {
		if u.Key == "" || u.At.After(now) {
			continue
		}
		signature := "food:" + familyName(u.Item)
		if strings.HasPrefix(u.Key, "workout:") || u.Item == "" {
			signature = "key:" + u.Key
		}
		c := bySignature[signature]
		if c == nil {
			c = &buttonCandidate{signature: signature, newest: u}
			bySignature[signature] = c
		}
		c.uses = append(c.uses, u)
		if !u.At.Before(cutoff) {
			c.count++
		}
	}
	candidates := make([]*buttonCandidate, 0, len(bySignature))
	for _, c := range bySignature {
		candidates = append(candidates, c)
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.count != b.count {
			return a.count > b.count
		}
		if !a.newest.At.Equal(b.newest.At) {
			return a.newest.At.After(b.newest.At)
		}
		return a.signature < b.signature
	})
	var slots []buttonSlot
	for _, c := range candidates {
		tokens := familyTokens([]string{familyName(c.newest.Item)})
		isolated := strings.HasPrefix(c.signature, "key:")
		idx := -1
		if !isolated && len(tokens) > 0 {
			for i, s := range slots {
				if !s.workout && (subset(tokens, s.tokens) || subset(s.tokens, tokens)) {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
			idx = len(slots)
			slots = append(slots, buttonSlot{tokens: tokens, workout: isolated, newest: c.newest})
		}
		s := &slots[idx]
		s.uses = append(s.uses, c.uses...)
		if newerButtonUse(c.newest, s.newest) {
			s.newest = c.newest
		}
		for _, u := range c.uses {
			if !u.At.Before(cutoff) {
				s.score += math.Pow(0.5, now.Sub(u.At).Hours()/24/21)
			}
		}
	}
	prefByKey := map[string]ButtonPreference{}
	for _, p := range prefs {
		prefByKey[p.Key] = p
	}
	seen := map[string]bool{}
	for _, s := range slots {
		var selected *ButtonPreference
		hidden := false
		for _, u := range s.uses {
			seen[u.Key] = true
			p, ok := prefByKey[u.Key]
			if !ok {
				continue
			}
			hidden = hidden || p.Hidden
			if selected == nil || buttonPrefBefore(p, *selected) {
				p := p
				selected = &p
			}
		}
		if hidden || (!includeZeroScore && s.score == 0 && (selected == nil || selected.PinRank == nil)) {
			continue
		}
		b := RankedButton{Key: s.newest.Key, Item: s.newest.Item, Kind: s.newest.Kind, Label: s.newest.Item, LastUsedAt: s.newest.At, Score: s.score, source: s.newest.source}
		scale := 1.0
		if selected != nil {
			b.Key = selected.Key
			b.PinRank = copyButtonPin(selected.PinRank)
			if selected.Label != nil {
				b.Label = *selected.Label
			}
			if selected.Scale != nil {
				scale = *selected.Scale
			}
		}
		b.Scale = scale
		b.Pinned = b.PinRank != nil
		b.Kcal = tenthFromPtr(s.newest.Kcal).scale(scale).ptr()
		b.ProteinG = tenthFromPtr(s.newest.ProteinG).scale(scale).ptr()
		b.PortionG = scaleButtonAmount(s.newest.PortionG, scale)
		b.VolumeML = scaleButtonAmount(s.newest.VolumeML, scale)
		out = append(out, b)
	}
	for _, p := range prefs {
		if p.Key == "" || seen[p.Key] || p.Hidden || p.PinRank == nil {
			continue
		}
		label := p.Key
		if p.Label != nil {
			label = *p.Label
		}
		scale := 1.0
		if p.Scale != nil {
			scale = *p.Scale
		}
		out = append(out, RankedButton{Key: p.Key, Label: label, PinRank: copyButtonPin(p.PinRank), Pinned: true, Scale: scale})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.PinRank != nil) != (b.PinRank != nil) {
			return a.PinRank != nil
		}
		if a.PinRank != nil && *a.PinRank != *b.PinRank {
			return *a.PinRank < *b.PinRank
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if !a.LastUsedAt.Equal(b.LastUsedAt) {
			return a.LastUsedAt.After(b.LastUsedAt)
		}
		return a.Key < b.Key
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func buttonPrefBefore(a, b ButtonPreference) bool {
	if (a.PinRank != nil) != (b.PinRank != nil) {
		return a.PinRank != nil
	}
	if a.PinRank != nil && *a.PinRank != *b.PinRank {
		return *a.PinRank < *b.PinRank
	}
	return a.Key < b.Key
}

func copyButtonPin(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func scaleButtonAmount(p *float64, scale float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p * scale
	return &v
}
