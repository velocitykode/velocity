package ai

import (
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Usage is the tokens a model call, or a whole turn, used.
type Usage struct {
	// Input is every token sent, the cached ones included; Output every
	// token made, thinking included.
	Input  int `json:"input"`
	Output int `json:"output"`
	// CacheRead and CacheWrite are the input tokens read from and written
	// to the provider's prompt cache.
	CacheRead  int `json:"cache_read,omitzero"`
	CacheWrite int `json:"cache_write,omitzero"`
}

// Add returns the sum of u and v.
func (u Usage) Add(v Usage) Usage {
	return Usage{u.Input + v.Input, u.Output + v.Output, u.CacheRead + v.CacheRead, u.CacheWrite + v.CacheWrite}
}

// Stop is why a model call or a turn stopped.
type Stop string

// The stop reasons.
const (
	StopDone    Stop = "done"    // a finished answer
	StopLength  Stop = "length"  // reached its token or context limit
	StopTool    Stop = "tool"    // a model call that asked for tools; a turn never ends with it
	StopRefused Stop = "refused" // a refusal, or the provider's safety filter
	StopPaused  Stop = "paused"  // a turn waiting for approval; a model call never has it
	StopOther   Stop = "other"   // any other reason the provider gave
)

// Call is the before event of each model call: every step, the repair
// call and nested runs. A listener's error stops the call and comes back
// to its caller, so the app can hold an owner to a budget.
type Call struct {
	// Agent is the agent's name; Owner the user it acts for, or "".
	Agent, Owner string
	// Provider and Model are as the app named them.
	Provider, Model string
	// Operation is chat or embeddings.
	Operation string
	// Step counts the turn's model calls from 1; 0 outside a turn.
	Step int
}

// Called is the after event of a model call, answered or failed.
type Called struct {
	Agent, Owner, Provider, Model, Operation string
	Step                                     int
	// Usage and Stop are the answer's; zero on a failure.
	Usage Usage
	Stop  Stop
	// Stream is true for a streamed call; FirstChunk is when its first
	// piece came, and Duration the whole call.
	Stream               bool
	FirstChunk, Duration time.Duration
	// Status is the provider's HTTP status on a failure, or 0.
	Status int
	// Error is a ProviderError's kind, or busy, timeout, canceled or
	// error; "" when it answered.
	Error string
}

// ToolRan is the after event of a tool call.
type ToolRan struct {
	Agent, Tool, CallID string
	Step                int
	Duration            time.Duration
	// Error is error, panic, timeout or canceled; "" when it returned.
	Error string
}

// Finished is the after event of a turn: answered, paused or failed.
type Finished struct {
	Agent, Owner string
	// Provider and Model are the last ones called.
	Provider, Model string
	Steps, Tools    int
	// Usage sums every step, a failed turn's included.
	Usage Usage
	Stop  Stop
	// Pause is the pause this turn made; Resumed the one it went on from.
	Pause, Resumed string
	// Error is as in Called, or steps, budget, output, input or shutdown.
	Error    string
	Duration time.Duration
}

// InDoubt is the after event of a resume refused because a call of its
// pause may have run; a person must Settle it.
type InDoubt struct {
	Agent, Owner, Pause string
	// Tools are the tools whose calls are not known to be done.
	Tools []string
}

// The ai event points.
var (
	callCheck = probe.NewBefore[Call]()
	called    = probe.NewAfter[Called](nil)
	toolRan   = probe.NewAfter[ToolRan](nil)
	finished  = probe.NewAfter[Finished](nil)
	inDoubt   = probe.NewAfter[InDoubt](nil)
)
