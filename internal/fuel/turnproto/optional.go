package turnproto

// DropDishes detaches full food adds from an optional invalid template.
// Compact adds still need their template values and must be repaired together.
func DropDishes(a Answer) (Answer, bool) {
	full := false
	for _, op := range a.Operations {
		if p, ok := op.Payload.(Add); ok {
			if p.Template != nil {
				return a, false
			}
			full = true
		}
	}
	if !full {
		return a, false
	}
	out := []Operation{}
	dropped := false
	for _, op := range a.Operations {
		if op.Kind == SaveDishesKind {
			dropped = true
			continue
		}
		if p, ok := op.Payload.(Add); ok {
			p.Dish = nil
			op.Payload = p
		}
		out = append(out, op)
	}
	a.Operations = out
	return a, dropped
}
func dropMalformedDishes(m fields, defs fields) bool {
	ops, _ := m["operations"].([]any)
	bad := map[string]bool{}
	full := false
	for _, v := range ops {
		op, _ := v.(fields)
		p, _ := op["payload"].(fields)
		if op["kind"] == "save_dishes" && check(p, ref("save_dishes"), defs, "payload") != nil {
			id, _ := op["op_id"].(string)
			bad[id] = true
		}
		if op["kind"] == "add" {
			item, _ := p["item"].(fields)
			if _, ok := item["item"]; !ok {
				return false
			}
			full = true
		}
	}
	if !full || len(bad) == 0 {
		return false
	}
	out := []any{}
	for _, v := range ops {
		op, _ := v.(fields)
		id, _ := op["op_id"].(string)
		if op["kind"] == "save_dishes" && bad[id] {
			continue
		}
		if op["kind"] == "add" {
			p, _ := op["payload"].(fields)
			d, _ := p["dish"].(fields)
			key, _ := d["save_op_id"].(string)
			if bad[key] {
				p["dish"] = nil
			}
		}
		out = append(out, op)
	}
	m["operations"] = out
	return true
}
