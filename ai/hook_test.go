package ai

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/span"
	"go.vel.build/velocity/problem"
)

// TestHookRun checks that aihook.Run runs a tool as the runner does: the
// call in ctx, the Timeout bound, an execute_tool span, a panic recovered
// as a call in doubt.
func TestHookRun(t *testing.T) {
	call := ToolCall{ID: "c1", Name: "echo", Input: jsontext.Value(`{"a":1}`)}

	// The tool sees its call, and its result comes back as it is, in an
	// execute_tool span.
	sink := span.NewSink(1)
	t.Cleanup(sink.Close)
	ctx, rec := sink.Start(t.Context(), span.Command, "", "")
	echo := &Tool{Name: "echo", Run: func(ctx context.Context, c ToolCall) (any, error) {
		got, ok := CallOf(ctx)
		if !ok || got.ID != "c1" {
			t.Errorf("CallOf = %v, %v", got, ok)
		}

		return map[string]int{"a": 1}, nil
	}}

	out, unknown, err := aihook.Run(ctx, echo, call)
	if err != nil || unknown || out.(map[string]int)["a"] != 1 {
		t.Fatalf("run = %v, %v, %v", out, unknown, err)
	}

	if s := rec.Slots(); len(s) != 1 || s[0].Name != "execute_tool echo" || s[0].Kind != span.Tool || !s[0].Done {
		t.Errorf("spans = %+v", s)
	}

	sink.Finish(rec, 0, span.OK)

	// A tool's error is known; a panic and a timeout are not.
	boom := &Tool{Name: "boom", Run: func(context.Context, ToolCall) (any, error) { return nil, errors.New("no") }}
	if _, unknown, err := aihook.Run(t.Context(), boom, call); err == nil || unknown {
		t.Errorf("error = %v, unknown %v", err, unknown)
	}

	panics := &Tool{Name: "panics", Run: func(context.Context, ToolCall) (any, error) { panic("x") }}
	if out, unknown, err := aihook.Run(t.Context(), panics, ToolCall{Name: "panics"}); err == nil || err.Error() != "ai: tool panics panicked" || !unknown || out != nil {
		t.Errorf("panic = %v, %v, %v", out, unknown, err)
	}

	synctest.Test(t, func(t *testing.T) {
		slow := &Tool{Name: "slow", Timeout: time.Second, Run: func(ctx context.Context, _ ToolCall) (any, error) {
			<-ctx.Done()

			return nil, ctx.Err()
		}}

		if _, unknown, err := aihook.Run(t.Context(), slow, call); !errors.Is(err, context.DeadlineExceeded) || !unknown {
			t.Errorf("timeout = %v, unknown %v", err, unknown)
		}
	})
}

// TestHookCheckText checks aihook.Check against a tool's schema and
// aihook.Text against the runner's error text.
func TestHookCheckText(t *testing.T) {
	type in struct {
		N int `json:"n"`
	}

	tool := new(Func("count", "counts", func(context.Context, in) (int, error) { return 0, nil }))
	if got, err := aihook.Check(tool, jsontext.Value(`{"n":2}`)); err != nil || string(got) != `{"n":2}` {
		t.Errorf("check = %s, %v", got, err)
	}

	if _, err := aihook.Check(tool, jsontext.Value(`{"n":"x"}`)); err == nil {
		t.Error("check took a string for an int")
	}

	if text, ok := aihook.Text(problem.New(problem.Invalid, "bad n")); !ok || text != "bad n" {
		t.Errorf("text = %q, %v", text, ok)
	}

	if text, ok := aihook.Text(errors.New("secret")); ok || text != "tool failed" {
		t.Errorf("hidden = %q, %v", text, ok)
	}
}
