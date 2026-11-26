package fuel

import "testing"

// Review 12, low finding: no long float, no ISO date and no raw metric id in a reply.
func TestProtocolReplyWordsForCustomValuesAndIds(t *testing.T) {
	for in, want := range map[float64]string{0.01234567890123: "0.012", 0.5: "0.5", 3.14159: "3.1", 12: "12", 0: "0"} {
		if got := protocolCustomNumber(in); got != want {
			t.Fatalf("custom number %v: %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"x_servings": "Servings", "x_alcoholic_drinks": "Alcoholic drinks", "x_": "Custom metric"} {
		if got := protocolMetricWords(in); got != want {
			t.Fatalf("metric words %q: %q, want %q", in, got, want)
		}
	}
	if a, b := protocolCustomPair(0.1234567890123, 0.1234567890124); a == b {
		t.Fatalf("a change must read as a change: %s to %s", a, b)
	}
	if a, b := protocolCustomPair(2, 3.5); a != "2" || b != "3.5" {
		t.Fatalf("plain pair: %s to %s", a, b)
	}
	if got := protocolDayWords("2026-11-24", "2026-11-26"); got != "Tue 24 Nov" {
		t.Fatalf("day words: %q", got)
	}
}
