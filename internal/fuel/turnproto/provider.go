package turnproto

import "encoding/json"

// ProviderSchema omits constants and labels supplied by the protocol adapter.
// It stays stable across turns with the same active metric definitions.
func providerV2Schema(profile Profile, customIDs []string) (map[string]any, error) {
	s, err := Schema(profile, customIDs)
	if err != nil {
		return nil, err
	}
	p := s["properties"].(fields)
	delete(p, "schema")
	p["reply"] = fields{"anyOf": []any{ref("reply"), fields{"type": "null"}}}
	s["required"] = sortedKeys(p)
	d := s["$defs"].(fields)
	// References avoid repeating the full food and dish reference schemas.
	d["change"].(fields)["properties"].(fields)["revised"] = fields{"anyOf": []any{ref("food"), fields{"type": "null"}}}
	for _, spec := range []struct{ kind, field string }{{"plan", "label"}, {"save_dishes", "title"}} {
		x := d[spec.kind].(fields)
		delete(x["properties"].(fields), spec.field)
		x["required"] = sortedKeys(x["properties"].(fields))
	}
	return s, nil
}

// DecodeProvider expands the compact envelope before the existing strict decoder.
// Previous full answers remain accepted for retries and recorded fixtures.
func DecodeProvider(raw []byte, profile Profile, customIDs []string) (Answer, error) {
	return DecodeProviderAt(raw, profile, customIDs, When{})
}

// DecodeProviderAt resolves null times against the admitted account-local turn.
func DecodeProviderAt(raw []byte, profile Profile, customIDs []string, now When) (Answer, error) {
	v, err := parse(raw)
	if err != nil {
		return Answer{}, err
	}
	m, ok := v.(fields)
	if !ok {
		return Answer{}, issue("$", "type", "answer must be an object")
	}
	if _, old := m["schema"]; old {
		return Decode(raw, profile, customIDs)
	}
	if err := expandCompact3(m, profile, customIDs, now); err != nil {
		return Answer{}, err
	}
	m["schema"] = AnswerSchema
	if m["reply"] == nil {
		m["reply"] = fields{"parts": []any{}, "widgets": []any{}}
	}
	ops, _ := m["operations"].([]any)
	for _, value := range ops {
		op, _ := value.(fields)
		payload, _ := op["payload"].(fields)
		if payload == nil {
			continue
		}
		field := ""
		switch op["kind"] {
		case "plan":
			field = "label"
		case "save_dishes":
			field = "title"
		}
		if field != "" {
			if _, supplied := payload[field]; !supplied {
				payload[field] = "Meal"
			}
		}
	}
	expanded, err := json.Marshal(m)
	if err != nil {
		return Answer{}, err
	}
	return Decode(expanded, profile, customIDs)
}
