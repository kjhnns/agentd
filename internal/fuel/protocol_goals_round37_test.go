package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// Review 15, medium: at 2026-01-01 01:00 UTC an account on UTC pasted a
// document with tz Etc/GMT+12 and birth_year 2008. The scan (account year
// 2026) saw an adult, the candidate check (still 2025 there) saw a minor, and
// nothing was stored; a later energy save without a profile passed.
func TestGoalsBirthYearEvidenceUsesTheEarliestYear(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Time
		want int
	}{
		{"new year in UTC, old year at UTC-12", time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC), 2025},
		{"the last zone has left the old year", time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), 2026},
		{"mid year", time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC), 2026},
		{"late on 31 December in UTC+14", time.Date(2025, 12, 31, 10, 30, 0, 0, time.UTC), 2025},
	} {
		if got := protocolEarliestYear(tc.at); got != tc.want {
			t.Fatalf("%s: year %d, want %d", tc.name, got, tc.want)
		}
	}
	for _, source := range []string{"PUT", "chat"} {
		t.Run(source, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Set(time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC))
			base := c7PutGoals(t, h, `{"schema":"fuel.goals/1","tz":"UTC"}`, nil, 200)
			abs := 2000.0
			doc := goals.Doc{Schema: goals.Schema, TZ: "Etc/GMT+12", Profile: &goals.Profile{BirthYear: gp(2008)},
				Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: &abs}, Period: "day"}}}
			raw, _ := json.Marshal(doc)
			if source == "PUT" {
				rev, _ := json.Marshal(base.Revision)
				rec := h.do("PUT", "/fuel/goals", strings.NewReader(fmt.Sprintf(`{"goals":%s,"base_revision":%s}`, raw, rev)), "application/json")
				if rec.Code == 200 {
					t.Fatalf("a document of a 17 year old with energy was saved: %s", rec.Body)
				}
			} else {
				goalRun(t, h, "paste", string(raw), goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { return turnproto.GoalsAnswer{} }))
			}
			if !round21Safety(t, h).Ineligible {
				t.Fatal("the under-18 evidence was not stored")
			}
			// The later save without a profile must not pass.
			_, revision, err := h.svc.consumerGoals(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			rev, _ := json.Marshal(revision)
			rec := h.do("PUT", "/fuel/goals", strings.NewReader(fmt.Sprintf(`{"goals":{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]},"base_revision":%s}`, rev)), "application/json")
			if rec.Code == 200 {
				t.Fatalf("energy was saved for an account with under-18 evidence: %s", rec.Body)
			}
		})
	}
}

// Review 16: (1) an invalid UTF-8 byte in a string made the scan give no
// evidence while the decoders accepted the document, and with an incomplete
// basis the PUT saved energy for birth_year 2010; (2) at 2026-01-01 01:00 UTC
// birth_year 2026 was outside the scan's admissible years (2025 at UTC-12).
func TestGoalsPutRefusesInvalidUTF8AndNewbornYear(t *testing.T) {
	t.Run("invalid UTF-8", func(t *testing.T) {
		h := newConsumerHarness(t)
		body := "{\"goals\":{\"schema\":\"fuel.goals/1\",\"notes\":\"a\xffb\",\"profile\":{\"birth_year\":2010},\"targets\":[{\"metric\":\"kcal\",\"kind\":\"cap\",\"value\":{\"abs\":2000}}]},\"base_revision\":null}"
		rec := h.do("PUT", "/fuel/goals", strings.NewReader(body), "application/json")
		if rec.Code == 200 {
			t.Fatalf("a body with invalid UTF-8 was saved: %s", rec.Body)
		}
		if raw, _, err := h.svc.consumerGoals(context.Background()); err != nil || raw != nil {
			t.Fatalf("goals stored: %+v %v", raw, err)
		}
	})
	t.Run("newborn year at the boundary", func(t *testing.T) {
		h := newConsumerHarness(t)
		h.clk.Set(time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC))
		body := `{"goals":{"schema":"fuel.goals/1","tz":"UTC","profile":{"birth_year":2026},"targets":[{"metric":"kcal","kind":"cap","value":{"abs":2000}}]},"base_revision":null}`
		rec := h.do("PUT", "/fuel/goals", strings.NewReader(body), "application/json")
		if rec.Code == 200 {
			t.Fatalf("energy for birth_year 2026 was saved: %s", rec.Body)
		}
		if !round21Safety(t, h).Ineligible {
			t.Fatal("the under-18 evidence was not stored")
		}
	})
	at := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	if protocolEarliestYear(at) != 2025 || protocolLatestYear(at) != 2026 {
		t.Fatalf("years at the boundary: %d %d", protocolEarliestYear(at), protocolLatestYear(at))
	}
	if mid := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC); protocolEarliestYear(mid) != 2026 || protocolLatestYear(mid) != 2026 {
		t.Fatal("mid year both are the same year")
	}
}

// Review 17: a multipart goals turn can carry text with an invalid UTF-8 byte.
// The scan read nothing from it while the paste decoder accepted the document
// (birth_year 2010), so a proposal was made and no flag was stored.
func TestGoalsTurnRefusesTextThatIsNotUTF8(t *testing.T) {
	h := newConsumerHarness(t)
	text := "{\"schema\":\"fuel.goals/1\",\"profile\":{\"birth_year\":2010},\"notes\":\"a\xffb\"}"
	req := executorRequest(h, "bad-utf8", text)
	req.Context.Turn.Mode = "goals"
	calls := 0
	tr := goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { calls++; return turnproto.GoalsAnswer{} })
	_, err := RunProtocolTurn(context.Background(), h.svc, ProtocolTurnRequest{Request: req, Transport: tr})
	if err == nil {
		t.Fatal("a goals turn with invalid UTF-8 text was accepted")
	}
	if calls != 0 {
		t.Fatalf("the model was called %d times for a refused request", calls)
	}
	if raw, _, err := h.svc.consumerGoals(context.Background()); err != nil || raw != nil {
		t.Fatalf("goals stored: %+v %v", raw, err)
	}
	if proposal, err := h.svc.local.db.LocalMeta(context.Background(), goalProposalKey); err != nil || proposal != "" {
		t.Fatalf("a proposal was stored: %q %v", proposal, err)
	}
	// The same document with valid bytes is evidence, as before.
	valid := `{"schema":"fuel.goals/1","profile":{"birth_year":2010},"notes":"ab"}`
	goalRun(t, h, "valid", valid, goalFake(t, func(ProtocolGoalsContext) turnproto.GoalsAnswer { return turnproto.GoalsAnswer{} }))
	if !round21Safety(t, h).Ineligible {
		t.Fatal("valid minor evidence was not stored")
	}
}
