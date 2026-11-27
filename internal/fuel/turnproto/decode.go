package turnproto

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Decode rejects structural faults before allocating typed operations.
// Reply is retained as bounded raw JSON for DecodeReply, including malformed parts.
func Decode(raw []byte, profile Profile, customIDs []string) (Answer, error) {
	var zero Answer
	s, err := fullSchema(profile, customIDs)
	if err != nil {
		return zero, err
	}
	v, err := parse(raw)
	if err != nil {
		return zero, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return zero, issue("$", "type", "answer must be an object")
	}
	if dropMalformedDishes(m, s["$defs"].(fields)) {
		raw, err = json.Marshal(m)
		if err != nil {
			return zero, err
		}
	}
	envelope := obj(fields{"schema": enum(AnswerSchema), "context_id": ref("id"), "clinical_topic": fields{"type": "boolean"}, "operations": s["properties"].(fields)["operations"]})
	copyMap := fields{}
	for k, v := range m {
		if k != "reply" {
			copyMap[k] = v
		}
	}
	if err = check(copyMap, envelope, s["$defs"].(fields), "$"); err != nil {
		return zero, err
	}
	var original struct {
		Operations []json.RawMessage `json:"operations"`
		Reply      json.RawMessage   `json:"reply"`
	}
	if err := json.Unmarshal(raw, &original); err != nil {
		return zero, err
	}
	var a Answer
	a.Schema = m["schema"].(string)
	a.ContextID = m["context_id"].(string)
	a.ClinicalTopic = m["clinical_topic"].(bool)
	a.Reply = original.Reply
	for i, b := range original.Operations {
		var wire struct {
			OpID    string          `json:"op_id"`
			Kind    Kind            `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		}
		if err = json.Unmarshal(b, &wire); err != nil {
			return zero, err
		}
		if wire.Kind == ProposeGoalsKind {
			var rawProposal struct {
				Document json.RawMessage `json:"document"`
			}
			if err := json.Unmarshal(wire.Payload, &rawProposal); err != nil {
				return zero, err
			}
			if len(rawProposal.Document) > 64*1024 {
				return zero, issue("document", "size", "goals document exceeds 64 KiB")
			}
		}
		payload := m["operations"].([]any)[i].(map[string]any)["payload"]
		canonical, err := json.Marshal(canonicalNumbers(payload))
		if err != nil {
			return zero, err
		}
		p, err := decodePayload(wire.Kind, canonical)
		if err != nil {
			return zero, err
		}
		if proposal, ok := p.(ProposeGoals); ok && len(proposal.Document) > 64*1024 {
			return zero, issue("document", "size", "goals document exceeds 64 KiB")
		}
		a.Operations = append(a.Operations, Operation{wire.OpID, wire.Kind, p})
	}
	return a, nil
}
func decodePayload(k Kind, b []byte) (any, error) {
	var p any
	switch k {
	case AcceptPendingKind, RejectPendingKind:
		p = &Pending{}
	case AddKind:
		p = &Add{}
	case FixKind:
		p = &Fix{}
	case UndoLastKind:
		return nil, nil
	case RemoveKind:
		p = &Remove{}
	case MoveKind:
		p = &Move{}
	case MoveDayKind:
		p = &MoveDay{}
	case RelogKind:
		p = &Relog{}
	case SaveDishesKind:
		p = &SaveDishes{}
	case PlanKind:
		p = &Plan{}
	case ProposeGoalsKind:
		p = &ProposeGoals{}
	case AskKind:
		p = &Ask{}
	default:
		return nil, issue("kind", "kind", "unknown operation kind")
	}
	if err := json.Unmarshal(b, p); err != nil {
		return nil, err
	}
	return reflect.ValueOf(p).Elem().Interface(), nil
}
func issue(path, code, message string) Issue { return Issue{path, code, message} }

// parse bounds the token walk and rejects duplicate keys before map decoding.
func parse(raw []byte) (any, error) {
	if len(raw) > MaxBytes {
		return nil, issue("$", "size", "answer exceeds 128 KiB")
	}
	if !utf8.Valid(raw) {
		return nil, issue("$", "encoding", "invalid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := readValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, issue("$", "trailing", "trailing JSON value or syntax")
	}
	return v, nil
}
func readValue(d *json.Decoder, depth int) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, issue("$", "json", "invalid JSON")
	}
	delim, container := t.(json.Delim)
	if !container {
		if n, ok := t.(json.Number); ok {
			v, e := n.Float64()
			if e != nil || math.IsInf(v, 0) || math.IsNaN(v) {
				return nil, issue("$", "number", "nonfinite number")
			}
		}
		return t, nil
	}
	if depth >= MaxDepth {
		return nil, issue("$", "depth", "JSON nesting exceeds 16")
	}
	switch delim {
	case '{':
		m := fields{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return nil, issue("$", "json", "invalid object")
			}
			key, ok := k.(string)
			if !ok {
				return nil, issue("$", "json", "invalid object key")
			}
			if _, exists := m[key]; exists {
				return nil, issue("$", "duplicate_key", "duplicate JSON key")
			}
			v, e := readValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			m[key] = v
		}
		if _, err = d.Token(); err != nil {
			return nil, issue("$", "json", "unclosed object")
		}
		return m, nil
	case '[':
		a := []any{}
		for d.More() {
			v, e := readValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		if _, err = d.Token(); err != nil {
			return nil, issue("$", "json", "unclosed array")
		}
		return a, nil
	}
	return nil, issue("$", "json", "unexpected delimiter")
}

// check interprets only the field-specification keywords generated by Schema.
func check(v any, s, defs fields, path string) error {
	if r, ok := s["$ref"].(string); ok {
		return check(v, defs[strings.TrimPrefix(r, "#/$defs/")].(fields), defs, path)
	}
	if variants, ok := s["anyOf"].([]any); ok {
		for _, candidate := range variants {
			if check(v, candidate.(fields), defs, path) == nil {
				return nil
			}
		}
		return issue(path, "union", "unknown kind or invalid union payload")
	}
	typ, ok := s["type"].(string)
	if !ok {
		types := s["type"].([]string)
		if v == nil && contains(types, "null") {
			return nil
		}
		typ = types[0]
	}
	bad := func(code, msg string) error { return issue(path, code, msg) }
	if typ == "null" && v == nil {
		return nil
	}
	if v == nil {
		return bad("type", "null is not allowed")
	}
	if choices, ok := s["enum"]; ok {
		found := false
		switch xs := choices.(type) {
		case []string:
			for _, x := range xs {
				found = found || v == x
			}
		case []any:
			for _, x := range xs {
				found = found || v == x
			}
		}
		if !found {
			return bad("enum", "unknown enum value")
		}
	}
	switch typ {
	case "null":
		if v != nil {
			return bad("type", "expected null")
		}
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return bad("type", "expected object")
		}
		p := s["properties"].(fields)
		for _, k := range sortedKeys(m) {
			if _, ok := p[k]; !ok {
				return issue(path+"."+k, "unknown_key", "unknown key")
			}
		}
		for _, k := range s["required"].([]string) {
			if _, ok := m[k]; !ok {
				return issue(path+"."+k, "required", "missing required key")
			}
		}
		for _, k := range sortedKeys(p) {
			if value, exists := m[k]; exists {
				if err := check(value, p[k].(fields), defs, path+"."+k); err != nil {
					return err
				}
			}
		}
	case "array":
		a, ok := v.([]any)
		if !ok {
			return bad("type", "expected array")
		}
		if len(a) < s["minItems"].(int) || len(a) > s["maxItems"].(int) {
			return bad("count", "array length out of bounds")
		}
		seen := map[string]bool{}
		for i, x := range a {
			if s["uniqueItems"] == true {
				b, _ := json.Marshal(x)
				if seen[string(b)] {
					return bad("duplicate", "duplicate set member")
				}
				seen[string(b)] = true
			}
			if err := check(x, s["items"].(fields), defs, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case "string":
		x, ok := v.(string)
		if !ok {
			return bad("type", "expected string")
		}
		n := utf8.RuneCountInString(x)
		if min, ok := s["minLength"].(int); ok && n < min {
			return bad("length", "string is empty")
		}
		if max, ok := s["maxLength"].(int); ok && n > max {
			return bad("length", "string too long")
		}
		if strings.TrimSpace(x) != x || (strings.TrimSpace(x) == "" && s["minLength"] != 0) {
			return bad("text", "string must be nonempty and trimmed")
		}
		if pattern, ok := s["pattern"].(string); ok && !regexp.MustCompile(pattern).MatchString(x) {
			return bad("format", "invalid string format")
		}
		if s["format"] == "date" {
			t, e := time.Parse("2006-01-02", x)
			if e != nil || t.Year() < 1 {
				return bad("date", "invalid calendar date")
			}
		}
	case "number", "integer":
		n, ok := v.(json.Number)
		if !ok {
			return bad("type", "expected number")
		}
		x, e := n.Float64()
		if e != nil || math.IsInf(x, 0) || math.IsNaN(x) {
			return bad("number", "nonfinite number")
		}
		if typ == "integer" && x != math.Trunc(x) {
			return bad("type", "expected integer")
		}
		if lo, ok := s["minimum"].(float64); ok && x < lo {
			return bad("bounds", "number below minimum")
		}
		if lo, ok := s["exclusiveMinimum"].(float64); ok && x <= lo {
			return bad("bounds", "number must be positive")
		}
		if hi, ok := s["maximum"].(float64); ok && x > hi {
			return bad("bounds", "number above maximum")
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return bad("type", "expected boolean")
		}
	default:
		return bad("schema", "unsupported schema type")
	}
	return nil
}
func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
func cloneOperations(ops []Operation) []Operation {
	out := make([]Operation, len(ops))
	for i, o := range ops {
		b, _ := json.Marshal(o.Payload)
		p, _ := decodePayload(o.Kind, b)
		out[i] = Operation{o.OpID, o.Kind, p}
	}
	return out
}
func clone[T any](v T) T { b, _ := json.Marshal(v); var out T; _ = json.Unmarshal(b, &out); return out }

// canonicalNumbers lets Go integer fields accept all JSON Schema integer spellings.
func canonicalNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Float64()
		if err == nil && finite(n) && math.Trunc(n) == n {
			return json.Number(strconv.FormatFloat(n, 'f', -1, 64))
		}
	case map[string]any:
		for key, value := range x {
			x[key] = canonicalNumbers(value)
		}
		return x
	case []any:
		for i, value := range x {
			x[i] = canonicalNumbers(value)
		}
		return x
	}
	return v
}
