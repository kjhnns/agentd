package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEveryConfigFieldParses(t *testing.T) {
	base, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := reflect.TypeOf(*base)
	for i := 0; i < root.NumField(); i++ {
		section := root.Field(i)
		name := section.Tag.Get("conf")
		if name == "" {
			t.Fatalf("section %s has no conf tag", section.Name)
		}
		typ := section.Type
		header := "[" + name + "]"
		if typ.Kind() == reflect.Slice {
			typ = typ.Elem()
			header = "[" + header + "]"
		}
		defaults, err := Parse([]byte(header))
		if err != nil {
			t.Fatal(err)
		}
		defaultSection := reflect.ValueOf(*defaults).Field(i)
		if defaultSection.Kind() == reflect.Slice {
			defaultSection = defaultSection.Index(0)
		}
		seen := map[string]bool{}
		for j := 0; j < typ.NumField(); j++ {
			field := typ.Field(j)
			key := field.Tag.Get("conf")
			if key == "" || seen[key] {
				t.Fatalf("%s.%s has missing or duplicate conf tag %q", name, field.Name, key)
			}
			seen[key] = true
			t.Run(name+"."+key, func(t *testing.T) {
				var raw string
				var want any
				switch field.Type.Kind() {
				case reflect.String:
					want = "value # with literal \\n"
					if name == "channel" && key == "kind" {
						want = "watch"
					}
					raw = `"` + want.(string) + `"`
				case reflect.Bool:
					want = !defaultSection.Field(j).Bool()
					raw = fmt.Sprint(want)
				case reflect.Int, reflect.Int64:
					want = reflect.ValueOf(int64(16)).Convert(field.Type).Interface()
					raw = "16"
					if field.Type == reflect.TypeOf(time.Duration(0)) {
						want = 77 * time.Second
						raw = `"77s"`
					}
				case reflect.Float64:
					want, raw = 0.42, "0.42"
				case reflect.Slice:
					want, raw = []string{"one", "two"}, `["one", "two"]`
				default:
					t.Fatalf("no test value for %s", field.Type)
				}
				cfg, err := Parse([]byte(header + "\n" + key + " = " + raw + " # comment\n"))
				if err != nil {
					t.Fatal(err)
				}
				got := reflect.ValueOf(*cfg).Field(i)
				if got.Kind() == reflect.Slice {
					got = got.Index(0)
				}
				if !reflect.DeepEqual(got.Field(j).Interface(), want) {
					t.Fatalf("got %#v, want %#v", got.Field(j).Interface(), want)
				}
			})
		}
	}
}

func TestHandoffKiB(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil || cfg.Workspace.HandoffKiB != 32 {
		t.Fatalf("default = %+v, %v", cfg, err)
	}
	for _, n := range []int{-1, 0, 3, 4, 16, 32, 64, 65} {
		cfg, err := Parse([]byte(fmt.Sprintf("[workspace]\nhandoff_kib = %d", n)))
		if n < 4 || n > 64 {
			if err == nil || !strings.Contains(err.Error(), "handoff_kib") {
				t.Fatalf("handoff_kib=%d: %v", n, err)
			}
		} else if err != nil || cfg.Workspace.HandoffKiB != n {
			t.Fatalf("handoff_kib=%d: %+v, %v", n, cfg, err)
		}
	}
}

func TestValueFormatsAndUnknownSections(t *testing.T) {
	for _, raw := range []string{`"30m"`, "30m", "1800"} {
		cfg, err := Parse([]byte("[session]\nidle_timeout = " + raw + " # comment"))
		if err != nil || cfg.Session.IdleTimeout != 30*time.Minute {
			t.Fatalf("duration %s: %+v, %v", raw, cfg, err)
		}
	}
	if _, err := Parse([]byte("[[channel]]\nallow = [\"one,two\"]")); err == nil {
		t.Fatal("array stopped splitting at every comma")
	}
	for _, section := range []string{"[unknown]", "[[unknown]]", "[channel]", "[harness]", "[job]"} {
		_, err := Parse([]byte(section))
		if err == nil || !strings.Contains(err.Error(), "line 1") || !strings.Contains(err.Error(), section) {
			t.Fatalf("missing section error location: %v", err)
		}
	}
	_, err := Parse([]byte("[server]\nkey = 1"))
	if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "key") || !strings.Contains(err.Error(), "[server]") {
		t.Fatalf("missing key error location: %v", err)
	}
}

func TestParseInt64(t *testing.T) {
	v, err := parseValue(reflect.TypeOf(int64(0)), "4294967296 # comment")
	if err != nil || v != int64(4294967296) {
		t.Fatalf("int64 = %v, %v", v, err)
	}
}
