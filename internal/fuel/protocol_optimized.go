package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// ProtocolOptimizedTransport enables the additive provider profile.
// Wrap the configured transport only when turn_protocol_optimized is enabled.
// The daemon config and transport wiring live outside this package's task scope.
type ProtocolOptimizedTransport struct{ Transport }

func (*ProtocolOptimizedTransport) ProtocolOptimized() bool { return true }

func protocolOptimized(t Transport) bool {
	capability, ok := t.(interface{ ProtocolOptimized() bool })
	return ok && capability.ProtocolOptimized()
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
	// Put the schema in the system prefix, not only in response_format.
	// JSON member order alone does not control the provider token prefix.
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(fields["messages"], &messages); err != nil {
		return nil, err
	}
	if len(messages) > 0 {
		var role, instructions string
		if json.Unmarshal(messages[0]["role"], &role) == nil && role == "system" && json.Unmarshal(messages[0]["content"], &instructions) == nil {
			messages[0]["content"], err = json.Marshal(instructions + "\nOutput format:\n" + string(fields["response_format"]))
			if err != nil {
				return nil, err
			}
			fields["messages"], err = json.Marshal(messages)
			if err != nil {
				return nil, err
			}
		}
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
