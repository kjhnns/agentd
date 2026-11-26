package turnproto

import (
	"testing"
)

func TestRound30UndoWire(t *testing.T) {
	for _, compact := range []bool{false, true} {
		for _, tc := range []struct {
			name, fields string
			valid        bool
		}{
			{"id only", ``, true}, {"payload", `,"payload":{}`, false},
			{"target", `,"target":"i1"`, false}, {"payload target", `,"payload":{"target":"i1"}`, false},
		} {
			t.Run(tc.name+map[bool]string{true: " compact", false: " long"}[compact], func(t *testing.T) {
				schema := `"schema":"fuel.turn.answer/1",`
				if compact {
					schema = ""
				}
				raw := []byte(`{` + schema + `"context_id":"ctx","clinical_topic":false,"operations":[{"op_id":"u","kind":"undo_last"` + tc.fields + `}],"reply":{"parts":[],"widgets":[]}}`)
				decode := Decode
				if compact {
					decode = DecodeProvider
				}
				a, err := decode(raw, Minimum, nil)
				if (err == nil) != tc.valid {
					t.Fatalf("decode: %v", err)
				}
				if err == nil {
					n, issues := Validate(a, testContext())
					if len(issues) > 0 || n.Operations()[0].Kind != UndoLastKind || n.Operations()[0].Payload != nil {
						t.Fatalf("%+v", issues)
					}
				}
			})
		}
	}
}

func TestRound30UndoRules(t *testing.T) {
	undo := op("u", UndoLastKind, nil)
	for _, tc := range []struct {
		name  string
		ops   []Operation
		mode  string
		photo bool
		code  string
	}{
		{"alone", []Operation{undo}, "auto", false, ""},
		{"log", []Operation{undo}, "log", false, ""},
		{"answer", []Operation{undo, ask("a", "answer")}, "auto", false, ""},
		{"photo", []Operation{undo}, "auto", true, "undo_photo"},
		{"photo add", []Operation{undo, add("a", "beans")}, "auto", true, "undo_photo"},
		{"add", []Operation{undo, add("a", "beans")}, "auto", false, "undo_exclusive"},
		{"fix", []Operation{undo, fix("f", "share", .5)}, "auto", false, "undo_exclusive"},
		{"remove", []Operation{undo, remove("r")}, "auto", false, "undo_exclusive"},
		{"move", []Operation{undo, move("m")}, "auto", false, "undo_exclusive"},
		{"relog", []Operation{undo, relog("r", "item", "i1", 1)}, "auto", false, "undo_exclusive"},
		{"plan", []Operation{undo, plan("p")}, "auto", false, "undo_exclusive"},
		{"save", []Operation{undo, save("s")}, "auto", false, "undo_exclusive"},
		{"pending", []Operation{undo, op("p", AcceptPendingKind, Pending{"pending"})}, "auto", false, "undo_exclusive"},
		{"twice", []Operation{undo, op("v", UndoLastKind, nil)}, "auto", false, "undo_exclusive"},
		{"question", []Operation{undo}, "question", false, "mode"},
		{"later", []Operation{undo}, "later", false, "mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Mode = tc.mode
			if tc.photo {
				c.PhotoIDs = []string{"photo"}
			}
			n, issues := Validate(testAnswer(tc.ops...), c)
			if tc.code != "" {
				if n != nil || len(issues) == 0 || issues[0].Code != tc.code {
					t.Fatalf("%+v", issues)
				}
				return
			}
			if len(issues) > 0 {
				t.Fatal(issues)
			}
			if _, issues = Simulate(n); len(issues) > 0 {
				t.Fatal(issues)
			}
		})
	}
}
