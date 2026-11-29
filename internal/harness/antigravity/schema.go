package antigravity

import (
	"context"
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
// exclusiveMaximum, minLength, maxLength, pattern. Annotations (description,
// title, format, default, examples, $comment, $schema, $id, deprecated,
// readOnly, writeOnly) are allowed and not checked. Any other keyword is
// rejected by CheckSchema before a turn runs, so nothing passes unchecked.
//
// Errors carry fixed words and trusted schema paths only (property names
// from the schema, "*" for additional properties): never text the model
// controls, because callers log them.
func Validate(schema, answer []byte) error {
	return ValidateContext(context.Background(), schema, answer)
}

// ValidationBudget bounds the schema nodes one validation may visit, so a
// branching recursive schema cannot make validation exponential.
const ValidationBudget = 200000

// ValidateContext is Validate with cancellation and the work budget.
func ValidateContext(ctx context.Context, schema, answer []byte) error {
	var s, v any
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("schema: not JSON")
	}
	if err := checkSchema(s); err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(answer)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("answer: not JSON")
	}
	root, _ := s.(map[string]any)
	return (&validator{ctx: ctx, root: root, budget: ValidationBudget}).check(s, v, "$")
}

type validator struct {
	ctx    context.Context
	root   map[string]any
	depth  int
	budget int
}

var (
	validationKeywords = map[string]bool{"type": true, "properties": true, "required": true, "additionalProperties": true,
		"items": true, "enum": true, "const": true, "anyOf": true, "oneOf": true, "allOf": true, "$ref": true,
		"$defs": true, "definitions": true, "minItems": true, "maxItems": true, "uniqueItems": true,
		"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true,
		"minLength": true, "maxLength": true, "pattern": true}
	annotationKeywords = map[string]bool{"description": true, "title": true, "format": true, "default": true,
		"examples": true, "$comment": true, "$schema": true, "$id": true, "deprecated": true, "readOnly": true, "writeOnly": true}
)

// CheckSchema rejects a schema with a keyword the validator does not
// implement, an unresolvable $ref or an invalid pattern.
func CheckSchema(schema []byte) error {
	var s any
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("schema: not JSON")
	}
	return checkSchema(s)
}

func checkSchema(s any) error {
	root, ok := s.(map[string]any)
	if !ok {
		return fmt.Errorf("schema: not an object")
	}
	vd := &validator{root: root}
	nodes := 0
	var walk func(n any, path string, depth int) error
	walk = func(n any, path string, depth int) error {
		nodes++
		if depth > 64 || nodes > 20000 {
			return fmt.Errorf("schema: too deep or too large")
		}
		switch x := n.(type) {
		case bool:
			return nil
		case map[string]any:
			for k, v := range x {
				switch {
				case annotationKeywords[k]:
				case !validationKeywords[k]:
					return fmt.Errorf("schema %s: unsupported keyword %q", clip(path), clip(k))
				case k == "properties" || k == "$defs" || k == "definitions":
					m, ok := v.(map[string]any)
					if !ok {
						return fmt.Errorf("schema %s: %s is not an object", clip(path), k)
					}
					for name, sub := range m {
						if err := walk(sub, path+"."+name, depth+1); err != nil {
							return err
						}
					}
				case k == "items" || k == "additionalProperties":
					if err := walk(v, path+"."+k, depth+1); err != nil {
						return err
					}
				case k == "anyOf" || k == "oneOf" || k == "allOf":
					list, ok := v.([]any)
					if !ok {
						return fmt.Errorf("schema %s: %s is not an array", clip(path), k)
					}
					for _, sub := range list {
						if err := walk(sub, path+"."+k, depth+1); err != nil {
							return err
						}
					}
				case k == "$ref":
					ref, _ := v.(string)
					if _, err := vd.resolve(ref); err != nil {
						return fmt.Errorf("schema %s: unsupported $ref", clip(path))
					}
				case k == "pattern":
					p, _ := v.(string)
					if _, err := regexp.Compile(p); err != nil {
						return fmt.Errorf("schema %s: invalid pattern", clip(path))
					}
				}
			}
			return nil
		}
		return fmt.Errorf("schema %s: not a schema", clip(path))
	}
	return walk(s, "$", 0)
}

// clip bounds a trusted schema path or name in an error.
func clip(s string) string {
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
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

var errBudget = fmt.Errorf("validation budget exceeded")

func (vd *validator) check(schema, v any, path string) error {
	vd.budget--
	if vd.budget < 0 {
		return errBudget
	}
	if vd.budget%256 == 0 && vd.ctx != nil && vd.ctx.Err() != nil {
		return fmt.Errorf("validation cancelled")
	}
	vd.depth++
	defer func() { vd.depth-- }()
	if vd.depth > 64 {
		return fmt.Errorf("%s: schema too deep", clip(path))
	}
	switch s := schema.(type) {
	case bool:
		if !s {
			return fmt.Errorf("%s: not allowed", clip(path))
		}
		return nil
	case map[string]any:
		return vd.checkObject(s, v, path)
	case nil:
		return nil
	}
	return fmt.Errorf("%s: invalid schema", clip(path))
}

func (vd *validator) checkObject(s map[string]any, v any, path string) error {
	if ref, ok := s["$ref"].(string); ok {
		target, err := vd.resolve(ref)
		if err != nil {
			return fmt.Errorf("%s: %v", clip(path), err)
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
			return fmt.Errorf("%s: type %s not allowed", clip(path), typeOf(v))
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
			return fmt.Errorf("%s: value not in enum", clip(path))
		}
	}
	if c, ok := s["const"]; ok && !equal(c, v) {
		return fmt.Errorf("%s: value differs from const", clip(path))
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
			err := vd.check(sub, v, path)
			if err == nil {
				ok = true
				break
			}
			if vd.budget < 0 || (vd.ctx != nil && vd.ctx.Err() != nil) {
				return err
			}
			if first == nil {
				first = err
			}
		}
		if !ok {
			return fmt.Errorf("%s: matches no anyOf branch", clip(path))
		}
	}
	if oneOf, ok := s["oneOf"].([]any); ok {
		n := 0
		for _, sub := range oneOf {
			err := vd.check(sub, v, path)
			if err == nil {
				n++
			} else if vd.budget < 0 || (vd.ctx != nil && vd.ctx.Err() != nil) {
				return err
			}
		}
		if n != 1 {
			return fmt.Errorf("%s: matches %d oneOf branches", clip(path), n)
		}
	}
	switch x := v.(type) {
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				if name, ok := r.(string); ok {
					if _, present := x[name]; !present {
						return fmt.Errorf("%s: missing %q", clip(path), name)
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
					return fmt.Errorf("%s: unexpected property", clip(path))
				}
			case map[string]any:
				if err := vd.check(ap, val, path+".*"); err != nil {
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
			return fmt.Errorf("%s: fewer than %v items", clip(path), n)
		}
		if n, ok := num(s["maxItems"]); ok && float64(len(x)) > n {
			return fmt.Errorf("%s: more than %v items", clip(path), n)
		}
		if u, _ := s["uniqueItems"].(bool); u {
			// Linear: one canonical encoding per item (normalized numbers,
			// sorted object keys), each charged to the work budget.
			seen := make(map[string]struct{}, len(x))
			for _, e := range x {
				vd.budget--
				if vd.budget < 0 {
					return errBudget
				}
				if vd.budget%256 == 0 && vd.ctx != nil && vd.ctx.Err() != nil {
					return fmt.Errorf("validation cancelled")
				}
				key, _ := json.Marshal(normalize(e))
				if _, dup := seen[string(key)]; dup {
					return fmt.Errorf("%s: items not unique", clip(path))
				}
				seen[string(key)] = struct{}{}
			}
		}
	case string:
		n := float64(utf8.RuneCountInString(x))
		if m, ok := num(s["minLength"]); ok && n < m {
			return fmt.Errorf("%s: shorter than %v", clip(path), m)
		}
		if m, ok := num(s["maxLength"]); ok && n > m {
			return fmt.Errorf("%s: longer than %v", clip(path), m)
		}
		if p, ok := s["pattern"].(string); ok {
			re, err := regexp.Compile(p)
			if err != nil {
				return fmt.Errorf("%s: unsupported pattern", clip(path))
			}
			if !re.MatchString(x) {
				return fmt.Errorf("%s: does not match pattern", clip(path))
			}
		}
	case json.Number:
		f, _ := x.Float64()
		if m, ok := num(s["minimum"]); ok && f < m {
			return fmt.Errorf("%s: below minimum", clip(path))
		}
		if m, ok := num(s["maximum"]); ok && f > m {
			return fmt.Errorf("%s: above maximum", clip(path))
		}
		if m, ok := num(s["exclusiveMinimum"]); ok && f <= m {
			return fmt.Errorf("%s: not above exclusiveMinimum", clip(path))
		}
		if m, ok := num(s["exclusiveMaximum"]); ok && f >= m {
			return fmt.Errorf("%s: not below exclusiveMaximum", clip(path))
		}
	}
	return nil
}
