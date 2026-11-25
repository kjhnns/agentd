package turnproto

import (
	"fmt"
	"strings"
)

// NutrientOrder defines compact/3 food and dish nutrient columns.
// The first five columns are required numbers. Other columns allow null.
const NutrientOrder = "kcal, protein_g, carbs_g, fat_g, sat_fat_g, net_carbs_g, fiber_g, sugar_g, caffeine_mg, alcohol_g"

// ProviderSchema describes compact/3. Internal operations retain their full types.
func ProviderSchema(profile Profile, customIDs []string) (map[string]any, error) {
	s, err := providerV2Schema(profile, customIDs)
	if err != nil {
		return nil, err
	}
	d := s["$defs"].(fields)
	food := d["food"].(fields)["properties"].(fields)
	details := fields{}
	for _, key := range []string{"portion_basis", "scale_g", "food_class", "staple_key", "assumption"} {
		value := food[key].(fields)
		if _, ok := value["type"].(string); ok {
			value = nullable(value)
		}
		details[key] = value
	}
	nutrients := array(nullable(number(0, 3000)), 10, 10)
	nutrients["description"] = "Columns: " + NutrientOrder + ". First five must be numbers; null means unknown for the rest."
	custom := fields{"anyOf": []any{ref("custom"), fields{"type": "null"}}}
	// Active goals metrics carry lever estimates under their account-specific IDs.
	d["food"] = obj(fields{"item": food["item"], "kind": nullable(food["kind"].(fields)), "portion_g": food["portion_g"], "volume_ml": food["volume_ml"], "nutrients": nutrients, "custom": custom, "details": nullable(obj(details))})
	d["add"] = obj(fields{"foods": array(ref("food"), 1, 12), "when": fields{"anyOf": []any{ref("when"), fields{"type": "null"}}}, "duplicate": fields{"anyOf": []any{ref("duplicate"), fields{"type": "null"}}}})
	d["fix"].(fields)["properties"].(fields)["evidence"] = fields{"anyOf": []any{ref("evidence"), fields{"type": "null"}}}
	for _, kind := range []string{"relog", "move"} {
		d[kind].(fields)["properties"].(fields)["when"] = fields{"anyOf": []any{ref("when"), fields{"type": "null"}}}
	}
	dish := d["dish"].(fields)["properties"].(fields)
	delete(dish, "levers")
	dish["kind"] = nullable(dish["kind"].(fields))
	dish["per_unit"] = nutrients
	d["dish"].(fields)["required"] = sortedKeys(dish)
	// Drop definitions no longer referenced by this wire profile.
	delete(d, "levers")
	delete(d, "nutrients")
	delete(d, "dish_ref")
	return s, nil
}

func expandCompact3(m fields, profile Profile, ids []string, now When) error {
	ops, _ := m["operations"].([]any)
	compact := false
	for _, v := range ops {
		op, _ := v.(fields)
		p, _ := op["payload"].(fields)
		if _, ok := p["foods"]; ok {
			compact = true
		}
		if v, ok := p["when"]; ok && v == nil {
			compact = true
		}
		if v, ok := p["evidence"]; ok && v == nil {
			compact = true
		}
		for _, key := range []string{"items", "dishes"} {
			if xs, ok := p[key].([]any); ok {
				for _, v := range xs {
					f, _ := v.(fields)
					if _, ok := f["nutrients"]; ok {
						compact = true
					}
					if _, ok := f["per_unit"].([]any); ok {
						compact = true
					}
				}
			}
		}
		if ch, ok := p["change"].(fields); ok {
			if f, ok := ch["revised"].(fields); ok {
				if _, ok := f["nutrients"]; ok {
					compact = true
				}
			}
		}
	}
	if !compact {
		return nil
	} // Accept recorded compact/2 answers.
	schema, err := ProviderSchema(profile, ids)
	if err != nil {
		return err
	}
	if err := check(m, schema, schema["$defs"].(fields), "$"); err != nil {
		return err
	}
	used := map[string]bool{}
	for _, v := range ops {
		op := v.(fields)
		id := op["op_id"].(string)
		if used[id] {
			return issue("op_id", "duplicate", "duplicate operation id")
		}
		used[id] = true
	}
	expanded := []any{}
	for _, v := range ops {
		op := v.(fields)
		p := op["payload"].(fields)
		if when, ok := p["when"]; ok && when == nil {
			if now.Date == "" {
				return issue("when", "context", "null when needs the admitted turn time")
			}
			var clock any
			if now.Time != nil {
				clock = *now.Time
			}
			p["when"] = fields{"date": now.Date, "time": clock}
		}
		switch op["kind"] {
		case "add":
			duplicate := p["duplicate"]
			if duplicate == nil {
				duplicate = fields{"question_id": nil}
			}
			for i, v := range p["foods"].([]any) {
				f := v.(fields)
				if err := expandCompactFood(f, ids); err != nil {
					return err
				}
				id := op["op_id"].(string)
				if i > 0 {
					for n := i; ; n++ {
						id = fmt.Sprintf("food_%d", n)
						if !used[id] {
							used[id] = true
							break
						}
					}
				}
				expanded = append(expanded, fields{"op_id": id, "kind": "add", "payload": fields{"when": p["when"], "item": f, "dish": nil, "duplicate": duplicate}})
			}
			continue
		case "fix":
			if p["evidence"] == nil {
				p["evidence"] = fields{"basis": "user_description", "user_span": nil, "photo_ids": []any{}}
			}
			ch := p["change"].(fields)
			if f, ok := ch["revised"].(fields); ok {
				if err := expandCompactFood(f, ids); err != nil {
					return err
				}
			}
		case "plan":
			for _, v := range p["items"].([]any) {
				if err := expandCompactFood(v.(fields), ids); err != nil {
					return err
				}
			}
		case "save_dishes":
			for _, v := range p["dishes"].([]any) {
				d := v.(fields)
				if d["kind"] == nil {
					d["kind"] = "food"
				}
				d["levers"] = nil
				nutrients, err := expandNutrients(d["per_unit"])
				if err != nil {
					return err
				}
				if nutrients["sugar_g"] != nil {
					return issue("per_unit", "metric", "dish templates cannot store sugar")
				}
				delete(nutrients, "sugar_g")
				d["per_unit"] = nutrients
			}
		}
		expanded = append(expanded, op)
	}
	m["operations"] = expanded
	return nil
}

func expandNutrients(v any) (fields, error) {
	xs, ok := v.([]any)
	keys := strings.Split(NutrientOrder, ", ")
	if !ok || len(xs) != len(keys) {
		return nil, issue("nutrients", "count", "nutrients must have ten columns")
	}
	out := fields{}
	for i, key := range keys {
		out[key] = xs[i]
	}
	return out, nil
}

func expandCompactFood(f fields, ids []string) error {
	nutrients, err := expandNutrients(f["nutrients"])
	if err != nil {
		return err
	}
	delete(f, "nutrients")
	for key, value := range nutrients {
		f[key] = value
	}
	defaults := fields{"portion_basis": "unspecified", "food_class": "other", "scale_g": nil, "staple_key": nil, "assumption": ""}
	if details, ok := f["details"].(fields); ok {
		for key, value := range details {
			if value != nil {
				defaults[key] = value
			}
		}
	}
	delete(f, "details")
	for key, value := range defaults {
		f[key] = value
	}
	if f["kind"] == nil {
		f["kind"] = "food"
	}
	if f["custom"] == nil {
		custom := fields{}
		for _, id := range ids {
			custom[id] = nil
		}
		f["custom"] = custom
	}
	f["levers"] = nil
	return nil
}
