package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// ProtocolOptimizedTransport enables the additive provider profile.
// Wrap the configured transport only when turn_protocol_optimized is enabled.
// The daemon config and transport wiring live outside this package's task scope.
type ProtocolOptimizedTransport struct{ Transport }

func protocolOptimized(t Transport) bool {
	_, ok := t.(*ProtocolOptimizedTransport)
	return ok
}

// protocolPlainLog keeps full context whenever the message can refer back.
func protocolPlainLog(req ProtocolContextRequest, c ProtocolContext) bool {
	if req.Turn.Mode != "auto" && req.Turn.Mode != "log" || len(req.SelectedItemIDs)+len(req.SelectedRecentKeys)+len(req.Selectors)+len(req.Dates) > 0 || req.SelectedPlanID != "" || req.PlanReference {
		return false
	}
	text := strings.TrimSpace(req.Message.Text + " " + req.Message.Transcript)
	if protocolSelectorWording(text) != normName(text) || protocolSelectorMutation(text) || protocolDeictic(text) || protocolAdditionalServing(text) || protocolCountAdditionRE.MatchString(normName(text)) || protocolAlcoholMoveRE.MatchString(normName(text)) || protocolUnresolvedDate(text) || len(protocolISODateRE.FindAllString(text, -1)) > 0 {
		return false
	}
	for _, phrase := range []string{"?", "plan", "planned", "ate it", "had it", "usual", "same", "again", "yesterday", "gestern", "tomorrow", "morgen", "actually", "only", "was", "were", "measured", "adjust", "instead", "half", "first", "last", "latest", "before", "earlier", "it", "this", "these", "those", "what", "how", "why", "should", "would", "could", "can", "compare", "goals", "budget", "remaining", "noch", "wieder", "war", "waren", "nur", "statt", "hälfte", "gemessen", "davon", "das", "diese", "was", "wie", "soll", "kann", "geplant", "gegessen"} {
		if strings.Contains(text, "?") || protocolPhrase(text, phrase) {
			return false
		}
	}
	loc, err := time.LoadLocation(req.Turn.TZ)
	if err != nil || len(protocolDates(text, req.Turn.EffectiveAt, loc)) > 0 {
		return false
	}
	// A matching stored name may be a correction without an explicit verb.
	return len(c.Selectors.Items) == 0
}

// protocolProviderContext trims only model data. Validation keeps the full snapshot.
func protocolProviderContext(req ProtocolContextRequest, c ProtocolContext) ([]byte, error) {
	if !protocolPlainLog(req, c) {
		return json.Marshal(c)
	}
	c.Days.Items = append([]ProtocolDay(nil), c.Days.Items...)
	for i := len(c.Days.Items) - 1; i >= 0; i-- {
		if c.Days.Items[i].Date != c.Turn.Date {
			c.Days.omit(i)
		}
	}
	c.Recent = protocolOmitted(c.Recent)
	c.History = protocolOmitted(c.History)
	c.Plans.ProtocolCollection = protocolOmitted(c.Plans.ProtocolCollection)
	c.Plans.DefaultPlanID = ""
	c.Goals.Inputs = protocolOmitted(c.Goals.Inputs)
	c.Goals.Result = nil
	c.Goals.LegacyTargets = nil
	return json.Marshal(c)
}

func protocolOmitted[T any](c ProtocolCollection[T]) ProtocolCollection[T] {
	c.OmittedCount += len(c.Items)
	c.Items = []T{}
	c.Complete = false
	return c
}

func protocolProviderRequest(req ProtocolContextRequest, built ProtocolContextResult, ids []string, effort string) (TransportRequest, error) {
	schema, err := turnproto.ProviderSchema(turnproto.Minimum, ids)
	if err != nil {
		return TransportRequest{}, err
	}
	data, err := protocolProviderContext(req, built.Context)
	return TransportRequest{Instructions: ProtocolOptimizedInstructions, Context: data, Images: built.Images, Schema: schema, SchemaName: "fuel_turn_answer", Effort: effort}, err
}

// Call retains the shared adapter and orders its stable fields before messages.
func (p *ProtocolOptimizedTransport) Call(ctx context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
	if provider, ok := p.Transport.(*OpenAITransport); ok {
		copy := *provider
		client := &http.Client{Timeout: 30 * time.Second}
		if provider.Client != nil {
			client = provider.Client
		}
		cloned := *client
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		cloned.Transport = protocolPrefixTransport{base: base}
		copy.Client = &cloned
		return copy.Call(ctx, req)
	}
	return p.Transport.Call(ctx, req)
}

type protocolPrefixTransport struct{ base http.RoundTripper }

func (p protocolPrefixTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	ordered := struct {
		Schema   json.RawMessage `json:"response_format"`
		Model    json.RawMessage `json:"model"`
		Messages json.RawMessage `json:"messages"`
		Effort   json.RawMessage `json:"reasoning_effort,omitempty"`
	}{fields["response_format"], fields["model"], fields["messages"], fields["reasoning_effort"]}
	// Refuse to silently drop a future adapter field.
	for key := range fields {
		if !protocolOneOf(key, "response_format", "model", "messages", "reasoning_effort") {
			return nil, errors.New("protocol: unsupported provider request fields")
		}
	}
	for _, key := range []string{"response_format", "model", "messages"} {
		if fields[key] == nil {
			return nil, errors.New("protocol: missing provider request field")
		}
	}
	body, err = json.Marshal(ordered)
	if err != nil {
		return nil, err
	}
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(body))
	cloned.ContentLength = int64(len(body))
	cloned.GetBody = nil
	return p.base.RoundTrip(cloned)
}
