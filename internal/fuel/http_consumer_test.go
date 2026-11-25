package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolHTTPCalendar(t *testing.T) {
	for _, zone := range []string{"Pacific/Honolulu", "Pacific/Kiritimati", ""} {
		t.Run(zone, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.clk.Add(13 * time.Hour)
			if zone != "" {
				c7PutGoals(t, h, `{"schema":"fuel.goals/1","tz":"`+zone+`"}`, nil, 200)
			}
			loc, err := h.svc.accountLocation(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			want := accountDate(h.clk.Now(), loc)
			h.svc.o.TurnProtocolEnabled = true
			h.svc.o.ProtocolProvider, h.svc.o.ProtocolModel = "fake", "test"
			calls := 0
			h.svc.o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if c.Turn.Date != want || c.Turn.TZ != loc.String() {
					t.Fatalf("wrong account calendar: %+v", c.Turn)
				}
				return []turnproto.Operation{executorAdd(c, executorFood("meal"), "add")}
			}, &calls)
			rec := h.logText("http-calendar", "meal")
			localCheck(t, rec)
			out := decode[LogResponse](t, rec)
			if calls != 1 || out.Status != StatusDone || out.Snapshot.Date != want {
				t.Fatalf("response %+v calls %d", out, calls)
			}
		})
	}
}

func TestProtocolHTTPPhotoRollback(t *testing.T) {
	for _, phase := range []string{"cancel_before_admission", "admitted_failure"} {
		t.Run(phase, func(t *testing.T) {
			h := newConsumerHarness(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h.svc.o.ProtocolProvider, h.svc.o.ProtocolModel = "fake", "test"
			h.svc.o.ProtocolTransport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				return nil, TransportUsage{}, errors.New("private answer")
			})
			if phase == "cancel_before_admission" {
				h.svc.o.Commit = func(ctx context.Context, fn func(context.Context) error) error {
					cancel()
					return ctx.Err()
				}
			}
			rec := httptest.NewRecorder()
			raw := testJPEG(8, 8)
			h.svc.runHTTPProtocol(ctx, rec, logInput{ClientID: "rollback-http", Text: "private food"}, []*processedImage{{Stored: raw, Model: raw}}, nil, h.clk.Now(), h.clk.Now(), time.UTC)
			want := 0
			if phase == "admitted_failure" {
				want = 1
				localCheck(t, rec)
			}
			if got := len(h.svc.photos.meta); got != want {
				t.Fatalf("photo count %d want %d: %s", got, want, rec.Body)
			}
			h.restart()
			h.svc.Stop()
			if got := len(h.svc.photos.meta); got != want {
				t.Fatalf("restart photo count %d want %d", got, want)
			}
			files, err := os.ReadDir(h.svc.photos.dir)
			if err != nil {
				t.Fatal(err)
			}
			jpg := 0
			for _, file := range files {
				if strings.HasSuffix(file.Name(), ".jpg") {
					jpg++
				}
			}
			if jpg != want {
				t.Fatalf("photo files %d want %d", jpg, want)
			}
		})
	}
}

func TestProtocolHTTPFailureLogging(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"invalid json", `private answer`},
		{"unknown field", `{"private food":true}`},
		{"invalid operation", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			h.svc.o.TurnProtocolEnabled = true
			h.svc.o.ProtocolProvider, h.svc.o.ProtocolModel = "fake", "test"
			h.svc.o.ProtocolTransport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				return json.RawMessage(tc.raw), TransportUsage{}, nil
			})
			if tc.name == "invalid operation" {
				calls := 0
				h.svc.o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					op := executorAdd(c, executorFood("private food"), "private_food")
					add := op.Payload.(turnproto.Add)
					add.When.Date = "1900-01-01"
					op.Payload = add
					return []turnproto.Operation{op}
				}, &calls)
			}
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			rec := h.logText("failed-logging", "private prompt food")
			localCheck(t, rec)
			out := decode[LogResponse](t, rec)
			turn, err := h.svc.local.db.GetTurn(context.Background(), out.EntryID)
			if err != nil || turn.State != sqlstore.TurnFailed {
				t.Fatalf("not failed: %+v %v", turn, err)
			}
			var failure ProtocolFailure
			if err := json.Unmarshal(turn.Failure, &failure); err != nil {
				t.Fatal(err)
			}
			lines := []string{}
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "protocol turn failed") {
					lines = append(lines, line)
				}
			}
			issueCode, issuePath := "", ""
			if len(failure.Issues) > 0 {
				issueCode, issuePath = failure.Issues[0].Code, protocolIssueLogPath(failure.Issues[0].Path)
			}
			if tc.name == "invalid operation" && issueCode == "" {
				t.Fatal("missing semantic issue")
			}
			if len(lines) != 1 || !strings.Contains(lines[0], out.EntryID) || !strings.Contains(lines[0], `failure_code="`+failure.Code+`"`) || !strings.Contains(lines[0], `issue_code="`+issueCode+`"`) || !strings.Contains(lines[0], `issue_path="`+issuePath+`"`) {
				t.Fatalf("diagnostic: %s", &logs)
			}
			if strings.Contains(logs.String(), "private") {
				t.Fatalf("content leaked: %s", &logs)
			}
			logs.Reset()
			localCheck(t, h.logText("failed-logging", "private prompt food"))
			if strings.Contains(logs.String(), "protocol turn failed") {
				t.Fatal("replay logged failure again")
			}
		})
	}
}

func TestProtocolIssueLogPath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"operations.fix_walnuts.target.selector_id", "operations.*.target.selector_id"},
		{"operations.protein_g.source", "operations.*.source"},
		{"$.operations[3].payload.private food", "$.operations[*].payload.*"},
		{"$.private\nanswer", "$.*"},
		{"context_id", "context_id"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			if got := protocolIssueLogPath(tc.in); got != tc.want {
				t.Fatalf("%q want %q", got, tc.want)
			}
		})
	}
}
