package web

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// dial opens a pipe connection to the server behind l and returns the
// client end.
func (l *pipeListener) dial() net.Conn {
	client, server := net.Pipe()
	l.conns <- server

	return client
}

// serveDefault starts Serve on l with h and the default settings, and
// returns a func that stops it and waits for it to return.
func serveDefault(t *testing.T, l *pipeListener, h http.Handler) func() {
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() { errc <- Serve(ctx, l, h, DefaultConfig()) }()

	return func() {
		cancel()
		if err := <-errc; err != nil {
			t.Errorf("Serve = %v", err)
		}
	}
}

// TestServeSlowBody checks that a client sending its body too slowly is cut
// off after readTimeout, not held forever.
func TestServeSlowBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newPipeListener()
		type result struct {
			err     error
			elapsed time.Duration
		}
		got := make(chan result, 1)
		stop := serveDefault(t, l, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			start := time.Now()
			_, err := io.ReadAll(r.Body)
			got <- result{err, time.Since(start)}
		}))
		defer stop()

		// Send the headers and 2 of the 10 body bytes, then stall.
		c := l.dial()
		defer c.Close()
		go io.Copy(io.Discard, c)
		io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nab")

		// The body read fails once readTimeout has passed.
		r := <-got
		if r.err == nil || r.elapsed != readTimeout {
			t.Errorf("ReadAll = %v after %v, want an error after %v", r.err, r.elapsed, readTimeout)
		}
	})
}

// TestServeSlowReader checks that a client that stops reading the answer
// fails the handler's write after writeTimeout.
func TestServeSlowReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newPipeListener()
		type result struct {
			err     error
			elapsed time.Duration
		}
		got := make(chan result, 1)
		stop := serveDefault(t, l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			start := time.Now()
			_, err := w.Write(make([]byte, 1<<20))
			got <- result{err, time.Since(start)}
		}))
		defer stop()

		// Send a request, then never read the answer.
		c := l.dial()
		defer c.Close()
		io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")

		// The write fails once writeTimeout has passed.
		r := <-got
		if r.err == nil || r.elapsed != writeTimeout {
			t.Errorf("Write = %v after %v, want an error after %v", r.err, r.elapsed, writeTimeout)
		}
	})
}

// TestServeIdle checks that an idle keep-alive connection is closed after
// idleTimeout.
func TestServeIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newPipeListener()
		stop := serveDefault(t, l, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer stop()

		// Send one request on a keep-alive connection and read its answer.
		c := l.dial()
		defer c.Close()
		io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}

		resp.Body.Close()

		// Wait: the server closes the connection after idleTimeout.
		start := time.Now()
		if _, err := br.ReadByte(); !errors.Is(err, io.EOF) || time.Since(start) != idleTimeout {
			t.Errorf("read = %v after %v, want EOF after %v", err, time.Since(start), idleTimeout)
		}
	})
}

// TestServeHeaderCap checks that the default header cap refuses headers over
// 64 KiB with 431.
func TestServeHeaderCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newPipeListener()
		stop := serveDefault(t, l, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer stop()

		// Send 80 KiB of cookie.
		c := l.dial()
		defer c.Close()
		go io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\nCookie: a="+strings.Repeat("x", 80<<10)+"\r\n\r\n")

		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil || resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
			t.Errorf("response = %v, %v, want 431", resp, err)
		}
	})
}

// TestServerSettings checks the settings Serve gives the server.
func TestServerSettings(t *testing.T) {
	cfg := DefaultConfig()
	srv := server(http.NotFoundHandler(), cfg)
	if srv.ReadHeaderTimeout != cfg.ReadHeaderTimeout || srv.MaxHeaderBytes != 64<<10 || srv.ReadTimeout != 30*time.Second || srv.WriteTimeout != 60*time.Second || srv.IdleTimeout != 120*time.Second {
		t.Errorf("server = read header %v, header bytes %d, read %v, write %v, idle %v", srv.ReadHeaderTimeout, srv.MaxHeaderBytes, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
}

// TestCrossOriginBeforeMiddleware checks that a cross-origin browser write
// is refused before any middleware runs, and still answered and logged.
func TestCrossOriginBeforeMiddleware(t *testing.T) {
	r, buf := newRouter(t)
	ran := false
	r.Use(func(next Handler) Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			ran = true
			return next(w, req)
		}
	})
	r.Handle("POST /x", ok)

	// A cross-site POST gets 403 and reaches no middleware.
	w := do(r, "POST", "/x", "Sec-Fetch-Site", "cross-site")
	if w.Code != http.StatusForbidden || ran {
		t.Errorf("got %d, middleware ran %v", w.Code, ran)
	}

	if ls := lines(t, buf); len(ls) != 1 || ls[0]["status"] != float64(http.StatusForbidden) {
		t.Errorf("log lines = %v", ls)
	}

	// A same-origin POST runs the middleware.
	if w := do(r, "POST", "/x", "Sec-Fetch-Site", "same-origin"); w.Code != http.StatusOK || !ran {
		t.Errorf("same-origin got %d, middleware ran %v", w.Code, ran)
	}
}

// nilError is an error type whose Error dereferences its receiver.
type nilError struct{ msg string }

// Error returns the message, and panics on a nil receiver.
func (e *nilError) Error() string { return e.msg }

// TestErrorTextPanics checks that an error whose Error panics, such as a
// nil pointer in an error interface, answers 500 and logs one line.
func TestErrorTextPanics(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error {
		var e *nilError
		return e
	})

	w := do(r, "GET", "/x")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"class":"internal"`) {
		t.Errorf("got %d %s", w.Code, w.Body)
	}

	ls := lines(t, buf)
	if len(ls) != 1 || !strings.HasPrefix(fmt.Sprint(ls[0]["error"]), "web: reading the error panicked: ") || ls[0]["level"] != "ERROR" {
		t.Errorf("log lines = %v", ls)
	}
}
