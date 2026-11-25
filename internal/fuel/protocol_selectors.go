package fuel

import (
	"errors"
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
		candidates := []ProtocolItem{}
		for _, it := range items {
			if q.ItemID != "" && q.ItemID != it.ItemID && q.ItemID != it.RowKey {
				continue
			}
			if q.Name != "" && normName(q.Name) != normName(it.Name) && !protocolAlias(it.Aliases, q.Name) {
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
// It never treats a replacement amount after a name as the old target amount.
func ProtocolTextSelectors(text string, items []ProtocolItem, at time.Time, loc *time.Location) []ProtocolSelectorQuery {
	out := []ProtocolSelectorQuery{}
	clauses := strings.FieldsFunc(text, func(r rune) bool { return r == ';' || r == '\n' })
	for _, clause := range clauses {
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
		// Prefer a full literal name over a shorter name contained within it.
		filtered := []string{}
		for _, n := range names {
			contained := false
			for _, other := range names {
				if n != other && protocolPhrase(other, n) {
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
		// Several constraints need clarification before any target is authorized.
		amounts := regexp.MustCompile(`(?i)[0-9]+(?:[.,][0-9]+)?\s*(?:g|ml|x)\b`).FindAllString(sourceText, -1)
		alternative := protocolPhrase(clause, "or") || protocolPhrase(clause, "oder")
		several := protocolPhrase(clause, "and") || protocolPhrase(clause, "und")
		if alternative || several || len(amounts) > 1 || len(filtered) > 1 || len(explicit) > 1 || len(dates) > 1 || len(protocolClockRE.FindAllString(sourceText, -1)) > 1 {
			q := ProtocolSelectorQuery{TextSpan: clause, Unresolved: true}
			if len(filtered) == 1 {
				q.Name = filtered[0]
			}
			out = append(out, q)
			continue
		}
		if len(explicit) > 0 {
			sort.Strings(explicit)
			for _, id := range explicit {
				q := ProtocolSelectorQuery{TextSpan: clause, ItemID: id, Date: date, Time: clock, UnresolvedDate: unresolvedDate}
				if len(filtered) == 1 {
					q.Name = filtered[0]
				}
				out = append(out, q)
			}
			continue
		}
		for _, name := range filtered {
			q := ProtocolSelectorQuery{TextSpan: clause, Name: name, Date: date, Time: clock, UnresolvedDate: unresolvedDate}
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
			amount := regexp.MustCompile(`(?i)([0-9]+(?:\.[0-9]+)?)\s*(g|ml|x)\s+` + regexp.QuoteMeta(name) + `(?:\b|$)`).FindStringSubmatch(clause)
			if len(amount) > 0 {
				n, err := strconv.ParseFloat(amount[1], 64)
				if err == nil {
					switch strings.ToLower(amount[2]) {
					case "g":
						q.PortionG = &n
					case "ml":
						q.VolumeML = &n
					case "x":
						q.Count = &n
					}
				}
			}
			out = append(out, q)
		}
		if len(filtered) == 0 && protocolDeictic(clause) {
			out = append(out, ProtocolSelectorQuery{TextSpan: clause, Date: date, Time: clock, Order: "newest_entry", UnresolvedDate: unresolvedDate})
		}
	}
	if len(out) > 1 {
		return []ProtocolSelectorQuery{{TextSpan: text, Unresolved: true}}
	}
	return out
}
func protocolDeictic(text string) bool {
	for _, p := range []string{"that", "only half", "the last meal", "the latest meal", "the newest entry"} {
		if protocolPhrase(text, p) {
			return true
		}
	}
	return false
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
