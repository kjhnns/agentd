package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolMinimumAccountSchemaGolden(t *testing.T) {
	for _, phase := range []string{"empty", "active", "retired"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			if phase != "empty" {
				saved := c7PutGoals(t, h, protocolMetricGoals, nil, 200)
				if phase == "retired" {
					c7PutGoals(t, h, `{"schema":"fuel.goals/1"}`, saved.Revision, 200)
				}
			}
			// Reuse the checked-in minimum golden. Only custom properties vary by account.
			raw, err := os.ReadFile("turnproto/testdata/minimum.schema.json")
			if err != nil {
				t.Fatal(err)
			}
			var golden map[string]any
			if err := json.Unmarshal(raw, &golden); err != nil {
				t.Fatal(err)
			}
			custom := golden["$defs"].(map[string]any)["custom"].(map[string]any)
			metric := custom["properties"].(map[string]any)["x_nuts_g"]
			custom["properties"] = map[string]any{}
			custom["required"] = []string{}
			if phase == "active" {
				custom["properties"] = map[string]any{"x_nuts": metric, "x_servings": metric}
				custom["required"] = []string{"x_nuts", "x_servings"}
			}
			want, _ := json.Marshal(golden)
			calls := 0
			answer := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if phase != "empty" && len(c.Goals.Metrics) != 2 {
					t.Fatal("registry definitions missing")
				}
				return []turnproto.Operation{{OpID: "ask", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
			}, &calls)
			transport := protocolTransportFunc(func(ctx context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
				got, err := json.Marshal(req.Schema)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("%s schema differs from minimum golden", phase)
				}
				if phase != "active" {
					unchanged, _ := turnproto.Schema(turnproto.Minimum, nil)
					baseline, _ := json.Marshal(unchanged)
					if !bytes.Equal(got, baseline) {
						t.Fatal("account without active metrics changed schema")
					}
				}
				return answer.Call(ctx, req)
			})
			result, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: executorRequest(h, "schema", "hello"), Transport: transport})
			if err != nil || calls != 1 || result.Log.Status != StatusDone {
				t.Fatalf("schema turn %+v %v", result, err)
			}
		})
	}
}

func TestProtocolRequestEffort(t *testing.T) {
	for _, tc := range []struct {
		name, effort string
		photo        bool
	}{{"text", "low", false}, {"photo", "medium", true}, {"default", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			calls := 0
			req := executorRequest(h, "effort", "what should I order?")
			req.Context.Turn.Mode = "question"
			if tc.photo {
				raw := testJPEG(8, 8)
				id, err := h.svc.photos.save(raw)
				if err != nil {
					t.Fatal(err)
				}
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: raw}}
			}
			answer := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "answer", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
			}, &calls)
			transport := protocolTransportFunc(func(ctx context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				if r.Effort != tc.effort {
					t.Fatalf("effort %q != %q", r.Effort, tc.effort)
				}
				return answer.Call(ctx, r)
			})
			result, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: transport, Effort: tc.effort})
			if err != nil || calls != 1 || result.Log.Status != StatusDone {
				t.Fatalf("result %+v %v", result, err)
			}
		})
	}
}
