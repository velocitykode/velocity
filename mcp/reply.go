package mcp

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"go.vel.build/velocity/internal/ssewire"
)

// errGone is the error of a notice sent once the response ended.
var errGone = errors.New("mcp: the response has ended")

// httpCall is the sender of one request served over HTTP: serve's
// goroutine hands each notice to the handler's loop, the one writer.
type httpCall struct {
	// started closes once the gate passed: the response may commit.
	started chan struct{}
	once    sync.Once
	// notes carries each notice to the loop, which answers on its done.
	notes chan note
	// over closes when the loop stops reading.
	over chan struct{}
}

// note is one notice and where the loop answers how its write went.
type note struct {
	b    []byte
	done chan error
}

// start lets the response commit.
func (c *httpCall) start() { c.once.Do(func() { close(c.started) }) }

// send hands b to the loop and waits for its write.
func (c *httpCall) send(ctx context.Context, b []byte) error {
	n := note{b: b, done: make(chan error, 1)}
	select {
	case c.notes <- n:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.over:
		return errGone
	}

	return <-n.done
}

// outcome is what serve made of a request.
type outcome struct {
	m      message
	status int
	ok     bool
}

// reply serves m on its own goroutine and writes what it sends, as the one
// writer: JSON while nothing precedes the reply, an event stream from the
// first notice or heartbeat after the gate passed. Without stream the
// client takes no event stream: notices are dropped and no heartbeat goes.
// Each write is bounded by Write; a failed write cancels the request.
func (s *Server) reply(w http.ResponseWriter, r *http.Request, m message, hint era, stream bool) error {
	// Serve it beside the loop; the loop waits for it to end.
	var wg sync.WaitGroup
	defer wg.Wait()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	c := &httpCall{started: make(chan struct{}), notes: make(chan note), over: make(chan struct{})}
	defer close(c.over)

	done := make(chan outcome, 1)
	wg.Go(func() {
		defer func() {
			if p := recover(); p != nil {
				s.log.Error(ctx, "mcp: request panicked", "method", m.Method, "panic", p)
				done <- outcome{errReply(m.ID, ErrInternal), http.StatusOK, true}
			}
		}()

		reply, status, ok := s.d.serve(ctx, m, hint, c)
		done <- outcome{reply, status, ok}
	})

	// Write until the answer comes.
	out := &httpOut{w: w, out: ssewire.NewWriter(w, r, s.cfg.Write), cancel: cancel}
	started := c.started
	var tick <-chan time.Time
	for {
		select {
		case <-started:
			// The gate passed: a quiet response gets heartbeats.
			started = nil
			if stream {
				t := time.NewTicker(s.cfg.Heartbeat)
				defer t.Stop()
				tick = t.C
			}
		case n := <-c.notes:
			var err error
			if stream {
				err = out.event(n.b)
			}

			n.done <- err
		case <-tick:
			out.heartbeat()
		case a := <-done:
			return out.final(a)
		}
	}
}

// httpOut writes one response: JSON until the first event, then an event
// stream. After a failed write it writes nothing more.
type httpOut struct {
	w         http.ResponseWriter
	out       *ssewire.Writer
	cancel    context.CancelFunc
	streaming bool
	err       error
}

// open starts the event stream, once.
func (o *httpOut) open() {
	if o.streaming {
		return
	}

	o.streaming = true
	h := o.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	o.w.WriteHeader(http.StatusOK)
}

// write writes b, bounded by Write; a failure cancels the request.
func (o *httpOut) write(b []byte) error {
	if o.err != nil {
		return o.err
	}

	if o.err = o.out.Write(b); o.err != nil {
		o.cancel()
	}

	return o.err
}

// gone returns the first write error, or nil when the client went away:
// a client that leaves ends its stream, which is no failure.
func (o *httpOut) gone() error {
	if o.out.Gone() {
		return nil
	}

	return o.err
}

// event writes b, one message, as an event.
func (o *httpOut) event(b []byte) error {
	o.open()

	return o.write(ssewire.Encode(nil, "", ssewire.Event{Data: string(b)}))
}

// heartbeat writes a comment line, which starts the stream if need be.
func (o *httpOut) heartbeat() {
	o.open()
	_ = o.write(ssewire.Heartbeat)
}

// final writes a, the answer: an event on a stream, else JSON with its
// status. A request with no reply, a listen the server ended, wrote its
// last notice already.
func (o *httpOut) final(a outcome) error {
	switch {
	case o.streaming && a.ok:
		_ = o.event(encode(a.m))

		return o.gone()
	case o.streaming || !a.ok:
		return o.gone()
	}

	o.w.Header().Set("Content-Type", "application/json")
	o.w.WriteHeader(a.status)
	_ = o.write(encode(a.m))

	return o.gone()
}
