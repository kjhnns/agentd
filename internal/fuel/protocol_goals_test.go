package fuel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func gp[T any](v T) *T { return &v }
func goalTestFacts() goals.Facts {
	return goals.Facts{Aim: gp("lose"), Sex: gp("male"), AgeYears: gp(40), HeightCM: gp(180.0), WeightKG: gp(80.0), Activity: gp("moderate"), Pace: gp("normal"), Diet: gp(""), TZ: "Europe/Zurich"}
}
func goalOp(kind string, p turnproto.GoalsPayload) turnproto.GoalsOperation {
	return turnproto.GoalsOperation{OpID: kind, Kind: kind, Payload: p}
}
func goalAsk(fact string) turnproto.GoalsOperation {
	return goalOp("ask", turnproto.GoalsPayload{Fact: fact, Question: "Please supply " + fact + "?"})
}

func goalWire(t *testing.T, a turnproto.GoalsAnswer) json.RawMessage {
	t.Helper()
	raw, _ := json.Marshal(a)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	nullable := func(m map[string]any, keys ...string) {
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				m[k] = nil
			}
		}
	}
	for _, value := range m["operations"].([]any) {
		op := value.(map[string]any)
		p := op["payload"].(map[string]any)
		switch op["kind"] {
		case "goal_facts":
			nullable(p["facts"].(map[string]any), "aim", "sex", "age_years", "height_cm", "weight_kg", "activity", "training_minutes_week", "pace", "diet", "constraints", "notes")
		case "propose_goals":
			nullable(p, "base_revision")
			d := p["document"].(map[string]any)
			nullable(d, "updated", "tz", "eating_window", "profile", "energy", "metrics", "targets", "notes")
			if profile, ok := d["profile"].(map[string]any); ok {
				nullable(profile, "sex", "birth_year", "height_cm", "weight_kg", "reference_weight_kg")
			}
			if energy, ok := d["energy"].(map[string]any); ok {
				nullable(energy, "basis")
			}
			if targets, ok := d["targets"].([]any); ok {
				for _, value := range targets {
					target := value.(map[string]any)
					nullable(target, "period", "tolerance", "when")
					nullable(target["value"].(map[string]any), "abs", "per_kg", "energy_frac", "per_1000kcal", "of_energy")
				}
			}
		}
	}
	raw, _ = json.Marshal(m)
	return raw
}

func goalFake(t *testing.T, fn func(ProtocolGoalsContext) turnproto.GoalsAnswer) Transport {
	return protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
		t.Helper()
		if r.Instructions != ProtocolGoalsInstructions {
			t.Fatal("wrong goals instructions")
		}
		want, _ := json.Marshal(turnproto.GoalsSchema())
		got, _ := json.Marshal(r.Schema)
		if !bytes.Equal(want, got) {
			t.Fatal("wrong goals schema")
		}
		var c ProtocolGoalsContext
		if err := json.Unmarshal(r.Context, &c); err != nil {
			t.Fatal(err)
		}
		a := fn(c)
		a.ContextID = c.ContextID
		return goalWire(t, a), TransportUsage{}, nil
	})
}
func goalRun(t *testing.T, h *harness, id, text string, tr Transport) ProtocolTurnResponse {
	t.Helper()
	req := executorRequest(h, id, text)
	req.Context.Turn.Mode = "goals"
	out, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: tr})
	if err != nil {
		t.Fatal(err)
	}
	if out.Log.Status != StatusDone {
		row, _ := h.svc.local.db.GetTurn(context.Background(), out.TurnID)
		t.Fatalf("status %s: %s", out.Log.Status, row.Failure)
	}
	return out
}
func goalProposal(out ProtocolTurnResponse) *ProtocolGoalsProposal {
	for _, b := range out.Log.Blocks {
		if b.Type == "goals_proposal" {
			return b.Data.(*ProtocolGoalsProposal)
		}
	}
	return nil
}
func goalReply(out ProtocolTurnResponse) string {
	lines := []string{}
	for _, b := range out.Log.Blocks {
		if b.Type == "text" {
			lines = append(lines, b.Text)
		}
	}
	return strings.Join(lines, " ")
}

func TestGoalsConversation(t *testing.T) {
	h := newConsumerHarness(t)
	steps := []struct {
		user    string
		facts   *goals.Facts
		missing string
	}{
		{"Set my goals", nil, "aim"}, {"Lose", &goals.Facts{Aim: gp("lose")}, "sex"}, {"Male", &goals.Facts{Sex: gp("male")}, "age_years"}, {"40", &goals.Facts{AgeYears: gp(40)}, "height_cm"}, {"180 cm", &goals.Facts{HeightCM: gp(180.0)}, "weight_kg"}, {"80 kg", &goals.Facts{WeightKG: gp(80.0)}, "activity"}, {"Moderate", &goals.Facts{Activity: gp("moderate")}, "pace"}, {"Normal", &goals.Facts{Pace: gp("normal")}, "diet"}, {"No preference", &goals.Facts{Diet: gp("")}, ""},
	}
	for i, step := range steps {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				if i > 0 && c.FirstMissing != steps[i-1].missing {
					t.Fatalf("missing %s", c.FirstMissing)
				}
				ops := []turnproto.GoalsOperation{}
				if step.facts != nil {
					ops = append(ops, goalOp("goal_facts", turnproto.GoalsPayload{Facts: step.facts}))
				}
				if step.missing != "" {
					ops = append(ops, goalAsk(step.missing))
				}
				return turnproto.GoalsAnswer{Operations: ops}
			})
			out := goalRun(t, h, fmt.Sprintf("interview-%d", i), step.user, tr)
			t.Logf("User: %s | reply: %s", step.user, goalReply(out))
		})
	}
	calls := 0
	propose := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
		calls++
		if !c.Basis.Complete || c.Basis.BMRKcal != 1730 || c.Basis.TDEEKcal != 2681.5 || c.FirstMissing != "" || c.Template == nil {
			t.Fatalf("%+v", c)
		}
		if len(c.History) != 9 {
			t.Fatal(c.History)
		}
		d := c.Template
		if *d.Targets[0].Value.Abs != 2280 || *d.Targets[1].Value.PerKg != 1.6 || *d.Targets[2].Value.Per1000Kcal != 14 {
			t.Fatal(d)
		}
		raw, _ := json.Marshal(d)
		return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: raw, BaseRevision: c.BaseRevision})}, Reply: "I used the starting template unchanged."}
	})
	out := goalRun(t, h, "proposal", "Please propose", propose)
	p := goalProposal(out)
	if p == nil {
		t.Fatal(out.Log)
	}
	t.Logf("User: Please propose | reply: %s | block: %s", goalReply(out), out.LogJSON)
	replay := goalRun(t, h, "proposal", "Please propose", propose)
	if calls != 1 || !bytes.Equal(out.LogJSON, replay.LogJSON) {
		t.Fatal("replay changed")
	}
	accepted := goalRun(t, h, "accept", "Yes", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
		return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
	}))
	if goalReply(accepted) != "Goals saved." {
		t.Fatal(accepted.Log)
	}
	t.Logf("User: Yes | reply: %s", goalReply(accepted))
	stored, _ := h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
	other := newConsumerHarness(t)
	c7PutGoals(t, other, string(p.Document), nil, 200)
	put, _ := other.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
	if stored != put || stored != string(p.Document) {
		t.Fatalf("saved bytes differ %s != %s", stored, put)
	}
	for _, key := range []string{goalDraftKey, goalProposalKey} {
		raw, _ := h.svc.local.db.LocalMeta(context.Background(), key)
		if raw != "" {
			t.Fatal(key, raw)
		}
	}
	if len(h.svc.journal.Ops()) != 0 || len(h.svc.feed.items) != 0 {
		t.Fatal("goals leaked to food")
	}
	polled, err := PollProtocolTurn(context.Background(), h.svc, out.TurnID)
	if err != nil || len(polled.Entry.Blocks) != 2 {
		t.Fatal(polled, err)
	}
	h.restart()
	h.svc.Stop()
	polled, err = PollProtocolTurn(context.Background(), h.svc, out.TurnID)
	if err != nil || !bytes.Equal(polled.LogJSON, out.LogJSON) {
		t.Fatal("restart replay", err)
	}
}

func TestGoalsLanguageAndUnorderedFacts(t *testing.T) {
	for _, message := range []string{"I am 40, 180 cm and 80 kg", "Ich bin 40, 180 cm und 80 kg", "blorp zqx"} {
		t.Run(message, func(t *testing.T) {
			h := newConsumerHarness(t)
			f := goalTestFacts()
			f.Aim = nil
			f.Sex = nil
			f.Diet = nil
			f.Pace = nil
			out := goalRun(t, h, "facts", message, goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &f}), goalAsk("aim")}}
			}))
			if goalReply(out) != "Please supply aim?" {
				t.Fatal(out.Log)
			}
			raw, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
			var d ProtocolGoalDraft
			_ = json.Unmarshal([]byte(raw), &d)
			if *d.Facts.WeightKG != 80 || *d.Facts.AgeYears != 40 {
				t.Fatal(d)
			}
		})
	}
}

func TestGoalsGuards(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		facts   goals.Facts
		doc     string
		message string
		pasted  bool
		want    string
	}{
		{"bmr", goalTestFacts(), `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":1600}}]}`, "", false, "below 2012"},
		{"deficit", goalTestFacts(), `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"floor","value":{"abs":2000}}]}`, "", false, "below 2012"},
		{"range", goalTestFacts(), `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"range","value":{"abs":1500},"tolerance":0.1}]}`, "", false, "below 2213"},
		{"weekly deficit", goalTestFacts(), `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":14000},"period":"week"}]}`, "", false, "below 2012"},
		{"safe", goalTestFacts(), `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2280}}]}`, "", false, ""},
		{"incomplete", goals.Facts{}, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`, "please", false, "complete the goal facts"},
		{"numeral", goals.Facts{}, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`, "2000", false, ""},
		{"wrong numeral", goals.Facts{}, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`, "12000", false, "complete the goal facts"},
		{"pasted", goals.Facts{}, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`, "", true, ""},
		{"relative paste", goals.Facts{}, `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":2000},"targets":[{"metric":"kcal","kind":"cap","value":{"of_energy":1}}]}`, "", true, ""},
		{"relative supplied", goals.Facts{}, `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":2000},"targets":[{"metric":"kcal","kind":"cap","value":{"of_energy":1}}]}`, "2000", false, ""},
		{"1200 floor", goals.Facts{}, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":1199.9}}]}`, "1199.9", false, "below 1200"},
		{"no energy", goals.Facts{}, `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":120}}]}`, "", false, ""},
		{"minor", goals.Facts{AgeYears: gp(17)}, `{"schema":"fuel.goals/1"}`, "", true, "age 18"},
		{"minor document", goals.Facts{}, `{"schema":"fuel.goals/1","profile":{"birth_year":2010}}`, "", true, "age 18"},
		{"baseline deficit", goalTestFacts(), `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":1800}}`, "", true, "below 2012"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := goals.Decode([]byte(tc.doc))
			if err != nil {
				t.Fatal(err)
			}
			got := protocolGoalsRefusal(d, tc.facts, tc.message, tc.pasted, now)
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("%q", got)
			}
			h := newConsumerHarness(t)
			draft, _ := json.Marshal(ProtocolGoalDraft{Facts: tc.facts, UpdatedAt: h.clk.Now()})
			if err := h.svc.local.db.SetLocalMeta(context.Background(), goalDraftKey, string(draft)); err != nil {
				t.Fatal(err)
			}
			message := tc.message
			if message == "" {
				message = "arbitrary text"
			}
			if tc.pasted {
				message = tc.doc
			}
			out := goalRun(t, h, "guard", message, goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(tc.doc), BaseRevision: c.BaseRevision})}}
			}))
			if tc.want == "" {
				if goalProposal(out) == nil {
					t.Fatal(out.Log)
				}
			} else if goalProposal(out) != nil || !strings.Contains(goalReply(out), tc.want) {
				t.Fatal(out.Log)
			}
		})
	}
}

func TestGoalsFoodPrefixFrozen(t *testing.T) {
	for _, tc := range []struct{ text, sha string }{{ProtocolInstructions, "49b96e78b1f49df6170fd1fe75af25177d364387a74ac29005b68561c107b181"}, {ProtocolOptimizedInstructions, "cb5dd1099cf53a5369d9deb3574d47823687973e36d7c2bb51d404a94d795729"}} {
		if fmt.Sprintf("%x", sha256.Sum256([]byte(tc.text))) != tc.sha {
			t.Fatal("food prefix instructions changed")
		}
	}
	// Existing schema goldens also cover the provider's food schema bytes.
	schema, _ := turnproto.Schema(turnproto.Minimum, []string{"x_nuts_g"})
	raw, _ := json.MarshalIndent(schema, "", "  ")
	gold, err := os.ReadFile("turnproto/testdata/minimum.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	_ = json.Unmarshal(raw, &a)
	_ = json.Unmarshal(gold, &b)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("food schema changed")
	}
}

func TestGoalsModeAdmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		consumer   bool
		mode, text string
		want       int
	}{{"consumer", true, "goals", "hello", 200}, {"legacy", false, "goals", "hello", 400}, {"unknown", true, "other", "hello", 400}, {"long goals", true, "goals", strings.Repeat("ä", 16000), 200}, {"too long", true, "goals", strings.Repeat("ä", 16001), 413}, {"long food", true, "", strings.Repeat("x", 2001), 413}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Consumer = tc.consumer })
			body, _ := json.Marshal(map[string]string{"client_id": "mode-test-00001", "mode": tc.mode, "text": tc.text})
			r := httptest.NewRequest("POST", "/fuel/log", bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			in, err := h.svc.readLogInput(w, r)
			if tc.want == 200 {
				if err != nil || in.Intent != "goals" {
					t.Fatal(in, err)
				}
			} else if err == nil {
				t.Fatal("accepted bad mode/input")
			}
		})
	}
}

func TestGoalsPasteAndIsolation(t *testing.T) {
	for _, raw := range []string{`{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":120}}]}`, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]}`} {
		t.Run(raw, func(t *testing.T) {
			a, b := newConsumerHarness(t), newConsumerHarness(t)
			tr := protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				t.Fatal("pasted document called model")
				return nil, TransportUsage{}, nil
			})
			out := goalRun(t, a, "paste", raw, tr)
			p := goalProposal(out)
			if p == nil || len(p.Summary) != 1 {
				t.Fatal(out.Log)
			}
			foreign := goalRun(t, b, "foreign", "yes", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
			}))
			if !strings.Contains(goalReply(foreign), "expired") {
				t.Fatal(foreign.Log)
			}
			if _, err := PollProtocolTurn(context.Background(), b.svc, out.TurnID); err == nil {
				t.Fatal("foreign turn visible")
			}
			stored, _ := a.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
			if stored != "" {
				t.Fatal("proposal saved automatically")
			}
		})
	}
}

func TestGoalsExpiryAndDraftLifetime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		age     time.Duration
		expired bool
	}{{"before", 24*time.Hour - time.Nanosecond, false}, {"at", 24 * time.Hour, true}, {"after", 25 * time.Hour, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			out := goalRun(t, h, "paste", `{"schema":"fuel.goals/1"}`, goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { t.Fatal("model"); return turnproto.GoalsAnswer{} }))
			p := goalProposal(out)
			h.clk.Add(tc.age)
			accepted := goalRun(t, h, "accept", "yes", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
			}))
			if strings.Contains(goalReply(accepted), "expired") != tc.expired {
				t.Fatal(accepted.Log)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		age     time.Duration
		expired bool
	}{{"before", 30*24*time.Hour - time.Nanosecond, false}, {"at", 30 * 24 * time.Hour, true}} {
		t.Run("draft "+tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			f := goals.Facts{Aim: gp("lose")}
			goalRun(t, h, "facts", "lose", goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &f}), goalAsk("sex")}}
			}))
			h.clk.Add(tc.age)
			goalRun(t, h, "next", "continue", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				if (c.Draft.Facts.Aim == nil) != tc.expired {
					t.Fatal(c.Draft)
				}
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk(c.FirstMissing)}}
			}))
		})
	}
}

func TestGoalsRevisionConflict(t *testing.T) {
	h := newConsumerHarness(t)
	out := goalRun(t, h, "paste", `{"schema":"fuel.goals/1"}`, goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { t.Fatal("model"); return turnproto.GoalsAnswer{} }))
	p := goalProposal(out)
	c7PutGoals(t, h, `{"schema":"fuel.goals/1","notes":"changed"}`, nil, 200)
	req := executorRequest(h, "accept", "yes")
	req.Context.Turn.Mode = "goals"
	_, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
		return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: p.ID})}}
	})})
	if err == nil || !strings.Contains(err.Error(), "revision") {
		t.Fatal(err)
	}
}

func TestGoalsModeOperationGates(t *testing.T) {
	for _, mode := range []string{"goals", "food"} {
		t.Run(mode, func(t *testing.T) {
			h := newConsumerHarness(t)
			calls := 0
			req := executorRequest(h, "gates", "nonsense")
			var tr Transport
			if mode == "goals" {
				req.Context.Turn.Mode = "goals"
				tr = protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					var c ProtocolGoalsContext
					_ = json.Unmarshal(r.Context, &c)
					raw, _ := json.Marshal(map[string]any{"context_id": c.ContextID, "clinical_topic": false, "reply": "", "operations": []any{map[string]any{"op_id": "food", "kind": "add", "payload": map[string]any{}}}})
					return raw, TransportUsage{}, nil
				})
			} else {
				tr = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "goals", Kind: turnproto.ProposeGoalsKind, Payload: turnproto.ProposeGoals{Document: json.RawMessage(`{"schema":"fuel.goals/1"}`)}}}
				}, &calls)
			}
			out, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: tr})
			if err != nil || out.State != sqlstore.TurnFailed || calls != 2 {
				t.Fatalf("%+v %v calls=%d", out, err, calls)
			}
			if len(h.svc.journal.Ops()) != 0 {
				t.Fatal("food written")
			}
		})
	}
}

func TestGoalsOperationRules(t *testing.T) {
	f := goalTestFacts()
	partial := goals.Facts{Aim: gp("lose")}
	for _, tc := range []struct {
		name     string
		ops      []turnproto.GoalsOperation
		clinical bool
		valid    bool
		reply    string
	}{
		{"wrong question", []turnproto.GoalsOperation{goalAsk("weight_kg")}, false, false, ""},
		{"two questions", []turnproto.GoalsOperation{goalAsk("aim"), goalAsk("sex")}, false, false, ""},
		{"facts after ask", []turnproto.GoalsOperation{goalAsk("aim"), goalOp("goal_facts", turnproto.GoalsPayload{Facts: &partial})}, false, false, ""},
		{"missing ask", []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &partial})}, false, false, ""},
		{"complete facts", []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &f})}, false, true, "basis is ready"},
		{"minor", []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{AgeYears: gp(17)}})}, false, true, "age 18"},
		{"clinical", []turnproto.GoalsOperation{}, true, true, "contact a clinician"},
		{"bad bounds", []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{WeightKG: gp(400.0)}}), goalAsk("aim")}, false, false, ""},
		{"decline sex", []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Sex: gp("")}}), goalAsk("aim")}, false, true, "aim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			req := executorRequest(h, "rule", "arbitrary text")
			req.Context.Turn.Mode = "goals"
			calls := 0
			tr := goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer {
				calls++
				return turnproto.GoalsAnswer{Operations: tc.ops, ClinicalTopic: tc.clinical}
			})
			out, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: tr})
			if err != nil {
				t.Fatal(err)
			}
			if (out.State == sqlstore.TurnCommitted) != tc.valid || tc.valid && !strings.Contains(goalReply(out), tc.reply) {
				t.Fatalf("%+v", out.Log)
			}
			if !tc.valid && calls != 2 {
				t.Fatal("missing repair")
			}
			if tc.name == "minor" || tc.clinical {
				raw, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
				if raw != "" || goalProposal(out) != nil {
					t.Fatal("unsafe draft/proposal")
				}
			}
		})
	}
}

func TestGoalsRepairPrefixAndDebug(t *testing.T) {
	for _, debugAll := range []bool{false, true} {
		t.Run(fmt.Sprint(debugAll), func(t *testing.T) {
			dir := t.TempDir()
			h := newConsumerHarness(t, func(o *Options) { o.ProtocolDebugDir = dir; o.ProtocolDebugAll = debugAll })
			calls := 0
			var prefix []byte
			var original map[string]any
			tr := protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				b, _ := json.Marshal(struct {
					Instructions string
					Schema       map[string]any
				}{r.Instructions, r.Schema})
				if calls == 1 {
					prefix = b
					_ = json.Unmarshal(r.Context, &original)
				} else if !bytes.Equal(prefix, b) {
					t.Fatal("repair changed prefix")
				}
				var c ProtocolGoalsContext
				_ = json.Unmarshal(r.Context, &c)
				if calls == 2 {
					var repaired map[string]any
					_ = json.Unmarshal(r.Context, &repaired)
					if repaired["repair"] == nil {
						t.Fatal("no repair issues")
					}
					delete(repaired, "repair")
					if !reflect.DeepEqual(original, repaired) {
						t.Fatal("changed repair context")
					}
				}
				ask := goalAsk("weight_kg")
				if calls == 2 {
					ask = goalAsk("aim")
				}
				return goalWire(t, turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{ask}}), TransportUsage{}, nil
			})
			out := goalRun(t, h, "repair", "hello", tr)
			if calls != 2 {
				t.Fatal(calls)
			}
			stored, _ := h.svc.local.db.GetTurn(context.Background(), out.TurnID)
			var r ProtocolReceipt
			_ = json.Unmarshal(stored.Receipt.Outcome, &r)
			if r.Execution.Attempts != 2 || r.Execution.Profile != turnproto.GoalsProfile {
				t.Fatal(r.Execution)
			}
			files, _ := os.ReadDir(dir)
			want := 0
			if debugAll {
				want = 2
			}
			if len(files) != want {
				t.Fatalf("debug files %d", len(files))
			}
		})
	}
}

func TestGoalsHTTPReplayQuotaAndLimit(t *testing.T) {
	h := newConsumerHarness(t)
	calls, charges := 0, 0
	h.svc.o.ProtocolProvider = "fake"
	h.svc.o.ProtocolModel = "goals"
	h.svc.o.AdmitLog = func(context.Context, bool) error { charges++; return nil }
	h.svc.o.ProtocolTransport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
		calls++
		return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk("aim")}}
	})
	for _, tc := range []struct {
		body                 string
		status, model, quota int
	}{
		{`{"client_id":"goals-http-0001","mode":"goals","text":"hello"}`, 200, 1, 1},
		{`{"client_id":"goals-http-0001","mode":"goals","text":"hello"}`, 200, 1, 1},
		{`{"client_id":"goals-http-0001","mode":"goals","text":"changed"}`, 409, 1, 1},
		{`{"client_id":"goals-http-0002","mode":"goals","text":""}`, 400, 1, 1},
	} {
		t.Run(tc.body, func(t *testing.T) {
			c7Request(t, h, "POST", "/fuel/log", tc.body, tc.status)
			if calls != tc.model || charges != tc.quota {
				t.Fatalf("calls %d charges %d", calls, charges)
			}
		})
	}
	if len(h.svc.feed.items) != 0 {
		t.Fatal("goals in feed")
	}
}

func TestGoalsGuardAndConcurrentRevision(t *testing.T) {
	for _, phase := range []string{"guard", "revision"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			blocked := false
			e, _ := protocolTurnExecutor(h.svc)
			original := e.Guard
			e.Guard = func(ctx context.Context, fn func() error) error {
				if blocked {
					return fmt.Errorf("revoked guard")
				}
				return original(ctx, fn)
			}
			e.Transport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				if phase == "guard" {
					blocked = true
				} else {
					c7PutGoals(t, h, `{"schema":"fuel.goals/1"}`, nil, 200)
				}
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Aim: gp("lose")}}), goalAsk("sex")}}
			})
			req := executorRequest(h, "guard", "lose")
			req.Context.Turn.Mode = "goals"
			_, err := e.Execute(context.Background(), req)
			if err == nil {
				t.Fatal("unguarded commit")
			}
			raw, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
			if raw != "" {
				t.Fatal("draft written after revocation/conflict")
			}
		})
	}
}

func TestGoalsDraftPutCleanupAndNoRefresh(t *testing.T) {
	for _, phase := range []string{"same fact", "put save"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			f := goals.Facts{Aim: gp("lose")}
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &f}), goalAsk("sex")}}
			})
			goalRun(t, h, "initial", "lose", tr)
			before, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
			h.clk.Add(time.Hour)
			if phase == "same fact" {
				goalRun(t, h, "same", "lose", tr)
				after, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
				if before != after {
					t.Fatal("unchanged fact extended lifetime")
				}
			} else {
				c7PutGoals(t, h, `{"schema":"fuel.goals/1"}`, nil, 200)
				goalRun(t, h, "after", "hello", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					if c.Draft.Facts.Aim != nil {
						t.Fatal("saved draft retained")
					}
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalAsk("aim")}}
				}))
				after, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
				if after != "" {
					t.Fatal(after)
				}
			}
		})
	}
}

func TestGoalsProfileSize(t *testing.T) {
	raw, _ := json.Marshal(turnproto.GoalsSchema())
	t.Logf("Goals schema: %d bytes; instructions: %d bytes", len(raw), len(ProtocolGoalsInstructions))
}

type goalsHTTPTransport func(*http.Request) (*http.Response, error)

func (f goalsHTTPTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGoalsHTTPWithFoodProtocolOff(t *testing.T) {
	for _, limited := range []bool{false, true} {
		t.Run(fmt.Sprint(limited), func(t *testing.T) {
			h := newConsumerHarness(t)
			calls := 0
			client := &http.Client{Transport: goalsHTTPTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				var body struct {
					Messages []struct {
						Role    string          `json:"role"`
						Content json.RawMessage `json:"content"`
					} `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				var system string
				_ = json.Unmarshal(body.Messages[0].Content, &system)
				if !strings.HasPrefix(system, ProtocolGoalsInstructions+"\nOutput format:\n") {
					t.Fatal("wrong profile prefix")
				}
				var parts []struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(body.Messages[1].Content, &parts)
				var c ProtocolGoalsContext
				_ = json.Unmarshal([]byte(parts[0].Text), &c)
				answer := goalWire(t, turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{goalAsk("aim")}})
				raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(answer)}, "finish_reason": "stop"}}})
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})}
			h.svc.o.Model = &OpenAI{Key: "test", Model: "configured", Client: client}
			if limited {
				h.svc.o.Model = slotModel{Model: h.svc.o.Model, slots: make(chan struct{}, 1)}
			}
			c7Request(t, h, "POST", "/fuel/log", `{"client_id":"goals-disabled-001","mode":"goals","text":"hello"}`, 200)
			if calls != 1 || h.svc.o.TurnProtocolEnabled {
				t.Fatal("food protocol flag changed")
			}
		})
	}
}

func TestGoalsReceiptRecovery(t *testing.T) {
	for _, phase := range []string{"before commit", "after commit", "before projection"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			e, _ := protocolTurnExecutor(h.svc)
			e.Transport = goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &goals.Facts{Aim: gp("lose")}}), goalAsk("sex")}}
			})
			if phase != "before projection" {
				e.Store = executorCommitFault{ProtocolTurnStore: e.Store, after: phase == "after commit"}
			}
			req := executorRequest(h, "recover", "lose")
			req.Context.Turn.Mode = "goals"
			result, err := e.Execute(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
			if raw != "" {
				t.Fatal("metadata written before receipt projection")
			}
			out, err := PollProtocolTurn(context.Background(), h.svc, result.TurnID)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ = h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
			if phase == "before commit" {
				if out.State != sqlstore.TurnFailed || raw != "" {
					t.Fatal(out, raw)
				}
			} else {
				if out.State != sqlstore.TurnCommitted || raw == "" {
					t.Fatal(out, raw)
				}
			}
			again, err := PollProtocolTurn(context.Background(), h.svc, result.TurnID)
			if err != nil || !bytes.Equal(out.LogJSON, again.LogJSON) {
				t.Fatal("recovery replay", err)
			}
			if len(h.svc.feed.items) != 0 || len(h.svc.journal.Ops()) != 0 {
				t.Fatal("recovery wrote food")
			}
		})
	}
}

func TestGoalsProposalValidation(t *testing.T) {
	for _, tc := range []struct{ name, doc string }{
		{"bad absolute", `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":9000}}]}`},
		{"ambiguous value", `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":100,"per_kg":1.6}}]}`},
		{"unknown metric", `{"schema":"fuel.goals/1","targets":[{"metric":"x_unknown","kind":"floor","value":{"abs":1}}]}`},
		{"retained meaning", `{"schema":"fuel.goals/1","metrics":[{"id":"x_test","label":"Test","unit":"mg","describe":"Grams of test."}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","metrics":[{"id":"x_test","label":"Test","unit":"g","describe":"Grams of test."}]}`, nil, 200)
			calls := 0
			req := executorRequest(h, "validation", "proposal")
			req.Context.Turn.Mode = "goals"
			out, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				calls++
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{BaseRevision: c.BaseRevision, Document: json.RawMessage(tc.doc)})}}
			})})
			if err != nil || out.State != sqlstore.TurnFailed || calls != 2 || goalProposal(out) != nil {
				t.Fatal(out, err, calls)
			}
		})
	}
}

func TestGoalsRefusalLanguageInvariant(t *testing.T) {
	for _, text := range []string{"A low energy cap", "Eine niedrige Energiegrenze", "quux blorp"} {
		t.Run(text, func(t *testing.T) {
			h := newConsumerHarness(t)
			raw, _ := json.Marshal(ProtocolGoalDraft{Facts: goalTestFacts(), UpdatedAt: h.clk.Now()})
			if err := h.svc.local.db.SetLocalMeta(context.Background(), goalDraftKey, string(raw)); err != nil {
				t.Fatal(err)
			}
			out := goalRun(t, h, "language", text, goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":1000}}]}`)})}}
			}))
			if goalReply(out) != "I cannot propose an energy cap or range top below 2012 kcal per day." || goalProposal(out) != nil {
				t.Fatal(out.Log)
			}
		})
	}
}
