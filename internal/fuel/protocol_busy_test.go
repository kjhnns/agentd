package fuel

import (
	"testing"
)

// Each provider failure class keeps its fixed reply.
func TestProtocolBusyLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    *ProtocolFailure
		want string
	}{
		{"nil", nil, ""},
		{"no transport", &ProtocolFailure{Code: "invalid_operations"}, ""},
		{"rate limited", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "rate_limited"}}, protocolBusySentence},
		{"timeout", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "timeout"}}, protocolTimeoutSentence},
		{"unavailable", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "unavailable"}}, protocolBusySentence},
		{"auth", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "auth"}}, ""},
		{"failed", &ProtocolFailure{Code: "transport", Transport: &CodexFailure{Class: "failed"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := protocolBusyLine(tc.f)
			if got != tc.want {
				t.Fatalf("reply %q, want %q", got, tc.want)
			}
		})
	}
}
