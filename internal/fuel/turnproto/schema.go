package turnproto

import (
	"fmt"
	"regexp"
	"sort"
)

// providerUnsupported lists the schema keywords that the model provider
// refuses in a strict response schema. The live eval of 2026-11-25 found
// uniqueItems ("'uniqueItems' is not permitted"). Code checks these rules.
var providerUnsupported = []string{"uniqueItems"}

// Schema returns a fresh schema for the provider request. It is the full
// schema without the keywords of providerUnsupported. Decode validates an
// answer against the full schema, so every removed rule still holds.
func Schema(profile Profile, customIDs []string) (map[string]any, error) {
	s, err := fullSchema(profile, customIDs)
	if err != nil {
		return nil, err
	}
	stripKeywords(s, providerUnsupported)
	return s, nil
}

// stripKeywords removes the given keys from every object of a schema tree.
func stripKeywords(v any, keys []string) {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range keys {
			delete(x, k)
		}
		for _, child := range x {
			stripKeywords(child, keys)
		}
	case []any:
		for _, child := range x {
			stripKeywords(child, keys)
		}
	}
}

// fullSchema returns the complete schema. encoding/json sorts all map keys.
// Required arrays and metric enums are sorted independently of caller order.
func fullSchema(profile Profile, customIDs []string) (map[string]any, error) {
	if profile != Minimum && profile != Full {
		return nil, fmt.Errorf("unknown profile %q", profile)
	}
	ids := append([]string(nil), customIDs...)
	sort.Strings(ids)
	if len(ids) > 8 {
		return nil, fmt.Errorf("at most eight active metrics")
	}
	for i, id := range ids {
		if !metricID.MatchString(id) || (i > 0 && ids[i-1] == id) {
			return nil, fmt.Errorf("invalid or duplicate metric id %q", id)
		}
	}
	d := map[string]any{}
	d["id"] = str(128)
	d["date"] = dateSchema()
	d["when"] = obj(fields{"date": ref("date"), "time": nullable(fields{"type": "string", "pattern": `^([01][0-9]|2[0-3]):[0-5][0-9]$`})})
	d["item_ref"] = obj(fields{"item_id": ref("id"), "version": ref("id"), "disambiguator": nullable(obj(fields{"kind": enum("amount", "time", "order"), "value": str(32), "user_span": fields{"type": "string", "minLength": 0, "maxLength": 200}}))})
	d["dish_ref"] = obj(fields{"save_op_id": ref("id"), "dish_index": integer(0, 19), "unit_count": fields{"type": "number", "exclusiveMinimum": float64(0)}})
	d["duplicate"] = obj(fields{"question_id": nullable(str(128))})
	d["levers"] = leversSchema()
	dishNutrients := nutrientFields()
	delete(dishNutrients, "sugar_g")
	d["nutrients"] = obj(dishNutrients)
	custom := fields{}
	for _, id := range ids {
		custom[id] = nullable(number(0, 1000000))
	}
	d["custom"] = obj(custom)
	f := nutrientFields()
	for k, v := range (fields{
		"item": str(200), "kind": enum("food", "drink", "supplement"), "portion_g": nullable(positive(5000)), "volume_ml": nullable(number(0, 5000)),
		"portion_basis": enum("stated", "scale", "label", "photo_estimate", "unspecified"), "scale_g": nullable(positive(5000)), "staple_key": nullable(str(128)),
		"food_class": enum("leafy_vegetable", "vegetable", "fruit", "meat_fish", "dairy", "grain_starch", "nuts_seeds", "oil_fat", "sweet", "mixed_dish", "drink", "supplement", "other"),
		"custom":     ref("custom"), "levers": nullable(leversSchema()), "assumption": fields{"type": "string", "minLength": 0, "maxLength": 400},
	}) {
		f[k] = v
	}
	d["food"] = obj(f)
	d["unit"] = obj(fields{"label": str(16), "plural": str(32), "g": nullable(positive(5000)), "ml": nullable(positive(5000))})
	d["dish"] = obj(fields{"name": str(60), "kind": enum("food", "drink", "supplement"), "photo_index": integer(0, 3), "x": nullable(number(0, 1)), "y": nullable(number(0, 1)), "unit": ref("unit"), "per_unit": ref("nutrients"), "levers": nullable(leversSchema())})
	d["change"] = obj(fields{"form": enum("portion_g", "volume_ml", "share", "portion_g_delta", "volume_ml_delta", "count_delta", "revised"), "value": nullable(number(-5000, 5000)), "revised": nullable(obj(f))})
	d["evidence"] = obj(fields{"basis": enum("stored_amount", "user_description", "photo", "label"), "user_span": nullable(str(200)), "photo_ids": set(ref("id"), 0, 8)})
	d["relog_source"] = obj(fields{"kind": enum("recent", "item", "plan"), "key": ref("id"), "version": ref("id")})
	d["choice"] = obj(fields{"item_id": ref("id"), "version": ref("id"), "label": str(80)})
	payloads := fields{
		"accept_pending": obj(fields{"pending_id": ref("id")}),
		"reject_pending": obj(fields{"pending_id": ref("id")}),
		"add":            obj(fields{"when": ref("when"), "item": ref("food"), "dish": nullable(d["dish_ref"].(fields)), "duplicate": ref("duplicate")}),
		"fix":            obj(fields{"target": ref("item_ref"), "change": ref("change"), "evidence": ref("evidence")}),
		"undo_last":      obj(fields{}),
		"remove":         obj(fields{"target": ref("item_ref")}),
		"move":           obj(fields{"targets": array(ref("item_ref"), 1, 12), "when": ref("when")}),
		"move_day":       obj(fields{"from": ref("date"), "when": ref("when"), "except": array(ref("item_ref"), 0, 12)}),
		"relog":          obj(fields{"source": ref("relog_source"), "scale": number(0.5, 2), "when": ref("when"), "duplicate": ref("duplicate")}),
		"save_dishes":    obj(fields{"title": str(60), "photo_indexes": set(integer(0, 3), 1, 4), "dishes": array(ref("dish"), 1, 20)}),
		"plan":           obj(fields{"label": str(60), "date": ref("date"), "purpose": enum("meal", "comparison"), "items": array(ref("food"), 1, 12)}),
		"ask":            obj(fields{"purpose": enum("answer", "clarify", "scope", "identity", "no_food"), "choices": array(ref("choice"), 0, 60), "missing": set(enum("item", "date", "amount", "photo", "source", "plan", "duplicate"), 0, 7)}),
	}
	if profile == Minimum {
		details := obj(fields{"portion_basis": f["portion_basis"], "scale_g": f["scale_g"], "food_class": f["food_class"], "assumption": f["assumption"]})
		compact := obj(fields{"sugar_g": f["sugar_g"], "custom": ref("custom"), "details": nullable(details)})
		payloads["add"] = fields{"anyOf": []any{payloads["add"], obj(fields{"when": ref("when"), "item": compact, "dish": ref("dish_ref"), "duplicate": nullable(d["duplicate"].(fields))})}}
	}
	if profile == Full {
		payloads["propose_goals"] = obj(fields{"base_revision": ref("id"), "document": goalsSchema()})
	}
	kinds := sortedKeys(payloads)
	variants := []any{}
	for _, kind := range kinds {
		if kind == string(UndoLastKind) {
			variants = append(variants, obj(fields{"op_id": ref("id"), "kind": enum(kind)}))
			continue
		}
		if kind == string(MoveDayKind) {
			variants = append(variants, obj(fields{"op_id": ref("id"), "kind": enum(kind), "payload": payloads[kind]}))
			continue
		}
		d[kind] = payloads[kind]
		variants = append(variants, obj(fields{"op_id": ref("id"), "kind": enum(kind), "payload": ref(kind)}))
	}
	d["operation"] = fields{"anyOf": variants}
	d["claim_ref"] = obj(fields{"kind": enum("item", "day", "week", "plan", "proposal"), "key": ref("id"), "item_index": nullable(integer(0, 11)), "metric": nullable(str(128)), "field": enum("name", "amount", "value", "total", "target", "consumed", "left", "status", "assumption")})
	d["number_source"] = obj(fields{"kind": enum("day", "week", "plan", "proposal"), "key": ref("id"), "metrics": set(str(128), 1, 11)})
	d["text_part"] = obj(fields{"kind": enum("note", "assumption", "question", "advice"), "template": str(128), "text": nullable(str(160)), "refs": array(ref("claim_ref"), 0, 4)})
	d["numbers_part"] = obj(fields{"kind": enum("numbers"), "source": ref("number_source")})
	d["reply_part"] = fields{"anyOf": []any{ref("text_part"), ref("numbers_part")}}
	d["reply"] = obj(fields{"parts": array(ref("reply_part"), 0, 12), "widgets": array(enum(widgetIDs...), 0, 4)})
	root := obj(fields{"schema": enum(AnswerSchema), "context_id": ref("id"), "clinical_topic": fields{"type": "boolean"}, "operations": array(ref("operation"), 1, 32), "reply": ref("reply")})
	root["$defs"] = d
	return root, nil
}

type fields = map[string]any

var metricID = regexp.MustCompile(`^x_[a-z0-9_]{1,24}$`)
var widgetIDs = []string{"macros_today", "week", "fluids", "weight_trend", "body_fat_trend", "streaks"}

func sortedKeys(m fields) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
func obj(p fields) fields {
	return fields{"type": "object", "properties": p, "required": sortedKeys(p), "additionalProperties": false}
}
func str(n int) fields             { return fields{"type": "string", "minLength": 1, "maxLength": n} }
func enum(v ...string) fields      { return fields{"type": "string", "enum": append([]string(nil), v...)} }
func number(lo, hi float64) fields { return fields{"type": "number", "minimum": lo, "maximum": hi} }
func positive(hi float64) fields {
	s := number(0, hi)
	delete(s, "minimum")
	s["exclusiveMinimum"] = float64(0)
	return s
}
func integer(lo, hi int) fields {
	s := number(float64(lo), float64(hi))
	s["type"] = "integer"
	return s
}
func nullable(s fields) fields {
	out := fields{}
	for k, v := range s {
		out[k] = v
	}
	out["type"] = []string{s["type"].(string), "null"}
	if e, ok := s["enum"].([]string); ok {
		a := []any{nil}
		for _, v := range e {
			a = append(a, v)
		}
		out["enum"] = a
	}
	return out
}
func array(s fields, lo, hi int) fields {
	return fields{"type": "array", "items": s, "minItems": lo, "maxItems": hi}
}
func set(s fields, lo, hi int) fields { r := array(s, lo, hi); r["uniqueItems"] = true; return r }
func ref(name string) fields          { return fields{"$ref": "#/$defs/" + name} }
func dateSchema() fields {
	return fields{"type": "string", "format": "date", "pattern": `^[0-9]{4}-[0-9]{2}-[0-9]{2}$`}
}
func leversSchema() fields {
	p := fields{}
	for _, k := range []string{"psyllium_g", "beta_glucan_g", "nuts_g", "pulses_g", "plant_protein_g"} {
		p[k] = nullable(number(0, 5000))
	}
	p["brew_method"] = nullable(enum("filtered", "unfiltered", "espresso", "instant", "unknown"))
	return obj(p)
}
func nutrientFields() fields {
	p := fields{"kcal": number(0, 3000)}
	for _, k := range []string{"protein_g", "carbs_g", "fat_g", "sat_fat_g"} {
		p[k] = number(0, 300)
	}
	for _, k := range []string{"net_carbs_g", "fiber_g", "sugar_g", "alcohol_g"} {
		p[k] = nullable(number(0, 300))
	}
	p["caffeine_mg"] = nullable(number(0, 1000))
	return p
}
