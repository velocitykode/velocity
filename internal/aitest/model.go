package aitest

import (
	"context"
	"errors"
	"iter"
	"sync"

	"go.vel.build/velocity/ai"
)

// Model is a provider that answers each model call with its next answer.
type Model struct {
	mu      sync.Mutex
	answers []Answer
	reqs    []ai.Request
}

// Answer is one model answer: its chunks, then Err when set.
type Answer struct {
	Chunks []ai.Chunk
	Err    error
}

// NewModel returns a model that answers with as, in order.
func NewModel(as ...Answer) *Model { return &Model{answers: as} }

// Text answers with s.
func Text(s string) Answer {
	return Answer{Chunks: []ai.Chunk{{Text: s}, {Stop: ai.StopDone, Usage: ai.Usage{Input: 1, Output: 1}}}}
}

// Calls answers with tool calls, each a name then its arguments.
func Calls(nameArgs ...string) Answer {
	var a Answer
	for i := 0; i < len(nameArgs); i += 2 {
		a.Chunks = append(a.Chunks, ai.Chunk{Call: &ai.ToolCall{Name: nameArgs[i], Input: []byte(nameArgs[i+1]), Wire: "w" + string(rune('a'+i/2))}})
	}

	a.Chunks = append(a.Chunks, ai.Chunk{Stop: ai.StopTool, Usage: ai.Usage{Input: 1, Output: 1}})

	return a
}

// Add appends answers.
func (m *Model) Add(as ...Answer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.answers = append(m.answers, as...)
}

// Requests returns the requests it got.
func (m *Model) Requests() []ai.Request {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]ai.Request(nil), m.reqs...)
}

// Send answers req with the next answer, or fails past the last.
func (m *Model) Send(_ context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	m.mu.Lock()
	i := len(m.reqs)
	m.reqs = append(m.reqs, req)
	var a Answer
	ok := i < len(m.answers)
	if ok {
		a = m.answers[i]
	}
	m.mu.Unlock()

	return func(yield func(ai.Chunk, error) bool) {
		if !ok {
			yield(ai.Chunk{}, errors.New("aitest: no answer left"))
			return
		}

		for _, c := range a.Chunks {
			if !yield(c, nil) {
				return
			}
		}

		if a.Err != nil {
			yield(ai.Chunk{}, a.Err)
		}
	}
}

// Close does nothing.
func (m *Model) Close() error { return nil }
