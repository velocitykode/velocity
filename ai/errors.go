package ai

import (
	"errors"
	"fmt"
	"time"

	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/problem"
)

// The errors a turn returns.
var (
	// ErrSteps means the turn reached its MaxSteps, nested runs included.
	ErrSteps = errors.New("ai: too many steps")
	// ErrBudget means the turn used its Budget of tokens.
	ErrBudget = errors.New("ai: token budget used")
	// ErrDepth means a run nested deeper than MaxDepth.
	ErrDepth = errors.New("ai: runs nested too deep")
	// ErrReply means the provider sent a reply the turn cannot use, such as
	// two tool calls with one ID.
	ErrReply = errors.New("ai: malformed reply")
	// ErrInput means a file is over AIMaxFile or a request over AIMaxInput.
	ErrInput = problem.New(problem.TooLarge, "ai: input too large")
	// ErrShutdown means the app began to shut down during the turn.
	ErrShutdown = problem.New(problem.Unavailable, "ai: shutting down")
	// ErrBusy means the client has AIMaxInFlight provider calls open.
	ErrBusy = problem.New(problem.Unavailable, "ai: too many provider calls")
)

// ProviderError is a provider's refusal or failure of a call, after the
// HTTP client's retries. Its message names the provider, the kind and the
// status, never the provider's body.
type ProviderError struct {
	// Provider is the driver's name, such as anthropic.
	Provider string
	// Kind is rate_limited, overloaded, credits, auth, invalid or failed.
	Kind string
	// Status is the HTTP status; 0 for an error event after a 200.
	Status int
	// RetryAfter is the wait the provider asked for, or 0.
	RetryAfter time.Duration
	// body is the provider's answer, its key values removed.
	body []byte
}

// init lets the drivers make a ProviderError with its body.
func init() {
	aihook.ProviderError = func(provider, kind string, status int, retryAfter time.Duration, body []byte) error {
		return &ProviderError{Provider: provider, Kind: kind, Status: status, RetryAfter: retryAfter, body: body}
	}
}

// Error returns, for example, "ai: anthropic: rate_limited (429)".
func (e *ProviderError) Error() string {
	return fmt.Sprintf("ai: %s: %s (%d)", e.Provider, e.Kind, e.Status)
}

// Class returns the kind and status, for telemetry.
func (e *ProviderError) Class() (kind string, status int) { return e.Kind, e.Status }

// Body returns the provider's answer, its key values removed. It can hold
// prompt text: log it only where the app keeps such text.
func (e *ProviderError) Body() []byte { return e.body }

// Unwrap returns problem.Unavailable for rate_limited and overloaded, so
// web answers 503; nil for the others.
func (e *ProviderError) Unwrap() error {
	if e.Kind == "rate_limited" || e.Kind == "overloaded" {
		return problem.Unavailable
	}

	return nil
}
