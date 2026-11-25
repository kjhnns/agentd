package turnproto

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
)

func TestSchemaGolden(t *testing.T) {
	s, e := Schema(Minimum, []string{"x_nuts_g"})
	if e != nil {
		t.Fatal(e)
	}
	got, e := json.MarshalIndent(s, "", "  ")
	if e != nil {
		t.Fatal(e)
	}
	got = append(got, '\n')
	path := "testdata/minimum.schema.json"
	if os.Getenv("UPDATE_TURNPROTO_GOLDEN") == "1" {
		if e := os.WriteFile(path, got, 0644); e != nil {
			t.Fatal(e)
		}
	}
	want, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("minimum schema differs from golden")
	}
}
func TestSchemaProfilesAndStrictObjects(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    Profile
		ids  []string
		ok   bool
	}{{"minimum", Minimum, nil, true}, {"full", Full, nil, true}, {"unknown", "future", nil, false}, {"bad metric", Minimum, []string{"nuts"}, false}, {"duplicate metric", Minimum, []string{"x_a", "x_a"}, false}, {"too many", Minimum, []string{"x_a", "x_b", "x_c", "x_d", "x_e", "x_f", "x_g", "x_h", "x_i"}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			s, e := Schema(tc.p, tc.ids)
			if (e == nil) != tc.ok {
				t.Fatalf("%v", e)
			}
			if e != nil {
				return
			}
			defs := s["$defs"].(fields)
			_, proposal := defs["propose_goals"]
			if proposal != (tc.p == Full) {
				t.Fatal("wrong profile kinds")
			}
			var walk func(any)
			walk = func(v any) {
				switch x := v.(type) {
				case map[string]any:
					if p, ok := x["properties"].(fields); ok {
						if x["additionalProperties"] != false || !reflect.DeepEqual(x["required"], sortedKeys(p)) {
							t.Fatal("object is not strict")
						}
					}
					for _, v := range x {
						walk(v)
					}
				case []any:
					for _, v := range x {
						walk(v)
					}
				}
			}
			walk(s)
		})
	}
	a, _ := Schema(Minimum, []string{"x_z", "x_a"})
	b, _ := Schema(Minimum, []string{"x_a", "x_z"})
	if !bytes.Equal(mustJSON(t, a), mustJSON(t, b)) {
		t.Fatal("schema depends on input order")
	}
}
func TestEveryOperationSchema(t *testing.T) {
	revised := testFood("rice revised")
	f := fix("rev", "revised", 1).Payload.(Fix)
	f.Change = Change{Form: "revised", Revised: &revised}
	cases := []Operation{add("a", "beans"), fix("f", "portion_g", 100), fix("v", "volume_ml", 100), fix("s", "share", .5), fix("pd", "portion_g_delta", 10), fix("vd", "volume_ml_delta", 10), fix("cd", "count_delta", 1), op("rev", FixKind, f), remove("r"), move("m"), relog("rl", "item", "i1", 1), save("d"), plan("p"), ask("ask", "answer")}
	for _, o := range cases {
		t.Run(o.OpID, func(t *testing.T) {
			a, e := Decode(mustJSON(t, testAnswer(o)), Minimum, nil)
			if e != nil {
				t.Fatal(e)
			}
			if a.Operations[0].Kind != o.Kind {
				t.Fatal("kind lost")
			}
			if !bytes.Equal(mustJSON(t, a.Operations[0]), mustJSON(t, o)) {
				t.Fatal("roundtrip changed operation")
			}
		})
	}
}

// The provider refuses uniqueItems in a strict schema (live eval 2026-11-25).
// The provider schema must not carry it; the decoder must still enforce it.
func TestProviderSchemaHasNoUnsupportedKeywords(t *testing.T) {
	s, err := Schema(Minimum, []string{"x_nuts_g"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range providerUnsupported {
		if bytes.Contains(raw, []byte(`"`+k+`"`)) {
			t.Fatalf("provider schema carries %q", k)
		}
	}
	full, err := fullSchema(Minimum, []string{"x_nuts_g"})
	if err != nil {
		t.Fatal(err)
	}
	rawFull, _ := json.Marshal(full)
	if !bytes.Contains(rawFull, []byte(`"uniqueItems"`)) {
		t.Fatal("the full schema lost uniqueItems: the decoder would stop checking set members")
	}
}

func TestDishSchemaExcludesItemMetrics(t *testing.T) {
	for _, ids := range [][]string{nil, {"x_nuts_g"}} {
		t.Run(fmt.Sprint(ids), func(t *testing.T) {
			schema, err := Schema(Minimum, ids)
			if err != nil {
				t.Fatal(err)
			}
			defs := schema["$defs"].(fields)
			for _, name := range []string{"dish", "nutrients"} {
				raw := mustJSON(t, defs[name])
				if bytes.Contains(raw, []byte(`"custom"`)) || bytes.Contains(raw, []byte(`"sugar_g"`)) {
					t.Fatal("dish contains item metrics", string(raw))
				}
			}
			raw := mustJSON(t, defs["food"])
			if !bytes.Contains(raw, []byte(`"custom"`)) || !bytes.Contains(raw, []byte(`"sugar_g"`)) {
				t.Fatal("food lost item metrics")
			}
		})
	}
}
