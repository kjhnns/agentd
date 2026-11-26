package goals

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// MaxDocumentBytes bounds goals JSON and legacy conversion input, including whitespace.
const MaxDocumentBytes = 64 * 1024

var ErrDocumentTooLarge = errors.New("goals: JSON exceeds 64 KiB")

// Decode checks JSON structure. Validate checks the document's rules.
// Use Decode at ingestion boundaries to check size before encoding/json scans.
func Decode(raw []byte) (Doc, error) {
	if len(raw) > MaxDocumentBytes {
		return Doc{}, ErrDocumentTooLarge
	}
	var doc Doc
	err := json.Unmarshal(raw, &doc)
	return doc, err
}

// UnmarshalJSON refuses unknown, duplicate, case-mismatched and null fields.
func (d *Doc) UnmarshalJSON(raw []byte) error {
	if len(raw) > MaxDocumentBytes {
		return ErrDocumentTooLarge
	}
	type plain Doc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := checkJSON(dec, reflect.TypeOf(plain{}), "$", true); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("goals: trailing JSON")
	}
	var p plain
	if err := json.Unmarshal(NormalizeIntegralNumbers(raw), &p); err != nil {
		return err
	}
	*d = Doc(p)
	return nil
}

// checkJSON checks exact field names before encoding/json can fold their case.
func checkJSON(dec *json.Decoder, typ reflect.Type, path string, root bool) error {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if token == nil {
		return fmt.Errorf("%s: null is not a value", path)
	}
	switch typ.Kind() {
	case reflect.Struct:
		if token != json.Delim('{') {
			return fmt.Errorf("%s: expected object", path)
		}
		fields := map[string]reflect.Type{}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Tag.Get("json") == "-" {
				continue
			}
			fields[strings.Split(f.Tag.Get("json"), ",")[0]] = f.Type
		}
		seen := map[string]bool{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok {
				return fmt.Errorf("%s: expected key", path)
			}
			ft, ok := fields[name]
			if !ok {
				return fmt.Errorf("%s.%s: unknown key", path, name)
			}
			if seen[name] {
				return fmt.Errorf("%s.%s: duplicate key", path, name)
			}
			seen[name] = true
			if err := checkJSON(dec, ft, path+"."+name, false); err != nil {
				return err
			}
		}
		if root && !seen["schema"] {
			return fmt.Errorf("$.schema: required")
		}
		_, err = dec.Token()
		return err
	case reflect.Slice:
		if token != json.Delim('[') {
			return fmt.Errorf("%s: expected array", path)
		}
		for i := 0; dec.More(); i++ {
			if err := checkJSON(dec, typ.Elem(), fmt.Sprintf("%s[%d]", path, i), false); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	default:
		if _, ok := token.(json.Delim); ok {
			return fmt.Errorf("%s: expected scalar", path)
		}
		if s, ok := token.(string); ok && s == "" && (path == "$.tz" || path == "$.profile.sex" || strings.HasSuffix(path, ".period")) {
			return fmt.Errorf("%s: must not be empty", path)
		}
		return nil
	}
}
