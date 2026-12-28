package ai

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"go.vel.build/velocity/internal/probtext"
	"go.vel.build/velocity/problem"
)

// Tool is a function the model may call.
type Tool struct {
	// Name is how the model calls it: letters, digits, _ and -, up to 64
	// bytes.
	Name string
	// Description tells the model when to call it.
	Description string
	// Input is the schema of its arguments; Func sets it from In. A zero
	// Input takes no arguments.
	Input Schema
	// Run runs the call. The model reads only the text of the first
	// problem error in what it returns; any other error, or a panic, is
	// logged and the model reads "tool failed".
	Run func(ctx context.Context, call ToolCall) (any, error)
	// Approval reports whether a call waits for a person first, from its
	// checked arguments; nil never asks. It is called for each gated call
	// of a reply, so it must have no effect beyond recording what the call
	// needs later.
	Approval func(ctx context.Context, call ToolCall) (bool, error)
	// Timeout bounds one call; 0 is the turn's.
	Timeout time.Duration
	// Serial runs every call of a reply that calls this tool one at a
	// time, in the model's order, for a tool that shares state such as a
	// db.Tx or needs its side effects in order.
	Serial bool
}

// Func returns a tool whose arguments are In and whose result is Out. The
// arguments are checked against In before fn runs.
func Func[In, Out any](name, description string, fn func(ctx context.Context, in In) (Out, error)) Tool {
	return Tool{Name: name, Description: description, Input: SchemaOf[In](), Run: func(ctx context.Context, call ToolCall) (any, error) {
		var in In
		if err := call.Decode(&in); err != nil {
			return nil, err
		}

		return fn(ctx, in)
	}}
}

// ToolCall is one call the model asked for.
type ToolCall struct {
	// ID is the framework's ID: the same for the same call of a retried
	// turn, so a tool passes it on as an idempotency key.
	ID string `json:"id"`
	// Name is the tool's name.
	Name string `json:"name"`
	// Input is the model's arguments, as JSON.
	Input jsontext.Value `json:"input"`
	// Wire is the provider's own ID, which the driver sends back.
	Wire string `json:"wire,omitzero"`
}

// Decode decodes the call's arguments into v.
func (c ToolCall) Decode(v any) error { return json.Unmarshal(c.Input, v) }

// ToolResult is a tool's answer to one call.
type ToolResult struct {
	// Call is the ID of the call it answers.
	Call string `json:"call"`
	// Content is the result as JSON, or the error text the model reads.
	Content string `json:"content"`
	// Error marks Content as an error.
	Error bool `json:"error,omitzero"`
}

// callKey keys the running call in a tool's ctx.
type callKey struct{}

// CallOf returns the call a tool runs for, so it can pass ID on as an
// idempotency key.
func CallOf(ctx context.Context) (ToolCall, bool) {
	c, ok := ctx.Value(callKey{}).(ToolCall)

	return c, ok
}

// failed is the text the model reads for an error it may not see.
const failed = "tool failed"

// toolText returns what the model reads for a tool's error: the own text
// of the first problem.New error in err's tree, a class's name or a field
// list, never the errors it wraps or the text that wraps it. ok is false
// when err holds none of them, and the model reads "tool failed".
func toolText(err error) (text string, ok bool) {
	walk(err, 0, func(e error) bool {
		switch v := e.(type) {
		case *problem.Fields:
			text = v.Error()
		case *problem.Class:
			text = v.Error()
		default:
			text, _ = probtext.Of(e)
		}

		return text != ""
	})
	if text == "" {
		return failed, false
	}

	return text, true
}

// maxWalk bounds how deep walk follows wrapped errors.
const maxWalk = 100

// walk calls f on err and the errors it wraps, depth first, until f
// returns true.
func walk(err error, depth int, f func(error) bool) bool {
	if err == nil || depth > maxWalk {
		return false
	}

	if f(err) {
		return true
	}

	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return walk(u.Unwrap(), depth+1, f)
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if walk(e, depth+1, f) {
				return true
			}
		}
	}

	return false
}

// runner runs the tool calls of one reply.
type runner struct {
	tools     map[string]*Tool
	parallel  int
	maxResult int
	run       *run
	step      int
}

// runAll runs calls, up to r.parallel at once, and returns one result per
// call in the calls' order. A reply that calls a Serial tool runs its
// calls one at a time.
func (r *runner) runAll(ctx context.Context, calls []ToolCall) []ToolResult {
	results := make([]ToolResult, len(calls))

	// Run in order when a call needs it, or one at a time is set.
	serial := r.parallel <= 1
	for _, c := range calls {
		if t := r.tools[c.Name]; t != nil && t.Serial {
			serial = true
		}
	}

	if serial {
		for i, c := range calls {
			results[i] = r.one(ctx, c)
		}

		return results
	}

	// Run them beside each other, each writing its own slot; the runner
	// waits for every one before the turn goes on.
	sem := make(chan struct{}, r.parallel)
	var wg sync.WaitGroup
	for i, c := range calls {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			results[i] = r.one(ctx, c)
		})
	}

	wg.Wait()

	return results
}

// one runs one call. It never panics: a tool's panic is the model's "tool
// failed".
func (r *runner) one(ctx context.Context, call ToolCall) ToolResult {
	res, _ := r.outcome(ctx, call)

	return res
}

// outcome runs one call and reports whether it may have acted without a
// known end: it panicked, or its time ran out.
func (r *runner) outcome(ctx context.Context, call ToolCall) (res ToolResult, unknown bool) {
	res.Call, res.Error = call.ID, true

	// An unknown tool or bad arguments are the model's mistake; tell it.
	t := r.tools[call.Name]
	if t == nil {
		res.Content = fmt.Sprintf("no tool named %q", call.Name)

		return res, false
	}

	// The tool gets the arguments as checked, enum values as its schema
	// writes them.
	in, err := t.Input.check(call.Input)
	if err != nil {
		res.Content, _ = toolText(err)

		return res, false
	}

	call.Input = in

	// Run it, observed; the model reads a problem error's own text and
	// nothing more.
	start := func(ctx context.Context) (context.Context, func(error, []byte)) {
		ctx, ob := r.run.startTool(ctx, call.Name, call.ID, r.step)

		return ctx, func(err error, stack []byte) { ob.end(ctx, err, stack) }
	}

	out, unknown, err := invoke(ctx, t, call, start, func(out any) (any, error) { return r.encode(out) })
	if err != nil {
		res.Content, _ = toolText(err)

		return res, unknown
	}

	res.Content, res.Error = out.(string), false

	return res, false
}

// invoke runs call of t, bounded by its Timeout, the call in ctx for
// CallOf, inside what start opens, which gets the error and a panic's
// stack at the end. finish turns the tool's result into what the caller
// keeps, inside the bound. A panic is an error; unknown reports a call that
// panicked or ran out of time.
func invoke(ctx context.Context, t *Tool, call ToolCall, start func(context.Context) (context.Context, func(error, []byte)), finish func(any) (any, error)) (out any, unknown bool, err error) {
	// Bound the call, tell the tool which call it runs for, and observe it.
	if t.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.Timeout)
		defer cancel()
	}

	ctx = context.WithValue(ctx, callKey{}, call)
	ctx, end := start(ctx)
	defer func() {
		if p := recover(); p != nil {
			out, unknown, err = nil, true, fmt.Errorf("ai: tool %s panicked", call.Name)
			end(err, debug.Stack())
		}
	}()

	// Run it and keep what finish makes of its result.
	out, err = t.Run(ctx, call)
	if err == nil {
		out, err = finish(out)
	}

	end(err, nil)
	if err != nil {
		return nil, errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil, err
	}

	return out, false, nil
}

// encode returns out as JSON within maxResult bytes. A result too big is a
// problem the model reads, so the tool's author sees its size.
func (r *runner) encode(out any) (string, error) {
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}

	if len(b) > r.maxResult {
		return "", problem.New(problem.TooLarge, fmt.Sprintf("result is %d bytes; at most %d", len(b), r.maxResult))
	}

	return string(b), nil
}

// mint gives each call of one reply the framework's ID, refusing a reply
// whose calls share a provider ID. seed hashes the turn so far, so a
// retried turn gives a repeated call the same ID. A call whose arguments
// are not JSON, or past maxCalls, stays in the reply with arguments {} and
// gets an error result, by its place, instead of a run.
func mint(seed []byte, step int, calls []ToolCall, maxCalls int) (run []ToolCall, refused map[int]ToolResult, err error) {
	// Refuse a reply whose calls share a provider ID.
	seen := make(map[string]bool, len(calls))
	for _, c := range calls {
		if c.Wire != "" && seen[c.Wire] {
			return nil, nil, ErrReply
		}

		seen[c.Wire] = true
	}

	// Name each call by the turn, the step, its place and its content.
	refused = map[int]ToolResult{}
	for i := range calls {
		c := &calls[i]
		c.ID = callID(seed, step, i, c.Name, c.Input)
		switch {
		case !c.Input.IsValid():
			c.Input = jsontext.Value("{}")
			refused[i] = ToolResult{Call: c.ID, Content: "the arguments are not JSON", Error: true}
		case i >= maxCalls:
			refused[i] = ToolResult{Call: c.ID, Content: fmt.Sprintf("too many calls in one reply; at most %d", maxCalls), Error: true}
		default:
			run = append(run, *c)
		}
	}

	return run, refused, nil
}

// idEncoding writes call IDs: base32 without padding.
var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// callID returns 26 base32 characters, 130 bits of a SHA-256, of the
// call's seed, step, place, name and input.
func callID(seed []byte, step, i int, name string, input []byte) string {
	h := sha256.New()
	h.Write(seed)
	var n [8]byte
	for _, v := range []int{step, i, len(name), len(input)} {
		binary.BigEndian.PutUint64(n[:], uint64(v))
		h.Write(n[:])
	}

	h.Write([]byte(name))
	h.Write(input)

	return idEncoding.EncodeToString(h.Sum(nil))[:26]
}

// seedOf hashes what a step's call IDs depend on: the agent, the owner,
// the call a nested run runs inside, and the request's messages as sent.
func seedOf(ctx context.Context, agent, owner string, msgs []byte) []byte {
	outer, _ := CallOf(ctx)
	h := sha256.New()
	for _, s := range []string{agent, owner, outer.ID} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}

	h.Write(msgs)

	return h.Sum(nil)
}

// errName is the error of a tool whose name a provider will not take.
var errName = errors.New("ai: bad tool name")

// checkTools returns the tools of a by name, refusing a bad or repeated
// name and a schema that did not build.
func checkTools(tools []Tool) (map[string]*Tool, error) {
	byName := make(map[string]*Tool, len(tools))
	for i := range tools {
		t := &tools[i]
		if !validName(t.Name) {
			return nil, fmt.Errorf("%w %q: use 1 to 64 letters, digits, _ or -", errName, t.Name)
		}

		if byName[t.Name] != nil {
			return nil, fmt.Errorf("%w %q: two tools have it", errName, t.Name)
		}

		if err := t.Input.Err(); err != nil {
			return nil, fmt.Errorf("ai: tool %s: %w", t.Name, err)
		}

		byName[t.Name] = t
	}

	return byName, nil
}

// validName reports whether s is 1 to 64 ASCII letters, digits, _ or -.
func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}

	for _, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}

	return true
}
