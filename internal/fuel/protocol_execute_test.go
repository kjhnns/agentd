package fuel

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type protocolTransportFunc func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error)

func (f protocolTransportFunc) Call(c context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
	return f(c, r)
}

type executorOrderedRandom struct {
	mu sync.Mutex
	n  uint64
}

func (r *executorOrderedRandom) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], r.n)
	for i := range p {
		p[i] = b[i%8]
	}
	return len(p), nil
}

func executorHarness(t *testing.T, opts ...func(*Options)) (*harness, *ProtocolExecutor) {
	t.Helper()
	// Monotonic random bytes make equal-clock ID tie breaks follow creation order.
	// These fixtures run serially and restore the process reader at cleanup.
	oldRandom := cryptorand.Reader
	cryptorand.Reader = &executorOrderedRandom{}
	t.Cleanup(func() { cryptorand.Reader = oldRandom })
	h := newLocalHarness(t, opts...)
	db, err := sqlstore.Open(h.svc.o.StorePath, sqlstore.WithConsumerSchema())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r := &ProtocolServiceReader{Service: h.svc, Plans: ProtocolPlanStore{Store: db}}
	return h, &ProtocolExecutor{Service: h.svc, Store: db, Readers: r.Readers()}
}
func executorRequest(h *harness, id, text string) ProtocolExecuteRequest {
	return ProtocolExecuteRequest{ClientID: id, Context: ProtocolContextRequest{Turn: ProtocolTurn{StateRevision: "test", ReceivedAt: h.clk.Now(), EffectiveAt: h.clk.Now(), TZ: "Europe/Zurich", Mode: "auto", Via: "app", Provider: "fake", Model: "test"}, Message: ProtocolMessage{Text: text}}}
}
func executorFood(name string) turnproto.Food {
	return turnproto.Food{Item: name, Kind: "food", PortionG: protocolFloat(100), PortionBasis: "stated", FoodClass: "other", Nutrients: turnproto.Nutrients{Kcal: 100, ProteinG: 10, CarbsG: 10, FatG: 2, SatFatG: 1, NetCarbsG: protocolFloat(8), FiberG: protocolFloat(2)}, Custom: map[string]*float64{}, Assumption: "none"}
}
func executorAnswer(t *testing.T, fn func(ProtocolContext) []turnproto.Operation, calls *int) Transport {
	return protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
		*calls++
		var c ProtocolContext
		if err := json.Unmarshal(r.Context, &c); err != nil {
			t.Fatal(err)
		}
		if len(r.Instructions) > 12*1024 || len(r.Schema) == 0 {
			t.Fatal("missing bounded instructions/schema")
		}
		a := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: c.Turn.ContextID, Operations: fn(c), Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
		raw, err := json.Marshal(a)
		return raw, TransportUsage{}, err
	})
}
func executorAdd(c ProtocolContext, f turnproto.Food, id string) turnproto.Operation {
	return turnproto.Operation{OpID: id, Kind: turnproto.AddKind, Payload: turnproto.Add{When: turnproto.When{Date: c.Turn.Date}, Item: f, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}
}
func executorRun(t *testing.T, e *ProtocolExecutor, r ProtocolExecuteRequest) ProtocolResult {
	t.Helper()
	out, err := e.Execute(context.Background(), r)
	if err != nil || out.State != sqlstore.TurnCommitted {
		t.Fatalf("execute state=%s failure=%+v err=%v", out.State, out.Failure, err)
	}
	return out
}

func TestProtocolExecutorAdmissionAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		good bool
	}{
		{"valid", "", true}, {"invalid_json", "{", false},
		{"outside_profile", `{"schema":"fuel.turn.answer/1","context_id":"x","clinical_topic":false,"operations":[{"op_id":"p","kind":"propose_goals","payload":{}}],"reply":{"parts":[],"widgets":[]}}`, false},
		{"outside_candidates", "target", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if tc.raw == "target" {
					return []turnproto.Operation{{OpID: "bad", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: turnproto.ItemRef{ItemID: "not_here", Version: "v", SelectorID: "s"}}}}
				}
				return []turnproto.Operation{executorAdd(c, executorFood("Test food"), "add")}
			}, &calls)
			if tc.raw != "" && tc.raw != "target" {
				e.Transport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					return json.RawMessage(tc.raw), TransportUsage{}, nil
				})
			}
			req := executorRequest(h, "protocol-replay-1", "meal")
			result, err := e.Execute(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.good && result.State != sqlstore.TurnCommitted || !tc.good && result.State != sqlstore.TurnFailed {
				t.Fatalf("result %+v failure %+v", result, result.Failure)
			}
			replay, err := e.Execute(context.Background(), req)
			if err != nil || !replay.Replay || calls != 1 || string(replay.ReceiptJSON) != string(result.ReceiptJSON) {
				t.Fatalf("replay %+v calls %d err %v", replay, calls, err)
			}
			req.Context.Message.Text = "changed"
			if _, err = e.Execute(context.Background(), req); !errors.Is(err, sqlstore.ErrConflict) {
				t.Fatalf("conflict: %v", err)
			}
			if !tc.good {
				rows, err := h.svc.local.db.LocalValues(context.Background(), "")
				if err != nil || len(rows) != 0 {
					t.Fatalf("failed wrote %d rows: %v", len(rows), err)
				}
			}
		})
	}
}

func executorLegacyLog(t *testing.T, h *harness, foods ...turnproto.Food) LogResponse {
	t.Helper()
	items := []ModelItem{}
	for _, f := range foods {
		var mi ModelItem
		if err := protocolCopyJSON(f, &mi); err != nil {
			t.Fatal(err)
		}
		items = append(items, mi)
	}
	clinical := false
	out := ModelOutput{Intent: "log", Items: items, Widgets: []string{}, Corrections: []ModelCorrection{}, Targets: []ModelUndoTarget{}, ClinicalTopic: &clinical}
	raw, _ := json.Marshal(out)
	h.model.fn = func(ModelInput) string { return string(raw) }
	rec := h.logText(fmt.Sprintf("legacy-log-%d", len(h.svc.journal.Ops())), "meal")
	localCheck(t, rec)
	return decode[LogResponse](t, rec)
}

func executorCompareReads(t *testing.T, a, b *harness) {
	t.Helper()
	am, bm := executorIdentityMap(t, a), executorIdentityMap(t, b)
	rows := func(h *harness, ids map[string]string) any {
		values, err := h.svc.local.db.LocalValues(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		out := []any{}
		for _, v := range values {
			var data any
			if err := json.Unmarshal([]byte(v.Raw), &data); err != nil {
				t.Fatal(err)
			}
			row := map[string]any{"sequence": v.Sequence, "id": v.ID, "op_id": v.OpID, "date": v.Date, "created_at": v.At.Format(time.RFC3339Nano), "data": data}
			executorNormalize(row, ids)
			out = append(out, row)
		}
		return out
	}
	if av, bv := rows(a, am), rows(b, bm); !reflect.DeepEqual(av, bv) {
		aa, _ := json.Marshal(av)
		bb, _ := json.Marshal(bv)
		t.Fatalf("stored rows differ\nlegacy %s\nprotocol %s", aa, bb)
	}
	for _, path := range []string{"/fuel/day", "/fuel/day?date=2026-09-30", "/fuel/week", "/fuel/snapshot", "/fuel/recent"} {
		ar, br := a.get(path), b.get(path)
		if ar.Code != br.Code {
			t.Fatalf("%s status %d != %d: %s %s", path, ar.Code, br.Code, ar.Body, br.Body)
		}
		var av, bv any
		if err := json.Unmarshal(ar.Body.Bytes(), &av); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(br.Body.Bytes(), &bv); err != nil {
			t.Fatal(err)
		}
		executorNormalize(av, am)
		executorNormalize(bv, bm)
		if !reflect.DeepEqual(av, bv) {
			aa, _ := json.Marshal(av)
			bb, _ := json.Marshal(bv)
			t.Fatalf("%s differs\nlegacy %s\nprotocol %s", path, aa, bb)
		}
	}
}

// IDs retain their relationships and use placeholders in durable creation order.
func executorIdentityMap(t *testing.T, h *harness) map[string]string {
	t.Helper()
	ids := map[string]string{}
	rows, err := h.svc.local.db.LocalEvents(context.Background(), "journal")
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range rows {
		var r journalRec
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		// Read parity concerns food entries. Plan-only entries have no legacy peer.
		for _, it := range r.Items {
			executorID(ids, it.EntryID)
			executorID(ids, it.ID)
		}
		for _, op := range r.Ops {
			executorID(ids, op.ID)
		}
		if r.Spread != nil {
			executorID(ids, r.Spread.ID)
			for _, id := range r.Spread.PhotoIDs {
				executorID(ids, id)
			}
		}
	}
	return ids
}
func executorID(ids map[string]string, id string) string {
	if mapped, ok := ids[id]; ok {
		return mapped
	}
	prefix, _, ok := strings.Cut(id, "_")
	if !ok || (prefix != "en" && prefix != "it" && prefix != "op" && prefix != "ph" && prefix != "sp") {
		return id
	}
	n := 1
	for key := range ids {
		if strings.HasPrefix(key, prefix+"_") {
			n++
		}
	}
	ids[id] = fmt.Sprintf("%s_%d", prefix, n)
	return ids[id]
}
func executorNormalize(v any, ids map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			y := x[k]
			if k == "revision" {
				// Cache revision counts refreshes, which differ between atomic and legacy writes.
				x[k] = "<revision>"
			} else if id, ok := y.(string); ok {
				x[k] = executorID(ids, id)
			} else {
				executorNormalize(y, ids)
			}
		}
	case []any:
		for i, y := range x {
			if id, ok := y.(string); ok {
				x[i] = executorID(ids, id)
			} else {
				executorNormalize(y, ids)
			}
		}
	}
}
func executorScrub(v any) { executorNormalize(v, map[string]string{}) }

func TestProtocolExecutorAddEquivalence(t *testing.T) {
	for _, count := range []int{1, 3} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			legacy, _ := executorHarness(t)
			h, e := executorHarness(t)
			foods := []turnproto.Food{}
			for i := 0; i < count; i++ {
				foods = append(foods, executorFood(fmt.Sprintf("Food %d", i)))
			}
			executorLegacyLog(t, legacy, foods...)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				ops := []turnproto.Operation{}
				for i, f := range foods {
					ops = append(ops, executorAdd(c, f, fmt.Sprintf("a%d", i)))
				}
				return ops
			}, &calls)
			r := executorRun(t, e, executorRequest(h, "protocol-add", "meal"))
			if len(r.Receipt.Changes) != count || calls != 1 {
				t.Fatal("wrong count")
			}
			executorCompareReads(t, legacy, h)
		})
	}
}

func TestProtocolExecutorInstructions(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"size", len(ProtocolInstructions) < 12*1024}, {"no_person", !strings.Contains(ProtocolInstructions, "Joe")},
		{"no_long_dash", !strings.Contains(ProtocolInstructions, "\u2014")}, {"operation", strings.Contains(ProtocolInstructions, "save_dishes")},
		{"account_goals", strings.Contains(ProtocolInstructions, "account's active metric")},
		{"question_meal", strings.Contains(ProtocolInstructions, "In question mode an actual proposed meal also uses purpose meal")},
		{"comparison_only", strings.Contains(ProtocolInstructions, "reserve comparison for comparisons")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ok {
				t.Fatal(tc.name)
			}
		})
	}
}

func executorTarget(t *testing.T, c ProtocolContext, name string) turnproto.ItemRef {
	t.Helper()
	for _, d := range c.Days.Items {
		for _, it := range d.Items {
			if it.Name != name {
				continue
			}
			for _, sel := range c.Selectors.Items {
				if sel.Complete && len(sel.CandidateItemIDs) == 1 && sel.CandidateItemIDs[0] == it.ItemID {
					return turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, SelectorID: sel.SelectorID}
				}
			}
		}
	}
	t.Fatalf("no target %s in %+v", name, c.Selectors)
	return turnproto.ItemRef{}
}
func executorFix(c ProtocolContext, target turnproto.ItemRef, form string, v float64, revised *turnproto.Food) turnproto.Operation {
	change := turnproto.Change{Form: form, Value: protocolFloat(v), Revised: revised}
	if revised != nil {
		change.Value = nil
	}
	span := c.Message.Text
	return turnproto.Operation{OpID: "fix", Kind: turnproto.FixKind, Payload: turnproto.Fix{Target: target, Change: change, Evidence: turnproto.Evidence{Basis: "user_description", UserSpan: &span, PhotoIDs: []string{}}}}
}

func TestProtocolExecutorMutationEquivalence(t *testing.T) {
	for _, tc := range []struct {
		name, form string
		value      float64
		drink      bool
	}{
		{"portion", "portion_g", 50, false}, {"share", "share", .5, false}, {"grams_added", "portion_g_delta", 25, false},
		{"count_added", "count_delta", 1, false}, {"volume", "volume_ml", 100, true}, {"volume_added", "volume_ml_delta", 100, true},
		{"revision", "revised", 0, false}, {"remove", "remove", 0, false}, {"move", "move", 0, false},
		{"fix_add", "fix_add", 50, false}, {"fix_move", "fix_move", 50, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := executorHarness(t)
			b, e := executorHarness(t)
			f := executorFood("Test food")
			if tc.drink {
				f.Kind = "drink"
				f.PortionG = nil
				f.VolumeML = protocolFloat(250)
				f.CaffeineMG = protocolFloat(95)
				f.AlcoholG = protocolFloat(0)
			}
			oldA := executorLegacyLog(t, a, f)
			oldB := executorLegacyLog(t, b, f)
			a.clk.Add(time.Minute)
			b.clk.Add(time.Minute)
			form := tc.form
			var revised *turnproto.Food
			if form == "revised" {
				x := executorFood("Revised food")
				x.PortionG = protocolFloat(150)
				x.Kcal = 150
				x.ProteinG = 15
				x.CarbsG = 15
				x.FatG = 3
				x.SatFatG = 1.5
				x.NetCarbsG = protocolFloat(12)
				x.FiberG = protocolFloat(3)
				revised = &x
			}
			switch form {
			case "remove":
				localCheck(t, a.mutate("undo", "legacy-remove", oldA.Items[0].ItemID, nil))
			case "move":
				localCheck(t, a.post("/fuel/move", map[string]any{"client_id": "legacy-move", "item_id": oldA.Items[0].ItemID, "day": "yesterday"}))
			case "revised":
				var mr ModelRevised
				_ = protocolCopyJSON(*revised, &mr)
				raw, _ := json.Marshal(mr)
				a.model.fn = func(ModelInput) string { return corr(corrForm(oldA.Items[0].ItemID, `"revised":`+string(raw))) }
				localCheck(t, a.logText("legacy-revise", "re-estimate Test food"))
			default:
				legacyForm := form
				if form == "fix_add" || form == "fix_move" {
					legacyForm = "portion_g"
				}
				if strings.HasSuffix(legacyForm, "_delta") {
					a.model.fn = func(ModelInput) string {
						return corr(corrForm(oldA.Items[0].ItemID, fmt.Sprintf(`%q:%g`, legacyForm, tc.value)))
					}
					localCheck(t, a.logText("legacy-delta", "correct amount"))
				} else {
					localCheck(t, a.fix("legacy-fix", oldA.Items[0].ItemID, map[string]any{legacyForm: tc.value}))
				}
				if form == "fix_add" {
					executorLegacyLog(t, a, executorFood("Butter"))
				}
				if form == "fix_move" {
					localCheck(t, a.post("/fuel/move", map[string]any{"client_id": "legacy-move", "item_id": oldA.Items[0].ItemID, "day": "yesterday"}))
				}
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				target := executorTarget(t, c, "Test food")
				switch form {
				case "remove":
					return []turnproto.Operation{{OpID: "remove", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: target}}}
				case "move":
					return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: "2026-09-30"}}}}
				case "fix_add":
					return []turnproto.Operation{executorFix(c, target, "portion_g", tc.value, nil), executorAdd(c, executorFood("Butter"), "add")}
				case "fix_move":
					return []turnproto.Operation{executorFix(c, target, "portion_g", tc.value, nil), {OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: "2026-09-30"}}}}
				default:
					return []turnproto.Operation{executorFix(c, target, form, tc.value, revised)}
				}
			}, &calls)
			req := executorRequest(b, "protocol-mutation", "change selected food")
			req.Context.SelectedItemIDs = []string{oldB.Items[0].ItemID}
			executorRun(t, e, req)
			executorCompareReads(t, a, b)
		})
	}
}

func TestProtocolExecutorRelogEquivalence(t *testing.T) {
	for _, scale := range []float64{.5, 1, 1.5, 2} {
		t.Run(fmt.Sprint(scale), func(t *testing.T) {
			a, _ := executorHarness(t)
			b, e := executorHarness(t)
			f := executorFood("Test food")
			executorLegacyLog(t, a, f)
			executorLegacyLog(t, b, f)
			a.clk.Add(11 * time.Minute)
			b.clk.Add(11 * time.Minute)
			key := recentKey(f.Kind, f.Item, f.PortionG, f.VolumeML)
			localCheck(t, a.post("/fuel/relog", map[string]any{"client_id": "legacy-repeat", "key": key, "scale": scale}))
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				for _, r := range c.Recent.Items {
					if r.Key == key {
						return []turnproto.Operation{{OpID: "again", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "recent", Key: key, Version: r.Version}, Scale: scale, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
					}
				}
				t.Fatal("missing recent")
				return nil
			}, &calls)
			req := executorRequest(b, "protocol-repeat", "repeat selected food")
			req.Context.SelectedRecentKeys = []string{key}
			executorRun(t, e, req)
			executorCompareReads(t, a, b)
		})
	}
}

func TestProtocolExecutorGuardAndStateChange(t *testing.T) {
	for _, tc := range []string{"admission", "commit", "state_change", "cancelled", "pending_retry"} {
		t.Run(tc, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			guards := 0
			e.Guard = func(ctx context.Context, fn func() error) error {
				guards++
				if tc == "admission" || tc == "commit" && guards > 1 {
					return errors.New("lease rejected")
				}
				return fn()
			}
			req := executorRequest(h, "guard-client", "meal")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			e.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
				if tc == "state_change" {
					if err := h.svc.local.db.CommitLocal(ctx, nil, nil, false); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "cancelled" {
					cancel()
				}
				if tc == "pending_retry" {
					replay, err := e.Execute(ctx, req)
					if err != nil || replay.State != sqlstore.TurnAccepted || !replay.Replay {
						t.Fatalf("pending %+v %v", replay, err)
					}
				}
				return base.Call(ctx, in)
			})
			result, err := e.Execute(ctx, req)
			if tc == "pending_retry" {
				if err != nil || result.State != sqlstore.TurnCommitted || calls != 1 {
					t.Fatalf("result %+v %v", result, err)
				}
				return
			}
			if tc == "admission" && (calls != 0 || err == nil) {
				t.Fatalf("admission %d %v", calls, err)
			}
			if tc != "admission" && calls != 1 {
				t.Fatalf("calls %d", calls)
			}
			if result.State == sqlstore.TurnCommitted || len(h.svc.journal.Ops()) != 0 {
				t.Fatal("guard wrote food")
			}
		})
	}
}

func TestProtocolExecutorOptionalReplyAndUnsupportedStorage(t *testing.T) {
	for _, tc := range []string{"invalid_reply", "clinical", "sugar"} {
		t.Run(tc, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				f := executorFood("Food")
				if tc == "sugar" {
					f.SugarG = protocolFloat(1)
				}
				return []turnproto.Operation{executorAdd(c, f, "a")}
			}, &calls)
			e.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
				raw, u, err := base.Call(ctx, in)
				var a map[string]any
				_ = json.Unmarshal(raw, &a)
				a["reply"] = map[string]any{"parts": []any{map[string]any{"kind": "note", "template": "values", "text": "I logged a million calories.", "refs": []any{}}}, "widgets": []string{"invalid"}}
				if tc == "clinical" {
					a["clinical_topic"] = true
				}
				raw, _ = json.Marshal(a)
				return raw, u, err
			})
			result, err := e.Execute(context.Background(), executorRequest(h, "reply-client", "meal"))
			if err != nil {
				t.Fatal(err)
			}
			if tc == "sugar" {
				if result.State != sqlstore.TurnCommitted || len(h.svc.journal.Ops()) != 1 || result.Receipt.Changes[0].After.SugarG == nil || *result.Receipt.Changes[0].After.SugarG != 1 {
					t.Fatal("lost sugar")
				}
				return
			}
			if result.State != sqlstore.TurnCommitted || len(result.Receipt.ReplyDropped) == 0 || strings.Contains(string(result.Receipt.Reply), "million") {
				t.Fatalf("reply %+v", result)
			}
		})
	}
}

func TestProtocolExecutorPhotoAndDishesEquivalence(t *testing.T) {
	for _, later := range []bool{false, true} {
		name := "photo_add"
		if later {
			name = "later"
		}
		t.Run(name, func(t *testing.T) {
			a := spreadHarness(t, true)
			b, e := executorHarness(t)
			photo := testJPEG(100, 100)
			aid, err := a.svc.photos.save(photo)
			if err != nil {
				t.Fatal(err)
			}
			bid, err := b.svc.photos.save(photo)
			if err != nil {
				t.Fatal(err)
			}
			intent := ""
			if later {
				intent = "later"
			}
			entry := Entry{ID: newID("en_"), Date: a.svc.today(), EatenAt: a.clk.Now(), CreatedAt: a.clk.Now(), Intent: "question", PhotoIDs: []string{aid}, IntentHint: intent, Chat: chatAgent, Agent: agentDone}
			if err = a.svc.journal.Append(journalRec{T: "txn", Entry: &entry}); err != nil {
				t.Fatal(err)
			}
			turn := a.svc.turnOpen(entry, a.clk.Now())
			defer a.svc.turnClose(turn)
			f := executorFood("Food")
			dish := turnproto.Dish{Name: f.Item, Kind: f.Kind, PhotoIndex: 0, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: protocolFloat(100)}, PerUnit: f.Nutrients, Custom: map[string]*float64{}}
			var d Dish
			_ = protocolCopyJSON(dish, &d)
			rec := spreadAgent(a, turn, "/fuel/spreads", map[string]any{"client_id": "legacy-spread", "title": "Meal", "dishes": []Dish{d}})
			localCheck(t, rec)
			var saved struct {
				Spread Spread `json:"spread"`
			}
			if err = json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
				t.Fatal(err)
			}
			if !later {
				var mi ModelItem
				_ = protocolCopyJSON(f, &mi)
				raw, _ := json.Marshal(mi)
				var item map[string]any
				_ = json.Unmarshal(raw, &item)
				item["spread_id"] = saved.Spread.ID
				item["dish_id"] = "d1"
				item["unit_count"] = 1
				localCheck(t, spreadAgent(a, turn, "/fuel/items", map[string]any{"client_id": "legacy-bound", "items": []any{item}}))
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				ops := []turnproto.Operation{{OpID: "save", Kind: turnproto.SaveDishesKind, Payload: turnproto.SaveDishes{Title: "Meal", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{dish}}}}
				if !later {
					op := executorAdd(c, f, "add")
					add := op.Payload.(turnproto.Add)
					add.Dish = &turnproto.DishRef{SaveOpID: "save", DishIndex: 0, UnitCount: 1}
					op.Payload = add
					ops = append(ops, op)
				}
				return ops
			}, &calls)
			req := executorRequest(b, "protocol-photo", "meal")
			req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: bid, Bytes: photo}}
			if later {
				req.Context.Turn.Mode = "later"
			}
			result := executorRun(t, e, req)
			executorCompareReads(t, a, b)
			if len(result.Receipt.Spreads) != 1 || result.Receipt.Spreads[0].PhotoIDs[0] != bid {
				t.Fatal("missing spread/photo receipt")
			}
			sp, ok := b.svc.journal.Spread(result.Receipt.Spreads[0].ID)
			if !ok || len(sp.Dishes) != 1 {
				t.Fatal("spread projection")
			}
			if !later {
				day := b.day("")
				if len(day.Items) != 1 || day.Items[0]["spread_id"] != sp.ID || day.Items[0]["unit_count"] != float64(1) {
					t.Fatalf("binding %+v", day.Items)
				}
			}
		})
	}
}

func TestProtocolExecutorFeedAddProjection(t *testing.T) {
	a, _ := executorHarness(t)
	b, e := executorHarness(t)
	executorLegacyLog(t, a, executorFood("Food"))
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
	}, &calls)
	result := executorRun(t, e, executorRequest(b, "protocol-feed", "meal"))
	// Use the existing renderer as the projection producer for this parity fixture.
	entry := result.Receipt.Entry
	response, _ := b.svc.buildLogResponse(entry)
	b.svc.appendEntryFeed(entry, response.Blocks)
	var av, bv any
	if err := json.Unmarshal(a.get("/fuel/feed").Body.Bytes(), &av); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b.get("/fuel/feed").Body.Bytes(), &bv); err != nil {
		t.Fatal(err)
	}
	executorScrub(av)
	executorScrub(bv)
	if !reflect.DeepEqual(av, bv) {
		aa, _ := json.Marshal(av)
		bb, _ := json.Marshal(bv)
		t.Fatalf("feed\n%s\n%s", aa, bb)
	}
}

func TestProtocolServingEvidence(t *testing.T) {
	for _, tc := range []struct{ text, name, want string }{
		{"another Rice", "Rice", "another Rice"},
		{"Rice was the same and another Water", "Rice", ""},
		{"Rice was the same and another Water", "Water", "another Water"},
		{"another", "Rice", ""},
		{"another Rice", "Water", ""},
		{strings.Repeat("x", 201) + " another Rice", "Rice", ""},
	} {
		t.Run(tc.text[:min(len(tc.text), 50)]+tc.name, func(t *testing.T) {
			if got := protocolServingSpan(tc.text, tc.name); got != tc.want {
				t.Fatalf("%q != %q", got, tc.want)
			}
		})
	}
}

func TestProtocolExecutorClinicalPrecall(t *testing.T) {
	for _, text := range []string{"blood pressure is high", "aorta question"} {
		t.Run(text, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			result, err := e.Execute(context.Background(), executorRequest(h, "clinical-request", text))
			if err != nil || calls != 0 || result.Failure == nil || result.Failure.Code != "clinical_blocked" {
				t.Fatalf("result %+v %v", result, err)
			}
		})
	}
}

func TestProtocolExecutorConcurrentAdmission(t *testing.T) {
	h, e := executorHarness(t)
	calls := 0
	started := make(chan struct{})
	release := make(chan struct{})
	base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
	}, &calls)
	e.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
		close(started)
		<-release
		return base.Call(ctx, in)
	})
	req := executorRequest(h, "concurrent-client", "meal")
	done := make(chan ProtocolResult, 1)
	errs := make(chan error, 1)
	go func() { r, err := e.Execute(context.Background(), req); done <- r; errs <- err }()
	<-started
	replay, err := e.Execute(context.Background(), req)
	if err != nil || !replay.Replay || replay.State != sqlstore.TurnAccepted {
		t.Fatalf("pending %+v %v", replay, err)
	}
	close(release)
	result := <-done
	err = <-errs
	if err != nil || result.State != sqlstore.TurnCommitted || calls != 1 {
		t.Fatalf("final %+v %v", result, err)
	}
}

func TestProtocolExecutorExistingTargetOutsideSelector(t *testing.T) {
	h, e := executorHarness(t)
	seed := executorLegacyLog(t, h, executorFood("First"), executorFood("Second"))
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		selector := ""
		for _, s := range c.Selectors.Items {
			if len(s.CandidateItemIDs) == 1 && s.CandidateItemIDs[0] == seed.Items[0].ItemID {
				selector = s.SelectorID
			}
		}
		for _, day := range c.Days.Items {
			for _, it := range day.Items {
				if it.ItemID == seed.Items[1].ItemID {
					return []turnproto.Operation{{OpID: "bad", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, SelectorID: selector}}}}
				}
			}
		}
		t.Fatal("missing candidate")
		return nil
	}, &calls)
	req := executorRequest(h, "outside-selector", "remove selected")
	req.Context.SelectedItemIDs = []string{seed.Items[0].ItemID}
	result, err := e.Execute(context.Background(), req)
	if err != nil || result.State != sqlstore.TurnFailed || result.Failure.Code != "invalid_operations" || len(h.svc.journal.Ops()) != 2 || calls != 1 {
		t.Fatalf("result %+v %v", result, err)
	}
}

func TestProtocolLegacyStorageBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		food turnproto.Food
		ok   bool
	}{
		{"legacy", executorFood("Food"), true},
		{"unknown_custom", turnproto.Food{Custom: map[string]*float64{"x_count": nil}}, true},
		{"known_custom", turnproto.Food{Custom: map[string]*float64{"x_count": protocolFloat(.04)}}, false},
		{"known_zero_custom", turnproto.Food{Custom: map[string]*float64{"x_count": protocolFloat(0)}}, false},
		{"sugar", turnproto.Food{Nutrients: turnproto.Nutrients{SugarG: protocolFloat(1)}}, false},
		{"zero_sugar", turnproto.Food{Nutrients: turnproto.Nutrients{SugarG: protocolFloat(0)}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, operation := range []string{"add", "relog", "undo", "plan", "share", "portion_g", "volume_ml", "save_dishes", "move", "revised", "recalibrate"} {
				want := tc.ok || !protocolOneOf(operation, "save_dishes", "move", "revised", "recalibrate")
				if (protocolRejectUnstoredMetrics(tc.food, operation) == nil) != want {
					t.Fatalf("storage boundary for %s", operation)
				}
			}
		})
	}
}

func TestProtocolExecutorReplayTimeIdentity(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			req := executorRequest(h, "time-identity", "meal")
			req.EffectiveAtExplicit = explicit
			first := executorRun(t, e, req)
			h.clk.Add(24 * time.Hour)
			req.Context.Turn.EffectiveAt = h.clk.Now()
			req.Context.Turn.ReceivedAt = h.clk.Now()
			result, err := e.Execute(context.Background(), req)
			if explicit {
				if !errors.Is(err, sqlstore.ErrConflict) {
					t.Fatalf("explicit time changed: %v", err)
				}
			} else if err != nil || !result.Replay || string(result.ReceiptJSON) != string(first.ReceiptJSON) {
				t.Fatalf("implicit time retry %+v %v", result, err)
			}
			if calls != 1 {
				t.Fatal("second model call")
			}
		})
	}
}

func TestProtocolExecutorSameDayMove(t *testing.T) {
	for _, clock := range []string{"12:00", "13:00"} {
		t.Run(clock, func(t *testing.T) {
			h, e := executorHarness(t)
			seed := executorLegacyLog(t, h, executorFood("Food"))
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{executorTarget(t, c, "Food")}, When: turnproto.When{Date: c.Turn.Date, Time: &clock}}}}
			}, &calls)
			req := executorRequest(h, "same-day-move", "move selected")
			req.Context.SelectedItemIDs = []string{seed.Items[0].ItemID}
			result, err := e.Execute(context.Background(), req)
			want := sqlstore.TurnCommitted
			if clock == "13:00" {
				want = sqlstore.TurnFailed
			}
			if err != nil || result.State != want || len(h.svc.journal.Ops()) != 1 {
				t.Fatalf("result %+v %v", result, err)
			}
		})
	}
}

func TestProtocolExecutorLegacyDateSequences(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"add", "relog"} {
		for _, tc := range []struct {
			name, received, effective, date, clock, want string
		}{
			{"received_today", "2026-11-25 10:00", "2026-11-24 19:00", "2026-11-25", "", "2026-11-25 10:00"},
			{"yesterday_noon", "2026-11-25 19:00", "2026-11-25 19:00", "2026-11-24", "", "2026-11-24 12:00"},
			{"future_clock", "2026-11-25 10:00", "2026-11-25 10:00", "2026-11-25", "23:59", "2026-11-25 10:00"},
			{"local_midnight", "2026-11-25 00:30", "2026-11-24 23:30", "2026-11-25", "", "2026-11-25 00:30"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				parse := func(s string) time.Time {
					at, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
					if err != nil {
						t.Fatal(err)
					}
					return at
				}
				a, _ := executorHarness(t)
				h, e := executorHarness(t)
				now := parse(tc.received)
				a.clk.Set(now.Add(-time.Hour))
				h.clk.Set(now.Add(-time.Hour))
				food := executorFood("Food")
				key := recentKey(food.Kind, food.Item, food.PortionG, food.VolumeML)
				if kind == "relog" {
					executorLegacyLog(t, a, food)
					executorLegacyLog(t, h, food)
				}
				a.clk.Set(now)
				h.clk.Set(now)
				var clock *string
				if tc.clock != "" {
					clock = &tc.clock
				}
				when := turnproto.When{Date: tc.date, Time: clock}
				if kind == "add" {
					var mi ModelItem
					_ = protocolCopyJSON(food, &mi)
					clinical := false
					out := ModelOutput{Intent: "log", Items: []ModelItem{mi}, Widgets: []string{}, Corrections: []ModelCorrection{}, Targets: []ModelUndoTarget{}, Day: &tc.date, Time: clock, ClinicalTopic: &clinical}
					raw, _ := json.Marshal(out)
					a.model.fn = func(ModelInput) string { return string(raw) }
					localCheck(t, a.post("/fuel/log", map[string]any{"client_id": "date-legacy", "text": "meal", "local_time": parse(tc.effective).Format(time.RFC3339)}))
				} else {
					localCheck(t, a.post("/fuel/relog", map[string]any{"client_id": "date-legacy", "key": key, "local_time": parse(tc.want).Format(time.RFC3339)}))
				}
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					if kind == "add" {
						return []turnproto.Operation{{OpID: "add", Kind: turnproto.AddKind, Payload: turnproto.Add{When: when, Item: food, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
					}
					for _, r := range c.Recent.Items {
						if r.Key == key {
							return []turnproto.Operation{{OpID: "relog", Kind: turnproto.RelogKind, Payload: turnproto.Relog{When: when, Scale: 1, Source: turnproto.RelogSource{Kind: "recent", Key: key, Version: r.Version}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
						}
					}
					t.Fatal("missing recent")
					return nil
				}, &calls)
				req := executorRequest(h, "date-protocol", "meal")
				req.Context.Turn.EffectiveAt = parse(tc.effective)
				req.Context.Dates = []string{tc.date}
				if kind == "relog" {
					req.Context.SelectedRecentKeys = []string{key}
				}
				result := executorRun(t, e, req)
				if !result.Receipt.Entry.EatenAt.Equal(parse(tc.want)) {
					t.Fatalf("eaten_at %s, want %s", result.Receipt.Entry.EatenAt, tc.want)
				}
				a.svc.loadWindow(context.Background())
				h.svc.loadWindow(context.Background())
				path := "/fuel/day?date=" + tc.date
				var av, bv any
				_ = json.Unmarshal(a.get(path).Body.Bytes(), &av)
				_ = json.Unmarshal(h.get(path).Body.Bytes(), &bv)
				executorNormalize(av, executorIdentityMap(t, a))
				executorNormalize(bv, executorIdentityMap(t, h))
				if !reflect.DeepEqual(av, bv) {
					t.Fatalf("legacy %+v\nprotocol %+v", av, bv)
				}
			})
		}
	}
}

func TestProtocolExecutorEveryOperationFeedAndReplay(t *testing.T) {
	for _, kind := range []turnproto.Kind{turnproto.AddKind, turnproto.FixKind, turnproto.RemoveKind, turnproto.MoveKind, turnproto.RelogKind, turnproto.SaveDishesKind, turnproto.PlanKind, turnproto.AskKind} {
		t.Run(string(kind), func(t *testing.T) {
			h, e := executorHarness(t)
			food := executorFood("Food")
			req := executorRequest(h, "feed-operation", "meal")
			key := recentKey(food.Kind, food.Item, food.PortionG, food.VolumeML)
			if kind == turnproto.FixKind || kind == turnproto.RemoveKind || kind == turnproto.MoveKind || kind == turnproto.RelogKind {
				seed := executorLegacyLog(t, h, food)
				req.Context.SelectedItemIDs = []string{seed.Items[0].ItemID}
				h.clk.Add(11 * time.Minute)
				req.Context.Turn.ReceivedAt = h.clk.Now()
				req.Context.Turn.EffectiveAt = h.clk.Now()
			}
			if kind == turnproto.RelogKind {
				req.Context.SelectedRecentKeys = []string{key}
			}
			if kind == turnproto.SaveDishesKind {
				photo := testJPEG(100, 100)
				id, err := h.svc.photos.save(photo)
				if err != nil {
					t.Fatal(err)
				}
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: photo}}
				req.Context.Turn.Mode = "later"
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				switch kind {
				case turnproto.AddKind:
					return []turnproto.Operation{executorAdd(c, food, "add")}
				case turnproto.FixKind:
					return []turnproto.Operation{executorFix(c, executorTarget(t, c, food.Item), "portion_g", 50, nil)}
				case turnproto.RemoveKind:
					return []turnproto.Operation{{OpID: "remove", Kind: kind, Payload: turnproto.Remove{Target: executorTarget(t, c, food.Item)}}}
				case turnproto.MoveKind:
					return []turnproto.Operation{{OpID: "move", Kind: kind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{executorTarget(t, c, food.Item)}, When: turnproto.When{Date: "2026-09-30"}}}}
				case turnproto.RelogKind:
					for _, r := range c.Recent.Items {
						if r.Key == key {
							return []turnproto.Operation{{OpID: "relog", Kind: kind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "recent", Key: key, Version: r.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
						}
					}
				case turnproto.SaveDishesKind:
					return []turnproto.Operation{{OpID: "save", Kind: kind, Payload: turnproto.SaveDishes{Title: "Meal", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{{Name: food.Item, Kind: "food", PhotoIndex: 0, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: protocolFloat(100)}, PerUnit: food.Nutrients, Custom: map[string]*float64{}}}}}}
				case turnproto.PlanKind:
					return []turnproto.Operation{{OpID: "plan", Kind: kind, Payload: turnproto.Plan{Label: "Meal", Purpose: "meal", Date: c.Turn.Date, Items: []turnproto.Food{food}}}}
				case turnproto.AskKind:
					return []turnproto.Operation{{OpID: "ask", Kind: kind, Payload: turnproto.Ask{Purpose: "no_food", Choices: []turnproto.Choice{}, Missing: []string{}}}}
				}
				t.Fatal("missing operation")
				return nil
			}, &calls)
			result := executorRun(t, e, req)
			out := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt))
			response, _ := json.Marshal(out.Log)
			idem, _ := json.Marshal(idemRec{ClientID: req.ClientID, Hash: result.Receipt.Entry.ReqHash, Kind: "log", At: h.clk.Now(), EntryID: result.TurnID, Status: 200, Response: response})
			line := FeedItem{At: h.clk.Now(), Role: "fuel", PhotoIDs: []string{}, EntryID: &result.TurnID, Blocks: out.Log.Blocks, Key: "r:" + result.TurnID, ShowItems: len(out.Log.Items) > 0}
			feed, _ := json.Marshal(line)
			if err := e.Project(context.Background(), result.TurnID, []sqlstore.LocalEvent{{Stream: "feed", Data: feed}, {Stream: "idem", Data: idem}}, h.clk.Now()); err != nil {
				t.Fatal(err)
			}
			var before []byte
			for _, rebuild := range []bool{false, true} {
				if rebuild {
					if err := e.RebuildProtocolMemory(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				var page struct {
					Items []feedOut `json:"items"`
				}
				wire := h.get("/fuel/feed").Body.Bytes()
				if err := json.Unmarshal(wire, &page); err != nil {
					t.Fatal(err)
				}
				if !rebuild {
					before = append([]byte(nil), wire...)
				} else {
					var av, bv any
					_ = json.Unmarshal(before, &av)
					_ = json.Unmarshal(wire, &bv)
					if !reflect.DeepEqual(av, bv) {
						t.Fatalf("feed replay changed\n%s\n%s", before, wire)
					}
				}
				found := 0
				for _, f := range page.Items {
					if f.EntryID != nil && *f.EntryID == result.TurnID && f.Role == "fuel" {
						found++
						want := feedOut{ID: f.ID, At: line.At, Role: "fuel", PhotoIDs: []string{}, EntryID: &result.TurnID, Items: out.Log.Items, Blocks: out.Log.Blocks}
						gotJSON, _ := json.Marshal(f)
						wantJSON, _ := json.Marshal(want)
						var gotValue, wantValue any
						_ = json.Unmarshal(gotJSON, &gotValue)
						_ = json.Unmarshal(wantJSON, &wantValue)
						if !reflect.DeepEqual(gotValue, wantValue) {
							t.Fatalf("feed differs\n%s\n%s", gotJSON, wantJSON)
						}
					}
				}
				if found != 1 {
					t.Fatalf("reply count %d: %s", found, wire)
				}
				stored, ok := h.svc.lookupIdem(req.ClientID)
				if !ok {
					t.Fatal("missing replay")
				}
				recorder := httptest.NewRecorder()
				h.svc.replayLog(context.Background(), recorder, stored)
				if recorder.Code != 200 || !bytes.Equal(recorder.Body.Bytes(), append(append([]byte(nil), response...), '\n')) {
					t.Fatalf("response replay changed: %s", recorder.Body)
				}
			}
			replay := executorRun(t, e, req)
			if !bytes.Equal(replay.ReceiptJSON, result.ReceiptJSON) || calls != 1 {
				t.Fatal("receipt replay changed")
			}
		})
	}
}

func TestProtocolEquivalenceKeepsEvidence(t *testing.T) {
	for _, field := range []string{"item_id", "source_item_id", "eaten_at", "created_at", "photo_ids", "order"} {
		t.Run(field, func(t *testing.T) {
			fixture := func() []any {
				return []any{map[string]any{"item_id": "it_a", "source_item_id": "it_a", "eaten_at": "2026-11-25T10:00:00Z", "created_at": "2026-11-25T10:00:00Z", "photo_ids": []any{"ph_a"}}, map[string]any{"item_id": "it_b"}}
			}
			a, b := fixture(), fixture()
			if field == "order" {
				b[0], b[1] = b[1], b[0]
			} else if field == "photo_ids" {
				b[0].(map[string]any)[field] = []any{"ph_b"}
			} else {
				b[0].(map[string]any)[field] = "changed"
			}
			ids := map[string]string{"it_a": "it_1", "it_b": "it_2", "ph_a": "ph_1", "ph_b": "ph_2"}
			executorNormalize(a, ids)
			executorNormalize(b, ids)
			if reflect.DeepEqual(a, b) {
				t.Fatalf("lost %s", field)
			}
		})
	}
}

func TestRunProtocolTurnEndToEnd(t *testing.T) {
	for _, scenario := range []string{"photo", "correction", "plan_then_ate", "invalid"} {
		t.Run(scenario, func(t *testing.T) {
			h := newConsumerHarness(t)
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"range","value":{"abs":2200}}]}`, nil, 200)
			calls := 0
			request := ProtocolTurnRequest{Request: executorRequest(h, "facade-"+scenario, "meal")}
			food := executorFood("Lunch")
			if scenario == "photo" {
				photo := testJPEG(100, 100)
				id, err := h.svc.photos.save(photo)
				if err != nil {
					t.Fatal(err)
				}
				request.Request.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: photo}}
			}
			if scenario == "plan_then_ate" {
				request.Request.Context.Turn.Mode = "question"
			}
			request.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				switch scenario {
				case "plan_then_ate":
					return []turnproto.Operation{{OpID: "plan", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Lunch", Date: c.Turn.Date, Purpose: "meal", Items: []turnproto.Food{food}}}}
				case "photo":
					add := executorAdd(c, food, "add")
					payload := add.Payload.(turnproto.Add)
					payload.Dish = &turnproto.DishRef{SaveOpID: "save", DishIndex: 0, UnitCount: 1}
					add.Payload = payload
					return []turnproto.Operation{{OpID: "save", Kind: turnproto.SaveDishesKind, Payload: turnproto.SaveDishes{Title: "Lunch", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{{Name: food.Item, Kind: "food", PhotoIndex: 0, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: protocolFloat(100)}, PerUnit: food.Nutrients, Custom: map[string]*float64{}}}}}, add}
				default:
					return []turnproto.Operation{executorAdd(c, food, "add")}
				}
			}, &calls)
			if scenario == "invalid" {
				request.Transport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					return json.RawMessage(`{"invalid":true}`), TransportUsage{}, nil
				})
			}
			out, err := RunProtocolTurn(context.Background(), h.svc, request)
			if err != nil {
				t.Fatal(err)
			}
			if out.HTTPStatus != 200 || out.Log.EntryID == "" || out.Log.Items == nil || out.Log.PhotoIDs == nil || out.Log.Blocks == nil || out.Entry.Snapshot.Date == "" {
				t.Fatalf("response %+v", out)
			}
			if scenario == "invalid" {
				if out.State != sqlstore.TurnFailed || out.Log.Status != StatusFailed || !strings.Contains(out.Log.Blocks[0].Text, "Nothing was logged") || len(h.svc.journal.Ops()) != 0 {
					t.Fatalf("invalid output %+v", out)
				}
			} else if out.State != sqlstore.TurnCommitted {
				t.Fatalf("not committed %+v", out)
			}
			if scenario == "photo" {
				if len(out.Log.PhotoIDs) != 1 || len(out.Log.Items) != 1 || len(h.svc.journal.spreads) != 1 {
					t.Fatalf("photo %+v", out.Log)
				}
			}
			if scenario == "plan_then_ate" {
				if len(h.svc.journal.Ops()) != 0 || !strings.Contains(fmt.Sprint(out.Log.Blocks), "Nothing logged") || !strings.Contains(fmt.Sprint(out.Log.Blocks), "100 kcal") {
					t.Fatalf("plan %+v", out.Log)
				}
			}
			// Config changes on retry cannot change the stored backend or dispatch again.
			h.clk.Add(time.Minute)
			request.Request.Context.Turn.Provider = "other"
			request.Request.Context.Turn.Model = "other"
			request.Transport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				t.Fatal("replay dispatched")
				return nil, TransportUsage{}, nil
			})
			replay, err := RunProtocolTurn(context.Background(), h.svc, request)
			if err != nil || !replay.Replay || calls != 1 || !bytes.Equal(out.LogJSON, replay.LogJSON) {
				t.Fatalf("replay %+v %v", replay, err)
			}
			poll, err := PollProtocolTurn(context.Background(), h.svc, out.TurnID)
			if err != nil || poll.Entry.Status != out.Log.Status || poll.Entry.EntryID != out.TurnID {
				t.Fatalf("poll %+v %v", poll, err)
			}
			if scenario != "correction" && scenario != "plan_then_ate" {
				h.restart()
				h.svc.Stop()
				restarted, err := RunProtocolTurn(context.Background(), h.svc, request)
				if err != nil || !bytes.Equal(restarted.LogJSON, out.LogJSON) || calls != 1 {
					t.Fatal("restart changed replay", err)
				}
				if !h.svc.feed.HasKey("r:" + out.TurnID) {
					t.Fatal("missing final feed")
				}
				return
			}
			h.clk.Add(time.Minute)
			follow := ProtocolTurnRequest{Request: executorRequest(h, "facade-follow", "change lunch to 50 g")}
			if scenario == "correction" {
				follow.Request.Context.SelectedItemIDs = []string{out.Log.Items[0].ItemID}
			} else {
				follow.Request.Context.Message.Text = "ate it"
				follow.Request.Context.PlanReference = true
			}
			follow.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if scenario == "correction" {
					return []turnproto.Operation{executorFix(c, executorTarget(t, c, food.Item), "portion_g", 50, nil)}
				}
				if len(c.Plans.Items) != 1 {
					t.Fatalf("plans %+v", c.Plans)
				}
				p := c.Plans.Items[0]
				return []turnproto.Operation{{OpID: "eat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "plan", Key: p.ID, Version: p.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
			}, &calls)
			followed, err := RunProtocolTurn(context.Background(), h.svc, follow)
			if err != nil || followed.State != sqlstore.TurnCommitted {
				t.Fatalf("follow %+v %v", followed, err)
			}
			if scenario == "correction" {
				if len(h.svc.journal.Ops()) != 2 || !strings.Contains(followed.Log.Blocks[0].Text, "50 g") {
					t.Fatalf("correction %+v", followed.Log)
				}
				poll, err := PollProtocolTurn(context.Background(), h.svc, out.TurnID)
				if err != nil || len(poll.Entry.Items) != 1 || !poll.Entry.Items[0].Effective.Kcal.OK || poll.Entry.Items[0].Effective.Kcal.V != 500 {
					t.Fatalf("current poll items %+v %v", poll.Entry.Items, err)
				}
				retry, err := RunProtocolTurn(context.Background(), h.svc, request)
				if err != nil || !bytes.Equal(retry.LogJSON, out.LogJSON) {
					t.Fatal("later correction changed POST replay")
				}
			} else if len(followed.Log.Items) != 1 || followed.Log.Items[0].Item != food.Item || len(h.svc.journal.Ops()) != 1 {
				t.Fatalf("ate %+v", followed.Log)
			}
			replay, err = RunProtocolTurn(context.Background(), h.svc, follow)
			if err != nil || !bytes.Equal(replay.LogJSON, followed.LogJSON) || calls != 2 {
				t.Fatalf("follow replay %+v %v", replay, err)
			}
		})
	}
}

func TestRunProtocolTurnPendingAndErrors(t *testing.T) {
	for _, scenario := range []string{"disabled", "missing_transport", "conflict", "unknown", "pending", "transport_failure"} {
		t.Run(scenario, func(t *testing.T) {
			h := newConsumerHarness(t)
			calls := 0
			req := ProtocolTurnRequest{Request: executorRequest(h, "facade-errors", "meal")}
			req.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "add")}
			}, &calls)
			switch scenario {
			case "disabled":
				h.svc.o.Consumer = false
				_, err := RunProtocolTurn(context.Background(), h.svc, req)
				if !errors.Is(err, ErrProtocolTurnDisabled) {
					t.Fatal(err)
				}
			case "missing_transport":
				req.Transport = nil
				_, err := RunProtocolTurn(context.Background(), h.svc, req)
				if !errors.Is(err, ErrProtocolTurnRequest) {
					t.Fatal(err)
				}
			case "unknown":
				_, err := PollProtocolTurn(context.Background(), h.svc, "unknown")
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal(err)
				}
			case "conflict":
				if _, err := RunProtocolTurn(context.Background(), h.svc, req); err != nil {
					t.Fatal(err)
				}
				req.Request.Context.Message.Text = "other"
				if _, err := RunProtocolTurn(context.Background(), h.svc, req); !errors.Is(err, sqlstore.ErrConflict) {
					t.Fatal(err)
				}
			case "pending":
				base := req.Transport
				req.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
					var c ProtocolContext
					if err := json.Unmarshal(in.Context, &c); err != nil {
						t.Fatal(err)
					}
					poll, err := PollProtocolTurn(ctx, h.svc, c.Turn.TurnID)
					if err != nil || poll.HTTPStatus != 202 || poll.Entry.Status != StatusPending {
						t.Fatalf("pending %+v %v", poll, err)
					}
					retry, err := RunProtocolTurn(ctx, h.svc, req)
					if err != nil || retry.HTTPStatus != 202 || !retry.Replay {
						t.Fatalf("pending retry %+v %v", retry, err)
					}
					return base.Call(ctx, in)
				})
				out, err := RunProtocolTurn(context.Background(), h.svc, req)
				if err != nil || out.State != sqlstore.TurnCommitted || calls != 1 {
					t.Fatalf("owner %+v %v", out, err)
				}
			case "transport_failure":
				req.Transport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					return nil, TransportUsage{}, errors.New("provider failed")
				})
				for i := 0; i < 2; i++ {
					out, err := RunProtocolTurn(context.Background(), h.svc, req)
					if err != nil || out.State != sqlstore.TurnFailed || calls != 1 {
						t.Fatalf("failure %+v %v", out, err)
					}
				}
			}
		})
	}
}

func TestProtocolExecutorNewestGroupEntryBoundary(t *testing.T) {
	for _, sameEntry := range []bool{false, true} {
		t.Run(fmt.Sprint(sameEntry), func(t *testing.T) {
			h, e := executorHarness(t)
			seed := executorLegacyLog(t, h, executorFood("Rice"), executorFood("Beans"))
			req := executorRequest(h, "group-boundary", "move that to yesterday")
			req.Context.Turn.TurnID, req.Context.Turn.ContextID = "en_group", "cx_group"
			built, err := BuildProtocolContext(context.Background(), e.Readers, req.Context)
			if err != nil {
				t.Fatal(err)
			}
			ids := []string{seed.Items[0].ItemID, seed.Items[1].ItemID}
			if !sameEntry {
				for di := range built.Context.Days.Items {
					for ii := range built.Context.Days.Items[di].Items {
						it := &built.Context.Days.Items[di].Items[ii]
						if it.ItemID == ids[1] {
							it.EntryID = "another-entry"
						}
					}
				}
			}
			// Even a reader that reports a complete tie cannot authorize two entries.
			built.Context.Selectors.Items = []ProtocolSelector{{SelectorID: "group", Rule: "newest_entry", CandidateItemIDs: ids, Complete: true}}
			v, err := e.validationContext(context.Background(), built)
			if err != nil {
				t.Fatal(err)
			}
			sel := v.Selectors["group"]
			if sameEntry && len(sel.Resolved) != 2 || !sameEntry && (sel.Complete || len(sel.Resolved) != 0) {
				t.Fatalf("selector %+v", sel)
			}
		})
	}
}

func TestProtocolExecutorPendingTelegramReader(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offset  time.Duration
		ask     bool
		pending bool
	}{
		{"pending_add", 0, false, true},
		{"pending_ask", 0, true, true},
		{"window_start", -3 * time.Hour, false, true},
		{"window_end", 3 * time.Hour, false, true},
		{"before_window", -3*time.Hour - time.Second, false, false},
		{"after_window", 3*time.Hour + time.Second, false, false},
	} {
		for _, caption := range []string{"", "rice with vegetables"} {
			t.Run(tc.name+"/"+caption, func(t *testing.T) {
				h, e := executorHarness(t)
				entry := Entry{ID: "en_telegram_pending", ClientID: "tg-chat-message", Date: h.svc.today(), CreatedAt: h.clk.Now(), EatenAt: h.clk.Now().Add(tc.offset), UserText: caption, Via: ViaTelegram, Chat: chatAgent, Agent: agentPending, Intent: "log"}
				if err := h.svc.journal.Append(journalRec{T: "txn", Entry: &entry}); err != nil {
					t.Fatal(err)
				}
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					if tc.pending {
						if len(c.Duplicates.Telegram.Items) != 1 || c.Duplicates.Telegram.Items[0].Outcome != "pending" || c.Duplicates.Telegram.Items[0].State != StatusPending {
							t.Fatalf("reader %+v", c.Duplicates.Telegram)
						}
					} else if len(c.Duplicates.Telegram.Items) != 0 {
						t.Fatal("out-of-window turn retained")
					}
					if tc.ask {
						return []turnproto.Operation{{OpID: "ask", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "clarify", Choices: []turnproto.Choice{}, Missing: []string{"duplicate"}}}}
					}
					return []turnproto.Operation{executorAdd(c, executorFood("Rice"), "add")}
				}, &calls)
				out, err := e.Execute(context.Background(), executorRequest(h, "telegram-duplicate", "rice"))
				refused := tc.pending && !tc.ask
				if err != nil || (out.State == sqlstore.TurnFailed) != refused || calls != 1 {
					t.Fatalf("pending duplicate %+v %v", out, err)
				}
				if refused && out.Failure.Code != "invalid_operations" {
					t.Fatal("add was not refused by validation")
				}
				want := 1
				if refused || tc.ask {
					want = 0
				}
				if len(h.svc.journal.Ops()) != want {
					t.Fatal("wrong food writes")
				}
			})
		}
	}
}

func TestRunProtocolTurnRejectsIngress(t *testing.T) {
	for _, field := range []string{"client_id", "provider", "model", "revision", "profile", "metadata", "tz", "mode", "via", "photo_id"} {
		t.Run(field, func(t *testing.T) {
			h := newConsumerHarness(t)
			req := ProtocolTurnRequest{Request: executorRequest(h, "bad-ingress", "meal"), Transport: protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				t.Fatal("invalid ingress dispatched")
				return nil, TransportUsage{}, nil
			})}
			switch field {
			case "client_id":
				req.Request.ClientID = ""
			case "provider":
				req.Request.Context.Turn.Provider = ""
			case "model":
				req.Request.Context.Turn.Model = ""
			case "revision":
				req.Request.Context.Turn.StateRevision = ""
			case "profile":
				req.Request.Context.Turn.Profile = "unknown"
			case "metadata":
				req.Request.Metadata = json.RawMessage(`{`)
			case "tz":
				req.Request.Context.Turn.TZ = "bad/zone"
			case "mode":
				req.Request.Context.Turn.Mode = "bad"
			case "via":
				req.Request.Context.Turn.Via = "bad"
			case "photo_id":
				req.Request.Context.CurrentPhotos = []ProtocolCurrentPhoto{{Bytes: testJPEG(100, 100)}}
			}
			if _, err := RunProtocolTurn(context.Background(), h.svc, req); !errors.Is(err, ErrProtocolTurnRequest) {
				t.Fatal(err)
			}
			if len(h.svc.feed.items) != 0 {
				t.Fatal("invalid ingress admitted")
			}
		})
	}
}

func TestRunProtocolTurnRechecksGuard(t *testing.T) {
	for _, phase := range []string{"admission", "commit", "projection", "replay", "poll"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			blocked := phase == "admission"
			calls := 0
			h.svc.o.Commit = func(ctx context.Context, fn func(context.Context) error) error {
				if blocked {
					return accounts.ErrUnauthorized
				}
				return fn(ctx)
			}
			req := ProtocolTurnRequest{Request: executorRequest(h, "guard", "meal")}
			base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Rice"), "add")}
			}, &calls)
			req.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
				if phase == "commit" {
					blocked = true
				}
				if phase == "projection" {
					h.svc.o.Commit = func(ctx context.Context, fn func(context.Context) error) error {
						if len(h.svc.journal.Ops()) > 0 {
							return accounts.ErrUnauthorized
						}
						return fn(ctx)
					}
				}
				return base.Call(ctx, in)
			})
			out, err := RunProtocolTurn(context.Background(), h.svc, req)
			if phase == "replay" || phase == "poll" {
				if err != nil {
					t.Fatal(err)
				}
				blocked = true
				if phase == "replay" {
					_, err = RunProtocolTurn(context.Background(), h.svc, req)
				} else {
					_, err = PollProtocolTurn(context.Background(), h.svc, out.TurnID)
				}
			}
			if !errors.Is(err, accounts.ErrUnauthorized) {
				t.Fatalf("guard error %v", err)
			}
			if phase == "admission" && calls != 0 || phase == "commit" && len(h.svc.journal.Ops()) != 0 {
				t.Fatal("unauthorized write or dispatch")
			}
			if phase == "projection" && len(h.svc.journal.Ops()) != 1 {
				t.Fatal("committed write lost")
			}
		})
	}
}
