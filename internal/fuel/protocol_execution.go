package fuel

import (
	"context"
	"time"
)

// ProtocolExecution records counts and elapsed times without provider text.
// CodeMS ends before the durable outcome write and excludes provider time.
// Commit, publication and response rendering happen after this measurement.
type ProtocolExecution struct {
	Attempts          int     `json:"attempts"`
	InputTokens       int     `json:"input_tokens"`
	CachedInputTokens int     `json:"cached_input_tokens"`
	OutputTokens      int     `json:"output_tokens"`
	ReasoningTokens   int     `json:"reasoning_tokens"`
	ProviderMS        float64 `json:"provider_ms"`
	CodeMS            float64 `json:"code_ms"`
	Profile           string  `json:"profile"`
}

type protocolExecutionKey struct{}
type protocolExecutionClock struct {
	savedFacts bool
	profile    string
	start      time.Time
	provider   time.Duration
	usage      TransportUsage
	attempts   int
	raw        []byte
}

func protocolRecordUsage(ctx context.Context, usage TransportUsage, elapsed time.Duration) {
	if c, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock); ok {
		c.usage.InputTokens += usage.InputTokens
		c.usage.CachedTokens += usage.CachedTokens
		c.usage.OutputTokens += usage.OutputTokens
		c.usage.ThinkingTokens += usage.ThinkingTokens
		c.provider += elapsed
		c.attempts++
	}
}

func protocolExecution(ctx context.Context) *ProtocolExecution {
	c, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock)
	if !ok {
		return nil
	}
	return &ProtocolExecution{Attempts: c.attempts, InputTokens: c.usage.InputTokens, CachedInputTokens: c.usage.CachedTokens, OutputTokens: c.usage.OutputTokens, ReasoningTokens: c.usage.ThinkingTokens, ProviderMS: float64(c.provider) / float64(time.Millisecond), CodeMS: float64(time.Since(c.start)-c.provider) / float64(time.Millisecond), Profile: c.profile}
}
