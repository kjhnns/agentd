package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolRound15ReplayClasses(t *testing.T) {
	for _, class := range []string{"A_fix_and_add", "B_remove", "C_pronoun", "D_optional_template", "E_relog"} {
		for _, text := range []string{"adjust the meal 50 g span", "passe das Essen an 50 g span", "ajuste a comida 50 g span", "zqq vvx 50 g span"} {
			t.Run(class+"/"+text, func(t *testing.T) {
				h, e := executorHarness(t)
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorAdd(c, executorFood("Stored food"), "seed")}
				}, &calls)
				seed := executorRun(t, e, executorRequest(h, "seed", "initial meal"))
				id := seed.Receipt.Changes[0].ItemID
				req := executorRequest(h, "follow", text)
				if class == "D_optional_template" {
					req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "photo", Bytes: testJPEG(8, 8)}}
				}
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					target := executorTarget(t, c, "Stored food")
					switch class {
					case "A_fix_and_add":
						return []turnproto.Operation{executorFix(c, target, "portion_g", 50, nil), executorAdd(c, executorFood("New food"), "new")}
					case "B_remove":
						return []turnproto.Operation{{OpID: "remove", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: target}}}
					case "C_pronoun":
						return []turnproto.Operation{executorFix(c, target, "share", .5, nil)}
					case "D_optional_template":
						save := liveDishes([]turnproto.Food{executorFood("Plate")}, 1)
						p := save.Payload.(turnproto.SaveDishes)
						p.Dishes[0].Unit.G = nil
						save.Payload = p
						add := executorAdd(c, executorFood("Plate"), "add")
						a := add.Payload.(turnproto.Add)
						a.Dish = &turnproto.DishRef{SaveOpID: save.OpID, UnitCount: 1}
						add.Payload = a
						return []turnproto.Operation{save, add}
					default:
						return []turnproto.Operation{{OpID: "repeat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: target.ItemID, Version: target.Version}, Scale: .5, When: turnproto.When{Date: c.Turn.Date}}}}
					}
				}, &calls)
				got := executorRun(t, e, req)
				if calls != 2 || len(got.Receipt.Ask) != 0 {
					t.Fatalf("calls=%d ask=%+v", calls, got.Receipt.Ask)
				}
				if class == "D_optional_template" && (len(got.Receipt.Spreads) != 0 || len(got.Receipt.Changes) != 1) {
					t.Fatal("template blocked food")
				}
				if class == "B_remove" && got.Receipt.Changes[0].ItemID != id {
					t.Fatal("wrong target")
				}
				replay := executorRun(t, e, req)
				if !replay.Replay || calls != 2 || !bytes.Equal(got.ReceiptJSON, replay.ReceiptJSON) {
					t.Fatal("replay changed outcome")
				}
			})
		}
	}
}
func TestProtocolRound15RepairAndDebug(t *testing.T) {
	for _, tc := range []struct {
		name              string
		secondGood, debug bool
	}{{"repaired", true, true}, {"failed_debug", false, true}, {"failed_off", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			h, e := executorHarness(t)
			if tc.debug {
				h.svc.o.ProtocolDebugDir = dir
			}
			calls := 0
			var first TransportRequest
			var last json.RawMessage
			e.Transport = &ProtocolOptimizedTransport{Transport: protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				var c ProtocolContext
				if err := json.Unmarshal(r.Context, &c); err != nil {
					t.Fatal(err)
				}
				if calls == 1 {
					first = r
				} else {
					if first.Instructions != r.Instructions || protocolHash(first.Schema) != protocolHash(r.Schema) || !bytes.HasPrefix(r.Context, first.Context[:len(first.Context)-1]) || !bytes.Contains(r.Context, []byte(`"repair":{"issues":`)) {
						t.Fatal("repair prefix/context")
					}
				}
				add := executorAdd(c, executorFood("Food"), "add")
				p := add.Payload.(turnproto.Add)
				if calls == 1 || !tc.secondGood {
					p.When.Date = "1999-01-01"
				}
				add.Payload = p
				a := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: c.Turn.ContextID, Operations: []turnproto.Operation{add}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
				last, _ = json.Marshal(a)
				return last, TransportUsage{InputTokens: 10, CachedTokens: 3, OutputTokens: 8, ThinkingTokens: 2}, nil
			})}
			got, err := e.Execute(context.Background(), executorRequest(h, "repair", "private user words"))
			if err != nil {
				t.Fatal(err)
			}
			if calls != 2 {
				t.Fatal(calls)
			}
			var execution *ProtocolExecution
			if tc.secondGood {
				if got.State != sqlstore.TurnCommitted {
					t.Fatalf("%+v", got.Failure)
				}
				execution = got.Receipt.Execution
			} else {
				if got.State != sqlstore.TurnFailed || len(h.svc.journal.Ops()) != 0 {
					t.Fatal(got.State)
				}
				execution = got.Failure.Execution
			}
			if execution == nil || execution.Attempts != 2 || execution.InputTokens != 20 || execution.CachedInputTokens != 6 || execution.OutputTokens != 16 || execution.ReasoningTokens != 4 {
				t.Fatalf("%+v", execution)
			}
			files, _ := os.ReadDir(dir)
			if tc.debug && !tc.secondGood {
				if len(files) != 1 {
					t.Fatal(files)
				}
				path := filepath.Join(dir, got.TurnID+".json")
				raw, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(raw, last) {
					t.Fatal("raw answer missing", err)
				}
				info, _ := os.Stat(path)
				if info.Mode().Perm() != 0600 || bytes.Contains(raw, []byte("private user words")) {
					t.Fatal("debug content or mode")
				}
			} else if len(files) != 0 {
				t.Fatal("unexpected debug file")
			}
		})
	}
}
func TestProtocolRound15DuplicateInputs(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		age                           time.Duration
		mode, text                    string
		photoChange, seedWrite, guard bool
	}{{"identical", time.Minute, "auto", "meal", false, true, true}, {"trimmed", time.Minute, "auto", " meal ", false, true, true}, {"changed text", time.Minute, "auto", "different", false, true, false}, {"changed mode", time.Minute, "log", "meal", false, true, false}, {"changed photo", time.Minute, "auto", "meal", true, true, false}, {"ten minutes", 10 * time.Minute, "auto", "meal", false, true, true}, {"expired", 10*time.Minute + time.Nanosecond, "auto", "meal", false, true, false}, {"no write", time.Minute, "auto", "meal", false, false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if !tc.seedWrite {
					return []turnproto.Operation{{OpID: "ask", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
				}
				return []turnproto.Operation{executorAdd(c, executorFood("Meal"), "a")}
			}, &calls)
			executorRun(t, e, executorRequest(h, "one", "meal"))
			h.clk.Add(tc.age)
			req := executorRequest(h, "two", tc.text)
			req.Context.Turn.Mode = tc.mode
			if tc.photoChange {
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "p", Bytes: testJPEG(8, 8)}}
			}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Meal"), "b")}
			}, &calls)
			got := executorRun(t, e, req)
			want := 2
			if tc.guard {
				want = 1
			}
			if calls != want {
				t.Fatal(calls, want)
			}
			if tc.guard {
				if len(got.Receipt.Ask) != 1 || !protocolContains(got.Receipt.Ask[0].Missing, "duplicate") {
					t.Fatal("missing question")
				}
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					if c.PendingQuestion == nil || c.PendingQuestion.ID != got.TurnID {
						t.Fatal("pending question absent")
					}
					op := executorAdd(c, executorFood("Meal"), "confirmed")
					a := op.Payload.(turnproto.Add)
					a.Duplicate.QuestionID = &c.PendingQuestion.ID
					op.Payload = a
					return []turnproto.Operation{op}
				}, &calls)
				confirmed := executorRun(t, e, executorRequest(h, "three", "confirmation"))
				if len(confirmed.Receipt.Entry.ItemIDs) != 1 {
					t.Fatal("confirmation failed")
				}
			}
		})
	}
}
func TestProtocolRound15AccountOffset(t *testing.T) {
	for _, tc := range []struct{ name, local, goal, want string }{{"unknown", "", "", "UTC"}, {"east", "2026-10-01T15:30:00+05:30", "", "UTC+05:30"}, {"west", "2026-10-01T06:00:00-04:00", "", "UTC-04:00"}, {"goals win", "2026-10-01T15:30:00+05:30", "Europe/Zurich", "Europe/Zurich"}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			seen := []string{}
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, true
				o.ProtocolProvider, o.ProtocolModel = "fake", "zone"
				o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					seen = append(seen, c.Turn.TZ)
					return []turnproto.Operation{{OpID: "answer", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
				}, &calls)
			})
			if tc.goal != "" {
				requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": map[string]any{"schema": "fuel.goals/1", "tz": tc.goal}}), 200)
			}
			for i := 0; i < 2; i++ {
				body := map[string]string{"client_id": fmt.Sprint("offset-", i), "text": fmt.Sprint("question", i)}
				if i == 0 && tc.local != "" {
					body["local_time"] = tc.local
				}
				requireCode(t, f.do("POST", "/fuel/log", f.bt, body), 200)
				if i == 0 {
					f.h.registry.closeEntry(f.b.ID)
				}
			}
			if len(seen) != 2 || seen[0] != tc.want || seen[1] != tc.want {
				t.Fatal(seen)
			}
			svc, release := f.service(t, f.b.ID)
			defer release()
			saved, err := svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
			if err != nil || tc.local != "" && saved == "" {
				t.Fatal(saved, err)
			}
		})
	}
}
func TestProtocolRound15QuestionWording(t *testing.T) {
	for _, kind := range []string{"twins", "week", "comparison"} {
		t.Run(kind, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			executorLegacyLog(t, h, executorFood("Rice"))
			h.clk.Add(time.Minute)
			executorLegacyLog(t, h, executorFood("Rice"))
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				switch kind {
				case "twins":
					return []turnproto.Operation{{OpID: "r", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: executorTarget(t, c, "Rice")}}}
				case "comparison":
					return []turnproto.Operation{livePlan(c, []turnproto.Food{executorFood("Beans"), executorFood("Peas")}, "comparison")}
				default:
					return []turnproto.Operation{{OpID: "q", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
				}
			}, &calls)
			if kind == "week" {
				base := e.Transport
				e.Transport = protocolTransportFunc(func(ctx context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
					raw, u, err := base.Call(ctx, r)
					var a turnproto.Answer
					json.Unmarshal(raw, &a)
					var c ProtocolContext
					json.Unmarshal(r.Context, &c)
					a.Reply = replyRawParts(t, turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "week", Key: mondayOf(c.Turn.Date), Metrics: []string{"kcal"}}})
					raw, _ = json.Marshal(a)
					return raw, u, err
				})
			}
			got := executorRun(t, e, executorRequest(h, "wording", "request"))
			text := liveText(replyRender(t, *got.Receipt, replySnapshot(t, h, *got.Receipt)).Log.Blocks)
			switch kind {
			case "twins":
				if len(got.Receipt.Ask) != 1 || strings.Count(text, "Rice") != 2 || !strings.Contains(text, "100 g") || !strings.Contains(text, "at ") {
					t.Fatal(text)
				}
			case "week":
				if !strings.Contains(text, "this week") || !strings.Contains(text, "200") {
					t.Fatal(text)
				}
			case "comparison":
				plans, err := e.Store.(*sqlstore.Store).ListPlans(context.Background())
				if err != nil || len(plans) != 0 || !strings.Contains(text, "Beans") || !strings.Contains(text, "Peas") || strings.Contains(text, "Planned") || strings.Contains(text, "in total") {
					t.Fatal(text, plans, err)
				}
			}
		})
	}
}

func TestProtocolRound15PendingExpiry(t *testing.T) {
	for _, age := range []time.Duration{29 * time.Minute, 30 * time.Minute} {
		t.Run(age.String(), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			executorRun(t, e, executorRequest(h, "seed", "meal"))
			question := executorRun(t, e, executorRequest(h, "duplicate", "meal"))
			h.clk.Add(age)
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if (c.PendingQuestion != nil) != (age < 30*time.Minute) {
					t.Fatal("wrong pending question age")
				}
				op := executorAdd(c, executorFood("Food"), "confirm")
				p := op.Payload.(turnproto.Add)
				p.Duplicate.QuestionID = &question.TurnID
				op.Payload = p
				return []turnproto.Operation{op}
			}, &calls)
			got, err := e.Execute(context.Background(), executorRequest(h, "confirmation", "acknowledgement"))
			if err != nil {
				t.Fatal(err)
			}
			if age < 30*time.Minute && got.State != sqlstore.TurnCommitted || age >= 30*time.Minute && got.State != sqlstore.TurnFailed {
				t.Fatal(got.State)
			}
		})
	}
}

func TestProtocolRound15HTTPExecution(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, true
				o.ProtocolProvider, o.ProtocolModel = "fake", "metrics"
				o.ProtocolTransport = protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
					usage := TransportUsage{InputTokens: 10, CachedTokens: 3, OutputTokens: 8, ThinkingTokens: 2}
					if fail {
						return json.RawMessage(`{`), usage, nil
					}
					var c ProtocolContext
					if err := json.Unmarshal(r.Context, &c); err != nil {
						t.Fatal(err)
					}
					raw, _ := json.Marshal(turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: c.Turn.ContextID, Operations: []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)})
					return raw, usage, nil
				})
			})
			response := f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "metrics-round15", "text": "food"})
			if !fail {
				requireCode(t, response, 200)
			}
			s, release := f.service(t, f.b.ID)
			defer release()
			var id string
			for _, item := range s.feed.items {
				if item.Role == "user" && item.EntryID != nil {
					id = *item.EntryID
				}
			}
			stored, err := s.local.db.GetTurn(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			var execution *ProtocolExecution
			if fail {
				var failure ProtocolFailure
				if err := json.Unmarshal(stored.Failure, &failure); err != nil {
					t.Fatal(err)
				}
				execution = failure.Execution
			} else {
				var receipt ProtocolReceipt
				if err := json.Unmarshal(stored.Receipt.Outcome, &receipt); err != nil {
					t.Fatal(err)
				}
				execution = receipt.Execution
			}
			if execution == nil || execution.Attempts != 1 || execution.InputTokens != 10 || execution.CachedInputTokens != 3 || execution.ReasoningTokens != 2 {
				t.Fatalf("execution %+v", execution)
			}
		})
	}
}

func TestProtocolRound15DebugConfig(t *testing.T) {
	for _, value := range []string{"", "private/answers"} {
		data := []byte(fmt.Sprintf("protocol_debug_dir = %q\n", value))
		cfg, err := ParseDaemonConfig(data)
		if err != nil || cfg.ProtocolDebugDir != value || cfg.TurnProtocolEnabled {
			t.Fatalf("%+v %v", cfg, err)
		}
	}
}

func TestProtocolRound15StaleCommitAsks(t *testing.T) {
	for _, kind := range []turnproto.Kind{turnproto.FixKind, turnproto.RemoveKind, turnproto.MoveKind} {
		t.Run(string(kind), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "seed")}
			}, &calls)
			executorRun(t, e, executorRequest(h, "seed", "food"))
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				target := executorTarget(t, c, "Food")
				other := *e
				other.Transport = executorAnswer(t, func(current ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorFix(current, executorTarget(t, current, "Food"), "portion_g", 80, nil)}
				}, &calls)
				executorRun(t, &other, executorRequest(h, "concurrent", "change amount"))
				switch kind {
				case turnproto.RemoveKind:
					return []turnproto.Operation{{OpID: "remove", Kind: kind, Payload: turnproto.Remove{Target: target}}}
				case turnproto.MoveKind:
					return []turnproto.Operation{{OpID: "move", Kind: kind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
				default:
					return []turnproto.Operation{executorFix(c, target, "portion_g", 50, nil)}
				}
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "stale", "adjust item"))
			if len(result.Receipt.Changes) != 0 || len(result.Receipt.Ask) != 1 || len(result.Receipt.Ask[0].Choices) != 1 {
				t.Fatalf("%+v", result.Receipt)
			}
			if !strings.Contains(result.Receipt.ChoiceLabels[result.Receipt.Ask[0].Choices[0].ItemID], "80 g") {
				t.Fatal("stale choice amount")
			}
		})
	}
}

func TestProtocolRound15InputIdentity(t *testing.T) {
	base := ProtocolExecuteRequest{Context: ProtocolContextRequest{Turn: ProtocolTurn{Mode: "auto"}, Message: ProtocolMessage{Text: "input", Transcript: "spoken"}, CurrentPhotos: []ProtocolCurrentPhoto{{ID: "old", Bytes: []byte{1, 2, 3}}}}}
	for _, tc := range []struct {
		name string
		edit func(*ProtocolExecuteRequest)
		same bool
	}{
		{"trim", func(r *ProtocolExecuteRequest) {
			r.Context.Message.Text = " input"
			r.Context.Message.Transcript = "spoken "
		}, true},
		{"photo id", func(r *ProtocolExecuteRequest) {
			r.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "new", Bytes: []byte{1, 2, 3}}}
		}, true},
		{"photo bytes", func(r *ProtocolExecuteRequest) {
			r.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "old", Bytes: []byte{4, 5, 6}}}
		}, false},
		{"transcript", func(r *ProtocolExecuteRequest) { r.Context.Message.Transcript = "changed" }, false},
		{"mode", func(r *ProtocolExecuteRequest) { r.Context.Turn.Mode = "question" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			tc.edit(&r)
			if (protocolInputHash(r) == protocolInputHash(base)) != tc.same {
				t.Fatal("wrong duplicate identity")
			}
		})
	}
}

func TestProtocolRound15RefusedTargetAsks(t *testing.T) {
	for _, code := range []string{"target_guard", "stale", "ownership", "bounds"} {
		t.Run(code, func(t *testing.T) {
			c := turnproto.Context{Items: map[string]turnproto.Item{"item": {ID: "item", Version: "v", Food: executorFood("Food"), When: turnproto.When{Date: "2026-11-25"}}}}
			a := turnproto.Answer{Operations: []turnproto.Operation{{OpID: "r", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: turnproto.ItemRef{ItemID: "item", Version: "v"}}}}}
			got, ok := protocolGuardAnswer(c, a, []turnproto.Issue{{Code: code}})
			if ok != (code != "bounds") {
				t.Fatal("wrong guard classification")
			}
			if ok {
				p, yes := got.Operations[0].Payload.(turnproto.Ask)
				if !yes || len(p.Choices) != 1 || p.Choices[0].Version != "v" {
					t.Fatal("missing current choice")
				}
			}
		})
	}
}
