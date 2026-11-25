package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolRound16FixCommitMatrix(t *testing.T) {
	for _, origin := range []string{"text", "legacy_text", "photo", "photo_template", "relog", "imported", "fixed", "moved", "revised"} {
		for _, fix := range []struct {
			form  string
			value float64
		}{{"portion_g", 150}, {"volume_ml", 150}, {"share", .5}, {"share", 1.5}, {"portion_g_delta", 50}, {"volume_ml_delta", 50}, {"count_delta", .5}, {"revised", 0}} {
			t.Run(fmt.Sprintf("%s/%s/%g", origin, fix.form, fix.value), func(t *testing.T) {
				h, e := executorHarness(t, func(o *Options) { o.Consumer = true })
				food := executorFood("Meal")
				food.VolumeML = protocolFloat(100)
				food.SugarG = protocolFloat(3.1)
				food.Levers = &turnproto.LegacyLevers{NutsG: protocolFloat(7.3)}
				food.FatG, food.SatFatG = 3.3, 1.7
				calls := 0
				if origin == "imported" {
					var data map[string]any
					raw, _ := json.Marshal(food)
					_ = json.Unmarshal(raw, &data)
					data["source"] = "agentd"
					h.addAt("var-food", h.svc.today(), data)
					if err := h.svc.local.importOnce(context.Background(), "", h.clk.Now()); err != nil {
						t.Fatal(err)
					}
				} else if origin == "legacy_text" {
					executorLegacyLog(t, h, food)
				} else {
					e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
						add := executorAdd(c, food, "a")
						if origin == "photo_template" {
							p := add.Payload.(turnproto.Add)
							p.Dish = &turnproto.DishRef{SaveOpID: "s", DishIndex: 0, UnitCount: 1}
							add.Payload = p
							save := turnproto.SaveDishes{Title: "Meal", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{{Name: food.Item, Kind: food.Kind, PhotoIndex: 0, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: food.PortionG}, PerUnit: food.Nutrients.DishValues(), Levers: food.Levers}}}
							return []turnproto.Operation{{OpID: "s", Kind: turnproto.SaveDishesKind, Payload: save}, add}
						}
						return []turnproto.Operation{add}
					}, &calls)
					req := executorRequest(h, "seed", "Meal")
					if origin == "photo" || origin == "photo_template" {
						raw := testJPEG(8, 8)
						id, err := h.svc.photos.save(raw)
						if err != nil {
							t.Fatal(err)
						}
						req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: raw}}
					}
					executorRun(t, e, req)
				}
				h.clk.Add(time.Minute)
				if origin == "fixed" || origin == "moved" || origin == "relog" || origin == "revised" {
					e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
						target := executorTarget(t, c, "Meal")
						switch origin {
						case "moved":
							return []turnproto.Operation{{OpID: "m", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
						case "relog":
							return []turnproto.Operation{{OpID: "r", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: target.ItemID, Version: target.Version}, Scale: 1.5, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
						case "revised":
							f := food
							f.Kcal = 120
							return []turnproto.Operation{executorFix(c, target, "revised", 0, &f)}
						default:
							return []turnproto.Operation{executorFix(c, target, "share", .75, nil)}
						}
					}, &calls)
					executorRun(t, e, executorRequest(h, "prepare", "adjust Meal"))
				}
				h.clk.Add(time.Minute)
				req := executorRequest(h, "fix", "correct Meal amount")
				buildReq := req.Context
				buildReq.Turn.TurnID, buildReq.Turn.ContextID = "matrix", "matrix"
				built, err := BuildProtocolContext(context.Background(), e.Readers, buildReq)
				if err != nil {
					t.Fatal(err)
				}
				vc, err := e.validationContext(context.Background(), built)
				if err != nil {
					t.Fatal(err)
				}
				target := executorTarget(t, built.Context, "Meal")
				if origin == "relog" {
					for _, it := range vc.Items {
						if it.When.Date == dateAdd(vc.Today, -1) {
							target = turnproto.ItemRef{ItemID: it.ID, Version: it.Version}
						}
					}
				}
				var revised *turnproto.Food
				if fix.form == "revised" {
					f := food
					f.Kcal = 130
					revised = &f
				}
				operation := executorFix(built.Context, target, fix.form, fix.value, revised)
				a := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: vc.ID, Operations: []turnproto.Operation{operation}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
				n, issues := turnproto.Validate(a, vc)
				if len(issues) > 0 {
					if origin != "imported" || fix.form != "revised" {
						t.Fatalf("validation: %+v", issues)
					}
					e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{operation} }, &calls)
					out := executorRun(t, e, req)
					if len(out.Receipt.Ask) != 1 || len(out.Receipt.Changes) != 0 {
						t.Fatal("unsupported revision did not ask")
					}
					return
				}
				sim, issues := turnproto.Simulate(n)
				if len(issues) > 0 {
					t.Fatalf("simulation: %+v", issues)
				}
				want := sim.Items[target.ItemID].Food
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{operation} }, &calls)
				out := executorRun(t, e, req)
				if len(out.Receipt.Changes) != 1 || out.Receipt.Changes[0].After == nil || !protocolSameFood(*out.Receipt.Changes[0].After, want) {
					gotJSON, _ := json.Marshal(out.Receipt.Changes[0].After)
					wantJSON, _ := json.Marshal(want)
					t.Fatalf("stored != simulated: %s want %s", gotJSON, wantJSON)
				}
				rows, err := e.protocolRows(context.Background(), sim.Items[target.ItemID].When.Date)
				if err != nil {
					t.Fatal(err)
				}
				key := built.ItemKeys[target.ItemID]
				if key == "" {
					key = target.ItemID
				}
				group := itemGroup(rows, key)
				if dish := sim.Items[target.ItemID].Dish; dish != nil {
					stored := spreadItemFromGroup(group)
					if stored.UnitCount == nil || *stored.UnitCount != dish.Count {
						t.Fatal("stored dish count differs from simulation")
					}
				}
				got := protocolEffectiveFood(itemGroup(rows, key), want)
				if !protocolSameFood(got, want) {
					t.Fatalf("durable values %+v != %+v", got, want)
				}
			})
		}
	}
}

func TestProtocolRound16DebugAll(t *testing.T) {
	for _, tc := range []struct {
		name             string
		all, dir, repair bool
		want             int
	}{{"default", false, true, false, 0}, {"all", true, true, false, 1}, {"no directory", true, false, false, 0}, {"repair", true, true, true, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			dir := t.TempDir()
			h.svc.o.ProtocolDebugAll = tc.all
			if tc.dir {
				h.svc.o.ProtocolDebugDir = dir
			}
			raws := []json.RawMessage{}
			e.Transport = &ProtocolOptimizedTransport{Transport: protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				var c ProtocolContext
				_ = json.Unmarshal(r.Context, &c)
				nutrients := `[100,10,10,2,1,8,2,null,null,null]`
				if tc.repair && len(raws) == 0 {
					nutrients = `[100]`
				}
				raw := json.RawMessage(fmt.Sprintf(`{"context_id":%q,"clinical_topic":false,"operations":[{"op_id":"a","kind":"add","payload":{"when":null,"duplicate":null,"foods":[{"item":"Food","kind":null,"portion_g":100,"volume_ml":null,"nutrients":%s,"custom":null,"details":null}]}}],"reply":null}`, c.Turn.ContextID, nutrients))
				raws = append(raws, raw)
				return raw, TransportUsage{}, nil
			})}
			req := executorRequest(h, "debug", "private input text")
			result := executorRun(t, e, req)
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != tc.want {
				t.Fatalf("files=%v err=%v", files, err)
			}
			for i, raw := range raws {
				if tc.want == 0 {
					break
				}
				name := result.TurnID
				if i > 0 {
					name += fmt.Sprintf("-repair-%d", i)
				}
				path := filepath.Join(dir, name+".json")
				stored, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(raw, stored) || bytes.Contains(stored, []byte("private input text")) {
					t.Fatal("not answer only", err)
				}
				info, _ := os.Stat(path)
				if info.Mode().Perm() != 0600 {
					t.Fatal("private permissions")
				}
			}
			replay, err := e.Execute(context.Background(), req)
			if err != nil || !replay.Replay {
				t.Fatal(err)
			}
			files, _ = os.ReadDir(dir)
			if len(files) != tc.want {
				t.Fatal("replay wrote answer")
			}
		})
	}
}

func TestProtocolRound16DebugConfig(t *testing.T) {
	for _, tc := range []struct {
		raw         string
		want, valid bool
	}{{"", false, true}, {"protocol_debug_all = false", false, true}, {"protocol_debug_all = true", true, true}, {"protocol_debug_all = maybe", false, false}} {
		t.Run(tc.raw, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fueld.toml")
			if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := LoadDaemonConfig(path)
			if (err == nil) != tc.valid || err == nil && (c.ProtocolDebugAll != tc.want || c.TurnProtocolEnabled) {
				t.Fatalf("%+v %v", c, err)
			}
		})
	}
}

func TestProtocolRound16UnrepresentableRevisionAsks(t *testing.T) {
	for _, field := range []string{"fiber", "caffeine", "weight"} {
		t.Run(field, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true })
			food := executorFood("Meal")
			if field == "fiber" {
				food.FiberG = nil
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, food, "a")} }, &calls)
			executorRun(t, e, executorRequest(h, "seed", "meal"))
			h.clk.Add(time.Minute)
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				revised := food
				switch field {
				case "fiber":
					revised.FiberG = protocolFloat(3)
				case "caffeine":
					revised.CaffeineMG = protocolFloat(3)
				case "weight":
					revised.PortionG = nil
				}
				return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Meal"), "revised", 0, &revised)}
			}, &calls)
			out := executorRun(t, e, executorRequest(h, "revise", "re-estimate Meal"))
			if len(out.Receipt.Ask) != 1 || len(out.Receipt.Changes) != 0 || calls != 2 {
				t.Fatalf("ask=%+v changes=%+v calls=%d", out.Receipt.Ask, out.Receipt.Changes, calls)
			}
		})
	}
}

func TestProtocolRound16EffectiveReadDoesNotMutateSimulation(t *testing.T) {
	for _, field := range []string{"nutrients", "levers"} {
		t.Run(field, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true })
			food := executorFood("Meal")
			food.SugarG = protocolFloat(3)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, food, "a")} }, &calls)
			out := executorRun(t, e, executorRequest(h, "seed", "meal"))
			rows, err := e.protocolRows(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			want := executorFood("Meal")
			if field == "nutrients" {
				want.FiberG = protocolFloat(8)
				want.SugarG = protocolFloat(9)
			} else {
				want.Levers = &turnproto.LegacyLevers{NutsG: protocolFloat(5)}
			}
			before, _ := json.Marshal(want)
			protocolEffectiveFood(itemGroup(rows, out.Receipt.Changes[0].ItemID), want)
			after, _ := json.Marshal(want)
			if !bytes.Equal(before, after) {
				t.Fatal("stored read mutated expected values")
			}
		})
	}
}
