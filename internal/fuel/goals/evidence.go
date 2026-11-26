package goals

import (
	"bytes"
	"encoding/json"
	"io"
	"unicode/utf8"
)

// MinorEvidence visits every key occurrence before any typed decoding.
// Invalid JSON contributes no evidence, including an incomplete suffix.
func MinorEvidence(raw []byte, decisionYear int) (int, bool) {
	return MinorEvidenceAt(raw, decisionYear, decisionYear)
}

// MinorEvidenceAt takes the age from a birth year in earliestYear (the
// conservative side) and admits birth years up to latestYear: around New Year
// the calendars on Earth span two years, and a year that some calendar already
// shows is a possible birth year (a newborn, or a typo).
func MinorEvidenceAt(raw []byte, earliestYear, latestYear int) (int, bool) {
	decisionYear := earliestYear
	// Bytes that are not valid UTF-8 are not JSON: no evidence, as for any
	// other malformed input (the decoder would replace the bad bytes and go on).
	if !utf8.Valid(raw) {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		object bool
		key    string
		value  bool
	}
	var stack []frame
	age, found, complete := 0, false, false
	for {
		token, err := dec.Token()
		if err == io.EOF {
			if complete && found {
				return age, true
			}
			return 0, false
		}
		if err != nil || complete {
			return 0, false
		}
		if delim, ok := token.(json.Delim); ok && (delim == '}' || delim == ']') {
			stack = stack[:len(stack)-1]
			complete = len(stack) == 0
			continue
		}
		key := ""
		if len(stack) > 0 {
			parent := &stack[len(stack)-1]
			if parent.object {
				if !parent.value {
					parent.key, _ = token.(string)
					parent.value = true
					continue
				}
				key = parent.key
				parent.value = false
			}
		}
		if number, ok := token.(json.Number); ok {
			var n int
			var minor bool
			switch key {
			case "age_years":
				n, minor = IntegralJSON([]byte(number), 0, 17)
			case "birth_year":
				if year, valid := IntegralJSON([]byte(number), 1900, latestYear); valid {
					n = max(decisionYear-year, 0)
					minor = n < 18
				}
			}
			if minor && !found {
				age, found = n, true
			}
		}
		if delim, ok := token.(json.Delim); ok {
			stack = append(stack, frame{object: delim == '{'})
		} else if len(stack) == 0 {
			complete = true
		}
	}
}
