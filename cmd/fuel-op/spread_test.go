package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type spreadTransport func(*http.Request) (*http.Response, error)

func (f spreadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestSpreadAndItemPassThrough(t *testing.T) {
	var out bytes.Buffer
	c := &client{cfg: config{url: "http://fueld.invalid"}, tok: tok, out: &out, http: &http.Client{}}
	calls := 0
	c.http.Transport = spreadTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("X-Fuel-Turn") != "e_cap" {
			t.Error("missing turn")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["client_id"] == "" {
			t.Error("missing request id")
		}
		response := `{"spread":{"spread_id":"sp_0123456789abcdef","dishes":[{"dish_id":"d1"}]}}`
		if calls == 1 {
			if r.URL.Path != "/fuel/spreads" || body["title"] != "Lunch" {
				t.Errorf("wrong spread %s %+v", r.URL, body)
			}
		} else {
			if r.URL.Path != "/fuel/items" {
				t.Error(r.URL)
			}
			item := body["items"].([]any)[0].(map[string]any)
			if item["spread_id"] != "sp_0123456789abcdef" || item["dish_id"] != "d1" || item["unit_count"] != 2.0 {
				t.Errorf("lost keys %+v", item)
			}
			response = `{"result":"written","date":"2026-11-22","items":[],"snapshot":{}}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response)), Request: r}, nil
	})
	if code := c.spread(args{flags: map[string]string{"turn": "e_cap"}, pos: []string{`{"title":"Lunch","dishes":[]}`}}); code != 0 || !strings.Contains(out.String(), "sp_0123456789abcdef") {
		t.Fatalf("%d %s", code, &out)
	}
	if code := c.items(args{flags: map[string]string{"turn": "e_cap"}, pos: []string{`[{"item":"Croquette","spread_id":"sp_0123456789abcdef","dish_id":"d1","unit_count":2}]`}}); code != 0 {
		t.Fatalf("%d %s", code, &out)
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}
