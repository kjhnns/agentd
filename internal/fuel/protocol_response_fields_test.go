package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolSharedTypesHaveNoJSONMethods(t *testing.T) {
	for _, value := range []any{LogResponse{}, entryResponse{}, Block{}} {
		typ := reflect.TypeOf(value)
		for _, typ := range []reflect.Type{typ, reflect.PointerTo(typ)} {
			t.Run(typ.String(), func(t *testing.T) {
				for _, iface := range []reflect.Type{
					reflect.TypeOf((*json.Marshaler)(nil)).Elem(),
					reflect.TypeOf((*json.Unmarshaler)(nil)).Elem(),
				} {
					if typ.Implements(iface) {
						t.Errorf("%s implements %s", typ, iface)
					}
				}
			})
		}
	}
}

func TestProtocolLegacyBlockJSONUnchanged(t *testing.T) {
	// Keep the production fields and their order independent of Block.
	type legacyBlock struct {
		Spread   *Spread    `json:"spread,omitempty"`
		Type     string     `json:"type"`
		Text     string     `json:"text,omitempty"`
		Widget   string     `json:"widget,omitempty"`
		AsOf     *time.Time `json:"as_of,omitempty"`
		Date     string     `json:"date,omitempty"`
		Revision *int       `json:"revision,omitempty"`
		Data     any        `json:"data,omitempty"`
	}
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, block := range []Block{
		{Type: "text", Text: "Logged <rice>."},
		{Type: "widget", Widget: "macros_today", AsOf: &at, Date: "2026-11-25", Revision: gp(0), Data: map[string]any{"kcal": 250}},
		{Type: "spread", Spread: &Spread{ID: "sp_test", CreatedAt: at, Title: "Lunch", PhotoIDs: []string{"photo"}, Dishes: []Dish{}}},
	} {
		t.Run(block.Type, func(t *testing.T) {
			old := legacyBlock{block.Spread, block.Type, block.Text, block.Widget, block.AsOf, block.Date, block.Revision, block.Data}
			want, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(block)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("legacy JSON changed: %s != %s: %v", got, want, err)
			}
		})
	}
}

func TestProtocolBlockRootFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block Block
		want  string
	}{
		{"confirm", Block{Type: "confirm", PendingID: "pending", Question: "Apply?", AcceptLabel: "Apply", RefuseLabel: "Cancel"}, `{"type":"confirm","pending_id":"pending","question":"Apply?","accept_label":"Apply","refuse_label":"Cancel"}`},
		{"goals", Block{Type: "goals_proposal", ProposalID: "proposal", BaseRevision: gp("revision"), Document: json.RawMessage(`{"schema":"fuel.goals/1"}`), Summary: []string{"A target."}}, `{"type":"goals_proposal","proposal_id":"proposal","base_revision":"revision","document":{"schema":"fuel.goals/1"},"summary":["A target."]}`},
		{"goals without revision", Block{Type: "goals_proposal", ProposalID: "proposal", Document: json.RawMessage(`{"schema":"fuel.goals/1"}`)}, `{"type":"goals_proposal","proposal_id":"proposal","document":{"schema":"fuel.goals/1"}}`},
		{"undo", Block{Type: "undo", TurnID: "turn"}, `{"type":"undo","turn_id":"turn"}`},
		{"empty optional fields", Block{Type: "future"}, `{"type":"future"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.block)
			if err != nil || string(raw) != tc.want {
				t.Fatalf("JSON %s, want %s: %v", raw, tc.want, err)
			}
			var decoded Block
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded, tc.block) {
				t.Fatalf("round trip: %+v != %+v", decoded, tc.block)
			}
		})
	}
}

func TestProtocolEmbeddedResponsesPreserveOuterFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"log", &struct {
			LogResponse
			Counts map[string]int `json:"counts"`
		}{Counts: map[string]int{"d1": 2}}},
		{"entry", &struct {
			entryResponse
			Counts map[string]int `json:"counts"`
		}{Counts: map[string]int{"d1": 2}}},
		{"block", &struct {
			Block
			Counts map[string]int `json:"counts"`
		}{Counts: map[string]int{"d1": 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.value)
			if err != nil || !bytes.Contains(raw, []byte(`"counts":{"d1":2}`)) {
				t.Fatalf("outer field lost: %s: %v", raw, err)
			}
			decoded := reflect.New(reflect.TypeOf(tc.value).Elem())
			if err := json.Unmarshal(raw, decoded.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Elem().FieldByName("Counts").Interface(), map[string]int{"d1": 2}) {
				t.Fatal("outer field lost on decode")
			}
		})
	}
}

func TestProtocolResponseBlocksReplayAndPoll(t *testing.T) {
	for _, kind := range []string{"undo", "confirm", "goals_proposal"} {
		t.Run(kind, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			req := executorRequest(h, "blocks", "Rice")
			var out ProtocolTurnResponse
			if kind == "goals_proposal" {
				req.Context.Turn.Mode = "goals"
				e.Transport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					calls++
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":120}}]}`), BaseRevision: c.BaseRevision})}}
				})
			} else if kind == "confirm" {
				pending := round18Pending(t, h, e)
				req = executorRequest(h, "question", "remove these")
				var err error
				out, err = e.protocolTurnResponse(context.Background(), pending)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorAdd(c, executorFood("Rice"), "add")}
				}, &calls)
			}
			run := func() ProtocolTurnResponse {
				t.Helper()
				result, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: e.Transport})
				if err != nil || result.Log.Status != StatusDone {
					t.Fatalf("run: %+v: %v", result, err)
				}
				return result
			}
			if out.TurnID == "" {
				out = run()
			}
			var expected Block
			for _, b := range out.Log.Blocks {
				if b.Type == kind {
					if expected.Type != "" {
						t.Fatal("duplicate block")
					}
					expected = b
				}
			}
			if expected.Type == "" || expected.Data != nil {
				t.Fatalf("missing root fields: %+v", out.Log.Blocks)
			}
			switch kind {
			case "undo":
				if expected.TurnID != out.TurnID {
					t.Fatal(expected)
				}
			case "confirm":
				if expected.PendingID == "" || expected.Question == "" || expected.AcceptLabel == "" || expected.RefuseLabel == "" {
					t.Fatal(expected)
				}
			case "goals_proposal":
				if expected.ProposalID == "" || len(expected.Document) == 0 || len(expected.Summary) == 0 {
					t.Fatal(expected)
				}
			}
			beforeCalls := calls
			for _, phase := range []string{"before restart", "after restart"} {
				t.Run(phase, func(t *testing.T) {
					if phase == "after restart" {
						h.restart()
						h.svc.Stop()
					}
					replay := run()
					if !replay.Replay || !bytes.Equal(out.LogJSON, replay.LogJSON) || calls != beforeCalls {
						t.Fatal("client replay changed the response or called the model")
					}
					poll := h.get("/fuel/entry/" + out.TurnID)
					localCheck(t, poll)
					stored, ok := h.svc.idem.Get(req.ClientID)
					if !ok {
						t.Fatal("stored response missing")
					}
					for _, raw := range [][]byte{replay.LogJSON, poll.Body.Bytes(), stored.Response} {
						var envelope map[string]json.RawMessage
						if err := json.Unmarshal(raw, &envelope); err != nil {
							t.Fatal(err)
						}
						if envelope["revert_turn_id"] != nil || envelope["confirm"] != nil {
							t.Fatalf("top-level protocol field: %s", raw)
						}
						var blocks []Block
						if err := json.Unmarshal(envelope["blocks"], &blocks); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(blocks, out.Log.Blocks) {
							t.Fatalf("blocks changed: %+v != %+v", blocks, out.Log.Blocks)
						}
					}
				})
			}
		})
	}
}

func TestProtocolNewBlockFieldsOmitEmpty(t *testing.T) {
	typ := reflect.TypeOf(Block{})
	for _, field := range []string{"PendingID", "Question", "AcceptLabel", "RefuseLabel", "ProposalID", "BaseRevision", "Document", "Summary", "TurnID"} {
		t.Run(field, func(t *testing.T) {
			f, ok := typ.FieldByName(field)
			if !ok || !strings.HasSuffix(f.Tag.Get("json"), ",omitempty") || f.Type.Kind() == reflect.Interface {
				t.Fatalf("field must be typed and optional: %+v", f)
			}
		})
	}
}

func TestProtocolUndoBlockEligibility(t *testing.T) {
	food := executorFood("Rice")
	for _, tc := range []struct {
		name     string
		changes  []ProtocolChange
		reverted string
		want     bool
	}{
		{"no writes", nil, "", false},
		{"add", []ProtocolChange{{Kind: turnproto.AddKind, After: &food}}, "", true},
		{"fix", []ProtocolChange{{Kind: turnproto.FixKind, Before: &food, After: &food}}, "", true},
		{"remove", []ProtocolChange{{Kind: turnproto.RemoveKind, Before: &food}}, "", true},
		{"move", []ProtocolChange{{Kind: turnproto.MoveKind, Before: &food, After: &food}}, "", true},
		{"relog", []ProtocolChange{{Kind: turnproto.RelogKind, After: &food}}, "", true},
		{"revert", []ProtocolChange{{Kind: turnproto.RemoveKind, Before: &food}}, "previous-turn", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := ProtocolReceipt{Schema: "fuel.turn.receipt/1", TurnID: "turn", Entry: Entry{ID: "turn", Date: "2026-11-25"}, Changes: tc.changes, RevertedTurnID: tc.reverted}
			out, err := RenderProtocolReply(receipt, ProtocolReplySnapshot{Snapshot: Snapshot{Date: receipt.Entry.Date}})
			if err != nil {
				t.Fatal(err)
			}
			for _, blocks := range [][]Block{out.Log.Blocks, out.Entry.Blocks} {
				count := 0
				for _, block := range blocks {
					if block.Type == "undo" {
						count++
						if block.TurnID != receipt.TurnID {
							t.Fatal(block)
						}
					}
				}
				if (count == 1) != tc.want || count > 1 {
					t.Fatalf("got %d undo blocks, want present=%v", count, tc.want)
				}
			}
		})
	}
}
