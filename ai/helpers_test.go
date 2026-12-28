package ai

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/log"
)

// answer is one scripted model answer: its chunks, then err when set.
type answer struct {
	chunks []Chunk
	err    error
}

// text answers with s, in pieces split on spaces.
func text(s string) answer {
	var cs []Chunk
	for i, w := range strings.SplitAfter(s, " ") {
		if i == 0 {
			cs = append(cs, Chunk{Text: w, Model: "fake-1", ID: "msg_1"})
			continue
		}

		cs = append(cs, Chunk{Text: w})
	}

	return answer{chunks: append(cs, Chunk{Stop: StopDone, Usage: Usage{Input: 3, Output: 2}})}
}

// calls answers with tool calls, each name then its arguments.
func calls(nameArgs ...string) answer {
	var cs []Chunk
	for i := 0; i < len(nameArgs); i += 2 {
		cs = append(cs, Chunk{Call: &ToolCall{Name: nameArgs[i], Input: []byte(nameArgs[i+1]), Wire: "w" + nameArgs[i] + string(rune('0'+i))}})
	}

	return answer{chunks: append(cs, Chunk{Stop: StopTool, Usage: Usage{Input: 3, Output: 1}})}
}

// fake is a provider that answers from a script and keeps each request.
type fake struct {
	mu      sync.Mutex
	answers []answer
	reqs    []Request
	closed  bool
	// hold, when set, blocks every Send until ctx is done.
	hold bool
}

// newFake returns a fake that answers with as, in order.
func newFake(as ...answer) *fake { return &fake{answers: as} }

// Send answers req with the next answer.
func (f *fake) Send(ctx context.Context, req Request) iter.Seq2[Chunk, error] {
	f.mu.Lock()
	i := len(f.reqs)
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()

	return func(yield func(Chunk, error) bool) {
		if f.hold {
			<-ctx.Done()
			yield(Chunk{}, ctx.Err())

			return
		}

		if i >= len(f.answers) {
			yield(Chunk{}, errors.New("fake: no answer left"))
			return
		}

		for _, c := range f.answers[i].chunks {
			if !yield(c, nil) {
				return
			}
		}

		if err := f.answers[i].err; err != nil {
			yield(Chunk{}, err)
		}
	}
}

// Close records that it closed.
func (f *fake) Close() error {
	f.closed = true

	return nil
}

// requests returns the requests it got.
func (f *fake) requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.reqs
}

// logBuf is a log the tests read, safe for tools in parallel.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}

// levelOf returns the level of the JSON log line with msg, or "".
func levelOf(log, msg string) string {
	for line := range strings.Lines(log) {
		var l struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.Msg == msg {
			return l.Level
		}
	}

	return ""
}

// rig is a client on a fake, its app and its log.
type rig struct {
	app *velocity.App
	c   *Client
	f   *fake
	log *logBuf
}

// newRig returns a client on a fake answering as, with the app's AI fields.
func newRig(t *testing.T, fields map[string]any, as ...answer) *rig {
	t.Helper()

	// Build the app, logging to a buffer the test reads.
	lb := &logBuf{}
	cfg := log.DefaultConfig()
	cfg.Format = "json"
	l, err := log.NewWriter(cfg, lb)
	if err != nil {
		t.Fatal(err)
	}

	app := apptest.New(t, l, fields)

	// Put the client on the fake.
	f := newFake(as...)
	c, err := NewClient(app, f)
	if err != nil {
		t.Fatal(err)
	}

	return &rig{app: app, c: c, f: f, log: lb}
}

// listen adds after listeners for every ai event and returns where they go.
func listen(app *velocity.App) chan any {
	ch := make(chan any, 256)
	app.Events(
		event.After(func(_ context.Context, e Called) { ch <- e }),
		event.After(func(_ context.Context, e ToolRan) { ch <- e }),
		event.After(func(_ context.Context, e Finished) { ch <- e }),
	)

	return ch
}

// next waits for the next event of type T on ch, skipping others.
func next[T any](t *testing.T, ch chan any) T {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e := <-ch:
			if v, ok := e.(T); ok {
				return v
			}
		case <-timeout:
			var zero T
			t.Fatalf("no %T event", zero)

			return zero
		}
	}
}

// listenAll sends every ai event to ch.
func listenAll(app *velocity.App, ch chan any) {
	app.Events(
		event.Before(func(_ context.Context, e Call) error { ch <- e; return nil }),
		event.After(func(_ context.Context, e Called) { ch <- e }),
		event.After(func(_ context.Context, e ToolRan) { ch <- e }),
		event.After(func(_ context.Context, e Finished) { ch <- e }),
	)
}

// fmtAny prints v with its fields.
func fmtAny(v any) string { return fmt.Sprintf("%+v", v) }
