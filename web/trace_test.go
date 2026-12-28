package web_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/web"
)

// hex32 is a trace id.
var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

// TestTraceRequests checks the root span of each request: its name, status
// and request id, the trace id as the request id, and a continued trace.
func TestTraceRequests(t *testing.T) {
	// A traced router with a route of each outcome.
	var logs bytes.Buffer
	r, _ := testkit.LoggedRouter(t, &logs)
	tr, spans := testkit.Tracer(t)
	r.Trace(tr)
	r.Handle("GET /users/{id}", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "ok") })
	r.Handle("GET /quiet", func(http.ResponseWriter, *http.Request) error { return nil })
	r.Handle("GET /fail", func(http.ResponseWriter, *http.Request) error { return errors.New("boom") })
	r.Handle("GET /panic", func(http.ResponseWriter, *http.Request) error { panic("oops") })

	// Without a client id, the request id is the trace id.
	send := func(path string, h ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		for i := 0; i+1 < len(h); i += 2 {
			req.Header.Set(h[i], h[i+1])
		}

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		return w
	}

	w := send("/users/7")
	id := w.Header().Get(web.RequestIDHeader)
	if !hex32.MatchString(id) {
		t.Fatalf("request id = %q, want a trace id", id)
	}

	// A client id is kept; a traceparent is continued.
	send("/quiet", web.RequestIDHeader, "client-1", "Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	send("/fail")
	send("/panic")
	send("/nowhere")

	got := spans.Wait(t, tr)
	if len(got) != 5 {
		t.Fatalf("spans = %d, want 5", len(got))
	}

	ok := testkit.Find(t, got, "GET /users/{id}")
	if ok.Failed || ok.Kind != 2 || testkit.Attr(ok, "http.response.status_code").Int64() != 200 || testkit.Attr(ok, "velocity.request_id").String() != id || testkit.Attr(ok, "url.path").String() != "/users/7" {
		t.Fatalf("ok = %+v", ok)
	}

	if hexID := ok.TraceID; strings.ToLower(id) != hex.EncodeToString(hexID[:]) {
		t.Fatalf("trace id %x, request id %s", hexID, id)
	}

	quiet := testkit.Find(t, got, "GET /quiet")
	if testkit.Attr(quiet, "http.response.status_code").Int64() != 200 || testkit.Attr(quiet, "velocity.request_id").String() != "client-1" || hex.EncodeToString(quiet.TraceID[:]) != "0af7651916cd43dd8448eb211c80319c" || quiet.Parent == [8]byte{} {
		t.Fatalf("quiet = %+v", quiet)
	}

	fail := testkit.Find(t, got, "GET /fail")
	if !fail.Failed || testkit.Attr(fail, "http.response.status_code").Int64() != 500 || testkit.Attr(fail, "error.type").String() != "500" {
		t.Fatalf("fail = %+v", fail)
	}

	panicked := testkit.Find(t, got, "GET /panic")
	if !panicked.Failed || testkit.Attr(panicked, "error.type").String() != "panic" {
		t.Fatalf("panic = %+v", panicked)
	}

	missed := testkit.Find(t, got, "GET")
	if missed.Failed || testkit.Attr(missed, "http.response.status_code").Int64() != 404 {
		t.Fatalf("404 = %+v", missed)
	}

	// The failure's log line carries its trace and span ids.
	if !strings.Contains(logs.String(), `"trace_id":"`+hex.EncodeToString(fail.TraceID[:])+`","span_id":"`+hex.EncodeToString(fail.SpanID[:])+`"`) {
		t.Fatalf("log lacks the trace ids:\n%s", logs.String())
	}
}

// TestTraceAbort checks that a request ended by http.ErrAbortHandler still
// ends its trace, as a panic, and the abort goes on.
func TestTraceAbort(t *testing.T) {
	r := testkit.Router(t)
	tr, spans := testkit.Tracer(t)
	r.Trace(tr)
	r.Handle("GET /abort", func(http.ResponseWriter, *http.Request) error { panic(http.ErrAbortHandler) })

	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want ErrAbortHandler", p)
			}
		}()

		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/abort", nil))
	}()

	got := testkit.Find(t, spans.Wait(t, tr), "GET /abort")
	if !got.Failed || testkit.Attr(got, "error.type").String() != "panic" {
		t.Fatalf("abort = %+v", got)
	}
}

// TestTraceOff checks that a nil tracer leaves requests untraced, with a
// random request id, and that Trace refuses a group.
func TestTraceOff(t *testing.T) {
	r := testkit.Router(t)
	r.Trace(nil)
	r.Handle("GET /", func(http.ResponseWriter, *http.Request) error { return nil })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if id := w.Header().Get(web.RequestIDHeader); len(id) != 26 {
		t.Fatalf("request id = %q", id)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("Trace on a group did not panic")
		}
	}()

	r.Group("/g").Trace(nil)
}

// TestTraceStream checks that an event stream ends its request's trace when
// it starts, by WriteHeader or by a first Write, with the status sent, and
// that an abort after the start ends nothing twice.
func TestTraceStream(t *testing.T) {
	r := testkit.Router(t)
	tr, spans := testkit.Tracer(t)
	r.Trace(tr)
	stream := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		time.Sleep(100 * time.Millisecond)
	}

	r.Handle("GET /events", func(w http.ResponseWriter, _ *http.Request) error {
		stream(w)
		_, err := w.Write([]byte(": hi\n"))

		return err
	})
	r.Handle("GET /write", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := w.Write([]byte(": hi\n"))
		time.Sleep(100 * time.Millisecond)

		return err
	})
	r.Handle("GET /abort", func(w http.ResponseWriter, _ *http.Request) error {
		stream(w)
		panic(http.ErrAbortHandler)
	})

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/events", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/write", nil))
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want ErrAbortHandler", p)
			}
		}()

		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/abort", nil))
	}()

	got := spans.Wait(t, tr)
	if len(got) != 3 {
		t.Fatalf("spans = %d, want 3", len(got))
	}

	for _, name := range []string{"GET /events", "GET /write", "GET /abort"} {
		s := testkit.Find(t, got, name)
		if s.Failed || testkit.Attr(s, "http.response.status_code").Int64() != 200 || s.End.Sub(s.Start) >= 100*time.Millisecond {
			t.Fatalf("%s = %+v, lasted %v", name, s, s.End.Sub(s.Start))
		}
	}
}

// TestTraceSwitch checks that a 101 ends the request's trace as it is
// written, with status 101, though the handler runs on.
func TestTraceSwitch(t *testing.T) {
	r := testkit.Router(t)
	tr, spans := testkit.Tracer(t)
	r.Trace(tr)
	r.Handle("GET /ws", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusSwitchingProtocols)
		time.Sleep(100 * time.Millisecond)

		return nil
	})

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/ws", nil))
	got := spans.Wait(t, tr)
	s := testkit.Find(t, got, "GET /ws")
	if s.Failed || testkit.Attr(s, "http.response.status_code").Int64() != 101 || s.End.Sub(s.Start) >= 100*time.Millisecond {
		t.Fatalf("span = %+v, lasted %v", s, s.End.Sub(s.Start))
	}
}
