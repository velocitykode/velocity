// Package aihook holds package ai's hooks for its drivers, tests and mcp: a
// driver makes an *ai.ProviderError, whose body is unexported so its text
// never reaches an error message, a test moves ai's clock, and mcp runs a
// tool as ai's runner does.
package aihook

import (
	"context"
	"encoding/json/jsontext"
	"time"

	"go.vel.build/velocity/internal/jsonschema"
)

// ProviderError returns an *ai.ProviderError; package ai sets it in init.
var ProviderError func(provider, kind string, status int, retryAfter time.Duration, body []byte) error

// Now is the clock ai's pauses read; a test replaces it.
var Now = time.Now

// The hooks below let package mcp run an ai.Tool as ai's runner does, with
// no exported ai name. tool is an *ai.Tool and call an ai.ToolCall, typed
// any because ai imports this package; ai sets them in init.

// Check returns input as tool's schema checks it, each enum value as the
// schema writes it, or a *problem.Fields the model can fix.
var Check func(tool any, input jsontext.Value) (jsontext.Value, error)

// Run runs call of tool as ai's runner does. unknown reports a call that
// may have acted without a known end: it panicked, or its time ran out.
var Run func(ctx context.Context, tool, call any) (out any, unknown bool, err error)

// Text returns what a model reads for a tool's error, and false when it
// reads "tool failed".
var Text func(err error) (string, bool)

// Lease is the only hold an ai.Schema has on a schema package mcp lends
// it, so letting it go frees the schema whoever keeps the tool.
type Lease interface {
	// Hold holds the schemas of all, the leases of one turn, until release,
	// which the turn calls once when it ends: every one of them, or none
	// and why.
	Hold(ctx context.Context, all []Lease) (release func(), err error)
	// Schema returns the schema and its built patterns, nil while
	// they are not held.
	Schema() (*jsonschema.Schema, jsonschema.Patterns)
}

// LeasedSchema returns the ai.Schema of l, which a turn holds from its
// start until it ends in any way.
var LeasedSchema func(l Lease) any

// PauseOf returns the id of the pause a gated call belongs to, and false
// outside its Approval and its run after Resume.
var PauseOf func(ctx context.Context) (string, bool)
