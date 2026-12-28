// Package script is a scripted model for tests: each model call gets the
// next reply of its script, and Embed returns vectors from a hash of the
// text. It never reaches a network.
//
// Build a client on it with ai.NewClient, or pick it with AI_DRIVER=script,
// which gives a model with no replies: its turns fail and Embed works.
package script

import (
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/fnv"
	"iter"
	"math"
	"math/rand/v2"
	"sync"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/db"
)

// errNoReply is the error of a model call past the last reply.
var errNoReply = errors.New("script: no reply left")

// Model is a provider that answers each model call with its next reply.
type Model struct {
	mu      sync.Mutex
	replies []Reply
	reqs    []ai.Request
	embeds  []ai.EmbedRequest
}

// Reply is one scripted model answer.
type Reply struct {
	text  string
	calls []call
	err   error
}

// call is one scripted tool call.
type call struct{ tool, args string }

// New returns a model that answers with replies, in order.
func New(replies ...Reply) *Model { return &Model{replies: replies} }

// Text answers with s.
func Text(s string) Reply { return Reply{text: s} }

// JSON answers a typed turn with v encoded as JSON. A v that cannot be
// encoded fails the model call that gets it.
func JSON(v any) Reply {
	b, err := json.Marshal(v)
	if err != nil {
		return Reply{err: fmt.Errorf("script: %w", err)}
	}

	return Reply{text: string(b)}
}

// Call answers with one call of tool, with args as its JSON input.
func Call(tool, args string) Reply { return Reply{calls: []call{{tool, args}}} }

// Calls answers with the calls of each reply, in one reply, so the turn
// runs them together. It panics with no replies or one not made by Call.
func Calls(calls ...Reply) Reply {
	if len(calls) == 0 {
		panic("script: Calls needs at least one Call reply")
	}

	var r Reply
	for i, c := range calls {
		if len(c.calls) != 1 || c.text != "" || c.err != nil {
			panic(fmt.Sprintf("script: Calls argument %d is not a Call reply", i))
		}

		r.calls = append(r.calls, c.calls[0])
	}

	return r
}

// Fail answers with err, as a provider that fails the call.
func Fail(err error) Reply { return Reply{err: err} }

// Requests returns the model calls it got, in order.
func (m *Model) Requests() []ai.Request {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]ai.Request(nil), m.reqs...)
}

// EmbedRequests returns the embedding requests it got, in order.
func (m *Model) EmbedRequests() []ai.EmbedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]ai.EmbedRequest(nil), m.embeds...)
}

// Send answers req with the next reply. Each reply counts one input and
// one output token.
func (m *Model) Send(_ context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	// Take the next reply.
	m.mu.Lock()
	n := len(m.reqs)
	m.reqs = append(m.reqs, req)
	r, ok := Reply{err: errNoReply}, n < len(m.replies)
	if ok {
		r = m.replies[n]
	}
	m.mu.Unlock()

	return func(yield func(ai.Chunk, error) bool) {
		if r.err != nil {
			yield(ai.Chunk{}, r.err)
			return
		}

		// Send its text or its calls, then the end.
		stop := ai.StopDone
		if r.text != "" && !yield(ai.Chunk{Text: r.text}, nil) {
			return
		}

		for i, c := range r.calls {
			stop = ai.StopTool
			tc := &ai.ToolCall{Name: c.tool, Input: []byte(c.args), Wire: fmt.Sprintf("call_%d_%d", n, i)}
			if !yield(ai.Chunk{Call: tc}, nil) {
				return
			}
		}

		yield(ai.Chunk{Stop: stop, Model: req.Model, Usage: ai.Usage{Input: 1, Output: 1}}, nil)
	}
}

// EmbedLimits returns 2048 inputs and 1 MiB.
func (m *Model) EmbedLimits() (inputs, bytes int) { return 2048, 1 << 20 }

// Embed returns per input a unit vector from a hash of its text, Dims long
// or 8 when Dims is 0, so the same text gives the same vector.
func (m *Model) Embed(_ context.Context, req ai.EmbedRequest) ([]db.Vector, ai.Usage, error) {
	// Record the request.
	m.mu.Lock()
	m.embeds = append(m.embeds, req)
	m.mu.Unlock()

	dims := req.Dims
	if dims == 0 {
		dims = 8
	}

	vs := make([]db.Vector, len(req.Inputs))
	for i, text := range req.Inputs {
		vs[i] = vector(text, dims)
	}

	return vs, ai.Usage{Input: len(req.Inputs)}, nil
}

// vector returns the unit vector of text.
func vector(text string, dims int) db.Vector {
	// Seed a generator from the hash of the text.
	h := fnv.New64a()
	h.Write([]byte(text))
	var seed [32]byte
	binary.LittleEndian.PutUint64(seed[:], h.Sum64())
	g := rand.New(rand.NewChaCha8(seed))

	// Fill it, then scale it to length one.
	v, sum := make(db.Vector, dims), 0.0
	for i := range v {
		v[i] = float32(g.Float64()*2 - 1)
		sum += float64(v[i]) * float64(v[i])
	}

	norm := float32(math.Sqrt(sum))
	for i := range v {
		v[i] /= norm
	}

	return v
}

// Close does nothing.
func (m *Model) Close() error { return nil }

// driver opens a model with no replies for AI_DRIVER=script.
type driver struct{}

func init() { ai.Register(driver{}) }

// Name returns "script".
func (driver) Name() string { return "script" }

// Open returns a model with no replies.
func (driver) Open(context.Context, *velocity.App, ai.Config) (ai.Provider, error) {
	return New(), nil
}
