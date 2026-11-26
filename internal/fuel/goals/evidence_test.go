package goals

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func TestMinorEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		minor     bool
	}{
		{"duplicate age", `{"age_years":16.0,"age_years":40}`, true},
		{"duplicate birth year", `{"birth_year":2010.0,"birth_year":1980}`, true},
		{"operations", `{"operations":[{"age_years":16}],"operations":[]}`, true},
		{"payload", `{"payload":{"age_years":16},"payload":{}}`, true},
		{"facts", `{"facts":{"age_years":16},"facts":{}}`, true},
		{"document", `{"document":{"birth_year":2010},"document":{}}`, true},
		{"profile", `{"profile":{"birth_year":2010},"profile":{}}`, true},
		{"goals", `{"goals":{"birth_year":2010},"goals":{}}`, true},
		{"array", `[{"age_years":16},[{"birth_year":1980}]]`, true},
		{"string", `{"notes":"\"age_years\":16,\"birth_year\":2010"}`, false},
		{"string document", `{"document":"{\"age_years\":16}"}`, false},
		{"string array", `["age_years",16,"birth_year",2010]`, false},
		{"array value", `{"age_years":[16],"birth_year":[2010]}`, false},
		{"container with evidence", `{"age_years":{"birth_year":2010}}`, true},
		{"escaped key", `{"age_\u0079ears":16}`, true},
		{"case sensitive", `{"Age_years":16,"Birth_year":2010}`, false},
		{"deep document", strings.Repeat(`{"document":[`, 1000) + `{"age_years":16}` + strings.Repeat(`]}`, 1000), true},
		{"truncated document", `{"age_years":16,"document":`, false},
		{"truncated number", `{"age_years":1`, false},
		{"trailing garbage", `{"age_years":16}x`, false},
		{"second document", `{"age_years":16}{}`, false},
		{"missing comma", `{"age_years":16 "a":1}`, false},
		{"empty", ``, false},
		{"non JSON", `My age_years: 16`, false},
		{"null", `null`, false},
		{"scalar", `16`, false},
		{"empty containers", `{"a":[],"b":{}}`, false},
		{"16 KB paste", `{"notes":"` + strings.Repeat("x", 16384-len(`{"notes":"","profile":{"birth_year":2010}}`)) + `","profile":{"birth_year":2010}}`, true},
		{"adult only", `{"age_years":18,"age_years":40,"profile":{"birth_year":2008,"birth_year":1980}}`, false},
		{"future year", `{"birth_year":2027}`, false},
		{"current year", `{"birth_year":2026}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			age, got := MinorEvidence([]byte(tc.raw), 2026)
			if got != tc.minor || got && (age < 0 || age >= 18) {
				t.Fatalf("age=%d minor=%t, want minor=%t", age, got, tc.minor)
			}
		})
	}
	for _, key := range []string{"age_years", "birth_year"} {
		for _, tc := range []struct {
			age, year string
			minor     bool
		}{
			{"0", "2026", true}, {"-0e9999", "2010.0", true},
			{"17", "2009", true}, {"18", "2008", false},
			{"16.0", "2010e0", true}, {"1.6e1", "2.010e3", true},
			{"1600e-2", "201000e-2", true},
			{"-1", "-2010", false}, {"16.5", "2010.5", false},
			{"16.00000000000000001", "2010.00000000000000001", false},
			{`"16"`, `"2010"`, false}, {"null", "null", false},
			{"true", "false", false}, {"{}", "{}", false}, {"[]", "[]", false},
			{"1e999999", "1e999999", false}, {"1e-999999", "1e-999999", false},
		} {
			value := tc.age
			if key == "birth_year" {
				value = tc.year
			}
			t.Run(key+"/"+value, func(t *testing.T) {
				_, got := MinorEvidence([]byte(fmt.Sprintf(`{%q:%s}`, key, value)), 2026)
				if got != tc.minor {
					t.Fatalf("minor=%t, want=%t", got, tc.minor)
				}
			})
		}
	}
}

// Preserve object entries as pairs so the reference never overwrites duplicates.
type evidencePair struct {
	key   string
	value any
}
type evidenceObject []evidencePair

func referenceEvidenceValue(t *testing.T, dec *json.Decoder) any {
	t.Helper()
	token, err := dec.Token()
	if err != nil {
		t.Fatal(err)
	}
	if delim, ok := token.(json.Delim); ok {
		var result any
		if delim == '{' {
			var pairs evidenceObject
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					t.Fatal(err)
				}
				pairs = append(pairs, evidencePair{key.(string), referenceEvidenceValue(t, dec)})
			}
			result = pairs
		} else {
			var values []any
			for dec.More() {
				values = append(values, referenceEvidenceValue(t, dec))
			}
			result = values
		}
		if _, err := dec.Token(); err != nil {
			t.Fatal(err)
		}
		return result
	}
	return token
}

func referenceMinor(value any, year int) bool {
	switch v := value.(type) {
	case evidenceObject:
		for _, pair := range v {
			if number, ok := pair.value.(json.Number); ok {
				if pair.key == "age_years" {
					if _, ok := IntegralJSON([]byte(number), 0, 17); ok {
						return true
					}
				}
				if pair.key == "birth_year" {
					if n, ok := IntegralJSON([]byte(number), 1900, year); ok && year-n < 18 {
						return true
					}
				}
			}
			if referenceMinor(pair.value, year) {
				return true
			}
		}
	case []any:
		for _, element := range v {
			if referenceMinor(element, year) {
				return true
			}
		}
	}
	return false
}

func TestMinorEvidenceGenerated(t *testing.T) {
	rng := rand.New(rand.NewSource(35))
	keys := []string{"age_years", "birth_year", "operations", "payload", "facts", "document", "profile", "goals", "notes"}
	scalars := []string{"16", "16.0", "1.6e1", "40", "2010.0", "1980", "2009", "2008", "-1", "16.5", "true", "null", `"age_years"`, `"\"age_years\":16"`}
	var generate func(int) string
	generate = func(depth int) string {
		kind := rng.Intn(3)
		if depth == 0 || kind == 0 {
			return scalars[rng.Intn(len(scalars))]
		}
		var entries []string
		key := keys[rng.Intn(len(keys))]
		for i, n := 0, rng.Intn(5); i < n; i++ {
			value := generate(depth - 1)
			if kind == 1 {
				// Reuse some keys to exercise duplicates with independent values.
				if rng.Intn(2) == 0 {
					key = keys[rng.Intn(len(keys))]
				}
				value = fmt.Sprintf("%q:%s", key, value)
			}
			entries = append(entries, value)
		}
		if kind == 1 {
			return "{" + strings.Join(entries, ",") + "}"
		}
		return "[" + strings.Join(entries, ",") + "]"
	}
	minors, adults := 0, 0
	for i := 0; i < 1000; i++ {
		raw := generate(6)
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		want := referenceMinor(referenceEvidenceValue(t, dec), 2026)
		_, got := MinorEvidence([]byte(raw), 2026)
		if got != want {
			t.Fatalf("case %d: minor=%t want=%t: %s", i, got, want, raw)
		}
		if want {
			minors++
		} else {
			adults++
		}
		for _, invalid := range []string{raw + "?", `{"prefix":{"age_years":16},"document":` + raw} {
			if _, got := MinorEvidence([]byte(invalid), 2026); got {
				t.Fatalf("invalid case %d produced evidence: %s", i, invalid)
			}
		}
	}
	if minors == 0 || adults == 0 {
		t.Fatalf("generated coverage: minors=%d adults=%d", minors, adults)
	}
}

// Review 15, low: bytes that are not valid UTF-8 are not JSON and give no evidence.
func TestMinorEvidenceIgnoresInvalidUTF8(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte("{\"note\":\"\xff\",\"x\":{\"age_years\":16}}"),
		[]byte("{\"x\":{\"age_years\":16},\"note\":\"\xff\"}"),
	} {
		if _, minor := MinorEvidence(raw, 2026); minor {
			t.Fatalf("evidence from invalid UTF-8: %q", raw)
		}
	}
	if _, minor := MinorEvidence([]byte(`{"x":{"age_years":16}}`), 2026); !minor {
		t.Fatal("valid input lost its evidence")
	}
}

// Around New Year the calendars on Earth span two years: the age is taken in
// the earliest, and a birth year up to the latest is admissible.
func TestMinorEvidenceAtTheYearBoundary(t *testing.T) {
	if age, minor := MinorEvidenceAt([]byte(`{"birth_year":2026}`), 2025, 2026); !minor || age != 0 {
		t.Fatalf("a birth year that one calendar already shows: %d %v", age, minor)
	}
	if _, minor := MinorEvidenceAt([]byte(`{"birth_year":2027}`), 2025, 2026); minor {
		t.Fatal("a year that no calendar shows yet is not evidence")
	}
	if age, minor := MinorEvidenceAt([]byte(`{"birth_year":2008}`), 2025, 2026); !minor || age != 17 {
		t.Fatalf("the age is taken in the earliest year: %d %v", age, minor)
	}
	if _, minor := MinorEvidenceAt([]byte(`{"birth_year":2007}`), 2025, 2026); minor {
		t.Fatal("18 in the earliest year is an adult")
	}
}
