package ai

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
)

// TestRunText runs a text turn: the request it sends, the answer, the
// messages to keep, the events and the log line.
func TestRunText(t *testing.T) {
	r := newRig(t, map[string]any{"AIModel": "m1", "AIDriver": "fake"}, text("Hello there friend"))
	ch := listen(r.app)

	a := Agent{Name: "greeter", Instructions: "Be brief.", MaxTokens: 100, Owner: "u1"}
	res, err := Run[string](t.Context(), r.c, a, User("hi"))
	if err != nil {
		t.Fatal(err)
	}

	if res.Output != "Hello there friend" || res.Text != res.Output || res.Steps != 1 || res.Stop != StopDone || res.Model != "fake-1" || res.Usage != (Usage{Input: 3, Output: 2}) {
		t.Fatalf("res = %+v", res)
	}

	if len(res.Messages) != 2 || res.Messages[1].Role != RoleAssistant || res.Messages[1].Text != res.Output {
		t.Fatalf("messages = %+v", res.Messages)
	}

	req := r.f.requests()[0]
	if req.Model != "m1" || req.Instructions != "Be brief." || req.MaxTokens != 100 || req.Output != nil || len(req.Messages) != 1 {
		t.Fatalf("request = %+v", req)
	}

	// The events carry names, counts and classes, never text.
	c := next[Called](t, ch)
	if c.Agent != "greeter" || c.Owner != "u1" || c.Provider != "fake" || c.Model != "m1" || c.Operation != "chat" || c.Step != 1 || !c.Stream || c.Usage.Output != 2 || c.Stop != StopDone || c.Error != "" || c.FirstChunk <= 0 {
		t.Fatalf("called = %+v", c)
	}

	f := next[Finished](t, ch)
	if f.Steps != 1 || f.Usage.Input != 3 || f.Stop != StopDone || f.Error != "" || f.Model != "m1" {
		t.Fatalf("finished = %+v", f)
	}

	if !strings.Contains(r.log.String(), `"msg":"ai run"`) || strings.Contains(r.log.String(), "Hello") || strings.Contains(r.log.String(), `"hi"`) {
		t.Fatalf("log = %s", r.log)
	}
}

// Triage is a typed answer with tags and an app rule.
type Triage struct {
	Category string `json:"category" schema:"oneof=billing|bug"`
	Priority int    `json:"priority" schema:"min=1,max=5"`
}

// Validate is the app's own rule; a priority of 4 is refused with another
// error to show it ends the turn.
func (tr Triage) Validate() error {
	if tr.Priority == 4 {
		return errors.New("four is unlucky")
	}

	var errs validate.Errors
	if tr.Category == "bug" && tr.Priority < 2 {
		errs.Add("priority", "A bug is at least priority 2.")
	}

	return errs.Err()
}

// TestRunTyped checks a typed answer: told the schema, checked, repaired
// once, refused after a second break.
func TestRunTyped(t *testing.T) {
	// The first reply passes; the case of the enum is folded.
	r := newRig(t, nil, text(`{"category":"Billing","priority":3}`))
	res, err := Run[Triage](t.Context(), r.c, Agent{}, User("x"))
	if err != nil || res.Output != (Triage{"billing", 3}) || r.f.requests()[0].Output == nil {
		t.Fatalf("typed = %+v, %v", res, err)
	}

	// A broken reply gets one repair message, then passes.
	r = newRig(t, nil, text(`{"category":"bug","priority":9}`), text(`{"category":"bug","priority":2}`))
	res, err = Run[Triage](t.Context(), r.c, Agent{}, User("x"))
	if err != nil || res.Output.Priority != 2 || res.Steps != 2 {
		t.Fatalf("repaired = %+v, %v", res, err)
	}

	repair := r.f.requests()[1].Messages
	if last := repair[len(repair)-1]; last.Role != RoleUser || !strings.Contains(last.Text, "priority: Must be at most 5.") {
		t.Fatalf("repair message = %+v", last)
	}

	// A second break is an OutputError naming fields, never the reply.
	r = newRig(t, nil, text(`{"category":"bug","priority":9}`), text(`{"category":"bug","priority":1,"secret":"x"}`))
	_, err = Run[Triage](t.Context(), r.c, Agent{}, User("x"))
	oe, ok := errors.AsType[*OutputError](err)
	if !errors.Is(err, ErrOutput) || !ok || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "(the reply)") && !strings.Contains(err.Error(), "field") || oe.Fields == nil {
		t.Fatalf("broken twice = %v", err)
	}

	// A Validate field error gets the repair too.
	r = newRig(t, nil, text(`{"category":"bug","priority":1}`), text(`{"category":"bug","priority":3}`))
	res, err = Run[Triage](t.Context(), r.c, Agent{}, User("x"))
	if err != nil || res.Output.Priority != 3 || !strings.Contains(r.f.requests()[1].Messages[2].Text, "A bug is at least priority 2.") {
		t.Fatalf("validate repair = %+v, %v", res, err)
	}

	// Another error from Validate ends the turn as it is.
	r = newRig(t, nil, text(`{"category":"billing","priority":4}`))
	if _, err := Run[Triage](t.Context(), r.c, Agent{}, User("x")); err == nil || err.Error() != "four is unlucky" {
		t.Fatalf("validate error = %v", err)
	}

	// A type the model cannot be told about fails before any call.
	r = newRig(t, nil)
	if _, err := Run[map[string]int](t.Context(), r.c, Agent{}, User("x")); err == nil || len(r.f.requests()) != 0 {
		t.Fatalf("map = %v", err)
	}
}

// LookupIn is a tool's arguments.
type LookupIn struct {
	ID int `json:"id" schema:"min=1"`
}

// TestTools runs a turn whose reply calls three tools at once: they run
// beside each other, their results go back in the reply's order, and each
// is a span and an event.
func TestTools(t *testing.T) {
	r := newRig(t, nil, calls("lookup", `{"id":1}`, "lookup", `{"id":2}`, "lookup", `{"id":3}`), text("done"))
	ch := listen(r.app)

	// Each call waits until all three run at once.
	var running atomic.Int32
	all := make(chan struct{})
	lookup := Func("lookup", "Look one up.", func(ctx context.Context, in LookupIn) (map[string]int, error) {
		if running.Add(1) == 3 {
			close(all)
		}

		select {
		case <-all:
		case <-time.After(10 * time.Second):
			return nil, errors.New("not run beside each other")
		}

		if c, ok := CallOf(ctx); !ok || c.Name != "lookup" || len(c.ID) != 26 {
			return nil, errors.New("no call in ctx")
		}

		time.Sleep(time.Duration(4-in.ID) * time.Millisecond)

		return map[string]int{"id": in.ID}, nil
	})

	res, err := Run[string](t.Context(), r.c, Agent{Name: "a", Tools: []Tool{lookup}}, User("x"))
	if err != nil {
		t.Fatal(err)
	}

	results := res.Messages[2].Results
	if len(results) != 3 || results[0].Content != `{"id":1}` || results[2].Content != `{"id":3}` || results[1].Error {
		t.Fatalf("results = %+v", results)
	}

	calls := res.Messages[1].Calls
	if results[0].Call != calls[0].ID || calls[0].ID == calls[1].ID || calls[0].Wire == "" {
		t.Fatalf("calls = %+v", calls)
	}

	// The model is told each tool and its schema.
	if spec := r.f.requests()[0].Tools[0]; spec.Name != "lookup" || !strings.Contains(string(spec.Input.JSON(Dialect{})), `"id"`) {
		t.Fatalf("spec = %+v", spec)
	}

	if tr := next[ToolRan](t, ch); tr.Tool != "lookup" || tr.Agent != "a" || tr.Step != 1 || tr.Error != "" || len(tr.CallID) != 26 {
		t.Fatalf("tool ran = %+v", tr)
	}

	if f := next[Finished](t, ch); f.Tools != 3 || f.Steps != 2 {
		t.Fatalf("finished = %+v", f)
	}
}

// TestSerial checks that a reply calling a Serial tool, or a client with
// one tool at a time, runs its calls in order.
func TestSerial(t *testing.T) {
	for _, tt := range []struct {
		name   string
		serial bool
		fields map[string]any
	}{{"serial tool", true, nil}, {"one at a time", false, map[string]any{"AIToolParallel": 1}}} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, tt.fields, calls("step", `{"id":1}`, "step", `{"id":2}`, "step", `{"id":3}`), text("ok"))
			var order []int
			var inside atomic.Int32
			step := Func("step", "A step.", func(_ context.Context, in LookupIn) (int, error) {
				if inside.Add(1) > 1 {
					return 0, errors.New("two at once")
				}
				defer inside.Add(-1)
				order = append(order, in.ID)
				time.Sleep(time.Millisecond)

				return in.ID, nil
			})
			step.Serial = tt.serial

			if _, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{step}}, User("x")); err != nil || fmt.Sprint(order) != "[1 2 3]" {
				t.Fatalf("order = %v, %v", order, err)
			}
		})
	}
}

// TestToolPanicLevel checks a panic logs at ERROR, whatever it holds.
func TestToolPanicLevel(t *testing.T) {
	r := newRig(t, nil, calls("t", `{}`), text("ok"))
	tl := Tool{Name: "t", Run: func(context.Context, ToolCall) (any, error) { panic(problem.NotFound) }}
	if _, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{tl}}, User("x")); err != nil {
		t.Fatal(err)
	}

	if l := levelOf(r.log.String(), "ai tool failed"); l != "ERROR" {
		t.Fatalf("panic logged at %q", l)
	}
}

// TestToolErrors checks what the model reads for each way a call fails,
// and that no failure's text reaches the log.
func TestToolErrors(t *testing.T) {
	inner := problem.New(problem.NotFound, "no such order")
	fails := map[string]error{
		"wrapped":  fmt.Errorf("refund 7: %w", inner),
		"driver":   fmt.Errorf("lookup: %w", problem.New(problem.Conflict, "db: unique violation")),
		"joined":   errors.Join(errors.New("SECRET sql"), inner),
		"class":    problem.Forbidden,
		"fields":   &problem.Fields{List: []problem.Field{{Path: []string{"id"}, Detail: "Too big."}}},
		"plain":    errors.New("SECRET connection to 10.0.0.1"),
		"deadline": context.DeadlineExceeded,
		"canceled": context.Canceled,
	}
	want := map[string]string{
		"wrapped": "no such order", "driver": "db: unique violation", "joined": "no such order", "class": "forbidden",
		"fields": "id: Too big.", "plain": "tool failed", "deadline": "tool failed", "canceled": "tool failed",
	}
	// A client's mistake logs as web logs a 4xx; the rest as a 5xx.
	level := map[string]string{
		"wrapped": "INFO", "driver": "INFO", "joined": "INFO", "class": "INFO", "fields": "INFO", "plain": "ERROR", "deadline": "ERROR", "canceled": "INFO",
	}

	for name, ferr := range fails {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil, calls("t", `{}`), text("ok"))
			tl := Tool{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return nil, ferr }}
			res, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{tl}}, User("x"))
			if err != nil {
				t.Fatal(err)
			}

			got := res.Messages[2].Results[0]
			if !got.Error || !strings.Contains(got.Content, want[name]) || strings.Contains(got.Content, "SECRET") {
				t.Fatalf("model reads %+v, want %q", got, want[name])
			}

			if strings.Contains(r.log.String(), "SECRET") || levelOf(r.log.String(), "ai tool failed") != level[name] {
				t.Fatalf("log = %s, want level %s", r.log, level[name])
			}
		})
	}
}

// TestToolMistakes checks the calls that never reach a tool's func, a
// panic, a result too big or that will not encode, and a tool's timeout.
func TestToolMistakes(t *testing.T) {
	r := newRig(t, map[string]any{"AIMaxResult": 64}, calls(
		"nope", `{}`,
		"lookup", `{"id":0}`,
		"boom", `{}`,
		"big", `{}`,
		"chan", `{}`,
		"slow", `{}`,
		"none", `{"x":1}`,
	), text("ok"))
	ch := listen(r.app)
	var ran atomic.Bool
	tools := []Tool{
		Func("lookup", "", func(context.Context, LookupIn) (int, error) { ran.Store(true); return 0, nil }),
		{Name: "boom", Run: func(context.Context, ToolCall) (any, error) { panic("SECRET panic") }},
		{Name: "big", Run: func(context.Context, ToolCall) (any, error) { return strings.Repeat("x", 100), nil }},
		{Name: "chan", Run: func(context.Context, ToolCall) (any, error) { return make(chan int), nil }},
		{Name: "slow", Timeout: time.Millisecond, Run: func(ctx context.Context, _ ToolCall) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		{Name: "none", Run: func(context.Context, ToolCall) (any, error) { ran.Store(true); return 0, nil }},
	}

	res, err := Run[string](t.Context(), r.c, Agent{Tools: tools}, User("x"))
	if err != nil {
		t.Fatal(err)
	}

	got := res.Messages[2].Results
	want := []string{`no tool named "nope"`, "id: Must be at least 1.", "tool failed", "result is 102 bytes; at most 64", "tool failed", "tool failed", "Takes no arguments."}
	for i, w := range want {
		if !got[i].Error || !strings.Contains(got[i].Content, w) {
			t.Fatalf("result %d = %+v, want %q", i, got[i], w)
		}
	}

	if ran.Load() {
		t.Fatal("a func ran on bad arguments")
	}

	// The panic is logged with its stack and kind, never its value.
	if l := r.log.String(); !strings.Contains(l, `"error":"panic"`) || !strings.Contains(l, "stack") || strings.Contains(l, "SECRET") {
		t.Fatalf("log = %s", l)
	}

	kinds := map[string]string{}
	for range 4 {
		tr := next[ToolRan](t, ch)
		kinds[tr.Tool] = tr.Error
	}

	if kinds["boom"] != "panic" || kinds["slow"] != "timeout" || kinds["big"] != "error" || kinds["chan"] != "error" {
		t.Fatalf("kinds = %v", kinds)
	}
}

// TestMint checks that call IDs repeat for a retried turn, differ by
// owner, and that a reply is refused for a repeated provider ID and capped
// at MaxToolCalls.
func TestMint(t *testing.T) {
	ids := func(owner string) []string {
		r := newRig(t, nil, calls("t", `{}`, "t", `{"a":1}`), text("ok"))
		tl := Tool{Name: "t", Input: RawSchema([]byte(`{"type":"object","properties":{"a":{"type":"integer"}}}`)), Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}
		res, err := Run[string](t.Context(), r.c, Agent{Name: "a", Owner: owner, Tools: []Tool{tl}}, User("refund 9"))
		if err != nil {
			t.Fatal(err)
		}

		return []string{res.Messages[1].Calls[0].ID, res.Messages[1].Calls[1].ID}
	}

	first, again, other := ids("u1"), ids("u1"), ids("u2")
	if first[0] != again[0] || first[1] != again[1] || first[0] == first[1] || first[0] == other[0] {
		t.Fatalf("ids = %v %v %v", first, again, other)
	}

	// Two calls with one provider ID end the turn, which keeps what ran.
	dup := answer{chunks: []Chunk{{Call: &ToolCall{Name: "t", Input: []byte(`{}`), Wire: "x"}}, {Call: &ToolCall{Name: "t", Input: []byte(`{}`), Wire: "x"}}}}
	r := newRig(t, nil, dup)
	res, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}}}, User("x"))
	if !errors.Is(err, ErrReply) || res == nil || res.Steps != 1 {
		t.Fatalf("dup = %+v, %v", res, err)
	}

	// Calls past the cap get an error result and never run.
	r = newRig(t, map[string]any{"AIMaxToolCalls": 1}, calls("t", `{}`, "t", `{}`), text("ok"))
	var n atomic.Int32
	res, err = Run[string](t.Context(), r.c, Agent{Tools: []Tool{{Name: "t", Run: func(context.Context, ToolCall) (any, error) { n.Add(1); return 1, nil }}}}, User("x"))
	if err != nil || n.Load() != 1 || !res.Messages[2].Results[1].Error || !strings.Contains(res.Messages[2].Results[1].Content, "at most 1") {
		t.Fatalf("capped = %+v, %v, ran %d", res, err, n.Load())
	}
}

// TestLimits checks the step, budget, depth, file and request limits.
func TestLimits(t *testing.T) {
	loop := Tool{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}
	many := []answer{calls("t", `{}`), calls("t", `{}`), calls("t", `{}`), text("ok")}

	// Steps.
	r := newRig(t, map[string]any{"AIMaxSteps": 2}, many...)
	res, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{loop}}, User("x"))
	if !errors.Is(err, ErrSteps) || res.Steps != 2 {
		t.Fatalf("steps = %+v, %v", res, err)
	}

	// Budget: 4 tokens a call, a budget of 5.
	r = newRig(t, nil, many...)
	if _, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{loop}, Budget: 5}, User("x")); !errors.Is(err, ErrBudget) || len(r.f.requests()) != 2 {
		t.Fatalf("budget = %v after %d calls", err, len(r.f.requests()))
	}

	if l := levelOf(r.log.String(), "ai run failed"); l != "ERROR" {
		t.Fatalf("budget logged at %q", l)
	}

	// A file too big, and a request too big, fail before any call.
	r = newRig(t, map[string]any{"AIMaxFile": 4, "AIMaxInput": 200})
	if _, err := Run[string](t.Context(), r.c, Agent{}, User("x", File{Type: "image/png", Data: []byte("12345")})); !errors.Is(err, ErrInput) || !errors.Is(err, problem.TooLarge) {
		t.Fatalf("file = %v", err)
	}

	if l := levelOf(r.log.String(), "ai run failed"); l != "INFO" {
		t.Fatalf("a 413 logged at %q", l)
	}

	if _, err := Run[string](t.Context(), r.c, Agent{}, User(strings.Repeat("x", 300))); !errors.Is(err, ErrInput) || len(r.f.requests()) != 0 {
		t.Fatalf("request = %v", err)
	}
}

// TestNested runs agents inside tools: they share the outer turn's steps,
// and a fourth level fails.
func TestNested(t *testing.T) {
	r := newRig(t, nil)
	r.f.answers = []answer{calls("ask", `{}`), calls("ask", `{}`), calls("ask", `{}`), text("deep"), text("mid"), text("top")}
	var c *Client
	var depthErr error
	ask := Tool{Name: "ask"}
	ask.Run = func(ctx context.Context, _ ToolCall) (any, error) {
		res, err := Run[string](ctx, c, Agent{Tools: []Tool{ask}}, User("q"))
		if errors.Is(err, ErrDepth) {
			depthErr = err
		}

		if err != nil {
			return nil, err
		}

		return res.Output, nil
	}

	c = r.c
	res, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{ask}}, User("x"))
	if err != nil || depthErr == nil {
		t.Fatalf("nested = %+v, %v, depth %v", res, err, depthErr)
	}

	// Steps are shared: a cap of 2 stops the run inside the tool.
	r = newRig(t, map[string]any{"AIMaxSteps": 2}, calls("ask", `{}`), calls("ask", `{}`), text("x"))
	c = r.c
	var inner error
	ask.Run = func(ctx context.Context, _ ToolCall) (any, error) {
		_, err := Run[string](ctx, c, Agent{Tools: []Tool{ask}}, User("q"))
		if errors.Is(err, ErrSteps) {
			inner = err
		}

		return nil, err
	}

	Run[string](t.Context(), r.c, Agent{Tools: []Tool{ask}}, User("x"))
	if inner == nil {
		t.Fatal("the nested run did not share the steps")
	}
}

// TestProviderFails checks a provider error after text: the result keeps
// what ran, and the error's message and events hold no body.
func TestProviderFails(t *testing.T) {
	perr := &ProviderError{Provider: "fake", Kind: "rate_limited", Status: 429, body: []byte("SECRET prompt")}
	r := newRig(t, nil, calls("t", `{}`), answer{chunks: []Chunk{{Text: "par"}}, err: perr})
	ch := listen(r.app)
	res, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}}}, User("x"))
	if !errors.Is(err, problem.Unavailable) || res == nil || len(res.Messages) != 3 || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("fails = %+v, %v", res, err)
	}

	next[Called](t, ch)
	if c := next[Called](t, ch); c.Error != "rate_limited" || c.Status != 429 {
		t.Fatalf("called = %+v", c)
	}

	if f := next[Finished](t, ch); f.Error != "rate_limited" {
		t.Fatalf("finished = %+v", f)
	}

	if strings.Contains(r.log.String(), "SECRET") || !strings.Contains(r.log.String(), "ai call failed") || levelOf(r.log.String(), "ai run failed") != "ERROR" {
		t.Fatalf("log = %s", r.log)
	}
}

// TestCallRefused checks that a Call listener's error stops the call.
func TestCallRefused(t *testing.T) {
	r := newRig(t, nil, text("never"))
	over := errors.New("over budget")
	r.app.Events(event.Before(func(_ context.Context, c Call) error {
		if c.Owner == "broke" {
			return over
		}

		return nil
	}))

	if _, err := Run[string](t.Context(), r.c, Agent{Owner: "broke"}, User("x")); !errors.Is(err, over) || len(r.f.requests()) != 0 {
		t.Fatalf("refused = %v", err)
	}
}

// TestStream reads a turn's events, then its result; a second read fails.
func TestStream(t *testing.T) {
	r := newRig(t, nil, calls("t", `{}`), text("a b"))
	s := Stream[string](t.Context(), r.c, Agent{Tools: []Tool{{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}}}, User("x"))
	var kinds []string
	for e, err := range s.Events() {
		if err != nil {
			t.Fatal(err)
		}

		kinds = append(kinds, string(e.Kind)+":"+e.Text)
	}

	if fmt.Sprint(kinds) != "[tool_call: tool_result: text:a  text:b done:]" {
		t.Fatalf("kinds = %v", kinds)
	}

	if res, err := s.Result(); err != nil || res.Output != "a b" {
		t.Fatalf("result = %+v, %v", res, err)
	}

	for _, err := range s.Events() {
		if !errors.Is(err, errRead) {
			t.Fatalf("second read = %v", err)
		}
	}

	// A failed turn ends its events with the error.
	r = newRig(t, nil)
	for _, err := range Stream[string](t.Context(), r.c, Agent{}, User("x")).Events() {
		if err == nil || !strings.Contains(err.Error(), "no answer") {
			t.Fatalf("failed stream = %v", err)
		}
	}
}

// TestStreamBreak checks that leaving the loop cancels the turn, at a text
// piece, a tool call or a tool result.
func TestStreamBreak(t *testing.T) {
	tl := Tool{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}
	for _, at := range []Kind{KindText, KindCall, KindResult} {
		t.Run(string(at), func(t *testing.T) {
			r := newRig(t, nil, calls("t", `{}`), text("a b c"))
			ch := listen(r.app)
			s := Stream[string](t.Context(), r.c, Agent{Tools: []Tool{tl}}, User("x"))
			for e := range s.Events() {
				if e.Kind == at {
					break
				}
			}

			if _, err := s.Result(); !errors.Is(err, context.Canceled) {
				t.Fatalf("result after break = %v", err)
			}

			if f := next[Finished](t, ch); f.Error != "canceled" {
				t.Fatalf("finished = %+v", f)
			}
		})
	}
}

// TestShutdown checks that a turn ends at once with ErrShutdown when the
// client's context is done, and with the deadline at its Timeout.
func TestShutdown(t *testing.T) {
	r := newRig(t, nil)
	r.f.hold = true
	ctx, cancel := context.WithCancel(t.Context())
	r.c.ctx = ctx
	time.AfterFunc(10*time.Millisecond, cancel)
	res, err := Run[string](t.Context(), r.c, Agent{}, User("x"))
	if !errors.Is(err, ErrShutdown) || res == nil {
		t.Fatalf("shutdown = %+v, %v", res, err)
	}

	r = newRig(t, map[string]any{"AITimeout": 10 * time.Millisecond})
	r.f.hold = true
	if _, err := Run[string](t.Context(), r.c, Agent{}, User("x")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout = %v", err)
	}
}

// TestBadTools checks the tools a turn refuses before any call.
func TestBadTools(t *testing.T) {
	r := newRig(t, nil)
	for _, tools := range [][]Tool{
		{{Name: ""}},
		{{Name: strings.Repeat("a", 65)}},
		{{Name: "has space"}},
		{{Name: "dup"}, {Name: "dup"}},
		{{Name: "raw", Input: RawSchema([]byte(`{"oneOf":[]}`))}},
	} {
		if _, err := Run[string](t.Context(), r.c, Agent{Tools: tools}, User("x")); err == nil {
			t.Fatalf("tools %+v ran", tools)
		}
	}

	if len(r.f.requests()) != 0 {
		t.Fatal("a model call was made")
	}

	if !validName("Get_Order-2") {
		t.Fatal("refused a valid name")
	}
}

// TestDetach checks that a detached turn's spans start their own root;
// with tracing off it runs as any other.
func TestDetach(t *testing.T) {
	r := newRig(t, nil, text("ok"))
	s := Stream[string](t.Context(), r.c, Agent{}, User("x"))
	s.detach = true
	if res, err := s.Result(); err != nil || res.Output != "ok" {
		t.Fatalf("detached = %+v, %v", res, err)
	}
}

// TestTrim keeps the newest messages within the bytes, from a user
// message, and the last one whatever its size.
func TestTrim(t *testing.T) {
	msgs := []Message{User("one"), {Role: RoleAssistant, Calls: []ToolCall{{ID: "1"}}}, {Role: RoleTool, Results: []ToolResult{{Call: "1"}}}, User("two"), {Role: RoleAssistant, Text: "three"}}
	size := func(ms ...Message) int {
		n := 0
		for _, m := range ms {
			b, _ := json.Marshal(m)
			n += len(b)
		}

		return n
	}

	if got := Trim(msgs, 1<<20); len(got) != 5 {
		t.Fatalf("all = %d", len(got))
	}

	// Room for the tool result and later starts at the next user message.
	if got := Trim(msgs, size(msgs[2:]...)); len(got) != 2 || got[0].Text != "two" {
		t.Fatalf("trimmed = %+v", got)
	}

	if got := Trim(msgs, 1); len(got) != 1 || got[0].Text != "three" {
		t.Fatalf("tiny = %+v", got)
	}

	if got := Trim(nil, 10); len(got) != 0 {
		t.Fatalf("none = %+v", got)
	}
}

// TestCacheUsage checks a call's cache tokens and an app's history the
// request cannot send.
func TestCacheUsage(t *testing.T) {
	r := newRig(t, nil, answer{chunks: []Chunk{{Text: "ok", Stop: StopDone, Usage: Usage{Input: 9, Output: 1, CacheRead: 4, CacheWrite: 2}}}})
	ch := listen(r.app)
	if res, err := Run[string](t.Context(), r.c, Agent{}, User("x")); err != nil || res.Usage.CacheRead != 4 {
		t.Fatalf("cache = %+v, %v", res, err)
	}

	if c := next[Called](t, ch); c.Usage.CacheWrite != 2 {
		t.Fatalf("called = %+v", c)
	}

	// A history whose tool call holds no JSON cannot be sent.
	bad := Message{Role: RoleAssistant, Calls: []ToolCall{{ID: "1", Name: "t", Input: []byte("{")}}}
	if _, err := Run[string](t.Context(), r.c, Agent{}, User("x"), bad); err == nil {
		t.Fatal("sent a history that is not JSON")
	}
}

// TestBadArguments checks a call whose arguments are not JSON: it gets an
// error result, and the history stays JSON.
func TestBadArguments(t *testing.T) {
	r := newRig(t, nil, answer{chunks: []Chunk{{Call: &ToolCall{Name: "t", Input: []byte("{oops"), Wire: "w"}}}}, text("ok"))
	res, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}}}, User("x"))
	if err != nil || !res.Messages[2].Results[0].Error || string(res.Messages[1].Calls[0].Input) != "{}" {
		t.Fatalf("bad arguments = %+v, %v", res, err)
	}
}

// TestSchema checks the zero schema, a broken one, and the full JSON.
func TestSchema(t *testing.T) {
	var zero Schema
	if string(zero.JSON(Dialect{})) != empty || zero.Check([]byte("{}")) != nil || zero.Check(nil) != nil || zero.Check([]byte(`{"a":1}`)) == nil {
		t.Fatal("zero schema")
	}

	bad := RawSchema([]byte(`{"not":{}}`))
	if bad.JSON(Dialect{}) != nil || bad.Check([]byte("{}")) == nil {
		t.Fatal("broken schema")
	}

	if _, err := bad.MarshalJSON(); err == nil {
		t.Fatal("MarshalJSON of a broken schema")
	}

	full, err := SchemaOf[Triage]().MarshalJSON()
	if err != nil || !strings.Contains(string(full), `"maximum":5`) {
		t.Fatalf("full = %s, %v", full, err)
	}

	if err := SchemaOf[Triage]().Check([]byte(`{"category":"x","priority":1}`)); err == nil {
		t.Fatal("Check passed a bad enum")
	}

	// decode and Func's arguments fail only when the schema and the type
	// differ, which a tool written by hand can do.
	if _, _, err := decode[int](SchemaOf[Triage](), []byte(`{"category":"bug","priority":2}`)); err == nil {
		t.Fatal("decode into another type")
	}

	f := Func("f", "", func(context.Context, LookupIn) (int, error) { return 0, nil })
	if _, err := f.Run(t.Context(), ToolCall{Input: []byte(`{"id":"x"}`)}); err == nil {
		t.Fatal("Func decoded a bad argument")
	}
}

// TestCheckedArguments checks that a tool gets its arguments as checked:
// an enum value as its schema writes it, never as the model cased it.
func TestCheckedArguments(t *testing.T) {
	type in struct {
		Kind string `json:"kind" schema:"oneof=bug|billing"`
	}

	r := newRig(t, nil, calls("t", `{"kind":"Bug"}`), text("ok"))
	var got string
	tl := Func("t", "", func(ctx context.Context, v in) (int, error) {
		c, _ := CallOf(ctx)
		got = v.Kind + " " + string(c.Input)

		return 1, nil
	})

	if _, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{tl}}, User("x")); err != nil || got != `bug {"kind":"bug"}` {
		t.Fatalf("tool got %q, %v", got, err)
	}
}

// TestNestedOwnLimits checks that a nested agent's own MaxSteps and Budget
// hold inside a turn whose limits are wider.
func TestNestedOwnLimits(t *testing.T) {
	for _, tt := range []struct {
		name  string
		inner Agent
		want  error
	}{{"steps", Agent{MaxSteps: 1}, ErrSteps}, {"budget", Agent{Budget: 3}, ErrBudget}} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, nil, calls("ask", `{}`), calls("t", `{}`), calls("t", `{}`), text("x"), text("top"))
			noop := Tool{Name: "t", Run: func(context.Context, ToolCall) (any, error) { return 1, nil }}
			var inner error
			ask := Tool{Name: "ask", Run: func(ctx context.Context, _ ToolCall) (any, error) {
				a := tt.inner
				a.Tools = []Tool{noop}
				_, inner = Run[string](ctx, r.c, a, User("q"))

				return nil, inner
			}}

			if _, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{ask}}, User("x")); err != nil || !errors.Is(inner, tt.want) {
				t.Fatalf("outer %v, inner %v", err, inner)
			}
		})
	}
}

// TestCallFlood checks that a reply with more than twice MaxToolCalls calls
// is refused as malformed, before any is kept or sent back.
func TestCallFlood(t *testing.T) {
	flood := make([]string, 0, 2*33)
	for range 33 {
		flood = append(flood, "t", `{}`)
	}

	r := newRig(t, nil, calls(flood...), text("done"))
	tool := Func("t", "Do it.", func(context.Context, struct{}) (string, error) { return "ok", nil })
	_, err := Run[string](t.Context(), r.c, Agent{Name: "a", Tools: []Tool{tool}}, User("go"))
	if !errors.Is(err, ErrReply) || !strings.Contains(err.Error(), "more than 32 tool calls in one reply") || len(r.f.requests()) != 1 {
		t.Errorf("Run = %v after %d requests, want ErrReply after 1", err, len(r.f.requests()))
	}
}
