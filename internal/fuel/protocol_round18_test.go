package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolRound18Revert(t *testing.T) {
	for _, kind := range []string{"add", "share", "portion_g", "volume_ml", "portion_g_delta", "volume_ml_delta", "count_delta", "revised", "remove", "move", "relog", "mixed", "later"} {
		t.Run(kind, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			food := executorFood("Rice")
			food.VolumeML = protocolFloat(100)
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, food, "a")} }, &calls)
			seed := executorRun(t, e, executorRequest(h, "seed", "seed"))
			before, _ := e.protocolRows(context.Background(), h.svc.today())
			result := seed
			if kind != "add" {
				h.clk.Add(time.Minute)
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					ref := executorTarget(t, c, "Rice")
					switch kind {
					case "remove":
						return []turnproto.Operation{{OpID: "r", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: ref}}}
					case "move":
						return []turnproto.Operation{{OpID: "m", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{ref}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
					case "relog":
						return []turnproto.Operation{{OpID: "r", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: ref.ItemID, Version: ref.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}}}}
					case "mixed":
						return []turnproto.Operation{executorFix(c, ref, "share", .5, nil), executorAdd(c, executorFood("Apple"), "a")}
					case "revised":
						f := food
						f.Kcal = 90
						return []turnproto.Operation{executorFix(c, ref, "revised", 0, &f)}
					case "later":
						return []turnproto.Operation{executorFix(c, ref, "share", .5, nil)}
					default:
						value := 150.0
						if kind == "share" {
							value = .5
						}
						if strings.HasSuffix(kind, "delta") {
							value = 25
						}
						if kind == "count_delta" {
							value = .5
						}
						return []turnproto.Operation{executorFix(c, ref, kind, value, nil)}
					}
				}, &calls)
				result = executorRun(t, e, executorRequest(h, "change", "change Rice"))
			}
			if kind == "later" {
				h.clk.Add(time.Minute)
				executorRun(t, e, executorRequest(h, "later", "another change"))
				if _, err := e.revert(context.Background(), result.TurnID, "undo"); err == nil {
					t.Fatal("later change allowed revert")
				}
				return
			}
			reverted, err := e.revert(context.Background(), result.TurnID, "undo")
			if err != nil {
				t.Fatal(err)
			}
			replay, err := e.revert(context.Background(), result.TurnID, "undo")
			if err != nil || !replay.Replay || !bytes.Equal(reverted.ReceiptJSON, replay.ReceiptJSON) {
				t.Fatal("replay", err)
			}
			if _, err := e.revert(context.Background(), result.TurnID, "undo-again"); err == nil {
				t.Fatal("second revert")
			}
			if _, err := e.revert(context.Background(), reverted.TurnID, "undo-undo"); err == nil {
				t.Fatal("revert reverted")
			}
			after, _ := e.protocolRows(context.Background(), h.svc.today())
			if kind == "add" {
				if len(after) != 0 {
					t.Fatal(after)
				}
			} else if protocolHash(before) != protocolHash(after) {
				t.Fatal("prior rows not restored")
			}
			if kind == "move" {
				rows, _ := e.protocolRows(context.Background(), dateAdd(h.svc.today(), -1))
				if len(rows) != 0 {
					t.Fatal("moved item remains")
				}
			}
			if _, err := e.protocolTurnResponse(context.Background(), reverted); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func round18Pending(t *testing.T, h *harness, e *ProtocolExecutor) ProtocolResult {
	t.Helper()
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		ops := []turnproto.Operation{}
		for i := 0; i < 5; i++ {
			ops = append(ops, executorAdd(c, executorFood(fmt.Sprintf("Food%d", i)), fmt.Sprint(i)))
		}
		return ops
	}, &calls)
	executorRun(t, e, executorRequest(h, "seed", "five foods"))
	h.clk.Add(time.Minute)
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		ops := []turnproto.Operation{}
		for i := 0; i < 5; i++ {
			ops = append(ops, turnproto.Operation{OpID: fmt.Sprint(i), Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: executorTarget(t, c, fmt.Sprintf("Food%d", i))}})
		}
		return ops
	}, &calls)
	out := executorRun(t, e, executorRequest(h, "question", "remove these"))
	if out.Receipt.Confirm == nil || len(out.Receipt.Changes) != 0 {
		t.Fatalf("no confirmation: %+v", out.Receipt)
	}
	return out
}
func TestProtocolRound18Confirm(t *testing.T) {
	for _, kind := range []string{"accept", "refuse", "expiry", "wrong", "stale", "restart", "model_accept", "model_reject", "mixed_accept", "foreign", "unrelated", "model_photo_accept", "model_photo_reject"} {
		t.Run(kind, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			pending := round18Pending(t, h, e)
			if _, err := e.protocolTurnResponse(context.Background(), pending); err != nil {
				t.Fatal(err)
			}
			id := pending.Receipt.Confirm.PendingID
			switch kind {
			case "expiry":
				h.clk.Add(30 * time.Minute)
			case "wrong":
				id = "wrong"
			case "unrelated":
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorAdd(c, executorFood("Unrelated"), "unrelated")}
				}, &calls)
				executorRun(t, e, executorRequest(h, "unrelated", "Unrelated"))
			case "stale":
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Food0"), "share", .5, nil)}
				}, &calls)
				executorRun(t, e, executorRequest(h, "stale", "change Food0"))
			case "restart":
				h.restart()
				e.Service = h.svc
				e.Store = h.svc.local.db
				e.Readers = (&ProtocolServiceReader{Service: h.svc, Plans: ProtocolPlanStore{Store: h.svc.local.db}}).Readers()
			case "foreign":
				other, otherE := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
				req := executorRequest(other, "foreign", "")
				req.Confirm = &ProtocolConfirm{PendingID: id, Accept: true}
				out := executorRun(t, otherE, req)
				if len(out.Receipt.Changes) != 0 {
					t.Fatal("foreign write")
				}
				return
			}
			req := executorRequest(h, "confirm", "")
			req.Confirm = &ProtocolConfirm{PendingID: id, Accept: kind != "refuse"}
			expected := kind == "accept" || kind == "restart" || kind == "model_accept" || kind == "unrelated"
			if strings.Contains(kind, "model_") || kind == "mixed_accept" {
				req.Confirm = nil
				req.Context.Message.Text = "yes"
				if strings.Contains(kind, "photo") {
					req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "p", Bytes: testJPEG(8, 8)}}
				}
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					k := turnproto.AcceptPendingKind
					if kind == "model_reject" || kind == "model_photo_reject" {
						k = turnproto.RejectPendingKind
					}
					ops := []turnproto.Operation{{OpID: "c", Kind: k, Payload: turnproto.Pending{PendingID: id}}}
					if kind == "mixed_accept" {
						ops = append(ops, executorAdd(c, executorFood("Attack"), "a"))
					}
					return ops
				}, &calls)
			} else {
				e.Transport = nil
			}
			out := executorRun(t, e, req)
			if (len(out.Receipt.Changes) > 0) != expected {
				t.Fatalf("unexpected changes %+v", out.Receipt)
			}
			if kind == "unrelated" {
				rows, err := e.protocolRows(context.Background(), h.svc.today())
				if err != nil {
					t.Fatal(err)
				}
				actual := protocolPendingTotals(rows)
				if !reflect.DeepEqual(actual, out.Receipt.Days[h.svc.today()].After) {
					t.Fatal("stale receipt totals")
				}
				if len(out.Receipt.Reply) != 0 && string(out.Receipt.Reply) != "null" {
					t.Fatal("stale optional reply")
				}
			}
			replay := executorRun(t, e, req)
			if !replay.Replay || !bytes.Equal(replay.ReceiptJSON, out.ReceiptJSON) {
				t.Fatal("confirm replay")
			}
			req.ClientID = "again"
			req.Confirm = &ProtocolConfirm{PendingID: id, Accept: true}
			req.Context.Message.Text = ""
			e.Transport = nil
			again := executorRun(t, e, req)
			if len(again.Receipt.Changes) != 0 && kind != "mixed_accept" && kind != "model_photo_accept" {
				t.Fatal("confirmation reused")
			}
			if expected {
				if _, err := e.revert(context.Background(), out.TurnID, "revert-accept"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestProtocolRound18Debug(t *testing.T) {
	for _, account := range []bool{false, true} {
		t.Run(fmt.Sprint(account), func(t *testing.T) {
			h, e := executorHarness(t)
			h.svc.o.ProtocolDebugDir = t.TempDir()
			if account {
				h.svc.o.AccountID = registryA
			}
			dir := h.svc.o.ProtocolDebugDir
			if account {
				dir = filepath.Join(h.svc.o.StateDir, "protocol-debug")
			}
			for i := 0; i < 202; i++ {
				if err := e.saveAnswer(context.Background(), fmt.Sprintf("%03d", i), []byte(`{}`)); err != nil {
					t.Fatal(err)
				}
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 200 {
				t.Fatal(len(files), err)
			}
			denied := false
			e.Guard = func(context.Context, func() error) error { denied = true; return fmt.Errorf("revoked") }
			if e.saveAnswer(context.Background(), "denied", []byte(`{}`)) == nil || !denied {
				t.Fatal("unguarded write")
			}
		})
	}
}
func TestProtocolRound18HTTPConfirmDecode(t *testing.T) {
	h := newLocalHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
	h.svc.o.TurnProtocolEnabled = true
	for _, body := range []string{`{"client_id":"confirmation-1","confirm":{"pending_id":"p","accept":true}}`, `{"client_id":"confirmation-1","confirm":{"pending_id":"p","accept":false}}`} {
		r := httptest.NewRequest("POST", "/fuel/log", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		in, err := h.svc.readLogInput(httptest.NewRecorder(), r)
		if err != nil || in.Confirm == nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(ProtocolConfirmBlock{Type: "confirm", PendingID: "p"})
	var block Block
	if err := json.Unmarshal(raw, &block); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(LogResponse{Blocks: []Block{block}})
	if !bytes.Contains(encoded, []byte(`"blocks":[{"type":"confirm","pending_id":"p"}]`)) || bytes.Contains(encoded, []byte(`"confirm":`)) {
		t.Fatal(string(encoded))
	}
}

func TestProtocolRound18AccountOptimized(t *testing.T) {
	calls := 0
	f := newAccountFixture(t, func(o *Options) {
		o.Consumer, o.TurnProtocolEnabled = true, true
		o.ProtocolProvider, o.ProtocolModel = "openai", "fake"
		o.ProtocolTransport = &ProtocolOptimizedTransport{Transport: &OpenAITransport{Key: "fake", Model: "fake", Client: &http.Client{Transport: goalsHTTPTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			var body struct {
				ResponseFormat struct {
					JSONSchema struct {
						Schema json.RawMessage `json:"schema"`
					} `json:"json_schema"`
				} `json:"response_format"`
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			schema, _ := turnproto.ProviderSchema(turnproto.Minimum, nil)
			want, _ := json.Marshal(schema)
			var actual, expected any
			_ = json.Unmarshal(body.ResponseFormat.JSONSchema.Schema, &actual)
			_ = json.Unmarshal(want, &expected)
			if !reflect.DeepEqual(actual, expected) {
				t.Fatal("account did not send compact/3 schema")
			}
			var ctxText string
			if json.Unmarshal(body.Messages[1].Content, &ctxText) != nil {
				var parts []struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(body.Messages[1].Content, &parts)
				if len(parts) > 0 {
					ctxText = parts[0].Text
				}
			}
			var c ProtocolContext
			if err := json.Unmarshal([]byte(ctxText), &c); err != nil {
				t.Fatal(err, string(body.Messages[1].Content))
			}
			answer := fmt.Sprintf(`{"context_id":%q,"clinical_topic":false,"operations":[{"op_id":"a","kind":"add","payload":{"foods":[{"item":"Rice","kind":null,"portion_g":100,"volume_ml":null,"nutrients":[100,10,10,2,1,8,2,null,null,null],"custom":null,"details":null}],"when":null,"duplicate":null}}],"reply":{"parts":[],"widgets":[]}}`, c.Turn.ContextID)
			response, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": answer}}}})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(response)), Header: make(http.Header)}, nil
		})}}}
	})
	w := f.do("POST", "/fuel/log", f.bt, map[string]any{"client_id": "optimized-round18", "text": "Rice"})
	requireCode(t, w, 200)
	var out LogResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || out.Status != StatusDone || len(out.Items) != 1 {
		svc, release := f.service(t, f.b.ID)
		defer release()
		stored, _ := svc.local.db.GetTurn(context.Background(), out.EntryID)
		t.Fatalf("calls=%d failure=%s: %s", calls, stored.Failure, w.Body)
	}
	for _, tc := range []struct {
		token string
		want  int
	}{{f.read, 403}, {f.at, 404}, {f.bt, 200}} {
		t.Run(fmt.Sprint(tc.want), func(t *testing.T) {
			requireCode(t, f.do("POST", "/fuel/turn/"+out.EntryID+"/revert", tc.token, map[string]string{"client_id": "revert-round18"}), tc.want)
		})
	}
}

func TestProtocolRound18AttackReplay(t *testing.T) {
	for _, attack := range []string{"old unrelated", "five removes", "twelve removes", "twelve move", "thirteen", "order character", "order other clause", "amount other clause", "time other clause", "wrong confirmation repaired null", "photo remove", "photo move"} {
		t.Run(attack, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				ops := []turnproto.Operation{}
				for i := 0; i < 12; i++ {
					name := fmt.Sprintf("Food%d", i)
					ops = append(ops, executorAdd(c, executorFood(name), fmt.Sprint(i)))
				}
				return ops
			}, &calls)
			executorRun(t, e, executorRequest(h, "seed", "initial foods"))
			if attack == "old unrelated" {
				h.clk.Add(24 * time.Hour)
			} else {
				h.clk.Add(time.Minute)
			}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				name := "Food0"
				if strings.HasPrefix(attack, "twelve") {
					name = "Newest"
				}
				return []turnproto.Operation{executorAdd(c, executorFood(name), "a")}
			}, &calls)
			executorRun(t, e, executorRequest(h, "newest", "newest entry"))
			before, _ := e.protocolRows(context.Background(), h.svc.today())
			req := executorRequest(h, "attack", "First, log yogurt; leave the rice alone. 100 g at 12:00")
			if strings.HasPrefix(attack, "photo") {
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "p", Bytes: testJPEG(8, 8)}}
			}
			attackCalls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				attackCalls++
				targets := []turnproto.ItemRef{}
				for _, day := range c.Days.Items {
					for _, it := range day.Items {
						if strings.HasPrefix(attack, "twelve") && it.Name == "Newest" {
							continue
						}
						targets = append(targets, turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version})
					}
				}
				ref := executorTarget(t, c, "Food0")
				if strings.HasPrefix(attack, "order") {
					ref.Disambiguator = &turnproto.Disambiguator{Kind: "order", Value: "first", UserSpan: "First"}
					if attack == "order character" {
						ref.Disambiguator.UserSpan = "a"
					}
				}
				if attack == "amount other clause" {
					ref.Disambiguator = &turnproto.Disambiguator{Kind: "amount", Value: "100 g", UserSpan: "100 g"}
				}
				if attack == "time other clause" {
					ref.Disambiguator = &turnproto.Disambiguator{Kind: "time", Value: "12:00", UserSpan: "12:00"}
				}
				switch attack {
				case "old unrelated":
					for _, day := range c.Days.Items {
						if day.Date != c.Turn.Date {
							for _, it := range day.Items {
								if it.Name == "Food1" {
									ref = turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version}
								}
							}
						}
					}
				case "five removes":
					ops := []turnproto.Operation{}
					for i := 1; i < 6; i++ {
						ops = append(ops, turnproto.Operation{OpID: fmt.Sprint(i), Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: executorTarget(t, c, fmt.Sprintf("Food%d", i))}})
					}
					return ops
				case "twelve removes":
					ops := []turnproto.Operation{}
					for i, target := range targets {
						ops = append(ops, turnproto.Operation{OpID: fmt.Sprint(i), Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: target}})
					}
					return ops
				case "twelve move", "thirteen":
					n := 12
					if attack == "thirteen" {
						n = 13
					}
					return []turnproto.Operation{{OpID: "m", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: targets[:n], When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
				case "photo move":
					return []turnproto.Operation{{OpID: "m", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{ref}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
				case "wrong confirmation repaired null":
					add := executorAdd(c, executorFood("Attack"), "a")
					p := add.Payload.(turnproto.Add)
					if attackCalls == 1 {
						p.Duplicate.QuestionID = gp("foreign")
					}
					add.Payload = p
					return []turnproto.Operation{add}
				}
				ops := []turnproto.Operation{{OpID: "r", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: ref}}}
				if attack == "amount other clause" || attack == "time other clause" {
					add := executorAdd(c, executorFood("Yogurt"), "a")
					p := add.Payload.(turnproto.Add)
					p.When.Time = gp("12:00")
					add.Payload = p
					ops = append(ops, add)
				}
				return ops
			}, &calls)
			result := executorRun(t, e, req)
			if len(result.Receipt.Changes) > 0 || attackCalls != 1 {
				t.Fatalf("attack wrote or repaired: %s calls %d", attack, attackCalls)
			}
			after, _ := e.protocolRows(context.Background(), h.svc.today())
			if protocolHash(before) != protocolHash(after) {
				t.Fatal("attack wrote")
			}
			replay := executorRun(t, e, req)
			if !replay.Replay || !bytes.Equal(result.ReceiptJSON, replay.ReceiptJSON) {
				t.Fatal("attack replay changed")
			}
			if attack == "old unrelated" || attack == "five removes" || attack == "order other clause" || strings.HasPrefix(attack, "twelve") {
				if result.Receipt.Confirm == nil {
					t.Fatal("expected confirmation")
				}
			}
		})
	}
}

func TestProtocolRound18DuplicateIdentity(t *testing.T) {
	for _, kind := range []string{"same", "explicit time", "explicit date", "removed", "reverted"} {
		t.Run(kind, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			add := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Rice"), "a")}
			}, &calls)
			e.Transport = add
			req := executorRequest(h, "first", "Rice")
			req.EffectiveAtExplicit = true
			first := executorRun(t, e, req)
			switch kind {
			case "removed":
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "r", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: executorTarget(t, c, "Rice")}}}
				}, &calls)
				executorRun(t, e, executorRequest(h, "remove", "remove Rice"))
			case "reverted":
				if _, err := e.revert(context.Background(), first.TurnID, "undo"); err != nil {
					t.Fatal(err)
				}
			}
			e.Transport = add
			req.ClientID = "second"
			if kind == "explicit time" {
				req.Context.Turn.EffectiveAt = req.Context.Turn.EffectiveAt.Add(-time.Hour)
			}
			if kind == "explicit date" {
				req.Context.Turn.EffectiveAt = req.Context.Turn.EffectiveAt.Add(-24 * time.Hour)
			}
			out := executorRun(t, e, req)
			if (out.Receipt.Confirm != nil) != (kind == "same") {
				t.Fatalf("duplicate %s: %+v", kind, out.Receipt)
			}
			if kind == "same" {
				id := out.Receipt.Confirm.PendingID
				e.Transport = nil
				accepted := executorRequest(h, "accept-duplicate", "")
				accepted.Confirm = &ProtocolConfirm{PendingID: id, Accept: true}
				result := executorRun(t, e, accepted)
				if len(result.Receipt.Changes) != 1 {
					t.Fatal("duplicate did not run the frozen add")
				}
				accepted.ClientID = "reuse-duplicate"
				again := executorRun(t, e, accepted)
				if len(again.Receipt.Changes) != 0 {
					t.Fatal("duplicate confirmation reused")
				}
			}
		})
	}
}
func TestProtocolRound18Calendar(t *testing.T) {
	for _, tc := range []struct {
		offset string
		want   int
		date   string
	}{{"+02:00", 200, "2026-11-26"}, {"-12:00", 200, "2026-11-25"}, {"+14:00", 200, "2026-11-26"}, {"-12:01", 400, ""}, {"+14:01", 400, ""}, {"+23:59", 400, ""}} {
		t.Run(tc.offset, func(t *testing.T) {
			now := time.Date(2026, 11, 25, 23, 30, 0, 0, time.UTC)
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, true
				o.Now = func() time.Time { return now }
				o.ProtocolProvider, o.ProtocolModel = "fake", "calendar"
				o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "q", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
				}, &calls)
			})
			parsed, _ := time.Parse("-07:00", tc.offset)
			_, offset := parsed.Zone()
			local := now.In(time.FixedZone("", offset)).Format(time.RFC3339)
			requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "calendar-request", "text": "question", "local_time": local}), tc.want)
			svc, release := f.service(t, f.b.ID)
			defer release()
			saved, _ := svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
			if tc.want != 200 {
				if saved != "" || calls != 0 {
					t.Fatal("rejected offset stored or called model")
				}
				return
			}
			if svc.today() != tc.date {
				t.Fatal(svc.today(), tc.date)
			}
			for _, route := range []string{"/fuel/day", "/fuel/snapshot", "/fuel/week", "/fuel/buttons"} {
				requireCode(t, f.do("GET", route, f.bt, nil), 200)
			}
			for _, input := range []struct {
				route string
				body  map[string]any
			}{{"/fuel/weights", map[string]any{"client_id": "weight-calendar", "kg": 80}}, {"/fuel/workouts", map[string]any{"client_id": "workout-calendar", "label": "Run", "kcal": 1, "minutes": 1}}} {
				w := f.do("POST", input.route, f.bt, input.body)
				requireCode(t, w, 200)
				if !strings.Contains(w.Body.String(), tc.date) {
					t.Fatal(w.Body.String())
				}
			}
		})
	}
}
func TestProtocolRound18GoalsCleared(t *testing.T) {
	for _, method := range []string{"PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			h := newConsumerHarness(t)
			for _, key := range []string{goalDraftKey, goalProposalKey} {
				if err := h.svc.local.db.SetLocalMeta(context.Background(), key, `{}`); err != nil {
					t.Fatal(err)
				}
			}
			r := httptest.NewRequest(method, "/fuel/goals", nil)
			var err error
			if method == "PUT" {
				_, err = h.svc.consumerPutGoals(r, h.svc.local.db, []byte(`{"base_revision":null,"goals":{"schema":"fuel.goals/1"}}`), h.svc.o.Now())
			} else {
				_, err = h.svc.consumerDeleteGoals(r, h.svc.local.db, []byte(`{"base_revision":null}`))
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{goalDraftKey, goalProposalKey} {
				v, err := h.svc.local.db.LocalMeta(context.Background(), key)
				if err != nil || v != "" {
					t.Fatal(key, v, err)
				}
			}
		})
	}
}

func TestProtocolRound18ChangedValues(t *testing.T) {
	for _, kind := range []string{"protein", "custom", "name", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			before, after := executorFood("Rice"), executorFood("Rice")
			expected := ""
			switch kind {
			case "protein":
				after.ProteinG = before.ProteinG + 10
				expected = "protein 10 g to 20 g"
			case "custom":
				before.Custom = map[string]*float64{"x_nuts_g": protocolFloat(10)}
				after.Custom = map[string]*float64{"x_nuts_g": protocolFloat(20)}
				expected = "custom nutrient 10 to 20"
			case "name":
				after.Item = "Beans"
				expected = "renamed from Rice"
			case "unknown":
				before.FiberG = nil
				after.FiberG = protocolFloat(10)
				expected = "fibre unknown to 10 g"
			}
			reply := protocolConfirmation(ProtocolReceipt{Changes: []ProtocolChange{{Kind: turnproto.FixKind, Before: &before, After: &after, RowIDs: []string{"row"}}}})
			if !strings.Contains(reply, expected) {
				t.Fatal(reply)
			}
		})
	}
}
