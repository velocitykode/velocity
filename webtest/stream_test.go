package webtest_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/webtest"
)

// events is a handler that sends a stream of each kind of line, then waits
// for the client to go.
func events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Set-Cookie", "seen=1; Path=/; Secure")
	fmt.Fprint(w, "retry: 1500\r\n\r\n: a comment\n")
	fmt.Fprint(w, "id: 7\nevent: order.updated\ndata: {\"id\":\ndata: 7}\n\n")
	fmt.Fprint(w, "event: nothing\n\nretry: soon\ndata\n\n")
	fmt.Fprint(w, "data: line one\ndata: line two\n\n")
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

// TestStream reads a stream as EventSource does: the retry, the events
// with their id, name and lines of data, the cookies it sets, and an event
// with no data that is never sent.
func TestStream(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", events)
	mux.HandleFunc("GET /seen", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("seen"); err != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	c := webtest.New(t, mux)
	s := c.Stream("/events")
	var order struct {
		ID int `json:"id"`
	}
	first := s.Next().Is("order.updated").JSON(&order)
	if order.ID != 7 || first.ID != "7" {
		t.Fatalf("first = %+v, order %+v", first, order)
	}

	// A name with no data is dropped; a data field with no colon is an
	// empty line of data. The id stays, as the browser's last event id.
	if empty := s.Next(); empty.Name != "" || empty.Data != "" || empty.ID != "7" {
		t.Fatalf("empty = %+v", empty)
	}

	if third := s.Next(); third.Data != "line one\nline two" {
		t.Fatalf("third = %+v", third)
	}

	if s.Retry() != 1500*time.Millisecond || s.Header().Get("Content-Type") != "text/event-stream; charset=utf-8" {
		t.Fatalf("retry %v, header %v", s.Retry(), s.Header())
	}

	c.Get("/seen").Status(http.StatusOK)
	s.Close()
}

// TestStreamEnded checks Ended on a stream the app ends, and that Next
// then fails.
func TestStreamEnded(t *testing.T) {
	once := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: bye\n\n")
	})

	c := webtest.New(t, once)
	s := c.Stream("/")
	if s.Next().Data != "bye" {
		t.Fatal("no bye")
	}

	s.Ended()
	if msg := fails(t, func(tb testing.TB) { s := webtest.New(tb, once).Stream("/"); s.Next(); s.Ended(); s.Next() }); !strings.Contains(msg, "the stream ended") {
		t.Errorf("Next after the end = %q", msg)
	}
}

// TestStreamFails checks each failure: an answer that is not a stream, an
// answer that never starts, no event, a stream that does not end, the
// wrong name and data that is not JSON.
func TestStreamFails(t *testing.T) {
	defer webtest.SetWait(50 * time.Millisecond)()

	wait := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/started" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: hello\ndata: {\n\n")
		}

		<-r.Context().Done()
	})
	refuse := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	quiet := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

	for _, tc := range []struct {
		name, want string
		fn         func(tb testing.TB)
	}{
		{"not a stream", "got 401 , want 200 text/event-stream", func(tb testing.TB) { webtest.New(tb, refuse).Stream("/") }},
		{"no type", "got 200 , want 200 text/event-stream", func(tb testing.TB) { webtest.New(tb, quiet).Stream("/") }},
		{"no answer", "GET /: no answer in 50ms", func(tb testing.TB) { webtest.New(tb, wait).Stream("/") }},
		{"no event", "no event in 50ms", func(tb testing.TB) {
			s := webtest.New(tb, wait).Stream("/started")
			s.Next()
			s.Next()
		}},
		{"not ended", "the stream did not end in 50ms", func(tb testing.TB) { webtest.New(tb, wait).Stream("/started").Ended() }},
		{"wrong name", `event is "hello", want "bye"`, func(tb testing.TB) { webtest.New(tb, wait).Stream("/started").Next().Is("bye") }},
		{"not json", "event hello: decode the data", func(tb testing.TB) {
			var v any
			webtest.New(tb, wait).Stream("/started").Next().JSON(&v)
		}},
	} {
		if msg := fails(t, tc.fn); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: failed with %q, want %q", tc.name, msg, tc.want)
		}
	}
}

// TestStreamCloseUnread checks that Close ends a stream whose events no
// one read, while the app still writes.
func TestStreamCloseUnread(t *testing.T) {
	flood := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for r.Context().Err() == nil {
			if _, err := fmt.Fprint(w, "data: x\n\n"); err != nil {
				return
			}
		}
	})

	s := webtest.New(t, flood).Stream("/")
	time.Sleep(20 * time.Millisecond)
	s.Close()
}

// TestStreamCR reads a stream whose lines end in CR only, as the format
// allows, with a byte order mark first.
func TestStreamCR(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "\uFEFFevent: a\rdata: one\r\rdata: two\r\r")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	s := webtest.New(t, mux).Stream("/events")
	if e := s.Next(); e.Name != "a" || e.Data != "one" {
		t.Fatalf("first = %+v", e)
	}

	if e := s.Next(); e.Name != "" || e.Data != "two" {
		t.Fatalf("second = %+v", e)
	}
}
