package ai

import (
	"cmp"
	"context"
	"fmt"
	"slices"
)

// resumption is the pause a Resume goes on from and its decisions.
type resumption struct {
	id string
	ds map[string]Decision
}

// The results the model reads for a resumed call whose end is not known.
const (
	mayHaveRun = "the call may have run: it timed out or failed midway; do not call it again"
	ranUnkept  = "the call ran; its result was not kept"
	deniedText = "a person denied the call"
)

// gate reports which calls of a reply wait for a person. When a tool's
// Approval rule holds any call, every call of the reply waits, so a person
// sees all that a resume would run and nothing runs on a rule read once;
// a call that would not run, an unknown tool or arguments that do not
// check, gets its error result now, never at the resume.
func (t *turn[T]) gate(ctx context.Context, calls []ToolCall) (waiting []string, refused map[string]ToolResult, err error) {
	held := false
	refused = map[string]ToolResult{}
	for _, c := range calls {
		tl := t.tools[c.Name]
		if tl == nil {
			refused[c.ID] = ToolResult{Call: c.ID, Content: fmt.Sprintf("no tool named %q", c.Name), Error: true}
			continue
		}

		in, err := tl.Input.check(c.Input)
		if err != nil {
			text, _ := toolText(err)
			refused[c.ID] = ToolResult{Call: c.ID, Content: text, Error: true}

			continue
		}

		// Ask every gated call, even once one is held, so each can record
		// what it needs for its run after the pause.
		waiting = append(waiting, c.ID)
		if tl.Approval == nil {
			continue
		}

		c.Input = in
		hold, err := tl.Approval(ctx, c)
		if err != nil {
			return nil, nil, err
		}

		held = held || hold
	}

	if !held {
		return nil, nil, nil
	}

	return waiting, refused, nil
}

// pauseKey keys, in a gated call's ctx, the id its pause has or will have.
type pauseKey struct{}

// pauseOf returns the pause id ctx carries.
func pauseOf(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(pauseKey{}).(string)

	return id, ok
}

// pause stores the turn before the calls of its reply at step run, and
// ends it with the pause.
func (t *turn[T]) pause(ctx context.Context, id string, step int, calls []ToolCall, waiting []string, refused map[int]ToolResult, invalid map[string]ToolResult) error {
	// Store the turn so far, with the calls' order and the refused ones.
	sv := &saved{History: t.res.Messages, Calls: calls, Waiting: waiting, Refused: invalid, Step: step}
	for i, r := range refused {
		sv.Refused[calls[i].ID] = r
	}

	from := ""
	if t.claimed != nil {
		from = t.claimed.ID
	}

	r, err := t.s.c.store.insert(context.WithoutCancel(ctx), id, t.s.a.Name, t.s.a.Owner, from, sv)
	if err != nil {
		return err
	}

	// End the turn with the pause.
	p := r.pause(sv)
	t.res.Pause, t.res.Stop = &p, StopPaused
	if !t.emit(Event{Kind: KindApproval, Pause: &p}) {
		return errStopped
	}

	return nil
}

// resumeCalls claims the pause, runs its calls one at a time, recording
// each outcome before the next, and puts their results in the turn's
// messages. It returns the paused reply's step.
func (t *turn[T]) resumeCalls(ctx context.Context) (int, error) {
	c, a, rs := t.s.c, t.s.a, t.s.resume

	// Find the owner's pause of this agent, still in time.
	r, sv, err := c.store.find(ctx, rs.id)
	if err != nil {
		return 0, err
	}

	if r.Agent != a.Name || r.Owner != a.Owner {
		return 0, ErrNoPause
	}

	// Check the decisions against its state.
	switch r.State {
	case Waiting:
		if !c.store.now().Before(r.pause(sv).Expires) {
			return 0, ErrNoPause
		}

		if err := checkDecisions(sv.Waiting, rs.ds); err != nil {
			return 0, err
		}

		sv.Decisions = rs.ds
	case Failed:
		// A failed pause whose calls may still run lapses as a waiting one
		// does; one whose calls all ended goes on until a later pause trims
		// it, once it lapsed.
		if rs.ds != nil {
			return 0, ErrDecided
		}

		if len(sv.toRun()) > 0 && !c.store.now().Before(r.pause(sv).Expires) {
			return 0, ErrNoPause
		}
	case Done:
		return 0, ErrDecided
	default:
		return 0, t.doubt(ctx, r, sv)
	}

	// Claim it with the decisions, then read it back: of two resumes one
	// goes on, and it runs by the body as the claim left it.
	if err := c.store.claim(ctx, &r, sv); err != nil {
		return 0, err
	}

	t.claimed = &r
	if _, sv, err = c.store.find(ctx, r.ID); err != nil {
		t.inDoubt = true

		return 0, err
	}

	// Run the calls apart from the caller, so a client that leaves cannot
	// cut a payment in half; AITimeout bounds them all.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.Timeout)
	defer cancel()
	rctx = context.WithValue(rctx, pauseKey{}, r.ID)
	rn := &runner{tools: t.tools, maxResult: c.cfg.MaxResult, run: t.ob, step: sv.Step}
	for _, call := range sv.Calls {
		if !slices.Contains(sv.toRun(), call.ID) {
			continue
		}

		res, o := t.runOne(rctx, rn, sv, call)
		sv.Results[call.ID], sv.Outcomes[call.ID] = res, o
		if err := c.store.save(rctx, r, sv); err != nil {
			t.inDoubt = true

			return 0, err
		}
	}

	// Answer the reply's calls in its order.
	results := make([]ToolResult, len(sv.Calls))
	for i, call := range sv.Calls {
		results[i] = resultOf(sv, call.ID)
	}

	// Resume reads its stream to the end, so every event goes out.
	t.res.Messages = append(sv.History, Message{Role: RoleTool, Results: results})
	for i := range results {
		t.emit(Event{Kind: KindResult, Result: &results[i]})
	}

	return sv.Step, nil
}

// runOne runs one resumed call, or answers it denied: a call runs only on
// its stored approval.
func (t *turn[T]) runOne(ctx context.Context, rn *runner, sv *saved, call ToolCall) (ToolResult, Outcome) {
	if d := sv.Decisions[call.ID]; !d.Approved {
		return ToolResult{Call: call.ID, Content: cmp.Or(d.Reason, deniedText), Error: true}, Denied
	}

	res, unknown := rn.outcome(ctx, call)
	if unknown {
		res.Content = mayHaveRun

		return res, Unknown
	}

	return res, Ran
}

// resultOf is the result the model reads for call id of a resumed pause.
func resultOf(sv *saved, id string) ToolResult {
	if r, ok := sv.Refused[id]; ok {
		return r
	}

	if r, ok := sv.Results[id]; ok {
		return r
	}

	// Settled as run: its result was not kept.
	return ToolResult{Call: id, Content: ranUnkept, Error: true}
}

// doubt reports a resume refused because calls of r may have run.
func (t *turn[T]) doubt(ctx context.Context, r row, sv *saved) error {
	var tools []string
	for _, c := range sv.Calls {
		if slices.Contains(sv.open(), c.ID) && !slices.Contains(tools, c.Name) {
			tools = append(tools, c.Name)
		}
	}

	t.s.c.obs.doubt(ctx, r.Agent, r.Owner, r.ID, tools)

	return ErrInDoubt
}
