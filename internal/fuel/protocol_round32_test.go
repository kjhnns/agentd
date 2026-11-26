package fuel

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"fmt"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type round32Harness struct {
	cardIDs map[string]bool
	t       *testing.T
	f       *accountFixture
	next    func(ProtocolContext) []turnproto.Operation
	serial  int
}

func round32New(t *testing.T) *round32Harness {
	h := &round32Harness{t: t, cardIDs: map[string]bool{}}
	tr, _ := round27Raw(t, round30Undo, func(a map[string]any, c ProtocolContext, _ int) {
		ops := h.next(c)
		// Use compact foods for additions and the shared compact mutation payloads.
		raw, _ := json.Marshal(ops)
		var wire []map[string]any
		_ = json.Unmarshal(raw, &wire)
		for i, op := range ops {
			if add, ok := op.Payload.(turnproto.Add); ok {
				f := add.Item
				wire[i]["payload"] = map[string]any{"when": nil, "duplicate": nil, "foods": []any{map[string]any{"item": f.Item, "kind": "food", "portion_g": f.PortionG, "volume_ml": nil, "nutrients": []any{f.Kcal, f.ProteinG, f.CarbsG, f.FatG, f.SatFatG, f.NetCarbsG, f.FiberG, nil, nil, nil}, "custom": nil, "details": nil}}}
			}
		}
		a["operations"] = wire
	})
	h.f = newAccountFixture(t, func(o *Options) {
		o.Consumer, o.TurnProtocolEnabled = true, true
		o.ProtocolProvider, o.ProtocolModel = "fake", "round32"
		o.ProtocolTransport = tr
	})
	return h
}
func (h *round32Harness) id() string { h.serial++; return fmt.Sprintf("round32-%d", h.serial) }
func (h *round32Harness) chat(fn func(ProtocolContext) []turnproto.Operation) LogResponse {
	h.t.Helper()
	h.next = fn
	id := h.id()
	w := h.f.do("POST", "/fuel/log", h.f.bt, map[string]any{"client_id": id, "text": id})
	requireCode(h.t, w, 200)
	out := decode[LogResponse](h.t, w)
	if out.Status != StatusDone {
		h.t.Fatalf("chat failed: %s", w.Body.String())
	}
	for _, b := range out.Blocks {
		if b.Type == "confirm" {
			h.t.Fatalf("unexpected confirmation: %+v", b)
		}
	}
	for _, it := range out.Items {
		h.cardIDs[it.ItemID] = true
	}
	return out
}
func (h *round32Harness) seed() LogResponse {
	return h.chat(func(c ProtocolContext) []turnproto.Operation {
		var ops []turnproto.Operation
		for i, food := range []struct {
			name    string
			g, kcal float64
		}{{"burger", 200, 495}, {"fries", 120, 365}} {
			f := executorFood(food.name)
			f.PortionG = gp(food.g)
			f.Kcal = food.kcal
			ops = append(ops, executorAdd(c, f, fmt.Sprint("add", i)))
		}
		return ops
	})
}
func round32Targets(c ProtocolContext, kind turnproto.Kind) []turnproto.Operation {
	var ops []turnproto.Operation
	for _, day := range c.Days.Items {
		for _, it := range day.Items {
			ref := turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version}
			op := turnproto.Operation{OpID: fmt.Sprint("op", len(ops)), Kind: kind}
			switch kind {
			case turnproto.MoveKind:
				op.Payload = turnproto.Move{Targets: []turnproto.ItemRef{ref}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}
			case turnproto.RemoveKind:
				op.Payload = turnproto.Remove{Target: ref}
			case turnproto.FixKind:
				op.Payload = turnproto.Fix{Target: ref, Change: turnproto.Change{Form: "portion_g", Value: gp(50.0)}, Evidence: turnproto.Evidence{Basis: "user_description", UserSpan: gp(c.Message.Text), PhotoIDs: []string{}}}
			}
			ops = append(ops, op)
		}
	}
	return ops
}

type round32Day struct {
	Items    []DayItem `json:"items"`
	Snapshot Snapshot  `json:"snapshot"`
}

func (h *round32Harness) day(date string) round32Day {
	h.t.Helper()
	w := h.f.do("GET", "/fuel/day?date="+date, h.f.bt, nil)
	requireCode(h.t, w, 200)
	return decode[round32Day](h.t, w)
}
func TestRound32LiveMoveRevertUndo(t *testing.T) {
	h := round32New(t)
	h.seed()
	h.chat(func(c ProtocolContext) []turnproto.Operation { return round32Targets(c, turnproto.MoveKind) })
	if len(h.day("2026-09-30").Items) != 2 {
		t.Fatal("move missing")
	}
	h.chat(func(ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{{OpID: "u", Kind: turnproto.UndoLastKind}}
	})
	rows := h.day("2026-10-01").Items
	if len(rows) != 2 {
		t.Fatal("restore missing", rows)
	}
	for _, row := range rows {
		w := h.f.do("POST", "/fuel/undo", h.f.bt, map[string]any{"client_id": h.id(), "row_key": row.RowKey})
		requireCode(t, w, 200)
	}
	if got := h.day("2026-10-01").Items; len(got) != 0 {
		t.Fatal("restored rows survived undo", got)
	}
}

func (h *round32Harness) check(want map[string]int) map[string]DayItem {
	h.t.Helper()
	active := map[string]DayItem{}
	for _, date := range []string{"2026-10-01", "2026-09-30"} {
		day := h.day(date)
		if len(day.Items) != want[date] {
			h.t.Fatalf("%s: got %d items, want %d", date, len(day.Items), want[date])
		}
		total := zeroMacros()
		for _, it := range day.Items {
			active[it.RowKey] = it
			total = total.Add(it.Macros)
		}
		w := h.f.do("GET", "/fuel/snapshot?date="+date, h.f.bt, nil)
		requireCode(h.t, w, 200)
		snap := decode[Snapshot](h.t, w)
		for _, s := range []Snapshot{day.Snapshot, snap} {
			for _, m := range s.Macros {
				if m.Consumed != total.Get(m.Key).float() {
					h.t.Fatalf("%s snapshot %s=%g day=%g", date, m.Key, m.Consumed, total.Get(m.Key).float())
				}
			}
		}
	}
	w := h.f.do("GET", "/fuel/feed?limit=100", h.f.bt, nil)
	requireCode(h.t, w, 200)
	var feed struct {
		Items []struct {
			Items []ItemState `json:"items"`
		} `json:"items"`
	}
	feed = decode[struct {
		Items []struct {
			Items []ItemState `json:"items"`
		} `json:"items"`
	}](h.t, w)
	seen := map[string]bool{}
	for _, entry := range feed.Items {
		for _, it := range entry.Items {
			day, ok := active[it.ItemID]
			if ok {
				seen[it.ItemID] = true
				if it.Undone || it.Effective != day.Macros {
					h.t.Fatalf("feed disagrees for %s: %+v day=%+v", it.ItemID, it, day)
				}
			} else if it.Effective.Kcal.float() != 0 {
				h.t.Fatalf("feed retained absent item: %+v", it)
			}
		}
	}
	for id := range active {
		if h.cardIDs[id] && !seen[id] {
			h.t.Fatalf("active row %s absent from feed", id)
		}
	}
	return active
}
func (h *round32Harness) revert(id string) LogResponse {
	h.t.Helper()
	w := h.f.do("POST", "/fuel/turn/"+id+"/revert", h.f.bt, map[string]any{"client_id": h.id()})
	requireCode(h.t, w, 200)
	return decode[LogResponse](h.t, w)
}

func TestRound32RevertedRowsRemainMutable(t *testing.T) {
	for _, kind := range []turnproto.Kind{turnproto.AddKind, turnproto.FixKind, turnproto.MoveKind, turnproto.RemoveKind} {
		for _, restart := range []bool{false, true} {
			for _, action := range []string{"undo", "fix", "button_move", "button_relog", "move", "relog", "chat_fix"} {
				t.Run(fmt.Sprintf("%s/restart=%v/%s", kind, restart, action), func(t *testing.T) {
					h := round32New(t)
					seed := h.seed()
					h.check(map[string]int{"2026-10-01": 2})
					changed := seed
					if kind != turnproto.AddKind {
						changed = h.chat(func(c ProtocolContext) []turnproto.Operation { return round32Targets(c, kind) })
						counts := map[string]int{}
						if kind == turnproto.FixKind {
							counts["2026-10-01"] = 2
						}
						if kind == turnproto.MoveKind {
							counts["2026-09-30"] = 2
						}
						h.check(counts)
					}
					restored := h.revert(changed.EntryID)
					counts := map[string]int{"2026-10-01": 2}
					if kind == turnproto.AddKind {
						counts["2026-10-01"] = 0
					}
					h.check(counts)
					if restart {
						h.f.h.registry.closeEntry(h.f.b.ID)
						h.check(counts)
					}
					// Reverting an addition removes its items; it cannot restore a prior item.
					if kind == turnproto.AddKind {
						for _, it := range seed.Items {
							w := h.f.do("POST", "/fuel/undo", h.f.bt, map[string]any{"client_id": h.id(), "row_key": it.ItemID})
							requireCode(t, w, 409)
						}
						h.check(counts)
						return
					}
					if restored.Status != StatusDone {
						t.Fatal(restored)
					}
					rows := h.day("2026-10-01").Items
					for _, row := range rows {
						if row.Item == "burger" && (row.PortionG == nil || *row.PortionG != 200 || row.Macros.Kcal.float() != 495) {
							t.Fatal("burger not restored", row)
						}
						if row.Item == "fries" && (row.PortionG == nil || *row.PortionG != 120 || row.Macros.Kcal.float() != 365) {
							t.Fatal("fries not restored", row)
						}
					}
					switch action {
					case "button_move", "button_relog":
						for _, row := range rows {
							path := "/fuel/move"
							body := map[string]any{"client_id": h.id(), "item_id": row.RowKey, "day": "yesterday"}
							if action == "button_relog" {
								path = "/fuel/relog"
								body = map[string]any{"client_id": h.id(), "key": row.RecentKey, "scale": .5}
							}
							w := h.f.do("POST", path, h.f.bt, body)
							requireCode(t, w, 200)
							if action == "button_move" {
								counts["2026-10-01"]--
								counts["2026-09-30"]++
							} else {
								counts["2026-10-01"]++
							}
							active := h.check(counts)
							scale := 1.0
							if action == "button_relog" {
								scale = .5
							}
							copies := 0
							for id, it := range active {
								if id != row.RowKey && it.Item == row.Item && it.PortionG != nil && *it.PortionG == *row.PortionG*scale && it.Macros.Kcal.float() == row.Macros.Kcal.float()*scale {
									copies++
								}
							}
							if copies != 1 {
								t.Fatal("button did not preserve the selected food", row)
							}
						}
					case "undo", "fix":
						for _, row := range rows {
							body := map[string]any{"client_id": h.id(), "row_key": row.RowKey}
							if action == "fix" {
								body["portion_g"] = 80.0
							}
							w := h.f.do("POST", "/fuel/"+action, h.f.bt, body)
							requireCode(t, w, 200)
							if action == "undo" {
								counts["2026-10-01"]--
							}
							active := h.check(counts)
							if action == "fix" {
								if got := active[row.RowKey]; got.PortionG == nil || *got.PortionG != 80 {
									t.Fatal("fix did not change row", got)
								}
							}
						}
					default:
						h.chat(func(c ProtocolContext) []turnproto.Operation {
							if action == "move" {
								return round32Targets(c, turnproto.MoveKind)
							}
							if action == "chat_fix" {
								return round32Targets(c, turnproto.FixKind)
							}
							var ops []turnproto.Operation
							for _, day := range c.Days.Items {
								for _, it := range day.Items {
									ops = append(ops, turnproto.Operation{OpID: fmt.Sprint("r", len(ops)), Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: it.ItemID, Version: it.Version}, Scale: .5, When: turnproto.When{Date: c.Turn.Date}}})
								}
							}
							return ops
						})
						if action == "move" {
							counts["2026-10-01"], counts["2026-09-30"] = 0, 2
						}
						if action == "relog" {
							counts["2026-10-01"] = 4
						}
						active := h.check(counts)
						if action == "chat_fix" {
							for _, it := range active {
								if it.PortionG == nil || *it.PortionG != 50 {
									t.Fatal("chat fix failed", it)
								}
							}
						}
						if action == "relog" {
							for _, row := range rows {
								copies := 0
								for id, it := range active {
									if id != row.RowKey && it.Item == row.Item && it.PortionG != nil && *it.PortionG == *row.PortionG*.5 {
										copies++
									}
								}
								if copies != 1 {
									t.Fatal("relog did not copy restored food", row)
								}
							}
						}
					}
					h.f.h.registry.closeEntry(h.f.b.ID)
					h.check(counts)
				})
			}
		}
	}
}

func TestRound32ButtonUndoBeforeRevert(t *testing.T) {
	for _, kind := range []turnproto.Kind{turnproto.AddKind, turnproto.FixKind, turnproto.MoveKind} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%v", kind, restart), func(t *testing.T) {
				h := round32New(t)
				seed := h.seed()
				changed := seed
				counts := map[string]int{"2026-10-01": 2}
				date := "2026-10-01"
				if kind != turnproto.AddKind {
					changed = h.chat(func(c ProtocolContext) []turnproto.Operation { return round32Targets(c, kind) })
				}
				if kind == turnproto.MoveKind {
					date = "2026-09-30"
					counts = map[string]int{date: 2}
				}
				h.check(counts)
				for _, row := range h.day(date).Items {
					requireCode(t, h.f.do("POST", "/fuel/undo", h.f.bt, map[string]any{"client_id": h.id(), "row_key": row.RowKey}), 200)
					counts[date]--
					h.check(counts)
				}
				if restart {
					h.f.h.registry.closeEntry(h.f.b.ID)
				}
				requireCode(t, h.f.do("POST", "/fuel/turn/"+changed.EntryID+"/revert", h.f.bt, map[string]any{"client_id": h.id()}), 409)
				h.check(counts)
				h.chat(func(ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "u", Kind: turnproto.UndoLastKind}}
				})
				h.check(counts)
			})
		}
	}
}

func TestRound32ExternalRevertedRows(t *testing.T) {
	for _, kind := range []turnproto.Kind{turnproto.FixKind, turnproto.MoveKind, turnproto.RemoveKind} {
		for _, action := range []string{"undo", "fix", "chat_remove", "chat_fix", "move", "relog"} {
			t.Run(string(kind)+"/"+action, func(t *testing.T) {
				h := round32New(t)
				svc, release := h.f.service(t, h.f.b.ID)
				data := map[string]any{"item": "pear", "portion_g": 100, "kcal": 100, "protein_g": 10, "carbs_g": 10, "fat_g": 2, "sat_fat_g": 1, "fiber_g": 2, "net_carbs_g": 8, "source": "other"}
				raw, _ := json.Marshal(data)
				err := svc.local.db.CommitLocal(context.Background(), nil, []sqlstore.LocalValue{{ID: "external-pear", Variable: svc.o.FoodVar, Date: "2026-10-01", At: time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC), Food: true, Raw: string(raw)}}, false)
				release()
				if err != nil {
					t.Fatal(err)
				}
				h.check(map[string]int{"2026-10-01": 1})
				changed := h.chat(func(c ProtocolContext) []turnproto.Operation { return round32Targets(c, kind) })
				h.revert(changed.EntryID)
				h.f.h.registry.closeEntry(h.f.b.ID)
				h.check(map[string]int{"2026-10-01": 1})
				row := h.day("2026-10-01").Items[0]
				if row.RowKey != "v:external-pear" {
					t.Fatal("changed external identity", row.RowKey)
				}
				counts := map[string]int{"2026-10-01": 1}
				switch action {
				case "undo", "fix":
					body := map[string]any{"client_id": h.id(), "row_key": row.RowKey}
					if action == "fix" {
						body["portion_g"] = 50
					}
					requireCode(t, h.f.do("POST", "/fuel/"+action, h.f.bt, body), 200)
					if action == "undo" {
						counts["2026-10-01"] = 0
					}
				default:
					h.chat(func(c ProtocolContext) []turnproto.Operation {
						switch action {
						case "chat_remove":
							return round32Targets(c, turnproto.RemoveKind)
						case "chat_fix":
							return round32Targets(c, turnproto.FixKind)
						case "move":
							return round32Targets(c, turnproto.MoveKind)
						default:
							it := c.Days.Items[0].Items
							for _, d := range c.Days.Items {
								if len(d.Items) > 0 {
									it = d.Items
								}
							}
							if len(it) != 1 {
								t.Fatal("missing external candidate")
							}
							return []turnproto.Operation{{OpID: "r", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: it[0].ItemID, Version: it[0].Version}, Scale: .5, When: turnproto.When{Date: c.Turn.Date}}}}
						}
					})
					if action == "chat_remove" {
						counts["2026-10-01"] = 0
					}
					if action == "move" {
						counts = map[string]int{"2026-09-30": 1}
					}
					if action == "relog" {
						counts["2026-10-01"] = 2
					}
				}
				active := h.check(counts)
				if action == "fix" || action == "chat_fix" {
					it := active[row.RowKey]
					if it.PortionG == nil || *it.PortionG != 50 {
						t.Fatal("external fix failed", it)
					}
				}
			})
		}
	}
}

func TestRound32UndoInstructions(t *testing.T) {
	for _, tc := range []struct{ name, text string }{{"long", ProtocolInstructions}, {"compact", ProtocolOptimizedInstructions}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, want := range []string{"ONLY to undo, revert or take back the last change itself.", "To delete or remove foods, even by pronoun, use remove with that entry's item IDs and guards."} {
				if !strings.Contains(tc.text, want) {
					t.Fatalf("missing instruction %q", want)
				}
			}
			if strings.Contains(tc.text, "when no food, amount or time is named") {
				t.Fatal("ambiguous undo instruction remains")
			}
		})
	}
}

func TestRound32RevertReplayAndReads(t *testing.T) {
	for _, kind := range []turnproto.Kind{turnproto.AddKind, turnproto.FixKind, turnproto.MoveKind, turnproto.RemoveKind} {
		t.Run(string(kind), func(t *testing.T) {
			h := round32New(t)
			seed := h.seed()
			changed := seed
			if kind != turnproto.AddKind {
				changed = h.chat(func(c ProtocolContext) []turnproto.Operation { return round32Targets(c, kind) })
			}
			before := map[string]int{}
			for _, date := range []string{"2026-10-01", "2026-09-30"} {
				before[date] = h.day(date).Snapshot.Revision
			}
			cid := h.id()
			path := "/fuel/turn/" + changed.EntryID + "/revert"
			body := map[string]any{"client_id": cid}
			first := h.f.do("POST", path, h.f.bt, body)
			requireCode(t, first, 200)
			counts := map[string]int{"2026-10-01": 2}
			if kind == turnproto.AddKind {
				counts["2026-10-01"] = 0
			}
			h.check(counts)
			after := map[string]int{}
			for date, revision := range before {
				after[date] = h.day(date).Snapshot.Revision
				touched := date == "2026-10-01" || kind == turnproto.MoveKind
				if touched && after[date] <= revision {
					t.Fatalf("%s revision did not advance: %d -> %d", date, revision, after[date])
				}
			}
			h.f.h.registry.closeEntry(h.f.b.ID)
			second := h.f.do("POST", path, h.f.bt, body)
			requireCode(t, second, 200)
			if first.Body.String() != second.Body.String() {
				t.Fatal("revert replay changed")
			}
			original := h.f.do("POST", "/fuel/log", h.f.bt, map[string]any{"client_id": "round32-1", "text": "round32-1"})
			requireCode(t, original, 200)
			got := decode[LogResponse](t, original)
			if protocolHash(got) != protocolHash(seed) {
				t.Fatal("original receipt replay changed")
			}
			requireCode(t, h.f.do("POST", path, h.f.bt, map[string]any{"client_id": h.id()}), 409)
			svc, release := h.f.service(t, h.f.b.ID)
			defer release()
			events := map[string]string{}
			for _, stream := range []string{"journal", "feed", "idem"} {
				raw, err := svc.local.db.LocalEvents(context.Background(), stream)
				if err != nil {
					t.Fatal(err)
				}
				events[stream] = protocolHash(raw)
			}
			h.check(counts)
			requireCode(t, h.f.do("GET", "/fuel/entry/"+seed.EntryID, h.f.bt, nil), 200)
			for date, revision := range after {
				if h.day(date).Snapshot.Revision != revision {
					t.Fatal("restart or replay changed revision")
				}
			}
			for stream, want := range events {
				raw, err := svc.local.db.LocalEvents(context.Background(), stream)
				if err != nil || protocolHash(raw) != want {
					t.Fatalf("read wrote %s: %v", stream, err)
				}
			}
		})
	}
}
