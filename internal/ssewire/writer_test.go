package ssewire

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// failWriter is a response whose write, deadline or flush fails, by fail.
// deadline is the write deadline now; bound is the last one that was not
// zero.
type failWriter struct {
	*httptest.ResponseRecorder
	fail     string
	deadline time.Time
	bound    time.Time
}

func (w *failWriter) Write(b []byte) (int, error) {
	if w.fail == "write" {
		return 0, errors.New("write failed")
	}

	return w.ResponseRecorder.Write(b)
}

func (w *failWriter) SetWriteDeadline(t time.Time) error {
	if w.fail == "deadline" {
		return errors.New("deadline failed")
	}

	w.deadline = t
	if !t.IsZero() {
		w.bound = t
	}

	return nil
}

func (w *failWriter) FlushError() error {
	if w.fail == "flush" {
		return errors.New("flush failed")
	}

	return nil
}

func TestWriter(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)

	// A write is bounded by the timeout, then by Until when set, flushed,
	// and the bound cleared after it.
	w := &failWriter{ResponseRecorder: httptest.NewRecorder()}
	out := NewWriter(w, req, time.Minute)
	before := time.Now()
	if err := out.Write([]byte("a")); err != nil || w.Body.String() != "a" || w.bound.Before(before.Add(time.Minute)) || !w.deadline.IsZero() {
		t.Errorf("write = %v, %q, bound %v, deadline after %v", err, w.Body.String(), w.bound, w.deadline)
	}

	until := time.Now().Add(time.Hour)
	out.Until = until
	if err := out.Write([]byte("b")); err != nil || !w.bound.Equal(until) || !w.deadline.IsZero() {
		t.Errorf("write until = %v, bound %v, deadline after %v", err, w.bound, w.deadline)
	}

	// A response without deadlines is written all the same.
	rec := httptest.NewRecorder()
	if err := NewWriter(rec, req, time.Minute).Write([]byte("c")); err != nil || rec.Body.String() != "c" || !rec.Flushed {
		t.Errorf("no deadline = %v, %q, flushed %v", err, rec.Body.String(), rec.Flushed)
	}

	// A failed deadline, write or flush is the write's error.
	for _, fail := range []string{"deadline", "write", "flush"} {
		w := &failWriter{ResponseRecorder: httptest.NewRecorder(), fail: fail}
		if err := NewWriter(w, req, time.Minute).Write([]byte("d")); err == nil || err.Error() != fail+" failed" {
			t.Errorf("%s = %v", fail, err)
		}
	}
}

func TestWriterGone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	out := NewWriter(httptest.NewRecorder(), req, time.Minute)
	if out.Gone() {
		t.Error("gone before the client left")
	}

	cancel()
	if !out.Gone() {
		t.Error("not gone after the client left")
	}
}

// TestWriterOutlivesServerTimeouts checks that a stream keeps going past
// the server's read and write timeouts, and past its own write bound while
// idle, over HTTP/1.1 and HTTP/2.
func TestWriterOutlivesServerTimeouts(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP/1.1", true: "HTTP/2"}[h2], func(t *testing.T) {
			// Serve a stream that writes, idles past every bound, then writes
			// again.
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				out := NewWriter(w, r, 100*time.Millisecond)
				if err := out.Write([]byte("data: a\n\n")); err != nil {
					t.Error(err)
					return
				}

				time.Sleep(400 * time.Millisecond)
				if err := out.Write([]byte("data: b\n\n")); err != nil {
					t.Error(err)
				}
			}))
			srv.Config.ReadTimeout = 100 * time.Millisecond
			srv.Config.WriteTimeout = 100 * time.Millisecond
			srv.EnableHTTP2 = h2
			if h2 {
				srv.StartTLS()
			} else {
				srv.Start()
			}

			defer srv.Close()

			// Read the whole stream: both events arrive.
			resp, err := srv.Client().Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}

			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "data: a\n\ndata: b\n\n" || resp.ProtoMajor != map[bool]int{false: 1, true: 2}[h2] {
				t.Errorf("body = %q, %v, proto %s", body, err, resp.Proto)
			}
		})
	}
}

// TestWriterStalledBody checks that a stream whose client never sends the
// body it announced ends within the server's read timeout: net/http drains
// the body at the first flush, and the read deadline still bounds it.
func TestWriterStalledBody(t *testing.T) {
	// Serve a stream and report when its first write returns.
	done := make(chan time.Duration, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w.Header().Set("Content-Type", "text/event-stream")
		_ = NewWriter(w, r, time.Minute).Write([]byte("data: a\n\n"))
		done <- time.Since(start)
	}))
	srv.Config.ReadTimeout = 200 * time.Millisecond
	srv.Start()
	defer srv.Close()

	// Announce 10 body bytes and send none.
	nc, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	defer nc.Close()
	io.WriteString(nc, "GET / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n")

	// The write returns once the read deadline passes, not never.
	select {
	case d := <-done:
		if d > 2*time.Second {
			t.Errorf("first write took %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first write still blocks on the unsent body")
	}
}

var _ http.ResponseWriter = (*failWriter)(nil)
