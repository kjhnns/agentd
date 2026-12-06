package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/wsutil"
)

// TestEventsSendsBearerHeaderNotQuery (hardening item 14): the CLI event
// stream authenticates with the Authorization header; the server no longer
// accepts ?token=, and a token in a URL would land in logs.
func TestEventsSendsBearerHeaderNotQuery(t *testing.T) {
	got := make(chan *http.Request, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Clone(r.Context())
		conn, err := wsutil.Upgrade(w, r)
		if err != nil {
			return
		}
		conn.Close()
	}))
	defer ts.Close()
	c := NewClient(strings.TrimPrefix(ts.URL, "http://"), "sekret", 0)
	_, stop, err := c.Events("s1")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	defer stop()
	r := <-got
	if r.URL.RawQuery != "" {
		t.Errorf("handshake query = %q, want none", r.URL.RawQuery)
	}
	if h := r.Header.Get("Authorization"); h != "Bearer sekret" {
		t.Errorf("Authorization = %q, want the bearer", h)
	}
}
