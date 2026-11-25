package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// These tables follow the Swift decoders, not Go response structs.
// See docs/specs/2026-11-build57-required-fields.md for optional screen data.
// A ? allows an absent or null key. [] visits every array element.
// A * visits dictionary values. @key=value selects a tagged object.
type compat57Field struct {
	path string
	kind string
}

type compat57Table []compat57Field

func compat57Join(tables ...compat57Table) compat57Table {
	var out compat57Table
	for _, table := range tables {
		out = append(out, table...)
	}
	return out
}

func compat57Under(path string, table compat57Table) compat57Table {
	out := make(compat57Table, len(table))
	for i, f := range table {
		out[i] = compat57Field{path + "." + f.path, f.kind}
	}
	return out
}

// Models.swift: Macro, NextAction, Weight, BodyFat, Week and Streaks.
var compat57Macro = compat57Table{
	{"key", "string"}, {"label", "string"}, {"unit", "string"},
	{"kind", "string"}, {"consumed", "number"}, {"unknown_rows", "integer"},
	{"status", "string"}, {"target?", "number"}, {"pace_target_now?", "number"},
}
var compat57NextAction = compat57Table{
	{"key", "string"}, {"grams", "number"}, {"by", "string"}, {"text", "string"},
}
var compat57Weight = compat57Table{
	{"points", "array"}, {"points.[].date", "string"}, {"points.[].kg", "number"},
	{"avg7_kg?", "number"}, {"delta7_kg?", "number"},
}
var compat57BodyFat = compat57Table{
	{"points", "array"}, {"points.[].date", "string"}, {"points.[].pct", "number"},
	{"latest_pct?", "number"}, {"latest_date?", "string"},
}
var compat57WeekSummary = compat57Table{
	{"strength_sessions", "integer"}, {"strength_target", "integer"},
	{"runs", "integer"}, {"run_km", "number"}, {"strava_as_of?", "string"},
}
var compat57Streaks = compat57Table{
	{"protein_g", "integer"}, {"sat_fat_g", "integer"}, {"fiber_g", "integer"},
}

// GET /fuel/snapshot: Snapshot in Models.swift. V7 is a separate tolerant decode.
var compat57Snapshot = compat57Join(compat57Table{
	{"revision", "integer"}, {"as_of", "string"}, {"data_as_of", "string"},
	{"date", "string"}, {"day_type", "string"}, {"macros", "array"},
	{"day_score", "object"}, {"day_score.hit", "integer"}, {"day_score.of", "integer"},
	{"week", "object"}, {"weight", "object"}, {"body_fat", "object"},
	{"streaks", "object"}, {"missing", "array"}, {"missing.[]", "string"},
	{"next_action?", "object"}, {"intake?", "array"},
}, compat57Under("macros.[]", compat57Macro),
	compat57Under("next_action?", compat57NextAction),
	compat57Under("week", compat57WeekSummary), compat57Under("weight", compat57Weight),
	compat57Under("body_fat", compat57BodyFat), compat57Under("streaks", compat57Streaks),
	compat57Under("intake?.[]", compat57Macro))

// Models.swift: every MacroValues member is optional, including kcal.
var compat57MacroValues = compat57Table{
	{"kcal?", "number"}, {"protein_g?", "number"}, {"carbs_g?", "number"},
	{"net_carbs_g?", "number"}, {"fat_g?", "number"}, {"sat_fat_g?", "number"},
	{"fiber_g?", "number"}, {"volume_ml?", "number"},
	{"caffeine_mg?", "number"}, {"alcohol_g?", "number"},
}
var compat57Unit = compat57Table{
	{"label", "string"}, {"plural", "string"}, {"g?", "number"}, {"ml?", "number"},
}
var compat57Association = compat57Join(compat57Table{
	{"spread_id?", "string"}, {"dish_id?", "string"},
	{"unit?", "object"}, {"unit_count?", "number"},
}, compat57Under("unit?", compat57Unit))
var compat57Item = compat57Join(compat57Table{
	{"item_id", "string"}, {"item", "string"}, {"portion_basis", "string"},
	{"needs_fraction", "boolean"}, {"undone", "boolean"}, {"effective", "object"},
	{"actions", "array"}, {"actions.[]", "string"},
	{"value_id?", "string"}, {"portion_g?", "number"}, {"fraction?", "number"},
	{"kind?", "string"}, {"check?", "string"}, {"levers?", "object"},
}, compat57MacroValues, compat57Under("effective", compat57MacroValues), compat57Association)

// Spread.swift: Spread, Dish and Unit. MacroValues has no required members.
var compat57Spread = compat57Join(compat57Table{
	{"spread_id", "string"}, {"created_at", "string"}, {"title", "string"},
	{"photo_ids", "array"}, {"photo_ids.[]", "string"}, {"entry_id?", "string"},
	{"dishes", "array"}, {"dishes.[].dish_id", "string"}, {"dishes.[].name", "string"},
	{"dishes.[].kind", "string"}, {"dishes.[].photo_index", "integer"},
	{"dishes.[].unit", "object"}, {"dishes.[].per_unit", "object"},
	{"dishes.[].x?", "number"}, {"dishes.[].y?", "number"}, {"dishes.[].levers?", "object"},
}, compat57Under("dishes.[].unit", compat57Unit),
	compat57Under("dishes.[].per_unit", compat57MacroValues))

// Models.swift: Block and WidgetBlock select their required payload by tag.
var compat57Block = compat57Join(compat57Table{
	{"type", "string"}, {"@type=text.text", "string"}, {"@type=spread.spread", "object"},
	{"@type=widget.widget", "string"}, {"@type=widget.as_of", "string"},
	{"@type=widget.revision", "integer"}, {"@type=widget.date", "string"},
	{"@type=widget.@widget=macros_today.data", "object"},
	{"@type=widget.@widget=macros_today.data.macros", "array"},
	{"@type=widget.@widget=macros_today.data.added", "object"},
	{"@type=widget.@widget=macros_today.data.added.*", "number|null"},
	{"@type=widget.@widget=next_action.data?", "object"},
	{"@type=widget.@widget=weight_trend.data", "object"},
	{"@type=widget.@widget=body_fat_trend.data", "object"},
	{"@type=widget.@widget=week.data", "object"},
	{"@type=widget.@widget=streaks.data", "object"},
	{"@type=widget.@widget=fluids.data", "array"},
}, compat57Under("@type=spread.spread", compat57Spread),
	compat57Under("@type=widget.@widget=macros_today.data.macros.[]", compat57Macro),
	compat57Under("@type=widget.@widget=next_action.data?", compat57NextAction),
	compat57Under("@type=widget.@widget=weight_trend.data", compat57Weight),
	compat57Under("@type=widget.@widget=body_fat_trend.data", compat57BodyFat),
	compat57Under("@type=widget.@widget=week.data", compat57WeekSummary),
	compat57Under("@type=widget.@widget=streaks.data", compat57Streaks),
	compat57Under("@type=widget.@widget=fluids.data.[]", compat57Macro))

// POST /fuel/log, /fuel/relog and spread tap/apply: LogResponse in Models.swift.
var compat57Log = compat57Join(compat57Table{
	{"status", "string"}, {"entry_id", "string"}, {"intent", "string"},
	{"photo_ids", "array"}, {"photo_ids.[]", "string"}, {"items", "array"},
	{"blocks", "array"}, {"snapshot", "object"}, {"transcript?", "string"},
	{"counts?", "object"}, {"counts?.*", "number"}, {"latency_ms?", "object"},
	{"latency_ms?.upload", "integer"}, {"latency_ms?.asr", "integer"},
	{"latency_ms?.model", "integer"}, {"latency_ms?.write", "integer"}, {"latency_ms?.total", "integer"},
}, compat57Under("items.[]", compat57Item), compat57Under("blocks.[]", compat57Block),
	compat57Under("snapshot", compat57Snapshot))

// POST /fuel/fix, /fuel/fraction, /fuel/undo and recalibration/revert: MutationResponse.
// Item decoding is swallowed by Swift; protect a present item from losing its card.
var compat57Mutation = compat57Join(compat57Table{
	{"snapshot", "object"}, {"blocks?", "array"}, {"item?", "object"},
}, compat57Under("snapshot", compat57Snapshot), compat57Under("blocks?.[]", compat57Block),
	compat57Under("item?", compat57Item))
var compat57PendingMutation = compat57Table{{"status", "string"}, {"entry_id?", "string"}}

// GET /fuel/entry/{id}: EntryResponse in Models.swift.
var compat57Entry = compat57Join(compat57Table{
	{"status", "string"}, {"entry_id", "string"}, {"items", "array"},
	{"blocks", "array"}, {"snapshot", "object"}, {"photo_ids?", "array"}, {"photo_ids?.[]", "string"},
}, compat57Under("items.[]", compat57Item), compat57Under("blocks.[]", compat57Block),
	compat57Under("snapshot", compat57Snapshot))

// GET /fuel/day: DayPage and DayRow in Day.swift. The server uses items, not rows.
var compat57Day = compat57Join(compat57Table{
	{"date?", "string"}, {"items?", "array"}, {"items?.[].row_key", "string"},
	{"items?.[].item", "string"}, {"snapshot?", "object"},
}, compat57Under("items?.[]", compat57Association), compat57Under("snapshot?", compat57Snapshot))

// GET /fuel/week: WeekPage, WeekPeriod, WeekBudget and DayCell in Week.swift.
var compat57Period = compat57Table{
	{"from", "string"}, {"to", "string"}, {"budgets", "array"},
	{"budgets.[].key", "string"}, {"budgets.[].consumed", "number"},
	{"budgets.[].days", "array"}, {"budgets.[].days.[].date", "string"},
}
var compat57Week = compat57Join(compat57Table{
	{"as_of", "string"}, {"date", "string"}, {"today", "string"},
	{"week", "object"}, {"last7", "object"}, {"data_as_of?", "string"},
}, compat57Under("week", compat57Period), compat57Under("last7", compat57Period))

// GET /fuel/feed: FeedPage and FeedItem in Models.swift, rendered by Feed.swift.
var compat57Feed = compat57Join(compat57Table{
	{"items", "array"}, {"items.[].id", "string"}, {"items.[].at", "string"},
	{"items.[].role", "string"}, {"items.[].photo_ids?", "array"},
	{"items.[].photo_ids?.[]", "string"}, {"items.[].items?", "array"},
	{"items.[].blocks?", "array"}, {"items.[].text?", "string"},
	{"items.[].entry_id?", "string"}, {"items.[].intent_hint?", "string"},
	{"items.[].intent?", "string"}, {"items.[].via?", "string"}, {"next_before?", "string"},
}, compat57Under("items.[].items?.[]", compat57Item), compat57Under("items.[].blocks?.[]", compat57Block))

// GET /fuel/recent: RecentPage and RecentItem in Models.swift.
var compat57RecentItem = compat57Join(compat57Table{
	{"key", "string"}, {"item", "string"}, {"last_eaten_at", "string"},
	{"times?", "integer"}, {"macros?", "object"},
}, compat57Under("macros?", compat57MacroValues), compat57Association)
var compat57Recent = compat57Join(compat57Table{{"items?", "array"}},
	compat57Under("items?.[]", compat57RecentItem))

// GET /fuel/frequent: APIClient.frequent.Page and FrequentMeal in Frequent.swift.
var compat57Frequent = compat57Join(compat57Table{
	{"items", "array"}, {"items.[].key", "string"}, {"items.[].times", "integer"},
	{"items.[].last_eaten_at", "string"}, {"items.[].items", "array"},
}, compat57Under("items.[].items.[]", compat57RecentItem))

// GET /fuel/spread/{id} and /fuel/spreads: SpreadWithCounts and SpreadsPage.
var compat57SpreadWithCounts = compat57Join(compat57Table{
	{"spread", "object"}, {"counts", "object"}, {"counts.*", "number"},
}, compat57Under("spread", compat57Spread))
var compat57Spreads = compat57Join(compat57Table{{"spreads", "array"}},
	compat57Under("spreads.[]", compat57SpreadWithCounts))

// GET /fuel/records: RecordsPage and FuelRecord in Records.swift.
var compat57Records = compat57Table{
	{"type", "string"}, {"records?", "array"}, {"records?.[].record_id", "string"},
	{"records?.[].type", "string"}, {"records?.[].measured_at", "string"}, {"records?.[].data", "object"},
	{"records?.[].pending?", "boolean"}, {"records?.[].data.systolic_mmhg?", "integer"},
	{"records?.[].data.diastolic_mmhg?", "integer"}, {"records?.[].data.pulse_bpm?", "integer"},
	{"records?.[].data.context?", "string"}, {"records?.[].data.category?", "string"},
	{"records?.[].data.present?", "boolean"}, {"records?.[].data.waist_cm?", "number"},
	{"records?.[].data.note?", "string"},
}

// Records.swift: record and void decode failures are caught by RecordState.
// Check present objects too, so polling does not silently lose their state.
var compat57Record = compat57Table{
	{"record_id", "string"}, {"type", "string"}, {"measured_at", "string"},
	{"data", "object"}, {"pending?", "boolean"},
	{"data.systolic_mmhg?", "integer"}, {"data.diastolic_mmhg?", "integer"},
	{"data.pulse_bpm?", "integer"}, {"data.context?", "string"},
	{"data.category?", "string"}, {"data.present?", "boolean"},
	{"data.waist_cm?", "number"}, {"data.note?", "string"},
}
var compat57RecordState = compat57Join(compat57Table{
	{"status", "string"}, {"void?", "object"}, {"void?.status", "string"},
	{"record?", "object"},
}, compat57Under("record?", compat57Record))

// RecordResponse tolerates missing fields but needs status to finish a save.
var compat57RecordResponse = compat57Join(compat57Table{
	{"status?", "string"}, {"record_id?", "string"}, {"record?", "object"},
	{"review?", "object"}, {"review?.text", "string"},
	{"review?.set_by?", "string"}, {"review?.set_on?", "string"},
}, compat57Under("record?", compat57Record))

// APIClient.send uses APIErrorBody in Models.swift for every non-2xx answer.
var compat57Error = compat57Table{
	{"error", "object"}, {"error.code", "string"},
	{"error.message", "string"}, {"error.retryable", "boolean"},
}

// FaceFetch decodes Snapshot before WatchFace projects budgets and fluids.
// Optional v7 objects stay optional, but protect their present payloads.
var compat57WatchSnapshot = compat57Join(compat57Snapshot, compat57Table{
	{"budgets?", "array"}, {"context?", "object"},
	{"context?.fluids_ml?", "object"}, {"context?.fluids_ml?.consumed", "number"},
}, compat57Under("budgets?.[]", compat57Macro))

// WatchFace and WatchSync encode these local keys with their Swift spelling.
// These are cache and phone-transfer shapes, not extra server response keys.
var compat57FaceSnapshot = compat57Table{
	{"date", "string"}, {"revision", "integer"}, {"asOf", "string"},
	{"budgets", "array"}, {"budgets.[].key", "string"},
	{"budgets.[].unit", "string"}, {"budgets.[].kind", "string"},
	{"budgets.[].consumed", "number"}, {"budgets.[].target?", "number"},
	{"budgets.[].paceTargetNow?", "number"}, {"fluidsMl?", "number"},
}
var compat57WatchCache = compat57Join(compat57Table{
	{"config", "object"}, {"config.url", "string"}, {"config.token", "string"},
	{"config.generation?", "integer"},
	{"snapshot", "object"}, {"snapshot.generation", "integer"}, {"snapshot.value", "object"},
	{"recent", "object"}, {"recent.generation", "integer"}, {"recent.value", "array"},
	{"frequent", "object"}, {"frequent.generation", "integer"}, {"frequent.value", "array"},
	{"frequent.value.[].key", "string"}, {"frequent.value.[].times", "integer"},
	{"frequent.value.[].last_eaten_at", "string"}, {"frequent.value.[].items", "array"},
}, compat57Under("snapshot.value", compat57FaceSnapshot),
	compat57Under("recent.value.[]", compat57RecentItem),
	compat57Under("frequent.value.[].items.[]", compat57RecentItem))

// compat57Check checks decoded JSON without depending on server response types.
func compat57Check(root map[string]any, table compat57Table) []string {
	if root == nil {
		return []string{"$: want object, got null"}
	}
	var errors []string
	var walk func(any, []string, string, string)
	walk = func(value any, path []string, at, kind string) {
		fail := func(want string) {
			errors = append(errors, fmt.Sprintf("%s: want %s, got %T (%v)", at, want, value, value))
		}
		if len(path) == 0 {
			ok := false
			switch kind {
			case "string":
				_, ok = value.(string)
			case "boolean":
				_, ok = value.(bool)
			case "object":
				_, ok = value.(map[string]any)
			case "array":
				_, ok = value.([]any)
			case "number", "number|null", "integer":
				n, number := value.(float64)
				ok = number && !math.IsNaN(n) && !math.IsInf(n, 0)
				if kind == "number|null" && value == nil {
					ok = true
				}
				if kind == "integer" {
					ok = ok && math.Trunc(n) == n && n >= -0x1p63 && n < 0x1p63
				}
			}
			if !ok {
				fail(kind)
			}
			return
		}
		part, rest := path[0], path[1:]
		if part == "[]" {
			values, ok := value.([]any)
			if !ok {
				fail("array")
				return
			}
			for i, child := range values {
				walk(child, rest, fmt.Sprintf("%s[%d]", at, i), kind)
			}
			return
		}
		object, ok := value.(map[string]any)
		if !ok {
			fail("object")
			return
		}
		if part == "*" {
			for key, child := range object {
				walk(child, rest, at+"."+key, kind)
			}
			return
		}
		if strings.HasPrefix(part, "@") {
			key, tag, ok := strings.Cut(part[1:], "=")
			if !ok {
				errors = append(errors, "invalid selector: "+part)
				return
			}
			if object[key] == tag {
				walk(value, rest, at, kind)
			}
			return
		}
		optional := strings.HasSuffix(part, "?")
		key := strings.TrimSuffix(part, "?")
		child, exists := object[key]
		if optional && (!exists || child == nil) {
			return
		}
		if !exists {
			errors = append(errors, at+"."+key+": missing required key")
			return
		}
		walk(child, rest, at+"."+key, kind)
	}
	for _, field := range table {
		walk(root, strings.Split(field.path, "."), "$", field.kind)
	}
	return errors
}

func compat57Response(t *testing.T, name string, rec *httptest.ResponseRecorder, table compat57Table) map[string]any {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("%s: HTTP %d: %s", name, rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	t.Run(name, func(t *testing.T) {
		for _, err := range compat57Check(body, table) {
			t.Error(err)
		}
	})
	return body
}

func TestCompat57Responses(t *testing.T) {
	model, err := os.ReadFile("testdata/compat57/log-model.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"legacy", "local"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarnessMode(t, true, func(o *Options) {
				if mode == "local" {
					o.StoreMode = mode
				}
				o.Chat.OpToken = opTok
				recOpts(o)
				if err := os.WriteFile(o.TargetsFile, []byte(v2()), 0600); err != nil {
					t.Fatal(err)
				}
			})
			h.svc.Stop()
			h.vars.add("var-body2", "2026-10-01", map[string]any{
				"weight_kg": 80, "fat_pct": 18, "method": "withings_bia", "measured_at": "2026-10-01T08:00:00+02:00",
			})
			if mode == "local" {
				if err := h.svc.local.importOnce(context.Background(), "", h.clk.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.svc.cache.RefreshBody(context.Background()); err != nil {
				t.Fatal(err)
			}
			h.model.fn = func(ModelInput) string { return string(model) }
			logged := compat57Response(t, "log", h.logText("compat57-log-001", "skyr and walnuts"), compat57Log)
			snapshot := logged["snapshot"].(map[string]any)
			for _, key := range []string{"weight", "body_fat"} {
				points := snapshot[key].(map[string]any)["points"].([]any)
				if len(points) == 0 {
					t.Fatalf("fixture must populate %s.points", key)
				}
			}
			items := logged["items"].([]any)
			if len(items) != 2 {
				t.Fatalf("log: want two items, got %d", len(items))
			}
			first := items[0].(map[string]any)["item_id"].(string)
			second := items[1].(map[string]any)["item_id"].(string)
			compat57Response(t, "fix", h.fix("compat57-fix-001", first, map[string]any{"portion_g": 200}), compat57Mutation)
			compat57Response(t, "fraction", h.mutate("fraction", "compat57-fraction-001", second, f64(0.5)), compat57Mutation)
			recent := compat57Response(t, "recent_before_relog", h.get("/fuel/recent"), compat57Recent)
			recentItems := recent["items"].([]any)
			if len(recentItems) == 0 {
				t.Fatal("recent is empty")
			}
			relog := compat57Response(t, "relog", h.post("/fuel/relog", map[string]any{
				"client_id": "compat57-relog-001", "key": recentItems[0].(map[string]any)["key"], "scale": 1,
			}), compat57Log)
			repeated := relog["items"].([]any)[0].(map[string]any)["item_id"].(string)
			compat57Response(t, "undo", h.mutate("undo", "compat57-undo-001", repeated, nil), compat57Mutation)
			sp, turn := seedSpread(t, h, "later")
			h.svc.turnClose(turn)
			tap := compat57Response(t, "tap", h.post("/fuel/spread/"+sp.ID+"/tap", map[string]any{
				"client_id": "compat57-tap-001", "dish_id": "d1", "delta": 1,
			}), compat57Log)
			compat57Response(t, "apply", h.post("/fuel/spread/"+sp.ID+"/apply", map[string]any{
				"client_id": "compat57-apply-001", "changes": []any{map[string]any{"dish_id": "d1", "delta": 2}},
			}), compat57Log)
			for _, record := range []struct {
				typ  string
				data map[string]any
			}{
				{"blood_pressure", bp(120, 80)},
				{"symptom", map[string]any{"category": "none", "present": false, "note": ""}},
				{"waist", map[string]any{"waist_cm": 84, "note": ""}},
			} {
				code, _, raw := h.record(record.typ, record.data, "")
				if code != 200 {
					t.Fatalf("seed %s: HTTP %d: %s", record.typ, code, raw)
				}
			}
			for _, read := range []struct {
				name, path string
				table      compat57Table
				populated  string
			}{
				{"entry", "/fuel/entry/" + logged["entry_id"].(string), compat57Entry, "items"},
				{"tap_entry", "/fuel/entry/" + tap["entry_id"].(string), compat57Entry, "items"},
				{"spread_entry", "/fuel/entry/" + *sp.EntryID, compat57Entry, "blocks"},
				{"snapshot", "/fuel/snapshot", compat57Snapshot, "macros"},
				{"watch_snapshot", "/fuel/snapshot", compat57WatchSnapshot, "budgets"},
				{"day", "/fuel/day", compat57Day, "items"},
				{"week", "/fuel/week", compat57Week, ""},
				{"feed", "/fuel/feed", compat57Feed, "items"},
				{"recent", "/fuel/recent", compat57Recent, "items"},
				{"frequent", "/fuel/frequent", compat57Frequent, "items"},
				{"spreads", "/fuel/spreads", compat57Spreads, "spreads"},
				{"spread", "/fuel/spread/" + sp.ID, compat57SpreadWithCounts, ""},
				{"records_bp", "/fuel/records?type=blood_pressure", compat57Records, "records"},
				{"records_symptom", "/fuel/records?type=symptom", compat57Records, "records"},
				{"records_waist", "/fuel/records?type=waist", compat57Records, "records"},
			} {
				body := compat57Response(t, read.name, h.get(read.path), read.table)
				if read.populated != "" {
					values, ok := body[read.populated].([]any)
					if !ok || len(values) == 0 {
						t.Errorf("%s: fixture must populate %s", read.name, read.populated)
					}
				}
			}
		})
	}
}

func TestCompat57PendingResponses(t *testing.T) {
	for _, route := range []string{"log", "fix", "fraction", "undo"} {
		t.Run(route, func(t *testing.T) {
			h := newHarnessMode(t, true)
			h.svc.Stop()
			h.model.fn = func(ModelInput) string { return pizzaPhoto }
			var itemID string
			if route != "log" {
				logged := compat57Response(t, "seed", h.logText("compat57-pending-seed", "pizza"), compat57Log)
				itemID = logged["items"].([]any)[0].(map[string]any)["item_id"].(string)
			}
			h.vars.onPost = func(int, map[string]any) (bool, int) { return false, 503 }
			var rec *httptest.ResponseRecorder
			table := compat57PendingMutation
			switch route {
			case "log":
				rec = h.logText("compat57-pending-log", "pizza")
				table = compat57Log
			case "fix":
				rec = h.fix("compat57-pending-fix", itemID, map[string]any{"share": 0.75})
			case "fraction":
				rec = h.mutate(route, "compat57-pending-fraction", itemID, f64(0.5))
			case "undo":
				rec = h.mutate(route, "compat57-pending-undo", itemID, nil)
			}
			if rec.Code != 202 {
				t.Fatalf("want 202, got %d: %s", rec.Code, rec.Body)
			}
			body := decode[map[string]any](t, rec)
			for _, err := range compat57Check(body, table) {
				t.Error(err)
			}
			if id, ok := body["entry_id"].(string); ok {
				entry := h.get("/fuel/entry/" + id)
				if entry.Code != 202 {
					t.Fatalf("pending entry: HTTP %d: %s", entry.Code, entry.Body)
				}
				for _, err := range compat57Check(decode[map[string]any](t, entry), compat57Entry) {
					t.Error(err)
				}
			}
		})
	}
}

func TestCompat57RecalibrationRevert(t *testing.T) {
	agent := &fakeAgentd{}
	h := newHarnessMode(t, true, func(o *Options) {
		o.Recal = RecalOptions{Enabled: true,
			Agent: &AgentdClient{Base: "http://127.0.0.1", Token: "agent-token",
				Client: &http.Client{Transport: harnessTransport{agent}}},
			Timeout: 5 * time.Second, MinInterval: time.Nanosecond, Tick: time.Hour}
	})
	h.svc.Stop()
	rh := &recalHarness{harness: h, agent: agent}
	log := rh.logPhoto("compat57-recal-log", photoMeal(photoItem("pasta", 200, 300, 10, 2, false)), 1)
	id := log.Items[0].ItemID
	rh.say(answerOf(opinion(id, "pasta", 300, 480, 16, 2.4, "high", "larger portion")))
	if !rh.run() {
		t.Fatal("recalibration did not run")
	}
	compat57Response(t, "recalibration_revert", rh.revert("compat57-recal-revert", id), compat57Mutation)
}

func compat57HTTPResponse(t *testing.T, rec *httptest.ResponseRecorder, code int, table compat57Table) map[string]any {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("want HTTP %d, got %d: %s", code, rec.Code, rec.Body)
	}
	body := decode[map[string]any](t, rec)
	for _, err := range compat57Check(body, table) {
		t.Error(err)
	}
	return body
}

func TestCompat57RecordPolling(t *testing.T) {
	for _, mode := range []string{"legacy", "local"} {
		for _, state := range []struct {
			name                 string
			pending, voidPending bool
			void                 bool
		}{
			{name: "pending", pending: true},
			{name: "completed"},
			{name: "voided", void: true},
			{name: "void_pending", void: true, voidPending: true},
		} {
			// Local records commit synchronously and do not await Variables.
			if mode == "local" && (state.pending || state.voidPending) {
				continue
			}
			for _, record := range []struct {
				typ  string
				data map[string]any
			}{
				{"blood_pressure", bp(120, 80)},
				{"symptom", map[string]any{"category": "none", "present": false, "note": ""}},
				{"waist", map[string]any{"waist_cm": 84, "note": ""}},
			} {
				t.Run(mode+"/"+state.name+"/"+record.typ, func(t *testing.T) {
					h := newHarnessMode(t, true, recOpts, func(o *Options) {
						if mode == "local" {
							o.StoreMode = mode
						}
					})
					h.svc.Stop()
					if state.pending {
						h.vars.onPost = func(int, map[string]any) (bool, int) { return false, 503 }
					}
					code, status := http.StatusOK, "done"
					if state.pending {
						code, status = http.StatusAccepted, "pending_reconciliation"
					}
					saved := compat57HTTPResponse(t, h.post("/fuel/record", map[string]any{
						"client_id": "compat57-record-save", "type": record.typ, "data": record.data,
					}), code, compat57RecordResponse)
					if saved["status"] != status {
						t.Fatalf("save status: got %v, want %s", saved["status"], status)
					}
					id, _ := saved["record_id"].(string)
					if r, ok := saved["record"].(map[string]any); ok {
						id, _ = r["record_id"].(string)
					}
					if id == "" {
						t.Fatal("save must identify the record to poll")
					}
					voidStatus := "done"
					if state.void {
						if state.voidPending {
							h.vars.onPost = func(int, map[string]any) (bool, int) { return false, 503 }
							code, voidStatus = http.StatusAccepted, "pending_reconciliation"
						}
						removed := compat57HTTPResponse(t, h.post("/fuel/record/void", map[string]any{
							"client_id": "compat57-record-void", "record_id": id,
						}), code, compat57RecordResponse)
						if removed["status"] != voidStatus || removed["record_id"] != id {
							t.Fatalf("void answer lost its status or record identity: %v", removed)
						}
					}
					polled := compat57HTTPResponse(t, h.get("/fuel/record/"+id), http.StatusOK, compat57RecordState)
					if polled["status"] != status {
						t.Errorf("poll status: got %v, want %s", polled["status"], status)
					}
					r, ok := polled["record"].(map[string]any)
					if !ok || r["record_id"] != id || r["type"] != record.typ || r["pending"] != state.pending {
						t.Errorf("poll lost record identity or pending state: %v", r)
					}
					if state.void {
						v, ok := polled["void"].(map[string]any)
						if !ok || v["status"] != voidStatus {
							t.Errorf("poll lost void status %s: %v", voidStatus, v)
						}
					} else if polled["void"] != nil {
						t.Errorf("unexpected void: %v", polled["void"])
					}
				})
			}
		}
	}
}

func TestCompat57Errors(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		retryable  bool
		request    func(*harness) *httptest.ResponseRecorder
	}{
		{"auth", "unauthorized", 401, false, func(h *harness) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			h.h.ServeHTTP(rec, httptest.NewRequest("GET", "/fuel/snapshot", nil))
			return rec
		}},
		{"bad_input", "bad_input", 400, false, func(h *harness) *httptest.ResponseRecorder {
			return h.post("/fuel/record", map[string]any{})
		}},
		{"missing_record", "not_found", 404, false, func(h *harness) *httptest.ResponseRecorder {
			return h.get("/fuel/record/rc_missing")
		}},
		{"conflict", "idempotency_conflict", 409, false, func(h *harness) *httptest.ResponseRecorder {
			body := map[string]any{"client_id": "compat57-conflict", "type": "blood_pressure", "data": bp(120, 80)}
			compat57HTTPResponse(h.t, h.post("/fuel/record", body), 200, compat57RecordResponse)
			body["data"] = bp(121, 80)
			return h.post("/fuel/record", body)
		}},
		{"upstream_rejected", "upstream_failed", 502, false, func(h *harness) *httptest.ResponseRecorder {
			h.vars.onPost = func(int, map[string]any) (bool, int) { return false, 400 }
			return h.post("/fuel/record", map[string]any{
				"client_id": "compat57-rejected", "type": "blood_pressure", "data": bp(120, 80),
			})
		}},
		{"starting", "busy", 503, true, func(h *harness) *httptest.ResponseRecorder {
			h.svc.mu.Lock()
			h.svc.ready = false
			h.svc.mu.Unlock()
			return h.get("/fuel/snapshot")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarnessMode(t, true, recOpts)
			h.svc.Stop()
			body := compat57HTTPResponse(t, tc.request(h), tc.status, compat57Error)
			detail, ok := body["error"].(map[string]any)
			if !ok || detail["code"] != tc.code || detail["retryable"] != tc.retryable {
				t.Errorf("error detail: got %v, want %s retryable=%v", detail, tc.code, tc.retryable)
			}
		})
	}
}

func TestCompat57Watch(t *testing.T) {
	for _, schema := range []string{"legacy", "v7"} {
		t.Run(schema, func(t *testing.T) {
			h := newHarnessMode(t, true, func(o *Options) {
				if schema == "v7" {
					if err := os.WriteFile(o.TargetsFile, []byte(v2()), 0600); err != nil {
						t.Fatal(err)
					}
				}
			})
			h.svc.Stop()
			body := compat57HTTPResponse(t, h.get("/fuel/snapshot"), 200, compat57WatchSnapshot)
			key := "macros"
			if schema == "v7" {
				key = "budgets"
				context, ok := body["context"].(map[string]any)
				if !ok || context["fluids_ml"] == nil {
					t.Fatal("fixture must exercise v7 fluids")
				}
			}
			values, ok := body[key].([]any)
			if !ok || len(values) == 0 {
				t.Fatalf("fixture must populate %s", key)
			}
		})
	}
	t.Run("shared_store", func(t *testing.T) {
		raw, err := os.ReadFile("testdata/compat57/watch-cache.json")
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		for _, err := range compat57Check(body, compat57WatchCache) {
			t.Error(err)
		}
	})
}

func TestCompat57Checker(t *testing.T) {
	for _, tc := range []struct {
		name, body, path, kind string
		valid                  bool
	}{
		{"missing", `{}`, "key", "string", false},
		{"null_root", `null`, "key?", "string", false},
		{"null_required", `{"key":null}`, "key", "string", false},
		{"wrong_type", `{"key":42}`, "key", "string", false},
		{"string", `{"key":"new_enum_value"}`, "key", "string", true},
		{"number", `{"key":1.5}`, "key", "number", true},
		{"integer_decimal", `{"key":1.0}`, "key", "integer", true},
		{"integer_fraction", `{"key":1.5}`, "key", "integer", false},
		{"integer_overflow", `{"key":9223372036854775808}`, "key", "integer", false},
		{"boolean", `{"key":false}`, "key", "boolean", true},
		{"boolean_number", `{"key":0}`, "key", "boolean", false},
		{"object", `{"key":{}}`, "key", "object", true},
		{"array", `{"key":[]}`, "key", "array", true},
		{"array_null", `{"key":null}`, "key", "array", false},
		{"array_second_element", `{"key":[{"id":"a"},{}]}`, "key.[].id", "string", false},
		{"array_scalar_element", `{"key":["a"]}`, "key.[].id", "string", false},
		{"empty_array", `{"key":[]}`, "key.[].id", "string", true},
		{"nested_missing", `{"key":{}}`, "key.id", "string", false},
		{"optional_missing", `{}`, "key?.id", "string", true},
		{"optional_null", `{"key":null}`, "key?.id", "string", true},
		{"optional_present", `{"key":{}}`, "key?.id", "string", false},
		{"optional_wrong_type", `{"key":false}`, "key?", "string", false},
		{"dictionary", `{"key":{"d1":2.5}}`, "key.*", "number", true},
		{"dictionary_null", `{"key":{"d1":null}}`, "key.*", "number", false},
		{"nullable_number", `{"key":{"kcal":null}}`, "key.*", "number|null", true},
		{"text_tag", `{"type":"text"}`, "@type=text.text", "string", false},
		{"unknown_tag", `{"type":"future"}`, "@type=text.text", "string", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
				t.Fatal(err)
			}
			errors := compat57Check(body, compat57Table{{tc.path, tc.kind}})
			if (len(errors) == 0) != tc.valid {
				t.Fatalf("valid=%v: %v", tc.valid, errors)
			}
		})
	}
}

// Exercise every table row even when the live response has an empty array.
func TestCompat57RequiredPaths(t *testing.T) {
	for _, response := range []struct {
		name  string
		table compat57Table
	}{
		{"log", compat57Log}, {"mutation", compat57Mutation}, {"pending", compat57PendingMutation},
		{"entry", compat57Entry}, {"snapshot", compat57Snapshot}, {"day", compat57Day},
		{"week", compat57Week}, {"feed", compat57Feed}, {"recent", compat57Recent},
		{"frequent", compat57Frequent}, {"spreads", compat57Spreads},
		{"spread", compat57SpreadWithCounts}, {"records", compat57Records},
		{"record_state", compat57RecordState}, {"record_response", compat57RecordResponse},
		{"error", compat57Error}, {"watch_snapshot", compat57WatchSnapshot},
		{"face_snapshot", compat57FaceSnapshot}, {"watch_cache", compat57WatchCache},
	} {
		t.Run(response.name, func(t *testing.T) {
			for _, field := range response.table {
				t.Run(field.path, func(t *testing.T) {
					var sample any
					switch field.kind {
					case "string":
						sample = "value"
					case "boolean":
						sample = true
					case "number", "number|null":
						sample = 1.5
					case "integer":
						sample = float64(1)
					case "object":
						sample = map[string]any{}
					case "array":
						sample = []any{}
					default:
						t.Fatalf("unknown type %s", field.kind)
					}
					// Build one branch, including tag selectors and one array element.
					wrap := func(value any, omitLeaf bool) map[string]any {
						parts := strings.Split(field.path, ".")
						for i := len(parts) - 1; i >= 0; i-- {
							part := parts[i]
							switch {
							case part == "[]":
								value = []any{value}
							case part == "*":
								value = map[string]any{"example": value}
							case strings.HasPrefix(part, "@"):
								key, tag, _ := strings.Cut(part[1:], "=")
								value.(map[string]any)[key] = tag
							default:
								if omitLeaf && i == len(parts)-1 {
									value = map[string]any{}
								} else {
									value = map[string]any{strings.TrimSuffix(part, "?"): value}
								}
							}
						}
						return value.(map[string]any)
					}
					if errors := compat57Check(wrap(sample, false), compat57Table{field}); len(errors) != 0 {
						t.Fatal(errors)
					}
					parts := strings.Split(field.path, ".")
					leaf := parts[len(parts)-1]
					optional := strings.HasSuffix(leaf, "?")
					nullOK := optional || field.kind == "number|null"
					if errors := compat57Check(wrap(nil, false), compat57Table{field}); (len(errors) == 0) != nullOK {
						t.Fatalf("null accepted=%v, want %v: %v", len(errors) == 0, nullOK, errors)
					}
					if leaf != "[]" && leaf != "*" {
						if errors := compat57Check(wrap(sample, true), compat57Table{field}); (len(errors) == 0) != optional {
							t.Fatalf("missing accepted=%v, want %v: %v", len(errors) == 0, optional, errors)
						}
					}
					// A wrong JSON type must fail even for a present optional key.
					wrong := any(false)
					if field.kind == "boolean" {
						wrong = "false"
					}
					if errors := compat57Check(wrap(wrong, false), compat57Table{field}); len(errors) == 0 {
						t.Fatal("accepted wrong JSON type")
					}
				})
			}
		})
	}
}
