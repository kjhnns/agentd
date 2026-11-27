package fuel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func assertUndoOffer(t *testing.T, blocks []Block, turnID string, want bool) {
	t.Helper()
	count := 0
	for _, block := range blocks {
		if block.Type == "undo" {
			count++
			if block.TurnID != turnID {
				t.Fatalf("undo targets %q, want %q", block.TurnID, turnID)
			}
		}
	}
	if (count == 1) != want || count > 1 {
		t.Fatalf("turn %s has %d undo offers, want present=%v", turnID, count, want)
	}
	if got := strings.Contains(renderTelegram(blocks), "Undo: /undo"); got != want {
		t.Fatalf("Telegram undo offer=%v, want %v", got, want)
	}
}

func TestRevertedTurnStillOffersUndo(t *testing.T) {
	h := round32New(t)
	h.next = func(c ProtocolContext) []turnproto.Operation {
		food := executorFood("skyr")
		food.PortionG = gp(200.0)
		return []turnproto.Operation{executorAdd(c, food, "add")}
	}
	request := map[string]any{"client_id": "undo-offer-skyr", "text": "200 g skyr"}
	logged := h.f.do("POST", "/fuel/log", h.f.bt, request)
	requireCode(t, logged, 200)
	original := append([]byte(nil), logged.Body.Bytes()...)
	first := decode[LogResponse](t, logged)
	assertUndoOffer(t, first.Blocks, first.EntryID, true)
	if len(first.Items) != 1 || first.Items[0].Undone {
		t.Fatalf("logged items: %+v", first.Items)
	}
	second := h.chat(func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("apple"), "add")}
	})
	check := func(t *testing.T, reverted bool) {
		t.Helper()
		feed := h.f.do("GET", "/fuel/feed", h.f.bt, nil)
		requireCode(t, feed, 200)
		page := decode[struct {
			Items []feedOut `json:"items"`
		}](t, feed)
		for _, turn := range []LogResponse{first, second} {
			undone := reverted && turn.EntryID == first.EntryID
			found := false
			for _, item := range page.Items {
				if item.Role != "fuel" || item.EntryID == nil || *item.EntryID != turn.EntryID {
					continue
				}
				found = true
				assertUndoOffer(t, item.Blocks, turn.EntryID, !undone)
				if len(item.Items) != 1 || item.Items[0].Undone != undone {
					t.Fatalf("feed items: %+v, want undone=%v", item.Items, undone)
				}
			}
			if !found {
				t.Fatalf("turn %s missing from feed", turn.EntryID)
			}
			response := h.f.do("GET", "/fuel/entry/"+turn.EntryID, h.f.bt, nil)
			requireCode(t, response, 200)
			entry := decode[entryResponse](t, response)
			assertUndoOffer(t, entry.Blocks, turn.EntryID, !undone)
			if len(entry.Items) != 1 || entry.Items[0].Undone != undone {
				t.Fatalf("entry items: %+v, want undone=%v", entry.Items, undone)
			}
		}
		for _, item := range h.day("").Items {
			if reverted && item.ItemID != nil && *item.ItemID == first.Items[0].ItemID {
				t.Fatal("reverted skyr remains in day")
			}
		}
	}
	check(t, false)
	revert := h.f.do("POST", "/fuel/turn/"+first.EntryID+"/revert", h.f.bt, map[string]any{"client_id": "undo-offer-revert"})
	requireCode(t, revert, 200)
	reverted := decode[LogResponse](t, revert)
	assertUndoOffer(t, reverted.Blocks, reverted.EntryID, false)
	for _, phase := range []string{"after revert", "after restart"} {
		t.Run(phase, func(t *testing.T) {
			if phase == "after restart" {
				h.f.h.registry.closeEntry(h.f.b.ID)
			}
			check(t, true)
			replay := h.f.do("POST", "/fuel/log", h.f.bt, request)
			requireCode(t, replay, 200)
			if !bytes.Equal(replay.Body.Bytes(), original) {
				t.Fatalf("stored replay changed: %s", replay.Body)
			}
			assertUndoOffer(t, decode[LogResponse](t, replay).Blocks, first.EntryID, true)
			check(t, true)
		})
	}
	requireCode(t, h.f.do("POST", "/fuel/turn/"+first.EntryID+"/revert", h.f.bt, map[string]any{"client_id": "undo-offer-again"}), 409)
}

func TestUndoOfferRemainsAfterAffectedItemChanges(t *testing.T) {
	h := round32New(t)
	first := h.chat(func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("skyr"), "add")}
	})
	h.chat(func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorFix(c, executorTarget(t, c, "skyr"), "portion_g", 200, nil)}
	})
	requireCode(t, h.f.do("POST", "/fuel/turn/"+first.EntryID+"/revert", h.f.bt, map[string]any{"client_id": "undo-offer-conflict"}), 409)
	entry := h.f.do("GET", "/fuel/entry/"+first.EntryID, h.f.bt, nil)
	requireCode(t, entry, 200)
	assertUndoOffer(t, decode[entryResponse](t, entry).Blocks, first.EntryID, true)
	feed := h.f.do("GET", "/fuel/feed", h.f.bt, nil)
	requireCode(t, feed, 200)
	page := decode[struct {
		Items []feedOut `json:"items"`
	}](t, feed)
	for _, item := range page.Items {
		if item.Role == "fuel" && item.EntryID != nil && *item.EntryID == first.EntryID {
			assertUndoOffer(t, item.Blocks, first.EntryID, true)
			return
		}
	}
	t.Fatal("original turn missing from feed")
}

func TestProtocolRendererSuppressesRevertedUndoOffer(t *testing.T) {
	receipt, current := replyFixture(t)
	food := executorFood("skyr")
	receipt.Changes = []ProtocolChange{{Kind: turnproto.AddKind, After: &food}}
	assertUndoOffer(t, replyRender(t, receipt, current).Log.Blocks, receipt.TurnID, true)
	current.Reverted = true
	out := replyRender(t, receipt, current)
	assertUndoOffer(t, out.Log.Blocks, receipt.TurnID, false)
	assertUndoOffer(t, out.Entry.Blocks, receipt.TurnID, false)
}

func TestRevertedUndoOfferRecoveryBeforeReplyProjection(t *testing.T) {
	for _, mode := range []string{"unprojected", "legacy finalization"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("skyr"), "add")}
			}, &calls)
			req := executorRequest(h, "undo-recovery-log", "100 g skyr")
			// Stop after the food commit, before publishing its reply.
			result := executorRun(t, e, req)
			turn, err := e.Store.GetTurn(ctx, result.TurnID)
			if err != nil || turn.Receipt == nil || turn.Receipt.ProjectedAt != nil {
				t.Fatalf("expected an unprojected receipt: %+v, %v", turn.Receipt, err)
			}
			if old, ok := h.svc.idem.Get(req.ClientID); ok && len(old.Response) > 0 {
				t.Fatal("reply was already stored")
			}
			if mode == "legacy finalization" {
				// Model the older server's finalization before receipt projection.
				old := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt)).Log
				raw, err := json.Marshal(old)
				if err != nil {
					t.Fatal(err)
				}
				idem, err := json.Marshal(idemRec{ClientID: req.ClientID, Hash: result.Receipt.Entry.ReqHash,
					Kind: "log", EntryID: result.TurnID, At: h.clk.Now(), Status: 200, Response: raw})
				if err != nil {
					t.Fatal(err)
				}
				if err := h.svc.local.db.CommitLocal(ctx, []sqlstore.LocalEvent{{Stream: "idem", Data: idem}}, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.revert(ctx, result.TurnID, "undo-recovery-revert"); err != nil {
				t.Fatal(err)
			}
			h.restart()
			h.svc.Stop()
			e.Service = h.svc
			out, err := PollProtocolTurn(ctx, h.svc, result.TurnID)
			if err != nil {
				t.Fatal(err)
			}
			assertUndoOffer(t, out.Entry.Blocks, result.TurnID, false)
			// Check the newly stored reply too, before the current poll filter.
			assertUndoOffer(t, out.Log.Blocks, result.TurnID, false)
			if len(out.Entry.Items) != 1 || !out.Entry.Items[0].Undone {
				t.Fatalf("recovered items: %+v", out.Entry.Items)
			}
			stored := append([]byte(nil), out.LogJSON...)
			for i := 0; i < 2; i++ {
				if i == 1 {
					h.restart()
					h.svc.Stop()
					e.Service = h.svc
				}
				replay := executorRun(t, e, req)
				response, err := e.protocolTurnResponse(ctx, replay)
				if err != nil || !replay.Replay || !bytes.Equal(response.LogJSON, stored) || calls != 1 {
					t.Fatalf("recovery replay changed: calls=%d, replay=%v, err=%v", calls, replay.Replay, err)
				}
			}
		})
	}
}

func assertAccountUndoOffer(t *testing.T, f *accountFixture, token, turnID string, undone bool) {
	t.Helper()
	response := f.do("GET", "/fuel/entry/"+turnID, token, nil)
	requireCode(t, response, 200)
	entry := decode[entryResponse](t, response)
	assertUndoOffer(t, entry.Blocks, turnID, !undone)
	if len(entry.Items) != 1 || entry.Items[0].Undone != undone {
		t.Fatalf("entry items: %+v, want undone=%v", entry.Items, undone)
	}
	feed := f.do("GET", "/fuel/feed", token, nil)
	requireCode(t, feed, 200)
	page := decode[struct {
		Items []feedOut `json:"items"`
	}](t, feed)
	for _, item := range page.Items {
		if item.Role == "fuel" && item.EntryID != nil && *item.EntryID == turnID {
			assertUndoOffer(t, item.Blocks, turnID, !undone)
			if len(item.Items) != 1 || item.Items[0].Undone != undone {
				t.Fatalf("feed items: %+v, want undone=%v", item.Items, undone)
			}
			return
		}
	}
	t.Fatal("original turn missing from feed")
}

func TestRevertedUndoOfferThroughChatIngress(t *testing.T) {
	h := round32New(t)
	first := h.chat(func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("skyr"), "add")}
	})
	assertAccountUndoOffer(t, h.f, h.f.bt, first.EntryID, false)
	h.next = round34Undo
	response := h.f.do("POST", "/fuel/log", h.f.bt, map[string]any{"client_id": "undo-offer-chat", "text": "undo that"})
	requireCode(t, response, 200)
	undo := decode[LogResponse](t, response)
	assertUndoOffer(t, undo.Blocks, undo.EntryID, false)
	assertAccountUndoOffer(t, h.f, h.f.bt, first.EntryID, true)
	h.f.h.registry.closeEntry(h.f.b.ID)
	assertAccountUndoOffer(t, h.f, h.f.bt, first.EntryID, true)
}

func TestRevertedUndoOfferThroughTelegramIngress(t *testing.T) {
	calls := 0
	tr := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("skyr"), "add")}
	}, &calls)
	f, _, api, send := round20Telegram(t, tr)
	send(tgJoe, 1, "100 g skyr")
	feed := f.do("GET", "/fuel/feed", f.at, nil)
	requireCode(t, feed, 200)
	page := decode[struct {
		Items []feedOut `json:"items"`
	}](t, feed)
	turnID := ""
	for _, item := range page.Items {
		if item.Role == "fuel" && item.EntryID != nil {
			turnID = *item.EntryID
		}
	}
	if turnID == "" {
		t.Fatal("Telegram log missing from feed")
	}
	assertAccountUndoOffer(t, f, f.at, turnID, false)
	texts := api.sentTexts()
	if len(texts) == 0 || !strings.Contains(texts[len(texts)-1], "Undo: /undo") {
		t.Fatalf("missing initial Telegram offer: %v", texts)
	}
	send(tgJoe, 2, "/undo")
	texts = api.sentTexts()
	last := texts[len(texts)-1]
	if calls != 1 || !strings.Contains(last, "Removed skyr") || strings.Contains(last, "Undo: /undo") {
		t.Fatalf("Telegram undo: calls=%d, reply=%s", calls, last)
	}
	assertAccountUndoOffer(t, f, f.at, turnID, true)
	f.h.registry.closeEntry(f.a.ID)
	assertAccountUndoOffer(t, f, f.at, turnID, true)
}

func TestRevertCommitAcknowledgementPreservesUndoOfferState(t *testing.T) {
	for _, phase := range []string{"before commit", "after commit"} {
		t.Run(phase, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("skyr"), "add")}
			}, &calls)
			logged := executorRun(t, e, executorRequest(h, "undo-ack-log", "100 g skyr"))
			if _, err := e.protocolTurnResponse(context.Background(), logged); err != nil {
				t.Fatal(err)
			}
			check := func(undone bool) {
				t.Helper()
				entry := decode[entryResponse](t, c7Request(t, h, "GET", "/fuel/entry/"+logged.TurnID, "", 200))
				assertUndoOffer(t, entry.Blocks, logged.TurnID, !undone)
				if len(entry.Items) != 1 || entry.Items[0].Undone != undone {
					t.Fatalf("entry items: %+v, want undone=%v", entry.Items, undone)
				}
				feed := decode[struct {
					Items []feedOut `json:"items"`
				}](t, c7Request(t, h, "GET", "/fuel/feed", "", 200))
				found := false
				for _, item := range feed.Items {
					if item.Role == "fuel" && item.EntryID != nil && *item.EntryID == logged.TurnID {
						found = true
						assertUndoOffer(t, item.Blocks, logged.TurnID, !undone)
						if len(item.Items) != 1 || item.Items[0].Undone != undone {
							t.Fatalf("feed items: %+v, want undone=%v", item.Items, undone)
						}
					}
				}
				if !found {
					t.Fatal("logged turn missing from feed")
				}
			}
			check(false)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			committed := phase == "after commit"
			e.revertCommit = func(ctx context.Context, conn *sql.Conn) error {
				if committed {
					if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
						t.Fatal(err)
					}
				}
				cancel()
				return ctx.Err()
			}
			reverted, err := e.revert(ctx, logged.TurnID, "undo-ack-revert")
			if committed && err != nil || !committed && !errors.Is(err, context.Canceled) {
				t.Fatalf("revert: committed=%v, err=%v", committed, err)
			}
			check(committed)
			if !committed {
				if h.svc.protocolTurnReverted(logged.TurnID) {
					t.Fatal("published an uncommitted revert")
				}
				return
			}
			if _, ok := h.svc.journal.Entry(reverted.TurnID); !ok {
				t.Fatal("committed revert journal was not published")
			}
			stored, err := e.protocolTurnResponse(context.Background(), reverted)
			if err != nil {
				t.Fatal(err)
			}
			for _, stale := range []bool{false, true} {
				if stale {
					// Model a set left stale by an older server's lost acknowledgement.
					h.svc.feed.mu.Lock()
					delete(h.svc.feed.revertedTurns, logged.TurnID)
					h.svc.feed.mu.Unlock()
				}
				replay := c7Request(t, h, "POST", "/fuel/turn/"+logged.TurnID+"/revert", `{"client_id":"undo-ack-revert"}`, 200)
				if !bytes.Equal(replay.Body.Bytes(), stored.LogJSON) {
					t.Fatalf("revert replay changed: %s", replay.Body)
				}
				check(true)
			}
		})
	}
}
