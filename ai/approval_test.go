package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/problem"
)

// TestApprovalWiring checks what a turn that can pause needs before any
// model call: an owner, the store, and no nesting.
func TestApprovalWiring(t *testing.T) {
	r := newRig(t, nil, text("x"))
	gatedTool := Tool{Name: "pay", Approval: Always, Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}

	if _, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{gatedTool}}, User("x")); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("no owner = %v", err)
	}

	if _, err := Run[string](t.Context(), r.c, Agent{Owner: "u", Tools: []Tool{gatedTool}}, User("x")); !errors.Is(err, ErrNoStore) {
		t.Fatalf("no store = %v", err)
	}

	if _, err := Resume[string](t.Context(), r.c, Agent{Owner: "u"}, "id", nil); !errors.Is(err, ErrNoStore) {
		t.Fatalf("resume no store = %v", err)
	}

	if _, err := r.c.Pause(t.Context(), "id"); !errors.Is(err, ErrNoStore) {
		t.Fatalf("pause no store = %v", err)
	}

	if err := r.c.Settle(t.Context(), "id", nil); !errors.Is(err, ErrNoStore) {
		t.Fatalf("settle no store = %v", err)
	}

	// A run in a tool cannot pause, nor resume.
	var nested, resumed error
	outer := Tool{Name: "ask", Run: func(ctx context.Context, _ ToolCall) (any, error) {
		_, nested = Run[string](ctx, r.c, Agent{Owner: "u", Tools: []Tool{gatedTool}}, User("q"))
		_, resumed = Resume[string](ctx, r.c, Agent{Owner: "u"}, "id", nil)

		return nil, nested
	}}

	r = newRig(t, nil, calls("ask", `{}`), text("ok"))
	if _, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{outer}}, User("x")); err != nil || !errors.Is(nested, ErrNestedApproval) || !errors.Is(resumed, ErrNestedApproval) {
		t.Fatalf("nested = %v, %v, %v", err, nested, resumed)
	}
}

func TestCheckDecisions(t *testing.T) {
	waiting := []string{"a", "b"}
	if err := checkDecisions(waiting, map[string]Decision{"a": {Approved: true}, "b": {Reason: "no"}}); err != nil {
		t.Fatal(err)
	}

	err := checkDecisions(waiting, map[string]Decision{"a": {Approved: true, Reason: "x"}, "z\n" + strings.Repeat("y", 100): {}})
	de, ok := errors.AsType[*DecisionError](err)
	if !ok || !errors.Is(err, problem.Invalid) || de.Calls["a"] == "" || de.Calls["b"] == "" || len(de.Calls) != 3 || strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), strings.Repeat("y", 70)) {
		t.Fatalf("decisions = %v", err)
	}

	if !strings.HasPrefix(err.Error(), "ai: decisions do not match the pause: a: ") {
		t.Fatalf("text = %q", err)
	}
	// At most 8 calls that are not of the pause are named; the rest are
	// counted in one entry.
	many := map[string]Decision{"a": {Approved: true}, "b": {Approved: true}}
	for i := range 1000 {
		many[fmt.Sprintf("x%04d", i)] = Decision{}
	}

	de, _ = errors.AsType[*DecisionError](checkDecisions(waiting, many))
	if de == nil || len(de.Calls) != 9 || de.Calls["x0000"] == "" || de.Calls["x0007"] == "" || de.Calls["992 others"] != "are not calls of this pause" {
		t.Fatalf("many = %v", de)
	}
}

func TestApprovalJSON(t *testing.T) {
	at := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	e := Event{Kind: KindApproval, Pause: &Pause{ID: "p", Owner: "secret-owner", Calls: []ToolCall{{ID: "c", Name: "pay", Input: []byte(`{"n":1}`), Wire: "w"}}, Expires: at}}
	b, err := e.MarshalJSON()
	if err != nil || string(b) != `{"pause":{"id":"p","calls":[{"id":"c","name":"pay","input":{"n":1}}],"expires":"2026-12-27T00:00:00Z"}}` {
		t.Fatalf("approval = %s, %v", b, err)
	}

	if b, _ := Always(t.Context(), ToolCall{}); !b {
		t.Fatal("Always said no")
	}
}
