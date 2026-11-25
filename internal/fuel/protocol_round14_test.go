package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolRound14RelogEvidence(t *testing.T) {
	for _, tc := range []struct {
		message, name, span string
		scale               float64
		accept              bool
	}{
		{"and I had a second cappuccino", "Cappuccino", "second cappuccino", 1, true},
		{"I had another two eggs", "Scrambled eggs", "another two eggs", .5, true},
		{"one more cappuccino", "Cappuccino", "one more", 1, true},
		{"cappuccino again", "Cappuccino", "again", 1, true},
		{"noch ein Cappuccino", "Cappuccino", "noch ein", 1, true},
		{"nochmal Cappuccino", "Cappuccino", "nochmal", 1, true},
		{"der zweite Cappuccino", "Cappuccino", "zweite", 1, true},
		{"ich hatte noch zwei Eier", "Eier", "noch zwei", .5, true},
		{"Cappuccino", "Cappuccino", "Cappuccino", 1, false},
		{"not another cappuccino", "Cappuccino", "another cappuccino", 1, false},
		{"keinen zweiten Cappuccino", "Cappuccino", "zweiten Cappuccino", 1, false},
		{"nochmal Tee", "Cappuccino", "nochmal", 1, false},
	} {
		t.Run(tc.message, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			food := executorFood(tc.name)
			food.PortionG = protocolFloat(200)
			for i, f := range []turnproto.Food{executorFood("Unrelated toast"), food} {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, f, "seed")} }, &calls)
				executorRun(t, e, executorRequest(h, fmt.Sprint("seed", i), "seed"))
				h.clk.Add(time.Second)
			}
			r := &ProtocolServiceReader{Service: h.svc}
			before, _ := r.ProtocolDay(context.Background(), h.svc.today())
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				var source ProtocolItem
				for _, day := range c.Days.Items {
					for _, it := range day.Items {
						if it.Name == tc.name {
							source = it
						}
					}
				}
				return []turnproto.Operation{{OpID: "relog", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: source.ItemID, Version: source.Version}, Scale: tc.scale, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "additional_serving", CandidateIDs: []string{source.ItemID}, UserSpan: &tc.span}}}}
			}, &calls)
			req := executorRequest(h, "repeat", tc.message)
			out, err := e.Execute(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if (out.Receipt != nil) != tc.accept {
				t.Fatalf("result: %+v", out)
			}
			after, _ := r.ProtocolDay(context.Background(), h.svc.today())
			for _, old := range before.Items {
				for _, it := range after.Items {
					if it.ItemID == old.ItemID && protocolHash(it) != protocolHash(old) {
						t.Fatal("old item changed")
					}
				}
			}
			want := before.Totals["kcal"]
			if tc.accept {
				want += food.Kcal * tc.scale
			}
			if after.Totals["kcal"] != want {
				t.Fatalf("kcal %v want %v", after.Totals, want)
			}
			if tc.accept {
				var added *ProtocolItem
				for i := range after.Items {
					if after.Items[i].EntryID == out.TurnID {
						added = &after.Items[i]
					}
				}
				if added == nil || *added.Effective.PortionG != 200*tc.scale {
					t.Fatalf("wrong serving %+v", added)
				}
			}
			count := calls
			replay, err := e.Execute(context.Background(), req)
			if err != nil || !replay.Replay || calls != count || !bytes.Equal(replay.ReceiptJSON, out.ReceiptJSON) {
				t.Fatal("replay", replay, err)
			}
		})
	}
}

func TestProtocolRound14PlainLog(t *testing.T) {
	for _, tc := range []struct {
		text  string
		plain bool
	}{
		{"", true}, {"250 g skyr and 30 g walnuts", true}, {"a cappuccino", true},
		{"and I had a second cappuccino", false}, {"I had another two eggs", false}, {"nochmal Cappuccino", false},
		{"actually the walnuts were only 15 g", false}, {"4x eggs and a little bit of butter and salt", false},
		{"I measured 380g for one half of the chicken can you adjust. But incl bones etc", false},
		{"I ended up eating 265g of chicken (pure meat and skin)", false}, {"ate it", false},
		{"plan is to eat almonds", false}, {"how am I doing on protein today?", false},
		{"remove eggs", false}, {"move all alcohol to yesterday", false}, {"only half", false},
		{"yesterday rice", false}, {"the usual skyr", false}, {"rice again", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			f, req := protocolFixture()
			req.Message.Text = tc.text
			c := protocolBuildTest(t, f, req)
			if got := protocolPlainLog(req, c.Context); got != tc.plain {
				t.Fatalf("plain %v want %v", got, tc.plain)
			}
			if !tc.plain {
				raw, err := protocolProviderContext(req, c.Context)
				if err != nil || !bytes.Equal(raw, c.JSON) {
					t.Fatal("reference context was trimmed", err)
				}
			}
		})
	}
}

func TestProtocolRound14PhotoContextSize(t *testing.T) {
	for _, goals := range []bool{false, true} {
		t.Run(fmt.Sprint(goals), func(t *testing.T) {
			f, req := protocolFixture()
			req.Message.Text = ""
			req.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "current", Bytes: testJPEG(8, 8)}}
			if !goals {
				f.goals = ProtocolGoalsData{}
			} else {
				f.goals.Raw = []byte(protocolMetricGoals)
				for _, date := range []string{"2026-11-23", "2026-11-24", "2026-11-25"} {
					f.goals.Inputs.Items = append(f.goals.Inputs.Items, ProtocolGoalInput{Date: date})
				}
			}
			for i := 0; i < 25; i++ {
				it := protocolTestItem(fmt.Sprint(i), "Yesterday food", "2026-11-24", req.Turn.EffectiveAt.Add(-24*time.Hour))
				day := f.days[it.RecordDate]
				day.Date, day.Complete = it.RecordDate, true
				day.Items = append(day.Items, it)
				f.days[it.RecordDate] = day
				f.recent.Items = append(f.recent.Items, ProtocolRecent{Key: it.ItemID, Version: "v", SourceItemID: it.ItemID, Item: it})
			}
			f.plans.Items = []ProtocolPlan{{ID: "plan", Version: "v", Consumable: true, Items: []turnproto.Food{executorFood("Dinner")}}}
			built := protocolBuildTest(t, f, req)
			raw, err := protocolProviderContext(req, built.Context)
			if err != nil || len(raw) >= 6*1024 {
				t.Fatalf("context bytes %d: %v", len(raw), err)
			}
			var got ProtocolContext
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if len(got.Days.Items) != 1 || len(got.Recent.Items)+len(got.Plans.Items) != 0 || got.Recent.Complete || got.Days.Complete {
				t.Fatal("omission semantics", string(raw))
			}
			if len(built.Context.Days.Items) != 2 || len(built.Context.Recent.Items) == 0 {
				t.Fatal("validation context changed")
			}
			t.Logf("first photo context: %d bytes (full %d)", len(raw), len(built.JSON))
		})
	}
}

type protocolRound14HTTP func(*http.Request) (*http.Response, error)

func (f protocolRound14HTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProtocolRound14StableProviderPrefix(t *testing.T) {
	for _, ids := range [][]string{nil, {"x_nuts_g"}} {
		t.Run(fmt.Sprint(ids), func(t *testing.T) {
			var bodies [][]byte
			transport := &ProtocolOptimizedTransport{Transport: &OpenAITransport{Key: "fake", Model: "test", Client: &http.Client{Transport: protocolRound14HTTP(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if r.GetBody != nil {
					t.Fatal("provider body can be replayed")
				}
				bodies = append(bodies, raw)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"{}"}}]}`)), Header: http.Header{}}, nil
			})}}}
			f, req := protocolFixture()
			for i := 0; i < 2; i++ {
				req.Turn.ContextID = fmt.Sprint("ctx", i)
				req.Message.Text = fmt.Sprint("food", i)
				req.Turn.ReceivedAt = req.Turn.ReceivedAt.Add(time.Minute)
				built := protocolBuildTest(t, f, req)
				r, err := protocolProviderRequest(req, built, ids, []string{"low", "medium"}[i])
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := transport.Call(context.Background(), r); err != nil {
					t.Fatal(err)
				}
			}
			// The first user text holds the volatile turn block after its context schema.
			marker := []byte(`\"turn\":`)
			a, b := bytes.Index(bodies[0], marker), bytes.Index(bodies[1], marker)
			if a < 0 || b != a || !bytes.Equal(bodies[0][:a], bodies[1][:b]) || bytes.Equal(bodies[0], bodies[1]) {
				t.Fatal("unstable prefix")
			}
			if !bytes.Contains(bodies[0][:a], []byte(`"response_format"`)) || !bytes.Contains(bodies[0][:a], []byte(`"role":"system"`)) {
				t.Fatal("stable parts follow volatile data")
			}
			t.Logf("identical provider prefix: %d bytes", a)
		})
	}
}

func TestProtocolRound14ExecutionMetrics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		fail    string
	}{
		{"off", false, ""}, {"success", true, ""}, {"invalid", true, "json"}, {"transport", true, "transport"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			transport := protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				usage := TransportUsage{InputTokens: 1234, CachedTokens: 1000, OutputTokens: 80, ThinkingTokens: 21}
				if tc.fail == "transport" {
					return nil, usage, fmt.Errorf("provider unavailable")
				}
				if tc.fail == "json" {
					return json.RawMessage(`{`), usage, nil
				}
				var c ProtocolContext
				if err := json.Unmarshal(r.Context, &c); err != nil {
					t.Fatal(err)
				}
				if len(r.Instructions) > 12*1024 {
					t.Fatalf("instructions: %d bytes", len(r.Instructions))
				}
				answer := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: c.Turn.ContextID, Operations: []turnproto.Operation{executorAdd(c, executorFood("Rice"), "a")}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
				raw, _ := json.Marshal(answer)
				if tc.enabled {
					var compact map[string]any
					if err := json.Unmarshal(raw, &compact); err != nil {
						t.Fatal(err)
					}
					delete(compact, "schema")
					compact["reply"] = nil
					raw, _ = json.Marshal(compact)
				}
				return raw, usage, nil
			})
			e.Transport = transport
			if tc.enabled {
				e.Transport = &ProtocolOptimizedTransport{Transport: transport}
			}
			req := executorRequest(h, "metrics", "rice")
			out, err := e.Execute(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			var metric *ProtocolExecution
			if tc.fail == "" {
				if out.Receipt == nil {
					t.Fatalf("no receipt: %+v", out.Failure)
				}
				metric = out.Receipt.Execution
			} else {
				if out.Failure == nil {
					t.Fatal("missing failure")
				}
				metric = out.Failure.Execution
			}
			if tc.enabled {
				if metric == nil || metric.InputTokens != 1234 || metric.CachedInputTokens != 1000 || metric.OutputTokens != 80 || metric.ReasoningTokens != 21 || metric.ProviderMS <= 0 || metric.CodeMS <= 0 {
					t.Fatalf("metrics %+v", metric)
				}
			} else if metric != nil {
				t.Fatal("default path changed")
			}
			replay, err := e.Execute(context.Background(), req)
			if err != nil || calls != 1 || !replay.Replay || !bytes.Equal(replay.ReceiptJSON, out.ReceiptJSON) || protocolHash(replay.Failure) != protocolHash(out.Failure) {
				t.Fatal("metrics replay", replay, err)
			}
		})
	}
}

func TestProtocolRound14PlanWording(t *testing.T) {
	for _, tc := range []struct {
		name          string
		menu, unknown bool
	}{{name: "meal"}, {name: "unknown", unknown: true}, {name: "menu", menu: true}} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = &ProtocolOptimizedTransport{Transport: executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				food := executorFood("Yam Wun Sen")
				food.Kcal, food.ProteinG, food.CarbsG, food.FatG, food.SatFatG, food.FiberG = 416, 13.1, 15.2, 36.9, 4.1, protocolFloat(5.6)
				if tc.unknown {
					food.FiberG = nil
				}
				purpose := "meal"
				if tc.menu {
					purpose = "comparison"
				}
				return []turnproto.Operation{livePlan(c, []turnproto.Food{food}, purpose)}
			}, &calls)}
			req := executorRequest(h, "plan", "plan is to eat salad, what do I get")
			if tc.menu {
				req.Context.Message.Text = "I am at this restaurant. What should I order for my goals?"
				raw := testJPEG(8, 8)
				id, err := h.svc.photos.save(raw)
				if err != nil {
					t.Fatal(err)
				}
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: raw}}
			}
			out := executorRun(t, e, req)
			rendered := replyRender(t, *out.Receipt, replySnapshot(t, h, *out.Receipt))
			text := liveText(rendered.Log.Blocks)
			if tc.menu {
				if !strings.Contains(text, "Consider Yam Wun Sen.") || strings.Contains(text, `"Yam Wun Sen"`) {
					t.Fatal(text)
				}
			} else {
				want := "That plan has 416 kcal, 13.1 g protein, 15.2 g carbs, 36.9 g fat (4.1 g saturated) and 5.6 g fibre."
				if tc.unknown {
					want = strings.ReplaceAll(want, "5.6 g fibre", "an unknown amount of fibre")
				}
				if !strings.Contains(text, want) || !strings.Contains(text, "Nothing logged.") {
					t.Fatal(text)
				}
				count := 0
				for _, b := range rendered.Log.Blocks {
					if b.Type == "text" {
						count++
					}
				}
				if count != 2 {
					t.Fatalf("%d prose blocks: %s", count, text)
				}
			}
		})
	}
}

func TestProtocolRound14Instructions(t *testing.T) {
	for _, rule := range []string{"short plain food names", "assumptions in assumption, never in the name", "exactly as printed on the menu", "photo edge is excluded unless the user names it", "Clearly visible background foods still count", "Reply is null for a plain log", "scale 0.5"} {
		t.Run(rule, func(t *testing.T) {
			if !strings.Contains(ProtocolOptimizedInstructions, rule) {
				t.Fatal("missing rule")
			}
		})
	}
}

func TestProtocolRound14PrefixTransport(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		accept     bool
	}{
		{"base", `{"response_format":{},"model":"test","messages":[]}`, true},
		{"effort", `{"response_format":{},"model":"test","messages":[],"reasoning_effort":"low"}`, true},
		{"future field", `{"response_format":{},"model":"test","messages":[],"future":true}`, false},
		{"missing field", `{"model":"test","messages":[]}`, false},
		{"malformed", `{`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			adapter := protocolPrefixTransport{base: protocolRound14HTTP(func(r *http.Request) (*http.Response, error) {
				called = true
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if r.GetBody != nil || int64(len(body)) != r.ContentLength {
					t.Fatal("replay or length changed")
				}
				var got, want any
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(tc.body), &want); err != nil {
					t.Fatal(err)
				}
				if protocolHash(got) != protocolHash(want) {
					t.Fatal("changed request")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			r, err := http.NewRequest(http.MethodPost, "https://example.invalid", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			response, err := adapter.RoundTrip(r)
			if response != nil {
				_ = response.Body.Close()
			}
			if (err == nil) != tc.accept || called != tc.accept {
				t.Fatalf("called=%v err=%v", called, err)
			}
		})
	}
}
