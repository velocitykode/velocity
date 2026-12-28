package script_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/ai/script"
	"go.vel.build/velocity/internal/apptest"
)

// client returns a client on m with AIModel set.
func client(t *testing.T, m *script.Model) *ai.Client {
	t.Helper()
	c, err := ai.NewClient(apptest.New(t, nil, map[string]any{"AIModel": "m"}), m)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c
}

func TestText(t *testing.T) {
	m := script.New(script.Text("hi"))
	res, err := ai.Run[string](t.Context(), client(t, m), ai.Agent{Name: "a"}, ai.User("x"))
	if err != nil || res.Output != "hi" || res.Usage.Input != 1 || res.Usage.Output != 1 {
		t.Fatalf("Run = %+v, %v", res, err)
	}

	if reqs := m.Requests(); len(reqs) != 1 || reqs[0].Model != "m" {
		t.Fatalf("Requests = %+v", reqs)
	}

	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestJSON(t *testing.T) {
	type answer struct {
		City string `json:"city"`
	}

	m := script.New(script.JSON(answer{City: "Oslo"}))
	res, err := ai.Run[answer](t.Context(), client(t, m), ai.Agent{Name: "a"}, ai.User("x"))
	if err != nil || res.Output.City != "Oslo" {
		t.Fatalf("Run = %+v, %v", res, err)
	}

	m = script.New(script.JSON(make(chan int)))
	if _, err := ai.Run[answer](t.Context(), client(t, m), ai.Agent{Name: "a"}, ai.User("x")); err == nil {
		t.Fatal("unencodable JSON passed")
	}
}

func TestCalls(t *testing.T) {
	// Two tools that both run before the second reply.
	var mu sync.Mutex
	var ran []string
	tool := func(name string) ai.Tool {
		return ai.Func(name, "d", func(_ context.Context, in struct {
			N int `json:"n"`
		}) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			ran = append(ran, name)

			return in.N, nil
		})
	}

	m := script.New(
		script.Calls(script.Call("one", `{"n":1}`), script.Call("two", `{"n":2}`)),
		script.Call("one", `{"n":3}`),
		script.Text("done"),
	)
	a := ai.Agent{Name: "a", Tools: []ai.Tool{tool("one"), tool("two")}}
	res, err := ai.Run[string](t.Context(), client(t, m), a, ai.User("x"))
	if err != nil || res.Output != "done" || res.Steps != 3 {
		t.Fatalf("Run = %+v, %v", res, err)
	}

	slices.Sort(ran)
	if !slices.Equal(ran, []string{"one", "one", "two"}) {
		t.Fatalf("ran = %v", ran)
	}

	// The second request carries both calls of the first reply.
	var calls []ai.ToolCall
	for _, msg := range m.Requests()[1].Messages {
		calls = append(calls, msg.Calls...)
	}

	if len(calls) != 2 || calls[0].Wire == calls[1].Wire {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestCallsPanics(t *testing.T) {
	for name, f := range map[string]func(){
		"none": func() { script.Calls() },
		"text": func() { script.Calls(script.Call("a", "{}"), script.Text("x")) },
		"fail": func() { script.Calls(script.Fail(errors.New("x"))) },
		"two":  func() { script.Calls(script.Calls(script.Call("a", "{}"), script.Call("b", "{}"))) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("no panic")
				}
			}()
			f()
		})
	}
}

func TestFail(t *testing.T) {
	boom := errors.New("boom")
	m := script.New(script.Fail(boom))
	if _, err := ai.Run[string](t.Context(), client(t, m), ai.Agent{Name: "a"}, ai.User("x")); !errors.Is(err, boom) {
		t.Fatalf("Run = %v", err)
	}

	m = script.New()
	if _, err := ai.Run[string](t.Context(), client(t, m), ai.Agent{Name: "a"}, ai.User("x")); err == nil || !strings.Contains(err.Error(), "script: no reply left") {
		t.Fatalf("past last = %v", err)
	}
}

func TestSendStops(t *testing.T) {
	// A reader that stops at the first chunk ends the reply there.
	m := script.New(script.Text("hi"), script.Call("a", "{}"))
	for range 2 {
		n := 0
		for range m.Send(t.Context(), ai.Request{}) {
			n++
			break
		}

		if n != 1 {
			t.Fatalf("chunks = %d", n)
		}
	}
}

func TestEmbed(t *testing.T) {
	// Pick it by name, as AI_DRIVER=script does.
	app := apptest.New(t, nil, map[string]any{"AIDriver": "script", "AIEmbedModel": "e"})
	c, err := ai.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	// The same text and purpose give the same unit vector of length 8.
	e, err := c.Embed(t.Context(), ai.Document, "a", "b", "a")
	if err != nil || len(e.Vectors) != 3 || e.Usage.Input != 3 {
		t.Fatalf("Embed = %+v, %v", e, err)
	}

	if !slices.Equal(e.Vectors[0], e.Vectors[2]) || slices.Equal(e.Vectors[0], e.Vectors[1]) || len(e.Vectors[0]) != 8 {
		t.Fatalf("vectors = %v", e.Vectors)
	}

	sum := 0.0
	for _, f := range e.Vectors[0] {
		sum += float64(f) * float64(f)
	}

	if math.Abs(sum-1) > 1e-5 {
		t.Fatalf("length² = %v", sum)
	}

	// The same text searched meets the stored one exactly.
	q, err := c.Embed(t.Context(), ai.Query, "a")
	if err != nil || !slices.Equal(q.Vectors[0], e.Vectors[0]) {
		t.Fatalf("query = %v, %v", q.Vectors, err)
	}

	// Its turns fail: it has no replies.
	if _, err := ai.Run[string](t.Context(), c, ai.Agent{Name: "a", Model: "m"}, ai.User("x")); err == nil || !strings.Contains(err.Error(), "script: no reply left") {
		t.Fatalf("Run = %v", err)
	}
}

func TestEmbedDims(t *testing.T) {
	m := script.New()
	vs, _, err := m.Embed(t.Context(), ai.EmbedRequest{Dims: 3, Purpose: ai.Query, Inputs: []string{"x"}})
	if err != nil || len(vs[0]) != 3 {
		t.Fatalf("Embed = %v, %v", vs, err)
	}

	if got := m.EmbedRequests(); len(got) != 1 || got[0].Dims != 3 || got[0].Purpose != ai.Query || got[0].Inputs[0] != "x" {
		t.Fatalf("EmbedRequests = %+v", got)
	}

	if in, b := m.EmbedLimits(); in != 2048 || b != 1<<20 {
		t.Fatalf("EmbedLimits = %d, %d", in, b)
	}
}
