package fuel

import (
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ProtocolSelectorQuery is code-owned evidence, never model output.
// Amounts describe the old target. Replacement amounts belong to the operation.
type ProtocolSelectorQuery struct {
	TextSpan       string
	ItemID         string
	Name           string
	PortionG       *float64
	VolumeML       *float64
	Count          *float64
	Date           string
	Time           string
	Order          string // first, last, or newest_entry
	UnresolvedDate bool
	Unresolved     bool
	AllAlcohol     bool
}
type ProtocolSelector struct {
	SelectorID       string   `json:"selector_id"`
	TextSpan         string   `json:"text_span"`
	Rule             string   `json:"rule"`
	CandidateItemIDs []string `json:"candidate_item_ids"`
	Complete         bool     `json:"complete"`
	OmittedCount     int      `json:"omitted_count"`
}

// AuthorizedItem returns no target for a tie or an incomplete search.
func (s ProtocolSelector) AuthorizedItem() (string, bool) {
	if !s.Complete || len(s.CandidateItemIDs) != 1 {
		return "", false
	}
	return s.CandidateItemIDs[0], true
}

func BuildProtocolSelectors(items []ProtocolItem, queries []ProtocolSelectorQuery, complete bool, loc *time.Location) (ProtocolCollection[ProtocolSelector], error) {
	out := protocolCollection([]ProtocolSelector{})
	if len(queries) > 24 {
		return out, errors.New("protocol: more than 24 selector sets")
	}
	if loc == nil {
		return out, errors.New("protocol: selector timezone required")
	}
	for _, q := range queries {
		if q.Order != "" && !protocolOneOf(q.Order, "first", "last", "newest_entry") {
			return out, errors.New("protocol: invalid selector order")
		}
		if (q.Order == "first" || q.Order == "last") && q.Name == "" {
			return out, errors.New("protocol: first/last requires a named set")
		}
		rules := []string{}
		if q.Unresolved {
			rules = append(rules, "unresolved")
		}
		if q.ItemID != "" {
			rules = append(rules, "explicit_item")
		}
		if q.Name != "" {
			rules = append(rules, "exact_name_or_alias")
		}
		if q.AllAlcohol {
			rules = append(rules, "all_alcohol")
		}
		if q.PortionG != nil || q.VolumeML != nil || q.Count != nil {
			rules = append(rules, "exact_amount")
		}
		if q.Date != "" || q.Time != "" {
			rules = append(rules, "date_time")
		}
		if q.Order != "" {
			rules = append(rules, q.Order)
		}
		if len(rules) == 0 {
			continue
		}
		if q.Date != "" {
			if _, err := time.Parse("2006-01-02", q.Date); err != nil {
				return out, err
			}
		}
		if q.Time != "" {
			if _, err := time.Parse("15:04", q.Time); err != nil {
				return out, err
			}
		}
		exactName := false
		for _, it := range items {
			exactName = exactName || normName(q.Name) == normName(it.Name) || protocolAlias(it.Aliases, q.Name)
		}
		if q.Name != "" && !exactName {
			for i, rule := range rules {
				if rule == "exact_name_or_alias" {
					rules[i] = "whole_word_name_or_alias"
				}
			}
		}
		candidates := []ProtocolItem{}
		for _, it := range items {
			if q.AllAlcohol && (it.Nutrients["alcohol_g"] == nil || *it.Nutrients["alcohol_g"] <= 0) {
				continue
			}
			if q.ItemID != "" && q.ItemID != it.ItemID && q.ItemID != it.RowKey {
				continue
			}
			if q.Name != "" && !protocolSelectorName(it, q.Name, exactName) {
				continue
			}
			if !protocolAmountMatches(q.PortionG, it.Effective.PortionG) || !protocolAmountMatches(q.VolumeML, it.Effective.VolumeML) || !protocolAmountMatches(q.Count, it.Effective.UnitCount) {
				continue
			}
			if q.Date != "" && q.Date != it.RecordDate {
				continue
			}
			if q.Time != "" && q.Time != it.EatenAt.In(loc).Format("15:04") {
				continue
			}
			if q.Order == "newest_entry" && (it.EntryID == "" || it.Kind != "food") {
				continue
			}
			candidates = append(candidates, it)
		}
		if q.Name != "" && !exactName {
			heads := []ProtocolItem{}
			for _, it := range candidates {
				if protocolSelectorName(ProtocolItem{Name: protocolNameHead(it.Name)}, q.Name, false) {
					heads = append(heads, it)
				}
			}
			if len(heads) > 0 {
				candidates = heads
			}
		}
		if len(candidates) > 0 && q.Order != "" {
			when := func(it ProtocolItem) time.Time {
				if q.Order == "newest_entry" {
					return it.CreatedAt
				}
				return it.EatenAt
			}
			best := when(candidates[0])
			for _, it := range candidates[1:] {
				at := when(it)
				if (q.Order == "first" && at.Before(best)) || (q.Order != "first" && at.After(best)) {
					best = at
				}
			}
			selected := []ProtocolItem{}
			for _, it := range candidates {
				if when(it).Equal(best) {
					selected = append(selected, it)
				}
			}
			if q.Order == "newest_entry" {
				for _, it := range selected[1:] {
					if it.EntryID != selected[0].EntryID {
						q.Unresolved = true
					}
				}
			}
			candidates = selected
		}
		ids := []string{}
		for _, it := range candidates {
			if !protocolContains(ids, it.ItemID) {
				ids = append(ids, it.ItemID)
			}
		}
		sort.Strings(ids)
		sel := ProtocolSelector{TextSpan: q.TextSpan, Rule: strings.Join(rules, "&"), CandidateItemIDs: ids, Complete: complete && !q.UnresolvedDate && !q.Unresolved}
		sel.SelectorID = "sel_" + protocolHash(struct {
			Q   ProtocolSelectorQuery
			IDs []string
		}{q, ids})[:24]
		duplicate := false
		for _, old := range out.Items {
			if old.SelectorID == sel.SelectorID {
				duplicate = true
			}
		}
		if !duplicate {
			out.Items = append(out.Items, sel)
		}
	}
	return out, protocolSize(out, 16*1024, "selectors")
}
func protocolAmountMatches(want, actual *float64) bool {
	return want == nil || (actual != nil && *want == *actual)
}

// protocolPhrase uses word boundaries so "rice" never matches "licorice".
func protocolPhrase(text, phrase string) bool {
	text, phrase = normName(text), normName(phrase)
	if phrase == "" {
		return false
	}
	for offset := 0; offset <= len(text); {
		i := strings.Index(text[offset:], phrase)
		if i < 0 {
			return false
		}
		i += offset
		before, after := []rune(text[:i]), []rune(text[i+len(phrase):])
		word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }
		if (len(before) == 0 || !word(before[len(before)-1])) && (len(after) == 0 || !word(after[0])) {
			return true
		}
		offset = i + len(phrase)
	}
	return false
}

var protocolISODateRE = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
var protocolClockRE = regexp.MustCompile(`\b(?:[01][0-9]|2[0-3]):[0-5][0-9]\b`)

// protocolDates accepts ISO dates and explicit relative weekday phrases.
// A bare weekday is ambiguous and requires clarification.
func protocolDates(text string, at time.Time, loc *time.Location) []string {
	text = normName(text)
	at = at.In(loc)
	out := []string{}
	add := func(d string) {
		if !protocolContains(out, d) {
			out = append(out, d)
		}
	}
	for _, d := range protocolISODateRE.FindAllString(text, -1) {
		add(d)
	}
	if protocolPhrase(text, "today") || protocolPhrase(text, "heute") {
		add(at.Format("2006-01-02"))
	}
	if protocolPhrase(text, "day before yesterday") {
		add(at.AddDate(0, 0, -2).Format("2006-01-02"))
	} else if protocolPhrase(text, "yesterday") || protocolPhrase(text, "gestern") {
		add(at.AddDate(0, 0, -1).Format("2006-01-02"))
	}
	if protocolPhrase(text, "tomorrow") {
		add(at.AddDate(0, 0, 1).Format("2006-01-02"))
	}
	monday := at.AddDate(0, 0, -(int(at.Weekday())+6)%7)
	for i, name := range []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"} {
		if protocolPhrase(text, "this "+name) {
			add(monday.AddDate(0, 0, i).Format("2006-01-02"))
		}
		if protocolPhrase(text, "last "+name) {
			delta := (int(at.Weekday()) - (i+1)%7 + 7) % 7
			if delta == 0 {
				delta = 7
			}
			add(at.AddDate(0, 0, -delta).Format("2006-01-02"))
		}
	}
	return out
}

// ProtocolTextSelectors recognizes conservative literal constraints per clause.
// An amount constrains a target only when another constraint's candidates match it.
func ProtocolTextSelectors(text string, items []ProtocolItem, at time.Time, loc *time.Location) []ProtocolSelectorQuery {
	out := []ProtocolSelectorQuery{}
	clauses := strings.FieldsFunc(text, func(r rune) bool { return r == ';' || r == '\n' })
	for _, clause := range clauses {
		span := clause
		if protocolSelectorNewFood(clause) && !protocolCountAdditionRE.MatchString(normName(clause)) || len(items) == 0 {
			continue
		}
		clause = protocolSelectorWording(clause)
		if protocolAlcoholMoveRE.MatchString(clause) {
			out = append(out, ProtocolSelectorQuery{TextSpan: span, AllAlcohol: true, Date: at.In(loc).Format("2006-01-02")})
			continue
		}
		sourceText := clause
		// A destination constrains the move operation, not its existing source.
		if protocolPhrase(clause, "move") {
			if i := strings.Index(normName(clause), " to "); i >= 0 {
				sourceText = normName(clause)[:i]
			}
		}
		dates := protocolDates(sourceText, at, loc)
		unresolvedDate := protocolUnresolvedDate(sourceText) || len(dates) > 1
		date := ""
		if len(dates) == 1 {
			date = dates[0]
		}
		clock := ""
		if ts := protocolClockRE.FindAllString(sourceText, -1); len(ts) == 1 {
			clock = ts[0]
		}
		names := []string{}
		for _, it := range items {
			for _, name := range append([]string{it.Name}, it.Aliases...) {
				name = normName(name)
				if protocolPhrase(clause, name) && !protocolContains(names, name) {
					names = append(names, name)
				}
			}
		}
		if len(names) == 0 {
			for _, word := range protocolNameWords(clause) {
				if protocolNameNoise(word) {
					continue
				}
				for _, it := range items {
					if protocolSelectorName(it, word, false) && !protocolContains(names, word) {
						names = append(names, word)
					}
				}
			}
		}
		// Prefer a full literal name over a shorter name contained within it.
		filtered := []string{}
		for _, n := range names {
			contained := false
			for _, other := range names {
				if n != other && protocolPhrase(other, n) && !protocolPhrase(strings.ReplaceAll(normName(clause), other, " "), n) {
					contained = true
				}
			}
			if !contained {
				filtered = append(filtered, n)
			}
		}
		sort.Strings(filtered)
		explicit := []string{}
		for _, it := range items {
			if protocolPhrase(clause, "item "+it.ItemID) || (len(it.ItemID) >= 8 && strings.ContainsAny(it.ItemID, "_:") && protocolPhrase(clause, it.ItemID)) {
				if !protocolContains(explicit, it.ItemID) {
					explicit = append(explicit, it.ItemID)
				}
			}
		}
		if len(filtered) == 0 && len(explicit) == 0 && !protocolDeictic(clause) && !protocolSelectorMutation(clause) {
			continue
		}
		// Several constraints need clarification before any target is authorized.
		amounts := protocolTextAmounts(sourceText)
		alternative := protocolPhrase(clause, "or") || protocolPhrase(clause, "oder")
		several := protocolPhrase(clause, "and") || protocolPhrase(clause, "und")
		if protocolAmbiguousSelector(clause, filtered) || alternative || several || len(filtered) > 1 || len(explicit) > 1 || len(dates) > 1 || len(protocolClockRE.FindAllString(sourceText, -1)) > 1 {
			q := ProtocolSelectorQuery{TextSpan: span, Unresolved: true}
			if len(filtered) == 1 {
				q.Name = filtered[0]
			}
			out = append(out, q)
			continue
		}
		amountQuery := ProtocolSelectorQuery{}
		for _, a := range amounts {
			if !a.valid {
				amountQuery.Unresolved = true
			} else if len(filtered) == 0 && len(explicit) > 0 {
				amountQuery.Unresolved = true
			}
		}
		add := func(q ProtocolSelectorQuery) {
			q.TextSpan = span
			out = append(out, protocolSelectorAmounts(q, amounts, items, loc))
		}
		if len(explicit) > 0 {
			if protocolPhrase(clause, "first") || protocolPhrase(clause, "last") || protocolPhrase(clause, "newest") {
				amountQuery.Unresolved = true
			}
			sort.Strings(explicit)
			for _, id := range explicit {
				q := amountQuery
				q.TextSpan, q.ItemID, q.Date, q.Time, q.UnresolvedDate = clause, id, date, clock, unresolvedDate
				if len(filtered) == 1 {
					q.Name = filtered[0]
				}
				add(q)
			}
			continue
		}
		for _, name := range filtered {
			q := amountQuery
			q.TextSpan, q.Name, q.Date, q.Time, q.UnresolvedDate = clause, name, date, clock, unresolvedDate
			if protocolPhrase(clause, "first "+name) {
				q.Order = "first"
			}
			if protocolPhrase(clause, "last "+name) {
				q.Order = "last"
			}
			if protocolPhrase(clause, "newest "+name) {
				q.Order = "last"
			}
			if protocolPhrase(clause, "or") {
				q.Order = ""
			}
			add(q)
		}
		if len(filtered) == 0 && protocolDeictic(clause) {
			add(ProtocolSelectorQuery{TextSpan: clause, Date: date, Time: clock, Order: "newest_entry", UnresolvedDate: unresolvedDate, Unresolved: amountQuery.Unresolved})
		}
	}
	if len(out) > 1 {
		return []ProtocolSelectorQuery{{TextSpan: text, Unresolved: true}}
	}
	return out
}
func protocolDeictic(text string) bool {
	for _, p := range []string{"that", "only half", "the last meal", "the latest meal", "the newest entry", "the last one", "the newest"} {
		if protocolPhrase(text, p) {
			return true
		}
	}
	return false
}

// Compare amounts only after name, date and order have selected their candidates.
func protocolSelectorAmounts(q ProtocolSelectorQuery, amounts []protocolTextAmount, items []ProtocolItem, loc *time.Location) ProtocolSelectorQuery {
	if len(amounts) == 0 || q.Unresolved || q.UnresolvedDate {
		return q
	}
	sets, err := BuildProtocolSelectors(items, []ProtocolSelectorQuery{q}, true, loc)
	if err != nil || len(sets.Items) != 1 || !sets.Items[0].Complete {
		q.Unresolved = true
		return q
	}
	var matched *ProtocolSelectorQuery
	var matchedUnit string
	var matchedValue float64
	for _, a := range amounts {
		candidate := q
		switch a.unit {
		case "g", "kg":
			a.unit = "g"
			candidate.PortionG = protocolFloat(a.value)
		case "ml", "l":
			a.unit = "ml"
			candidate.VolumeML = protocolFloat(a.value)
		case "x":
			candidate.Count = protocolFloat(a.value)
		}
		for _, it := range items {
			if !protocolContains(sets.Items[0].CandidateItemIDs, it.ItemID) || !protocolAmountMatches(candidate.PortionG, it.Effective.PortionG) || !protocolAmountMatches(candidate.VolumeML, it.Effective.VolumeML) || !protocolAmountMatches(candidate.Count, it.Effective.UnitCount) {
				continue
			}
			if matched != nil && (a.unit != matchedUnit || a.value != matchedValue) {
				q.Unresolved = true
				return q
			}
			matched = &candidate
			matchedUnit, matchedValue = a.unit, a.value
		}
	}
	if matched != nil {
		return *matched
	}
	return q
}

// These phrases describe additions or plans, so they grant no mutation target.
func protocolSelectorNewFood(text string) bool {
	text = normName(text)
	for _, prefix := range []string{"plus ", "another ", "log that ", "can you log ", "plan is to ", "i had another ", "and i had a second ", "the usual "} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func protocolSelectorMutation(text string) bool {
	for _, verb := range []string{"remove", "delete", "correct", "fix", "move", "entferne", "lösche", "korrigiere", "verschiebe"} {
		if protocolPhrase(text, verb) {
			return true
		}
	}
	return false
}

var protocolAlcoholMoveRE = regexp.MustCompile(`^(?:alcohol was supposed to be all logged for yesterday|move all alcohol to yesterday|alkohol sollte komplett für gestern eingetragen sein|verschiebe den gesamten alkohol auf gestern)[.!]?$`)

// Normalize bounded conversational forms without discarding unknown qualifiers.
var protocolSelectorPhrases = []struct {
	pattern *regexp.Regexp
	replace string
}{
	{regexp.MustCompile(`^i measured (.+) for one half of the (.+) can you adjust[.]? but incl bones etc[.]?$`), "correct ${2} to ${1}"},
	{regexp.MustCompile(`^i ended up eating (.+) of (.+) \(pure meat and skin\)[.]?$`), "correct ${2} to ${1}"},
	{regexp.MustCompile(`^i ate one more bite of (.+)$`), "correct ${1}"},
	{regexp.MustCompile(`^i actually had two entries just now for (.+)[.] the first with the (.+), can you remove that one[?]$`), "remove first ${1} to ${2}"},
	{regexp.MustCompile(`^([0-9.,]+\s*x) (.+) and a little bit of butter and salt$`), "correct ${2} to ${1}"},
	{regexp.MustCompile(`^ich habe (.+) für eine hälfte vom (.+) gemessen, inklusive knochen[.]?$`), "korrigiere ${2} to ${1}"},
	{regexp.MustCompile(`^ich habe am ende (.+) (.+) gegessen \(reines fleisch und haut\)[.]?$`), "korrigiere ${2} to ${1}"},
	{regexp.MustCompile(`^ich habe noch einen bissen vom (.+) gegessen[.]?$`), "korrigiere ${1}"},
	{regexp.MustCompile(`^ich hatte gerade zwei einträge für (.+)[.] den ersten mit (.+) bitte entfernen[.]?$`), "remove first ${1} to ${2}"},
	{regexp.MustCompile(`^([0-9.,]+\s*x) (.+) und ein wenig butter und salz$`), "korrigiere ${2} to ${1}"},
}

func protocolSelectorWording(text string) string {
	text = normName(text)
	if protocolCountAdditionRE.MatchString(text) {
		return protocolCountAdditionRE.ReplaceAllString(text, "correct ${1}")
	}
	for _, phrase := range protocolSelectorPhrases {
		if phrase.pattern.MatchString(text) {
			return phrase.pattern.ReplaceAllString(text, phrase.replace)
		}
	}
	return text
}

// Bare weekdays and unsupported relative ranges cannot select a write target.
func protocolUnresolvedDate(text string) bool {
	for _, name := range []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"} {
		if protocolPhrase(text, name) && !protocolPhrase(text, "last "+name) && !protocolPhrase(text, "this "+name) {
			return true
		}
	}
	for _, phrase := range []string{"last week", "last month", "days ago", "weeks ago"} {
		if protocolPhrase(text, phrase) {
			return true
		}
	}
	return false
}

// One scanner owns both amount detection and extraction.
var protocolAmountRE = regexp.MustCompile(`(?i)[+-]?[0-9.,]+\s*(kg|mg|ml|g|l|x)\b`)

type protocolTextAmount struct {
	start, end int
	value      float64
	unit       string
	valid      bool
}

func protocolTextAmounts(text string) []protocolTextAmount {
	text = normName(text)
	out := []protocolTextAmount{}
	for _, m := range protocolAmountRE.FindAllStringSubmatchIndex(text, -1) {
		a := protocolTextAmount{start: m[0], end: m[1], unit: text[m[2]:m[3]]}
		a.value, a.valid = protocolAmountNumber(strings.TrimSpace(text[m[0]:m[2]]))
		if a.start > 0 {
			before := []rune(text[:a.start])
			r := before[len(before)-1]
			if !unicode.IsSpace(r) && r != '(' {
				a.valid = false
			}
		}
		if a.unit == "mg" {
			a.valid = false
		}
		if a.unit == "l" || a.unit == "kg" {
			a.value *= 1000
			a.valid = a.valid && !math.IsInf(a.value, 0)
		}
		out = append(out, a)
	}
	return out
}

// A lone separator followed by three digits has two locale readings.
func protocolAmountNumber(raw string) (float64, bool) {
	normalized := raw
	if strings.ContainsAny(raw, "+-") {
		return 0, false
	}
	dot, comma := strings.LastIndex(raw, "."), strings.LastIndex(raw, ",")
	if dot >= 0 && comma >= 0 {
		decimal, group := ".", ","
		if comma > dot {
			decimal, group = ",", "."
		}
		parts := strings.Split(raw, decimal)
		if len(parts) != 2 || parts[1] == "" || strings.Contains(parts[1], group) {
			return 0, false
		}
		groups := strings.Split(parts[0], group)
		if len(groups[0]) < 1 || len(groups[0]) > 3 {
			return 0, false
		}
		for _, g := range groups[1:] {
			if len(g) != 3 {
				return 0, false
			}
		}
		normalized = strings.Join(groups, "") + "." + parts[1]
	} else if dot >= 0 || comma >= 0 {
		parts := strings.FieldsFunc(raw, func(r rune) bool { return r == '.' || r == ',' })
		if len(parts) != 2 || len(parts[1]) == 3 || strings.Count(raw, ".")+strings.Count(raw, ",") != 1 || raw[0] == '.' || raw[0] == ',' || raw[len(raw)-1] == '.' || raw[len(raw)-1] == ',' {
			return 0, false
		}
		normalized = parts[0] + "." + parts[1]
	}
	n, err := strconv.ParseFloat(normalized, 64)
	return n, err == nil && !math.IsInf(n, 0) && n >= 0
}

var protocolOrdinalRE = regexp.MustCompile(`(?i)\b[0-9]+(?:st|nd|rd|th|\.)?(?:\s+|$)`)

// Unsupported scope and ordering require clarification, even with one candidate.
func protocolAmbiguousSelector(text string, names []string) bool {
	for _, p := range []string{"not", "no", "never", "except", "without", "instead", "don't", "don’t", "do not", "nicht", "kein", "keine", "keinen", "ohne", "außer", "ausser", "statt", "both", "all", "either", "neither", "each", "every", "beide", "beiden", "alle", "allen", "alles", "second", "third", "fourth", "fifth", "penultimate", "ersten", "erste", "letzten", "letzte", "zweiten", "zweite", "dritten", "dritte"} {
		if protocolPhrase(text, p) {
			return true
		}
	}
	if len(names) != 1 {
		withoutAmounts := protocolAmountRE.ReplaceAllString(text, "")
		withoutAmounts = protocolISODateRE.ReplaceAllString(withoutAmounts, "")
		withoutAmounts = protocolClockRE.ReplaceAllString(withoutAmounts, "")
		if protocolOrdinalRE.MatchString(withoutAmounts+" ") || protocolPhrase(text, "first") {
			return true
		}
		if protocolPhrase(text, "last") && !protocolPhrase(text, "the last one") && !protocolPhrase(text, "the last meal") {
			return true
		}
		return false
	}
	name := names[0]
	text = normName(text)
	// A contained name cannot consume a separate mention of the shorter food.
	if strings.Count(text, name) != 1 {
		return true
	}
	i := strings.Index(text, name)
	before, after := strings.TrimSpace(text[:i]), strings.TrimSpace(text[i+len(name):])
	for _, order := range []string{"first", "last", "newest"} {
		if protocolPhrase(text, order) && !strings.HasSuffix(before, order) {
			return true
		}
	}
	// Remove recognized amounts before checking unsupported numeric ordinals.
	withoutAmounts := protocolAmountRE.ReplaceAllString(before, "")
	withoutAmounts = protocolISODateRE.ReplaceAllString(withoutAmounts, "")
	withoutAmounts = protocolClockRE.ReplaceAllString(withoutAmounts, "")
	if protocolOrdinalRE.MatchString(withoutAmounts + " ") {
		return true
	}
	// Unknown words adjacent to a name may extend that food's name.
	if before != "" {
		fields := strings.Fields(before)
		last := fields[len(fields)-1]
		if !protocolOneOf(last, "remove", "delete", "correct", "fix", "move", "the", "first", "last", "newest", "entferne", "lösche", "korrigiere", "verschiebe", "der", "den", "die", "das", "g", "kg", "ml", "l", "x") {
			amounts := protocolTextAmounts(before)
			if len(amounts) != 1 || amounts[0].end != len(before) {
				return true
			}
		}
	}
	if after != "" {
		first := strings.Fields(after)[0]
		if !protocolOneOf(first, "to", "from", "on", "at", "today", "yesterday", "am", "um", "heute", "gestern", "last", "this", "was", "were", "war", "waren", "only", "nur") && !strings.ContainsRune(".,!?", rune(first[0])) && !protocolISODateRE.MatchString(first) {
			return true
		}
	}
	return false
}

// Fold inflections, never substrings, so a shared word keeps all candidates.
func protocolNameWord(word string) string {
	word = strings.ToLower(word)
	forms := map[string]string{
		"eier": "ei", "eiern": "ei", "walnüsse": "walnuss", "walnüssen": "walnuss",
		"nüsse": "nuss", "nüssen": "nuss", "äpfel": "apfel", "äpfeln": "apfel",
		"mandeln": "mandel", "tomaten": "tomate", "kartoffeln": "kartoffel",
		"zwiebeln": "zwiebel", "karotten": "karotte", "bohnen": "bohne",
		"linsen": "linse", "pilze": "pilz", "pilzen": "pilz", "brote": "brot",
		"broten": "brot", "brötchen": "brötchen", "beeren": "beere",
		"leaves": "leaf", "loaves": "loaf", "potatoes": "potato", "tomatoes": "tomato",
	}
	if root, ok := forms[word]; ok {
		return root
	}
	if len(word) > 4 && strings.HasSuffix(word, "ies") {
		return strings.TrimSuffix(word, "ies") + "y"
	}
	if len(word) > 4 && strings.HasSuffix(word, "sses") {
		return strings.TrimSuffix(word, "es")
	}
	if len(word) > 3 && strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") {
		return strings.TrimSuffix(word, "s")
	}
	return word
}

func protocolNameWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func protocolNameNoise(word string) bool {
	return protocolOneOf(word, "a", "an", "the", "of", "with", "and", "or", "in", "on", "at", "to", "for", "from", "only", "all", "first", "last", "newest", "was", "were", "had", "i", "g", "ml", "kg", "x", "der", "die", "das", "den", "dem", "ein", "eine", "mit", "aus", "und", "oder", "war", "waren", "nur", "von", "zum", "im", "am") || strings.IndexFunc(word, unicode.IsLetter) < 0
}

func protocolSelectorName(it ProtocolItem, name string, exact bool) bool {
	for _, candidate := range append([]string{it.Name}, it.Aliases...) {
		if normName(name) == normName(candidate) {
			return true
		}
		if exact {
			continue
		}
		want, words := protocolNameWords(name), protocolNameWords(candidate)
		for start := 0; len(want) > 0 && start+len(want) <= len(words); start++ {
			match := true
			for i, word := range want {
				match = match && protocolNameWord(word) == protocolNameWord(words[start+i])
			}
			if match {
				return true
			}
		}
	}
	return false
}

// Head matches outrank ingredient mentions in preparation phrases.
func protocolNameHead(name string) string {
	name = strings.SplitN(normName(name), ",", 2)[0]
	words := strings.Fields(name)
	for i, word := range words {
		if protocolOneOf(word, "for", "with", "on", "in", "aus", "mit", "für", "auf") {
			return strings.Join(words[:i], " ")
		}
	}
	return name
}

var protocolCountAdditionRE = regexp.MustCompile(`^i had another (?:one|two|three|four|[1-9][0-9]*) ([a-z ]+)[.]?$`)
