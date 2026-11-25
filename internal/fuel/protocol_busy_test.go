package fuel

import (
	"strings"
	"testing"
)

// A throttled, slow or unreachable provider gets the busy sentence. Every other failure keeps its own reply.
func TestProtocolBusyLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    *ProtocolFailure
		busy bool
	}{
		{"nil", nil, false},
		{"no transport", &ProtocolFailure{Code: "invalid_operations"}, false},
		{"rate limited", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "rate_limited"}}, true},
		{"timeout", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "timeout"}}, true},
		{"unavailable", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "unavailable"}}, true},
		{"auth", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "auth"}}, false},
		{"failed", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "failed"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := protocolBusyLine(tc.f)
			if (got != "") != tc.busy {
				t.Fatalf("busy line %q", got)
			}
			if tc.busy && (!strings.Contains(got, "busy") || strings.Contains(got, "could not process") || strings.Contains(got, "tried again")) {
				t.Fatalf("wording %q", got)
			}
		})
	}
}
