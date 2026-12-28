package ai

import (
	"context"
	"iter"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
)

// Driver opens a provider for Open, such as anthropic.
type Driver interface {
	// Name returns the name AIDriver picks it by.
	Name() string
	// Open returns the provider for cfg.
	Open(ctx context.Context, app *velocity.App, cfg Config) (Provider, error)
}

// Provider speaks one vendor's wire. The step loop, the tools, the checks
// and the telemetry are the client's.
type Provider interface {
	// Send sends one model call and yields its reply as it streams.
	Send(ctx context.Context, req Request) iter.Seq2[Chunk, error]
	// Close releases what it holds.
	Close() error
}

// Request is one model call.
type Request struct {
	Model, Instructions string
	// Messages are sent in order; a tool result goes in the vendor's
	// tool-result role, never as user or system text.
	Messages []Message
	Tools    []ToolSpec
	// Output is the schema of a typed answer; nil for text.
	Output    *Schema
	MaxTokens int
	Key       config.Secret
}

// ToolSpec is a tool as the model is told about it.
type ToolSpec struct {
	Name, Description string
	Input             Schema
}

// Chunk is one piece of a streamed reply: text, a whole tool call, or the
// end with its usage and stop reason.
type Chunk struct {
	Text string
	// Call is a whole tool call, with the provider's own ID in Wire.
	Call *ToolCall
	// Usage adds to the call's; a driver may send it in parts.
	Usage Usage
	// Stop, Model and ID count once given; Model and ID are the
	// provider's, cleaned before telemetry sees them.
	Stop      Stop
	Model, ID string
}
