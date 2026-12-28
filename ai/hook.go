package ai

import (
	"context"
	"encoding/json/jsontext"

	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/probe"
)

// init lets package mcp check, run and read a tool as the runner does,
// and read the pause a gated call belongs to.
func init() {
	aihook.Check = func(tool any, input jsontext.Value) (jsontext.Value, error) {
		return tool.(*Tool).Input.check(input)
	}

	aihook.Run = runHooked
	aihook.Text = toolText
	aihook.PauseOf = pauseOf
	aihook.LeasedSchema = func(l aihook.Lease) any { return Schema{lease: l} }
}

// runHooked runs call of tool as the runner does, outside a turn: the span
// is execute_tool, with no ToolRan event, which needs a turn.
func runHooked(ctx context.Context, tool, call any) (any, bool, error) {
	t, c := tool.(*Tool), call.(ToolCall)

	// Open the execute_tool span, as the runner does, without a step.
	start := func(ctx context.Context) (context.Context, func(error, []byte)) {
		op := probe.Start(ctx, probe.Tool, "execute_tool "+c.Name, "", []any{attrOperation, "execute_tool", attrTool, c.Name, attrCallID, c.ID})

		return op.Inside(ctx), func(err error, _ []byte) { op.End(0, err) }
	}

	return invoke(ctx, t, c, start, func(out any) (any, error) { return out, nil })
}
