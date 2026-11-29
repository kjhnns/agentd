package antigravity

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Validate checks a JSON answer against a JSON schema (draft 2020-12 subset):
// type, properties, required, additionalProperties, items, enum, const,
// anyOf, oneOf, allOf, $ref to "#/$defs/..." or "#/definitions/...",
// minItems, maxItems, uniqueItems, minimum, maximum, exclusiveMinimum,
// exclusiveMaximum, minLength, maxLength, pattern. Other keywords are ignored
// (annotations such as description and format). The caller still validates
// the answer with its own rules; this check makes a non-conforming answer a
// classified failure at the harness instead of a surprise downstream.
func Validate(schema, answer []byte) error {
	var s, v any
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("schema: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(answer)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("answer: not JSON")
	}
	root, _ := s.(map[string]any)
	return (&validator{root: root, depth: 0}).check(s, v, "$")
}

type validator struct {
	root  map[string]any
	depth int
}

func (vd *validator) resolve(ref string) (any, error) {
	for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
		if strings.HasPrefix(ref, prefix) {
			defs, _ := vd.root[strings.TrimSuffix(strings.TrimPrefix(prefix, "#/"), "/")].(map[string]any)
			if d, ok := defs[strings.TrimPrefix(ref, prefix)]; ok {
				return d, nil
			}
		}
	}
	if ref == "#" {
		return vd.root, nil
	}
	return nil, fmt.Errorf("unsupported $ref %q", ref)
}

func typeOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		if _, err := x.Int64(); err == nil {
			return "integer"
		}
		if f, err := x.Float64(); err == nil && f == math.Trunc(f) && !strings.ContainsAny(x.String(), ".eE") {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "unknown"
}

func typeMatches(want string, v any) bool {
	got := typeOf(v)
	if want == "number" {
		return got == "number" || got == "integer"
	}
	if want == "integer" && got == "number" {
		f, _ := v.(json.Number).Float64()
		return f == math.Trunc(f)
	}
	return want == got
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	}
	return 0, false
}

func equal(a, b any) bool {
	ja, _ := json.Marshal(normalize(a))
	jb, _ := json.Marshal(normalize(b))
	return string(ja) == string(jb)
}

// normalize turns json.Number into float64 so 1 and 1.0 compare equal.
func normalize(v any) any {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = normalize(x[i])
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = normalize(e)
		}
		return out
	}
	return v
}

func (vd *validator) check(schema, v any, path string) error {
	vd.depth++
	defer func() { vd.depth-- }()
	if vd.depth > 64 {
		return fmt.Errorf("%s: schema too deep", path)
	}
	switch s := schema.(type) {
	case bool:
		if !s {
			return fmt.Errorf("%s: not allowed", path)
		}
		return nil
	case map[string]any:
		return vd.checkObject(s, v, path)
	case nil:
		return nil
	}
	return fmt.Errorf("%s: invalid schema", path)
}

func (vd *validator) checkObject(s map[string]any, v any, path string) error {
	if ref, ok := s["$ref"].(string); ok {
		target, err := vd.resolve(ref)
		if err != nil {
			return fmt.Errorf("%s: %v", path, err)
		}
		if err := vd.check(target, v, path); err != nil {
			return err
		}
	}
	if t, ok := s["type"]; ok {
		matched := false
		switch tt := t.(type) {
		case string:
			matched = typeMatches(tt, v)
		case []any:
			for _, one := range tt {
				if name, ok := one.(string); ok && typeMatches(name, v) {
					matched = true
				}
			}
		}
		if !matched {
			return fmt.Errorf("%s: type %s not allowed", path, typeOf(v))
		}
	}
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, one := range e {
			if equal(one, v) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value not in enum", path)
		}
	}
	if c, ok := s["const"]; ok && !equal(c, v) {
		return fmt.Errorf("%s: value differs from const", path)
	}
	if all, ok := s["allOf"].([]any); ok {
		for _, sub := range all {
			if err := vd.check(sub, v, path); err != nil {
				return err
			}
		}
	}
	if anyOf, ok := s["anyOf"].([]any); ok {
		var first error
		ok := false
		for _, sub := range anyOf {
			if err := vd.check(sub, v, path); err == nil {
				ok = true
				break
			} else if first == nil {
				first = err
			}
		}
		if !ok {
			return fmt.Errorf("%s: matches no anyOf branch", path)
		}
	}
	if oneOf, ok := s["oneOf"].([]any); ok {
		n := 0
		for _, sub := range oneOf {
			if vd.check(sub, v, path) == nil {
				n++
			}
		}
		if n != 1 {
			return fmt.Errorf("%s: matches %d oneOf branches", path, n)
		}
	}
	switch x := v.(type) {
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				if name, ok := r.(string); ok {
					if _, present := x[name]; !present {
						return fmt.Errorf("%s: missing %q", path, name)
					}
				}
			}
		}
		for k, val := range x {
			if sub, ok := props[k]; ok {
				if err := vd.check(sub, val, path+"."+k); err != nil {
					return err
				}
				continue
			}
			switch ap := s["additionalProperties"].(type) {
			case bool:
				if !ap {
					return fmt.Errorf("%s: unexpected property %q", path, k)
				}
			case map[string]any:
				if err := vd.check(ap, val, path+"."+k); err != nil {
					return err
				}
			}
		}
	case []any:
		if items, ok := s["items"]; ok {
			for i, e := range x {
				if err := vd.check(items, e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
		if n, ok := num(s["minItems"]); ok && float64(len(x)) < n {
			return fmt.Errorf("%s: fewer than %v items", path, n)
		}
		if n, ok := num(s["maxItems"]); ok && float64(len(x)) > n {
			return fmt.Errorf("%s: more than %v items", path, n)
		}
		if u, _ := s["uniqueItems"].(bool); u {
			for i := range x {
				for j := i + 1; j < len(x); j++ {
					if equal(x[i], x[j]) {
						return fmt.Errorf("%s: items not unique", path)
					}
				}
			}
		}
	case string:
		n := float64(utf8.RuneCountInString(x))
		if m, ok := num(s["minLength"]); ok && n < m {
			return fmt.Errorf("%s: shorter than %v", path, m)
		}
		if m, ok := num(s["maxLength"]); ok && n > m {
			return fmt.Errorf("%s: longer than %v", path, m)
		}
		if p, ok := s["pattern"].(string); ok {
			re, err := regexp.Compile(p)
			if err != nil {
				return fmt.Errorf("%s: unsupported pattern", path)
			}
			if !re.MatchString(x) {
				return fmt.Errorf("%s: does not match pattern", path)
			}
		}
	case json.Number:
		f, _ := x.Float64()
		if m, ok := num(s["minimum"]); ok && f < m {
			return fmt.Errorf("%s: below minimum", path)
		}
		if m, ok := num(s["maximum"]); ok && f > m {
			return fmt.Errorf("%s: above maximum", path)
		}
		if m, ok := num(s["exclusiveMinimum"]); ok && f <= m {
			return fmt.Errorf("%s: not above exclusiveMinimum", path)
		}
		if m, ok := num(s["exclusiveMaximum"]); ok && f >= m {
			return fmt.Errorf("%s: not below exclusiveMaximum", path)
		}
	}
	return nil
}
