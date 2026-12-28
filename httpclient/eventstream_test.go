package httpclient_test

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/httpclient"
)

// response returns a hand-built response with status, type and body.
func response(status int, typ, body string) *http.Response {
	h := http.Header{}
	if typ != "" {
		h.Set("Content-Type", typ)
	}

	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

// collect reads every event of seq and the error that ended it.
func collect(seq func(func(httpclient.Event, error) bool)) ([]httpclient.Event, error) {
	var got []httpclient.Event
	for e, err := range seq {
		if err != nil {
			return got, err
		}

		got = append(got, e)
	}

	return got, nil
}

func TestEventsRead(t *testing.T) {
	got, err := collect(httpclient.Events(response(200, "text/event-stream; charset=utf-8", "id: 1\nevent: a\ndata: x\n\ndata: y\n\n"), 64))
	if err != nil || len(got) != 2 || got[0] != (httpclient.Event{ID: "1", Name: "a", Data: "x"}) || got[1] != (httpclient.Event{ID: "1", Data: "y"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestEventsRefused(t *testing.T) {
	// A status that is not 2xx, with and without its request.
	req := &http.Request{Method: http.MethodPost, URL: &url.URL{Scheme: "https", Host: "api.test", Path: "/secret"}}
	resp := response(429, "application/json", "{}")
	resp.Request = req
	_, err := collect(httpclient.Events(resp, 64))
	se, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok || se.Status != 429 || se.Method != http.MethodPost || se.URL != "https://api.test" {
		t.Fatalf("status = %#v", err)
	}

	_, err = collect(httpclient.Events(response(500, "", ""), 64))
	if se, ok := errors.AsType[*httpclient.StatusError](err); !ok || se.Method != http.MethodGet || se.URL != "" {
		t.Fatalf("no request = %#v", err)
	}

	// Another media type.
	if _, err := collect(httpclient.Events(response(200, "application/json", "{}"), 64)); !errors.Is(err, httpclient.ErrNotEvents) {
		t.Fatalf("type = %v", err)
	}

	// A nil response, as from a Do that failed, is an error, not a panic.
	if _, err := collect(httpclient.Events(nil, 64)); err == nil || err.Error() != "httpclient: Events of a nil response" {
		t.Fatalf("nil = %v", err)
	}
}

// TestEventsDefaultMax checks that a max not above zero reads events of up
// to 1 MiB and refuses a bigger one.
func TestEventsDefaultMax(t *testing.T) {
	for _, max := range []int{0, -1} {
		got, err := collect(httpclient.Events(response(200, "text/event-stream", "data: "+strings.Repeat("x", 1<<20-64)+"\n\n"), max))
		if err != nil || len(got) != 1 {
			t.Fatalf("max %d: %d events, %v", max, len(got), err)
		}

		_, err = collect(httpclient.Events(response(200, "text/event-stream", "data: "+strings.Repeat("x", 1<<20)+"\n\n"), max))
		if !errors.Is(err, httpclient.ErrTooLarge) || err.Error() != "httpclient: response body too large: event over 1048576 bytes" {
			t.Fatalf("max %d over 1 MiB = %v", max, err)
		}
	}
}

func TestEventsFails(t *testing.T) {
	// An event over max.
	_, err := collect(httpclient.Events(response(200, "text/event-stream", "data: "+strings.Repeat("x", 100)+"\n\n"), 64))
	if !errors.Is(err, httpclient.ErrTooLarge) {
		t.Fatalf("large = %v", err)
	}

	// A body cut inside an event.
	got, err := collect(httpclient.Events(response(200, "text/event-stream", "data: a\n\ndata: b"), 64))
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(got) != 1 {
		t.Fatalf("cut = %+v, %v", got, err)
	}
}

// closer reports whether its body was closed.
type closer struct {
	io.Reader
	closed bool
}

func (c *closer) Close() error { c.closed = true; return nil }

func TestEventsBreakCloses(t *testing.T) {
	body := &closer{Reader: strings.NewReader("data: a\n\ndata: b\n\n")}
	resp := response(200, "text/event-stream", "")
	resp.Body = body
	for range httpclient.Events(resp, 64) {
		break
	}

	if !body.closed {
		t.Fatal("body not closed after break")
	}
}

// TestEventsBreakEndsCall checks that breaking out of the loop drops the
// connection, so the server stops sending.
func TestEventsBreakEndsCall(t *testing.T) {
	dropped := make(chan struct{})
	h := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		silent("data: first\n\n", dropped)(w, r)
	}

	c := memClient(t, httpclient.DefaultConfig(), http.HandlerFunc(h))
	resp, err := getStream(t, c, time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	for e, err := range httpclient.Events(resp, 64) {
		if err != nil || e.Data != "first" {
			t.Fatalf("first = %+v, %v", e, err)
		}

		break
	}

	select {
	case <-dropped:
	case <-time.After(10 * time.Second):
		t.Fatal("server did not see the drop")
	}
}

// TestEventsIdle checks that a stream silent past its idle limit fails
// with ErrIdle between events.
func TestEventsIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dropped := make(chan struct{})
		h := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			silent("data: first\n\n", dropped)(w, r)
		}

		c := memClient(t, httpclient.DefaultConfig(), http.HandlerFunc(h))
		resp, err := getStream(t, c, time.Second, time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		got, err := collect(httpclient.Events(resp, 64))
		if !errors.Is(err, httpclient.ErrIdle) || len(got) != 1 {
			t.Fatalf("idle = %+v, %v", got, err)
		}

		<-dropped
	})
}
