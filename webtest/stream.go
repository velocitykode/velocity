package webtest

import (
	"context"
	"encoding/json/v2"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/internal/ssewire"
)

// wait bounds each wait of a Stream: its start, Next and Ended.
var wait = 5 * time.Second

// Stream is an event stream the app is sending, read as a browser's
// EventSource reads it: comment lines are skipped, and the retry field is
// kept.
type Stream struct {
	// t is the test the checks fail; req names the request.
	t   testing.TB
	req string
	// header is the response header.
	header http.Header
	// mu guards events, the ones read and not yet taken, and ended, true
	// once the stream ended; more gets a signal on each change. The app
	// never waits for the test, as it never waits for a browser.
	mu     sync.Mutex
	events []Event
	ended  bool
	more   chan struct{}
	// retry is the last retry field, in milliseconds.
	retry atomic.Int64
	// cancel ends the request; pr is what the app writes; done is closed
	// when the handler returns, read when all it wrote is read.
	cancel context.CancelFunc
	pr     *io.PipeReader
	done   chan struct{}
	read   chan struct{}
}

// Event is one event of a Stream or a Socket.
type Event struct {
	// ID, Name and Data are its id, event and data fields; Name is ""
	// for message, and reset for a reset.
	ID, Name, Data string
	// Channel is the channel a Socket's event came on, "" on a Stream.
	Channel string
	// t is the test the checks fail.
	t testing.TB
}

// Stream sends GET path and returns its event stream once the answer
// starts. It ends the test unless the answer is a 200 of
// text/event-stream. The request ends when the test does, or at Close.
//
//	s := c.Header("Last-Event-ID", id).Stream("/events")
//	s.Next().Is("order.updated").JSON(&order)
func (c *Client) Stream(path string) *Stream {
	c.t.Helper()

	// Send the request on its own goroutine, writing into a pipe.
	ctx, cancel := context.WithCancel(context.Background())
	req := c.prepare(httptest.NewRequestWithContext(ctx, http.MethodGet, origin+path, nil))
	pr, pw := io.Pipe()
	w := &streamWriter{header: http.Header{}, pw: pw, started: make(chan struct{})}
	s := &Stream{t: c.t, req: "GET " + path, header: w.header, more: make(chan struct{}, 1), cancel: cancel, pr: pr, done: make(chan struct{}), read: make(chan struct{})}
	go func() {
		defer close(s.done)
		c.h.ServeHTTP(w, req)
		w.start(http.StatusOK)
		_ = pw.Close()
	}()

	go s.parse()
	c.t.Cleanup(s.Close)

	// Wait for the answer to start, and check it is a stream.
	select {
	case <-w.started:
	case <-time.After(wait):
		c.t.Fatalf("webtest: %s: no answer in %v", s.req, wait)
	}

	mt, _, _ := mime.ParseMediaType(w.header.Get("Content-Type"))
	if w.status != http.StatusOK || mt != "text/event-stream" {
		c.t.Fatalf("webtest: %s: got %d %s, want 200 text/event-stream", s.req, w.status, mt)
	}

	c.jar.SetCookies(req.URL, (&http.Response{Header: w.header}).Cookies())

	return s
}

// Header returns the response header.
func (s *Stream) Header() http.Header { return s.header }

// Retry returns the last retry field read so far, or 0 for none.
func (s *Stream) Retry() time.Duration { return time.Duration(s.retry.Load()) * time.Millisecond }

// Next returns the next event, waiting up to 5s for it. It ends the test
// when none comes or the stream ends.
func (s *Stream) Next() Event {
	s.t.Helper()

	late := time.After(wait)
	for {
		// Take the oldest event read, if there is one.
		s.mu.Lock()
		var e Event
		ok, ended := len(s.events) > 0, s.ended
		if ok {
			e, s.events = s.events[0], s.events[1:]
		}
		s.mu.Unlock()

		switch {
		case ok:
			return e
		case ended:
			s.t.Fatalf("webtest: %s: the stream ended", s.req)
		}

		// Wait for the next one.
		select {
		case <-s.more:
		case <-late:
			s.t.Fatalf("webtest: %s: no event in %v", s.req, wait)
		}
	}
}

// Ended waits up to 5s for the app to end the stream and for all it sent
// to be read, and ends the test when it does not.
func (s *Stream) Ended() {
	s.t.Helper()

	late := time.After(wait)
	for _, ch := range []chan struct{}{s.done, s.read} {
		select {
		case <-ch:
		case <-late:
			s.t.Fatalf("webtest: %s: the stream did not end in %v", s.req, wait)
		}
	}
}

// Close ends the request, as a browser that leaves the page, and waits for
// the handler to return.
func (s *Stream) Close() {
	s.cancel()
	_ = s.pr.Close()
	<-s.done
}

// parse parses what the app writes into events (WHATWG HTML, 9.2.6),
// until the stream ends or Close.
func (s *Stream) parse() {
	defer close(s.read)
	defer s.add(Event{}, true)

	d := ssewire.NewDecoder(s.pr, 1<<20)
	d.OnRetry = s.retry.Store
	for {
		e, err := d.Next()
		if err != nil {
			return
		}

		s.add(Event{ID: e.ID, Name: e.Name, Data: e.Data, t: s.t}, false)
	}
}

// add queues e, or with end marks the stream ended, and signals Next.
func (s *Stream) add(e Event, end bool) {
	s.mu.Lock()
	if end {
		s.ended = true
	} else {
		s.events = append(s.events, e)
	}
	s.mu.Unlock()

	select {
	case s.more <- struct{}{}:
	default:
	}
}

// Is checks that the event is named name.
func (e Event) Is(name string) Event {
	e.t.Helper()

	if e.Name != name {
		e.t.Fatalf("webtest: event is %q, want %q: %s", e.Name, name, snippet(e.Data))
	}

	return e
}

// JSON decodes the event's data into v, ending the test when it is not
// JSON of v's shape.
func (e Event) JSON(v any) Event {
	e.t.Helper()

	if err := json.Unmarshal([]byte(e.Data), v); err != nil {
		e.t.Fatalf("webtest: event %s: decode the data: %v: %s", e.Name, err, snippet(e.Data))
	}

	return e
}

// streamWriter is the ResponseWriter of a Stream: what the app writes goes
// into a pipe that Stream reads as it comes.
type streamWriter struct {
	header http.Header
	pw     *io.PipeWriter
	// status is the status written; started is closed once it is.
	status  int
	once    sync.Once
	started chan struct{}
}

// Header returns the response header.
func (w *streamWriter) Header() http.Header { return w.header }

// WriteHeader starts the answer with status.
func (w *streamWriter) WriteHeader(status int) { w.start(status) }

// Write starts the answer with 200 when it has not started, and sends b.
func (w *streamWriter) Write(b []byte) (int, error) {
	w.start(http.StatusOK)

	return w.pw.Write(b)
}

// Flush does nothing: each write reaches the reader as it is made.
func (w *streamWriter) Flush() {}

// start sets the status, the first time, and says the answer started.
func (w *streamWriter) start(status int) {
	w.once.Do(func() {
		w.status = status
		close(w.started)
	})
}
