package aitest

import (
	"errors"
	"testing"

	"go.vel.build/velocity/ai"
)

// TestModel checks that a model answers in order, keeps each request,
// stops when the reader stops, and fails past its last answer.
func TestModel(t *testing.T) {
	m := NewModel(Text("hi"))
	defer m.Close()

	// The reader stops after the first chunk.
	for c, err := range m.Send(t.Context(), ai.Request{Model: "one"}) {
		if err != nil || c.Text != "hi" {
			t.Fatalf("chunk = %+v, %v", c, err)
		}

		break
	}

	// Past the last answer, it fails.
	var last error
	for _, err := range m.Send(t.Context(), ai.Request{Model: "two"}) {
		last = err
	}

	if last == nil || last.Error() != "aitest: no answer left" {
		t.Fatalf("past the last = %v", last)
	}

	// Both requests are kept, in order.
	if r := m.Requests(); len(r) != 2 || r[0].Model != "one" || r[1].Model != "two" {
		t.Fatalf("requests = %+v", r)
	}

	// An answer with an error ends with it.
	boom := errors.New("boom")
	m = NewModel()
	m.Add(Answer{Err: boom})
	for _, err := range m.Send(t.Context(), ai.Request{}) {
		last = err
	}

	if !errors.Is(last, boom) {
		t.Fatalf("answer error = %v", last)
	}
}
