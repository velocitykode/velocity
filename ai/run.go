package ai

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
)

// MaxDepth is how deep runs may nest: a turn, a run inside one of its
// tools, and one more.
const MaxDepth = 3

// Agent is a model's instructions, tools and limits. A zero field takes the
// client's setting.
type Agent struct {
	// Name names the agent in spans, events and logs.
	Name string
	// Instructions is the system prompt.
	Instructions string
	// Model names the model; empty is AIModel.
	Model string
	// Tools are the tools the model may call.
	Tools []Tool
	// MaxSteps bounds the model calls of one turn, the runs nested in its
	// tools included. A nested run counts against its outer turn's too;
	// its own 0 sets no limit of its own.
	MaxSteps int
	// MaxTokens bounds the reply of one model call.
	MaxTokens int
	// Budget bounds the tokens of one turn, the runs nested in its tools
	// included; 0 is none. A nested run counts against its outer turn's
	// too.
	Budget int
	// Owner is the user the turn acts for, which its events carry. A turn
	// whose tools have an Approval rule needs one, set from the session or
	// a job's payload, never a request's body; its pause belongs to it. It
	// scopes the call IDs: two turns of one agent with one owner and the
	// same history get the same IDs, as a retry does.
	Owner string
}

// Result is a finished, paused or failed turn.
type Result[T any] struct {
	// Output is the answer: the text for T string, else the checked value.
	Output T
	// Text is the reply's text, the JSON for a typed answer.
	Text string
	// Messages is the conversation so far plus this turn's messages. Pass
	// it back, with the next user message, for the next turn.
	Messages []Message
	// Steps is the model calls the turn made.
	Steps int
	// Usage is the tokens, every step summed.
	Usage Usage
	// Stop is why the turn stopped.
	Stop Stop
	// Model is the model that answered last.
	Model string
	// Pause is the stored pause, when the turn waits for approval.
	Pause *Pause
}

// Run sends a's turn on msgs and returns the answer as T: string for text,
// else a struct the model must fill. On an error after a model call, the
// result holds what ran, tool results included.
func Run[T any](ctx context.Context, c *Client, a Agent, msgs ...Message) (*Result[T], error) {
	return Stream[T](ctx, c, a, msgs...).Result()
}

// Streamed is a turn that streams. Nothing is sent until it is read.
type Streamed[T any] struct {
	ctx  context.Context
	c    *Client
	a    Agent
	msgs []Message
	// detach starts the turn's spans under a root of their own.
	detach bool
	// resume is the pause a Resume goes on from.
	resume *resumption
	// read is set once the turn ran; res and err are how it ended.
	read bool
	res  *Result[T]
	err  error
}

// Stream returns a's turn on msgs as a stream.
func Stream[T any](ctx context.Context, c *Client, a Agent, msgs ...Message) *Streamed[T] {
	return &Streamed[T]{ctx: ctx, c: c, a: a, msgs: msgs}
}

// errRead is the error of a stream read a second time.
var errRead = errors.New("ai: stream already read")

// errStopped ends a turn whose stream the app stopped reading.
var errStopped = fmt.Errorf("ai: stream not read to its end: %w", context.Canceled)

// Events yields the turn's events, then its error if it failed. Breaking
// out of the loop cancels the turn, and a stream runs once.
func (s *Streamed[T]) Events() iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		// A stream runs once.
		if s.read {
			yield(Event{}, errRead)
			return
		}

		s.read = true

		// Run the turn, stopping when the loop stops reading.
		stopped := false
		emit := func(e Event) bool {
			if !stopped && !yield(e, nil) {
				stopped = true
			}

			return !stopped
		}

		s.res, s.err = s.run(emit)
		if stopped {
			return
		}

		if s.err != nil {
			yield(Event{}, s.err)
			return
		}

		yield(Event{Kind: KindDone, Stop: s.res.Stop, Usage: s.res.Usage}, nil)
	}
}

// Result reads the rest of the stream and returns the turn. On an error
// after a model call, the result holds what ran.
func (s *Streamed[T]) Result() (*Result[T], error) {
	if !s.read {
		for range s.Events() {
		}
	}

	return s.res, s.err
}

// Kind is what an Event carries; each is also its name on the wire.
type Kind string

// The event kinds.
const (
	KindText     Kind = "text"
	KindCall     Kind = "tool_call"
	KindResult   Kind = "tool_result"
	KindApproval Kind = "approval"
	KindDone     Kind = "done"
	KindError    Kind = "error"
)

// Event is one event of a streamed turn.
type Event struct {
	Kind Kind
	// Text is a piece of the reply, for KindText.
	Text string
	// Call is the call, for KindCall; Result the answer, for KindResult.
	Call   *ToolCall
	Result *ToolResult
	// Pause is the stored pause, for KindApproval.
	Pause *Pause
	// Stop and Usage are the turn's, for KindDone.
	Stop  Stop
	Usage Usage
}

// frame is one run's counts, linked to the run it is nested in, so every
// limit of the chain holds: the outer turn's and each nested agent's own.
type frame struct {
	parent *frame
	depth  int
	steps  atomic.Int64
	max    int64
	tokens atomic.Int64
	budget int64
}

// frameKey keys a run's frame in its ctx.
type frameKey struct{}

// enter returns ctx marked as inside a run of a, with maxSteps its step
// limit; 0 sets none of its own. A run inside a tool of another counts
// against that turn's limits too, and may nest MaxDepth deep.
func enter(ctx context.Context, a Agent, maxSteps int) (context.Context, *frame, error) {
	// A nested run is bounded in depth and cannot pause.
	parent, _ := ctx.Value(frameKey{}).(*frame)
	f := &frame{parent: parent, depth: 1, max: int64(maxSteps), budget: int64(a.Budget)}
	if parent != nil {
		if parent.depth >= MaxDepth {
			return ctx, nil, ErrDepth
		}

		if gated(a) {
			return ctx, nil, ErrNestedApproval
		}

		f.depth = parent.depth + 1
	}

	return context.WithValue(ctx, frameKey{}, f), f, nil
}

// gated reports whether a has a tool that may need approval.
func gated(a Agent) bool {
	return slices.ContainsFunc(a.Tools, func(t Tool) bool { return t.Approval != nil })
}

// step takes one model call from the counts of each run in the chain,
// failing once any run's steps or token budget are used.
func (f *frame) step() error {
	for g := f; g != nil; g = g.parent {
		if g.budget > 0 && g.tokens.Load() >= g.budget {
			return ErrBudget
		}

		if n := g.steps.Add(1); g.max > 0 && n > g.max {
			return ErrSteps
		}
	}

	return nil
}

// spend adds u to the tokens of each run in the chain.
func (f *frame) spend(u Usage) {
	for g := f; g != nil; g = g.parent {
		g.tokens.Add(int64(u.Input + u.Output))
	}
}

// turn is one run of the step loop.
type turn[T any] struct {
	s     *Streamed[T]
	f     *frame
	ob    *run
	tools map[string]*Tool
	specs []ToolSpec
	out   *Schema
	model string
	emit  func(Event) bool
	res   *Result[T]
	// claimed is the pause a resume claimed; inDoubt is set when a save
	// after a call failed, so the pause stays running for a person.
	claimed *row
	inDoubt bool
}

// run runs the turn and returns how it ended, emitting its events.
func (s *Streamed[T]) run(emit func(Event) bool) (*Result[T], error) {
	c, a := s.c, s.a
	ctx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(nil)

	// Enter the turn: a nested run shares its outer turn's counts.
	maxSteps := a.MaxSteps
	if ctx.Value(frameKey{}) == nil {
		maxSteps = cmp.Or(maxSteps, c.cfg.MaxSteps)
	}

	ctx, f, err := enter(ctx, a, maxSteps)
	if err != nil {
		return nil, err
	}

	if f.depth == 1 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, c.cfg.Timeout)
		defer stop()
		defer context.AfterFunc(c.ctx, func() { cancel(ErrShutdown) })()
	}

	// A turn that can pause needs an owner and the store; a resume inside a
	// tool cannot pause either.
	if gated(a) || s.resume != nil {
		switch {
		case f.depth > 1:
			return nil, ErrNestedApproval
		case a.Owner == "":
			return nil, ErrNoOwner
		case c.store == nil:
			return nil, ErrNoStore
		}
	}

	// Hold the tools' leased schemas until the turn ends, however it ends.
	// It may ask a server for its tools, so it is inside the turn's time.
	release, err := hold(ctx, a.Tools)
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}

		return nil, err
	}

	defer release()

	// Check the pauses' table before any model call: once a call waits for a
	// person, the paid turn would have nowhere to pause.
	if gated(a) || s.resume != nil {
		if err := c.store.check(ctx); err != nil {
			if ctx.Err() != nil {
				err = context.Cause(ctx)
			}

			return nil, err
		}
	}

	// Check the tools and the answer's type before any model call.
	t := &turn[T]{s: s, f: f, model: cmp.Or(a.Model, c.cfg.Model), emit: emit}
	if t.tools, err = checkTools(a.Tools); err != nil {
		return nil, err
	}

	if reflect.TypeFor[T]() != reflect.TypeFor[string]() {
		out := SchemaOf[T]()
		if err := out.Err(); err != nil {
			return nil, err
		}

		t.out = &out
	}

	for _, tl := range a.Tools {
		t.specs = append(t.specs, ToolSpec{Name: tl.Name, Description: tl.Description, Input: tl.Input})
	}

	// Run the steps, a resume's calls first, then end the turn with how it
	// went.
	t.res = &Result[T]{Messages: slices.Clone(s.msgs)}
	resumed := ""
	if s.resume != nil {
		resumed = s.resume.id
	}

	ctx, t.ob = c.obs.startRun(ctx, a.Name, a.Owner, resumed, s.detach)
	err = t.run(ctx)
	if err != nil && ctx.Err() != nil && !errors.Is(err, errStopped) {
		err = context.Cause(ctx)
	}

	pause := ""
	if t.res.Pause != nil {
		pause = t.res.Pause.ID
	}

	t.ob.end(ctx, pause, errors.Join(err, t.endClaim(ctx, err)))

	return t.res, err
}

// run resumes the turn's pause when it has one, then runs its steps.
func (t *turn[T]) run(ctx context.Context) error {
	step := 0
	if t.s.resume != nil {
		var err error
		if step, err = t.resumeCalls(ctx); err != nil {
			return err
		}
	}

	return t.steps(ctx, step+1)
}

// endClaim ends the pause a resume claimed: done, or failed when the turn
// failed after its calls; a turn that paused again ended it when it stored
// the new pause, and one in doubt stays running for a person.
func (t *turn[T]) endClaim(ctx context.Context, err error) error {
	if t.claimed == nil || t.inDoubt || t.res.Pause != nil {
		return nil
	}

	state := Done
	if err != nil {
		state = Failed
	}

	return t.s.c.store.end(context.WithoutCancel(ctx), *t.claimed, state)
}

// steps calls the model and runs its tools until it answers or pauses,
// numbering its model calls from first.
func (t *turn[T]) steps(ctx context.Context, first int) error {
	c, a, res := t.s.c, t.s.a, t.res
	repaired := false
	for step := first; ; step++ {
		// Take a step from the turn's counts and check the request's size.
		if err := t.f.step(); err != nil {
			return err
		}

		sent, err := t.size(res.Messages)
		if err != nil {
			return err
		}

		// Call the model.
		req := Request{Model: t.model, Instructions: a.Instructions, Messages: res.Messages, Tools: t.specs, Output: t.out, MaxTokens: cmp.Or(a.MaxTokens, c.cfg.MaxTokens), Key: c.cfg.Key}
		r, err := t.call(ctx, step, req)
		if err != nil {
			return err
		}

		res.Steps, res.Usage, res.Stop, res.Model = res.Steps+1, res.Usage.Add(r.usage), r.stop, cmp.Or(clean(r.model), t.model)
		t.f.spend(r.usage)

		// A reply with no calls is the answer.
		if len(r.calls) == 0 {
			res.Text = r.text.String()
			res.Messages = append(res.Messages, Message{Role: RoleAssistant, Text: res.Text})
			done, err := t.answer(res.Text, &repaired)
			if done || err != nil {
				return err
			}

			continue
		}

		// Name the calls, then run the ones within the cap.
		run, refused, err := mint(seedOf(ctx, a.Name, a.Owner, sent), step, r.calls, c.cfg.MaxToolCalls)
		if err != nil {
			return err
		}

		res.Messages = append(res.Messages, Message{Role: RoleAssistant, Text: r.text.String(), Calls: r.calls})

		// A call a rule gates pauses the turn before any call runs. The
		// pause's id is made first, so each Approval can record it.
		pid := rand.Text()
		waiting, invalid, err := t.gate(context.WithValue(ctx, pauseKey{}, pid), run)
		if err != nil {
			return err
		}

		if waiting != nil {
			return t.pause(ctx, pid, step, r.calls, waiting, refused, invalid)
		}

		for i := range run {
			if !t.emit(Event{Kind: KindCall, Call: &run[i]}) {
				return errStopped
			}
		}

		rn := &runner{tools: t.tools, parallel: c.cfg.ToolParallel, maxResult: c.cfg.MaxResult, run: t.ob, step: step}
		results := merge(r.calls, rn.runAll(ctx, run), refused)
		res.Messages = append(res.Messages, Message{Role: RoleTool, Results: results})
		for i := range results {
			if !t.emit(Event{Kind: KindResult, Result: &results[i]}) {
				return errStopped
			}
		}
	}
}

// merge returns one result per call of a reply, in its order: the refused
// calls' by their place, the others' in the order they ran.
func merge(calls []ToolCall, ran []ToolResult, refused map[int]ToolResult) []ToolResult {
	out := make([]ToolResult, len(calls))
	for i := range calls {
		if r, ok := refused[i]; ok {
			out[i] = r
			continue
		}

		out[i], ran = ran[0], ran[1:]
	}

	return out
}

// answer takes the model's final text: as it is for text, checked and
// decoded for a typed answer. A typed reply that breaks a rule gets one
// repair message; done is false while the model has to answer again.
func (t *turn[T]) answer(text string, repaired *bool) (done bool, err error) {
	res := t.res
	if t.out == nil {
		res.Output = any(text).(T)

		return true, nil
	}

	out, fields, err := decode[T](*t.out, []byte(text))
	switch {
	case err != nil:
		return true, err
	case fields == nil:
		res.Output = out

		return true, nil
	case *repaired:
		return true, &OutputError{Fields: fields}
	}

	*repaired = true
	res.Messages = append(res.Messages, User(repairText(fields)))

	return false, nil
}

// size checks each file and the request's messages as sent against the
// client's limits, and returns the messages' JSON.
func (t *turn[T]) size(msgs []Message) ([]byte, error) {
	cfg := t.s.c.cfg
	for _, m := range msgs {
		for _, f := range m.Files {
			if len(f.Data) > cfg.MaxFile {
				return nil, fmt.Errorf("%w: a file of %d bytes; at most %d", ErrInput, len(f.Data), cfg.MaxFile)
			}
		}
	}

	b, err := json.Marshal(msgs)
	if err != nil {
		return nil, err
	}

	if n := len(b) + len(t.s.a.Instructions); n > cfg.MaxInput {
		return nil, fmt.Errorf("%w: a request of %d bytes; at most %d", ErrInput, n, cfg.MaxInput)
	}

	return b, nil
}

// reply is one model call's answer.
type reply struct {
	text      strings.Builder
	calls     []ToolCall
	usage     Usage
	stop      Stop
	model, id string
}

// call sends one model call, emitting its text as it comes.
func (t *turn[T]) call(ctx context.Context, step int, req Request) (*reply, error) {
	// Pass the Call listeners and open the call's span.
	cctx, cl, err := t.s.c.obs.startCall(ctx, t.ob, step, t.model, "chat", true)
	if err != nil {
		return nil, err
	}

	// Read the reply as it streams.
	r := &reply{}
	err = t.read(cctx, cl, req, r)
	cl.end(ctx, r.usage, r.stop, r.model, r.id, err)

	return r, err
}

// read reads one streamed reply into r.
func (t *turn[T]) read(ctx context.Context, cl *call, req Request, r *reply) error {
	for ch, err := range t.s.c.p.Send(ctx, req) {
		if err != nil {
			return err
		}

		// Keep each call, up to twice MaxToolCalls: past that the reply is
		// malformed, and nothing of it goes into the history.
		cl.firstChunk()
		if ch.Call != nil {
			if most := 2 * t.s.c.cfg.MaxToolCalls; len(r.calls) == most {
				return fmt.Errorf("%w: more than %d tool calls in one reply", ErrReply, most)
			}

			r.calls = append(r.calls, *ch.Call)
		}

		r.usage = r.usage.Add(ch.Usage)
		r.stop, r.model, r.id = cmp.Or(ch.Stop, r.stop), cmp.Or(ch.Model, r.model), cmp.Or(ch.ID, r.id)
		if ch.Text != "" {
			r.text.WriteString(ch.Text)
			if !t.emit(Event{Kind: KindText, Text: ch.Text}) {
				return errStopped
			}
		}
	}

	return nil
}
