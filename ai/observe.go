package ai

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
)

// The span attributes this package writes, from the OpenTelemetry GenAI
// conventions. No prompt, reply, tool input, tool result or error text is
// ever among them.
const (
	attrOperation  = "gen_ai.operation.name"
	attrProvider   = "gen_ai.provider.name"
	attrReqModel   = "gen_ai.request.model"
	attrRespModel  = "gen_ai.response.model"
	attrRespID     = "gen_ai.response.id"
	attrFinish     = "gen_ai.response.finish_reasons"
	attrStream     = "gen_ai.request.stream"
	attrFirstChunk = "gen_ai.response.time_to_first_chunk"
	attrIn         = "gen_ai.usage.input_tokens"
	attrOut        = "gen_ai.usage.output_tokens"
	attrCacheRead  = "gen_ai.usage.cache_read.input_tokens"
	attrCacheWrite = "gen_ai.usage.cache_write.input_tokens"
	attrAgent      = "gen_ai.agent.name"
	attrTool       = "gen_ai.tool.name"
	attrCallID     = "gen_ai.tool.call.id"
	attrStep       = "velocity.ai.step"
	attrSteps      = "velocity.ai.steps"
	attrStop       = "velocity.ai.stop"
)

// maxText is the longest provider-made string kept, as trace cuts a
// method or a path.
const maxText = 256

// clean returns provider-made s cut to maxText bytes, each byte outside
// printable ASCII replaced by '?'.
func clean(s string) string {
	b := []byte(s[:min(len(s), maxText)])
	for i, c := range b {
		if c < 0x21 || c > 0x7e {
			b[i] = '?'
		}
	}

	return string(b)
}

// classed is an error that names its class and HTTP status, such as a
// ProviderError.
type classed interface {
	error
	Class() (kind string, status int)
}

// classOf returns err's class for events and logs, never its text, and
// the provider's status.
func classOf(err error) (string, int) {
	if c, ok := errors.AsType[classed](err); ok {
		return c.Class()
	}

	for _, k := range kinds {
		if errors.Is(err, k.err) {
			return k.name, 0
		}
	}

	return probe.ErrorKind(err), 0
}

// kinds are the classes of the turn's own errors.
var kinds = []struct {
	err  error
	name string
}{{ErrSteps, "steps"}, {ErrBudget, "budget"}, {ErrOutput, "output"}, {ErrInput, "input"}, {ErrShutdown, "shutdown"}, {ErrBusy, "busy"}}

// failed returns the log write for a failure with err, as web logs a
// status: INFO for a client's mistake, a 4xx problem class or a canceled
// context; ERROR for a panic, a timeout, a 5xx class or any other error.
func (o *observer) failed(err error, stack []byte) func(context.Context, string, ...any) {
	if stack == nil && !errors.Is(err, context.DeadlineExceeded) {
		if c, ok := errors.AsType[*problem.Class](err); ok && c.Status() < 500 || errors.Is(err, context.Canceled) {
			return o.log.Info
		}
	}

	return o.log.Error
}

// observer turns AI work into spans, events and log lines; each client has
// one.
type observer struct {
	log *log.Logger
	// app is the app, whose tracer starts the root of a detached run.
	app any
	// provider is the driver's name.
	provider string
}

// run is one turn being observed.
type run struct {
	o            *observer
	op           probe.Op
	root         probe.Root
	agent, owner string
	resumed      string
	start        time.Time

	// mu guards the totals, which tools in parallel add to.
	mu           sync.Mutex
	steps, tools int
	usage        Usage
	model        string
	stop         Stop
}

// startRun starts observing a turn of agent for owner; resumed names the
// pause it goes on from. detach starts a root that continues ctx's trace,
// for a turn that outlives its request's root, such as one streamed.
func (o *observer) startRun(ctx context.Context, agent, owner, resumed string, detach bool) (context.Context, *run) {
	r := &run{o: o, agent: agent, owner: owner, resumed: resumed, start: time.Now()}

	// Start a root under the request's, so the spans are kept after the
	// request's root is sent.
	if detach {
		parent, state := probe.Parent(ctx)
		ctx, r.root = probe.Begin(ctx, probe.AppSource(o.app), probe.Run, parent, state)
		r.root.Run("ai stream")
	}

	r.op = probe.Start(ctx, probe.Agent, "invoke_agent "+agent, "", []any{attrOperation, "invoke_agent", attrAgent, agent})

	return r.op.Inside(ctx), r
}

// call is one model call being observed.
type call struct {
	o      *observer
	r      *run
	op     probe.Op
	ev     Call
	stream bool
	start  time.Time
	first  time.Duration
}

// startCall runs the Call listeners, then starts observing a model call of
// r, or of no turn when r is nil. Every model call goes through it, so
// every call passes the listeners; a listener's error comes back and no
// call is made.
func (o *observer) startCall(ctx context.Context, r *run, step int, model, operation string, stream bool) (context.Context, *call, error) {
	ev := Call{Provider: o.provider, Model: model, Operation: operation, Step: step}
	if r != nil {
		ev.Agent, ev.Owner = r.agent, r.owner
	}

	// Let the Call listeners stop it.
	if err := callCheck.Check(ctx, ev); err != nil {
		return ctx, nil, err
	}

	// Open its span: the HTTP calls it makes are its children.
	c := &call{o: o, r: r, ev: ev, stream: stream, start: time.Now()}
	c.op = probe.Start(ctx, probe.Model, operation+" "+model, o.provider, []any{attrOperation, operation, attrProvider, o.provider, attrReqModel, model, attrStep, step, attrStream, stream})

	return c.op.Inside(ctx), c, nil
}

// firstChunk records when the first piece came; later calls do nothing.
func (c *call) firstChunk() {
	if c.first == 0 {
		c.first = max(time.Since(c.start), 1)
	}
}

// end ends the call with the provider's answer, its usage, stop, model and
// id, or with err.
func (c *call) end(ctx context.Context, u Usage, stop Stop, respModel, respID string, err error) {
	took := time.Since(c.start)
	ctx = context.WithoutCancel(ctx)
	e := c.ev
	ev := Called{Agent: e.Agent, Owner: e.Owner, Provider: e.Provider, Model: e.Model, Operation: e.Operation, Step: e.Step, Stream: c.stream, FirstChunk: c.first, Duration: took}

	// A failed call: its span, its event and a warning, without the text.
	if err != nil {
		ev.Error, ev.Status = classOf(err)
		c.op.End(ev.Status, err)
		called.Emit(ctx, ev)
		c.o.log.Warn(ctx, "ai call failed", "agent", e.Agent, "provider", e.Provider, "model", e.Model, "step", e.Step, "status", ev.Status, "error", ev.Error, "duration", took)

		return
	}

	// An answer: the span's end attributes, the turn's totals and the event.
	end := []any{attrIn, u.Input, attrOut, u.Output}
	if u.CacheRead > 0 {
		end = append(end, attrCacheRead, u.CacheRead)
	}

	if u.CacheWrite > 0 {
		end = append(end, attrCacheWrite, u.CacheWrite)
	}

	if stop != "" {
		end = append(end, attrFinish, []string{string(stop)})
	}

	if respModel != "" {
		end = append(end, attrRespModel, clean(respModel))
	}

	if respID != "" {
		end = append(end, attrRespID, clean(respID))
	}

	if c.first > 0 {
		end = append(end, attrFirstChunk, c.first.Seconds())
	}

	c.op.End(0, nil, end...)
	if c.r != nil {
		c.r.add(e.Model, u, stop)
	}

	ev.Usage, ev.Stop = u, stop
	called.Emit(ctx, ev)
}

// add counts one answered call into the turn's totals.
func (r *run) add(model string, u Usage, stop Stop) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps++
	r.usage = r.usage.Add(u)
	r.model, r.stop = model, stop
}

// tool is one tool call being observed.
type tool struct {
	r     *run
	op    probe.Op
	ev    ToolRan
	start time.Time
}

// startTool starts observing call id of tool name, asked for in step.
func (r *run) startTool(ctx context.Context, name, id string, step int) (context.Context, *tool) {
	r.mu.Lock()
	r.tools++
	r.mu.Unlock()

	t := &tool{r: r, ev: ToolRan{Agent: r.agent, Tool: name, CallID: id, Step: step}, start: time.Now()}
	t.op = probe.Start(ctx, probe.Tool, "execute_tool "+name, "", []any{attrOperation, "execute_tool", attrTool, name, attrCallID, id, attrStep, step})

	return t.op.Inside(ctx), t
}

// end ends the tool call with err; stack is a recovered panic's stack. It
// writes the one log line of a failed tool, with its kind, never its text.
func (t *tool) end(ctx context.Context, err error, stack []byte) {
	ev := t.ev
	ev.Duration = time.Since(t.start)
	ctx = context.WithoutCancel(ctx)
	t.op.End(0, err)

	// The model gets the error; the event and the log get its kind.
	if err != nil {
		ev.Error = probe.ErrorKind(err)
		args := []any{"agent", ev.Agent, "tool", ev.Tool, "call_id", ev.CallID, "step", ev.Step}
		if stack != nil {
			ev.Error = "panic"
			args = append(args, "stack", string(stack))
		}

		t.r.o.failed(err, stack)(ctx, "ai tool failed", append(args, "error", ev.Error, "duration", ev.Duration)...)
	}

	toolRan.Emit(ctx, ev)
}

// end ends the turn: pause names the pause of a turn waiting for approval,
// else err ends it.
func (r *run) end(ctx context.Context, pause string, err error) {
	took := time.Since(r.start)
	ctx = context.WithoutCancel(ctx)

	r.mu.Lock()
	ev := Finished{Agent: r.agent, Owner: r.owner, Provider: r.o.provider, Model: r.model, Steps: r.steps, Tools: r.tools, Usage: r.usage, Stop: r.stop, Pause: pause, Resumed: r.resumed, Duration: took}
	r.mu.Unlock()

	if pause != "" {
		ev.Stop = StopPaused
	}

	if err != nil {
		ev.Error, _ = classOf(err)
	}

	// End the turn's span, then its root when it has one.
	r.op.End(0, err, attrSteps, ev.Steps, attrIn, ev.Usage.Input, attrOut, ev.Usage.Output, attrStop, string(ev.Stop))
	r.root.End("", 0, probe.CodeOf(err))
	finished.Emit(ctx, ev)

	// One line per turn; a failed one names its class, at the level web
	// logs its status.
	args := []any{"agent", ev.Agent, "provider", ev.Provider, "model", ev.Model, "steps", ev.Steps, "tools", ev.Tools, "input_tokens", ev.Usage.Input, "output_tokens", ev.Usage.Output, "stop", string(ev.Stop), "pause", ev.Pause, "resumed", ev.Resumed, "duration", took}
	if err != nil {
		r.o.failed(err, nil)(ctx, "ai run failed", append(args, "error", ev.Error)...)

		return
	}

	r.o.log.Info(ctx, "ai run", args...)
}

// doubt reports a resume refused because calls of its pause may have run.
func (o *observer) doubt(ctx context.Context, agent, owner, pause string, tools []string) {
	ctx = context.WithoutCancel(ctx)
	inDoubt.Emit(ctx, InDoubt{agent, owner, pause, tools})
	o.log.Warn(ctx, "ai pause in doubt", "agent", agent, "pause", pause, "tools", tools)
}
