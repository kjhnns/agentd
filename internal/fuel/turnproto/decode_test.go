package turnproto

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestHostileDecode(t *testing.T) {
	good := string(mustJSON(t, testAnswer(add("a", "beans"))))
	cases := []struct {
		name, raw string
		ok        bool
	}{
		{"valid", good, true}, {"missing reply", strings.Replace(good, `,"reply":{"parts":[],"widgets":[]}`, "", 1), true},
		{"invalid optional reply", strings.Replace(good, `{"parts":[],"widgets":[]}`, `{"parts":[{"bad":"arbitrary"}],"widgets":[9]}`, 1), true},
		{"reply string", strings.Replace(good, `{"parts":[],"widgets":[]}`, `"bad"`, 1), true},
		{"trailing", good + ` {}`, false}, {"bad json", good[:len(good)-1], false}, {"array root", "[]", false},
		{"duplicate root", strings.Replace(good, `"schema":`, `"schema":"fuel.turn.answer/1","schema":`, 1), false},
		{"duplicate nested", strings.Replace(good, `"item":"beans"`, `"item":"beans","item":"rice"`, 1), false},
		{"escaped duplicate", strings.Replace(good, `"item":"beans"`, `"item":"beans","\u0069tem":"rice"`, 1), false},
		{"duplicate reply", strings.Replace(good, `"parts":[]`, `"parts":[],"parts":[]`, 1), false},
		{"unknown envelope", strings.Replace(good, `"schema":`, `"unknown":true,"schema":`, 1), false},
		{"unknown food", strings.Replace(good, `"item":"beans"`, `"item":"beans","water_ml":12`, 1), false},
		{"unknown kind", strings.Replace(good, `"kind":"add"`, `"kind":"invent"`, 1), false},
		{"wrong payload", strings.Replace(good, `"kind":"add"`, `"kind":"remove"`, 1), false},
		{"missing nullable", strings.Replace(good, `"scale_g":null,`, "", 1), false},
		{"required null", strings.Replace(good, `"kcal":200`, `"kcal":null`, 1), false},
		{"wrong number type", strings.Replace(good, `"kcal":200`, `"kcal":"200"`, 1), false},
		{"overflow number", strings.Replace(good, `"kcal":200`, `"kcal":1e999`, 1), false},
		{"negative kcal", strings.Replace(good, `"kcal":200`, `"kcal":-1`, 1), false},
		{"huge string", strings.Replace(good, `"beans"`, `"`+strings.Repeat("a", MaxBytes)+`"`, 1), false},
		{"long name", strings.Replace(good, `"beans"`, `"`+strings.Repeat("ä", 201)+`"`, 1), false},
		{"unicode length", strings.Replace(good, `"beans"`, `"`+strings.Repeat("ä", 200)+`"`, 1), true},
		{"untrimmed", strings.Replace(good, `"beans"`, `" beans "`, 1), false},
		{"deep reply", strings.Replace(good, `"parts":[]`, `"parts":`+strings.Repeat("[", 17)+"0"+strings.Repeat("]", 17), 1), false},
		{"bad date", strings.Replace(good, "2026-11-25", "2026-02-30", 1), false},
		{"bad time", strings.Replace(good, `"time":null`, `"time":"24:00"`, 1), false},
		{"empty operations", `{"schema":"fuel.turn.answer/1","context_id":"ctx","clinical_topic":false,"operations":[]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, e := Decode([]byte(tc.raw), Minimum, nil)
			if (e == nil) != tc.ok {
				t.Fatalf("ok=%v err=%v", tc.ok, e)
			}
			if e != nil && len(a.Operations) > 0 {
				t.Fatal("partial answer leaked")
			}
		})
	}
	invalid := append([]byte(good[:10]), 0xff)
	if _, e := Decode(invalid, Minimum, nil); e == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}
func TestParserDepthAndSizeBoundary(t *testing.T) {
	for _, tc := range []struct {
		depth int
		ok    bool
	}{{16, true}, {17, false}} {
		raw := strings.Repeat("[", tc.depth) + "0" + strings.Repeat("]", tc.depth)
		_, e := parse([]byte(raw))
		if (e == nil) != tc.ok {
			t.Fatalf("depth %d: %v", tc.depth, e)
		}
	}
	for _, size := range []int{MaxBytes, MaxBytes + 1} {
		raw := append([]byte(`"`), bytes.Repeat([]byte("x"), size-2)...)
		raw = append(raw, '"')
		_, e := parse(raw)
		if (e == nil) != (size == MaxBytes) {
			t.Fatalf("size %d: %v", size, e)
		}
	}
}
func TestDecodeCustomKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		custom map[string]*float64
		ok     bool
	}{{"known", map[string]*float64{"x_nuts": ptr(2)}, true}, {"unknown", map[string]*float64{"x_other": ptr(2)}, false}, {"missing", map[string]*float64{}, false}, {"null", map[string]*float64{"x_nuts": nil}, true}, {"zero", map[string]*float64{"x_nuts": ptr(0)}, true}} {
		t.Run(tc.name, func(t *testing.T) {
			o := add("a", "beans")
			p := o.Payload.(Add)
			p.Item.Custom = tc.custom
			o.Payload = p
			_, e := Decode(mustJSON(t, testAnswer(o)), Minimum, []string{"x_nuts"})
			if (e == nil) != tc.ok {
				t.Fatalf("%v", e)
			}
		})
	}
}
func FuzzDecode(f *testing.F) {
	f.Add([]byte(`{"schema":"fuel.turn.answer/1","context_id":"ctx","clinical_topic":false,"operations":[{"op_id":"a","kind":"ask","payload":{"purpose":"answer","choices":[],"missing":[]}}]}`))
	f.Add([]byte(`{"a":1,"a":2}`))
	f.Add([]byte(`[[[[]]]]`))
	f.Fuzz(func(t *testing.T, b []byte) {
		a, e := Decode(b, Minimum, nil)
		if e == nil {
			if _, e = json.Marshal(a); e != nil {
				t.Fatal(e)
			}
		}
	})
}
