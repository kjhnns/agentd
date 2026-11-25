package goals

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestInputSizeLimit(t *testing.T) {
	for _, entry := range []struct {
		name, base string
		decode     func([]byte) error
	}{
		{"Decode", `{"schema":"fuel.goals/1"}`, func(raw []byte) error {
			_, err := Decode(raw)
			return err
		}},
		{"UnmarshalJSON", `{"schema":"fuel.goals/1"}`, func(raw []byte) error {
			d := Example()
			before := d
			err := d.UnmarshalJSON(raw)
			if err != nil && !reflect.DeepEqual(d, before) {
				t.Fatal("failed decoding changed the receiver")
			}
			return err
		}},
		{"FromTargetsV2", `{"schema":2}`, func(raw []byte) error {
			d, notes, err := FromTargetsV2(raw)
			if errors.Is(err, ErrDocumentTooLarge) && (!reflect.DeepEqual(d, Doc{}) || len(notes) != 0) {
				t.Fatal("oversized conversion returned a partial result")
			}
			return err
		}},
	} {
		for _, tc := range []struct {
			name      string
			size      int
			malformed bool
		}{
			{"below", 64*1024 - 1, false},
			{"limit", 64 * 1024, false},
			{"over", 64*1024 + 1, false},
			{"invalid_limit", 64 * 1024, true},
			{"invalid_over", 64*1024 + 1, true},
		} {
			for _, leading := range []bool{false, true} {
				t.Run(entry.name+"/"+tc.name+map[bool]string{false: "/trailing", true: "/leading"}[leading], func(t *testing.T) {
					base := entry.base
					if tc.malformed {
						base = "!"
					}
					padding := strings.Repeat(" ", tc.size-len(base))
					raw := base + padding
					if leading {
						raw = padding + base
					}
					err := entry.decode([]byte(raw))
					tooLarge := tc.size > 64*1024
					if errors.Is(err, ErrDocumentTooLarge) != tooLarge || (err != nil) != (tooLarge || tc.malformed) {
						t.Fatalf("size=%d malformed=%v error=%v", len(raw), tc.malformed, err)
					}
				})
			}
		}
	}
}

func TestDocumentSizeCountsBytes(t *testing.T) {
	for _, extra := range []int{0, 1} {
		for _, entry := range []struct {
			name, prefix string
			decode       func([]byte) error
		}{
			{"Decode", `{"schema":"fuel.goals/1","updated":"`, func(raw []byte) error { _, err := Decode(raw); return err }},
			{"json.Unmarshal", `{"schema":"fuel.goals/1","updated":"`, func(raw []byte) error { var d Doc; return json.Unmarshal(raw, &d) }},
			{"FromTargetsV2", `{"schema":2,"unknown":"`, func(raw []byte) error { _, _, err := FromTargetsV2(raw); return err }},
		} {
			t.Run(entry.name+strings.Repeat("_over", extra), func(t *testing.T) {
				n := 64*1024 + extra - len(entry.prefix) - len(`"}`)
				raw := []byte(entry.prefix + strings.Repeat("é", n/2) + strings.Repeat("a", n%2) + `"}`)
				err := entry.decode(raw)
				if extra == 0 && err != nil || extra == 1 && !errors.Is(err, ErrDocumentTooLarge) {
					t.Fatalf("size=%d error=%v", len(raw), err)
				}
			})
		}
	}
}
