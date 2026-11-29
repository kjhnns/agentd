package main

import "testing"

// The startup log names whether a bearer is set, never a fragment of it.
func TestRedactShowsNoFragment(t *testing.T) {
	if got := redact("bd0123456789"); got != "set" {
		t.Fatalf("redact = %q", got)
	}
	if got := redact(""); got != "(none)" {
		t.Fatalf("redact empty = %q", got)
	}
}
