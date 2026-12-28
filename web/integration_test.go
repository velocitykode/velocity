package web_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/web"
)

// guard bounds every wait, so a broken server fails the test instead of
// hanging it.
const guard = 10 * time.Second

// closeSignal is a listener that closes done when it is closed.
type closeSignal struct {
	net.Listener
	once sync.Once
	done chan struct{}
}

// Close closes the listener and signals done.
func (l *closeSignal) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// listen returns a listener on a free local port that signals when closed.
func listen(t *testing.T) *closeSignal {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	return &closeSignal{Listener: ln, done: make(chan struct{})}
}

// serve runs web.Serve on ln in a goroutine and returns its result channel and
// the cancel that stops it. The test waits for it at cleanup.
func serve(t *testing.T, ln net.Listener, h http.Handler, cfg web.Config) (<-chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() { result <- web.Serve(ctx, ln, h, cfg) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	return result, cancel
}

// wait returns the result of Serve, failing the test past the guard.
func wait(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		if errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve returned http.ErrServerClosed")
		}

		return err
	case <-time.After(guard):
		t.Fatal("Serve did not return")
		return nil
	}
}

// client returns an HTTP client bounded by the guard.
func client() *http.Client { return &http.Client{Timeout: guard} }

// get fetches url and returns the status and body.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := client().Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	return res.StatusCode, string(b)
}

// testConfig returns a config with short, safe limits for tests.
func testConfig() web.Config {
	cfg := web.DefaultConfig()
	cfg.Shutdown = guard

	return cfg
}

// TestServe checks that Serve answers requests through the router, and that
// cancelling ctx shuts it down and returns nil.
func TestServe(t *testing.T) {
	// Route two handlers.
	r, _, _ := newRouter(t)
	r.Handle("GET /hello", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "hi") })
	ln := listen(t)
	result, cancel := serve(t, ln, r, testConfig())
	base := "http://" + ln.Addr().String()

	// A route answers, and a missing one gets the router's 404.
	if status, body := get(t, base+"/hello"); status != 200 || strings.TrimSpace(body) != `"hi"` {
		t.Errorf("GET /hello = %d %q", status, body)
	}

	if status, _ := get(t, base+"/missing"); status != 404 {
		t.Errorf("GET /missing = %d, want 404", status)
	}

	// Cancel shuts down cleanly.
	cancel()
	if err := wait(t, result); err != nil {
		t.Errorf("Serve = %v, want nil", err)
	}

	// The port no longer answers.
	if _, err := net.DialTimeout("tcp", ln.Addr().String(), guard); err == nil {
		t.Error("listener still accepts after shutdown")
	}
}

// TestServeInFlight checks that a request running at shutdown finishes, and
// that Serve then returns nil.
func TestServeInFlight(t *testing.T) {
	// Route a handler that waits for release.
	started := make(chan struct{})
	release := make(chan struct{})
	r, _, _ := newRouter(t)
	r.Handle("GET /slow", func(w http.ResponseWriter, _ *http.Request) error {
		close(started)
		<-release
		return web.JSON(w, "done")
	})
	ln := listen(t)
	result, cancel := serve(t, ln, r, testConfig())

	// Start the request and wait until the handler runs.
	type response struct {
		status int
		body   string
		err    error
	}
	got := make(chan response, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		res, err := client().Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			got <- response{err: err}
			return
		}
		defer res.Body.Close()

		b, err := io.ReadAll(res.Body)
		got <- response{res.StatusCode, string(b), err}
	})
	defer wg.Wait()
	<-started

	// Cancel, and wait until shutdown has closed the listener.
	cancel()
	select {
	case <-ln.done:
	case <-time.After(guard):
		t.Fatal("shutdown did not close the listener")
	}

	// Serve waits for the running request.
	select {
	case err := <-result:
		t.Fatalf("Serve returned %v while a request was running", err)
	default:
	}

	// Release it: the client gets its answer and Serve returns nil.
	close(release)
	res := <-got
	if res.err != nil || res.status != 200 || strings.TrimSpace(res.body) != `"done"` {
		t.Errorf("response = %+v, want 200 done", res)
	}

	if err := wait(t, result); err != nil {
		t.Errorf("Serve = %v, want nil", err)
	}
}

// TestServeShutdownLimit checks that a request still running past
// cfg.Shutdown makes Serve return the shutdown error.
func TestServeShutdownLimit(t *testing.T) {
	// Route a handler that runs until the test ends.
	started := make(chan struct{})
	release := make(chan struct{})
	r, _, _ := newRouter(t)
	r.Handle("GET /stuck", func(w http.ResponseWriter, _ *http.Request) error {
		close(started)
		<-release
		return nil
	})
	ln := listen(t)
	cfg := testConfig()
	cfg.Shutdown = 50 * time.Millisecond
	result, cancel := serve(t, ln, r, cfg)

	// Start the request and wait until the handler runs.
	var wg sync.WaitGroup
	wg.Go(func() {
		res, err := client().Get("http://" + ln.Addr().String() + "/stuck")
		if err == nil {
			res.Body.Close()
		}
	})
	defer wg.Wait()
	defer close(release)
	<-started

	// Serve gives up after the limit and says so.
	cancel()
	err := wait(t, result)
	if err == nil {
		t.Fatal("Serve = nil, want the shutdown error")
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Serve = %v, want context.DeadlineExceeded", err)
	}
}

// TestServeReadHeaderTimeout checks that a client that never finishes its
// headers is cut off after ReadHeaderTimeout.
func TestServeReadHeaderTimeout(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Handle("GET /", func(w http.ResponseWriter, _ *http.Request) error { return nil })
	ln := listen(t)
	cfg := testConfig()
	cfg.ReadHeaderTimeout = 100 * time.Millisecond
	serve(t, ln, r, cfg)

	// Send half a request.
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), guard)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n"); err != nil {
		t.Fatal(err)
	}

	// The server closes the connection well before the guard.
	conn.SetReadDeadline(time.Now().Add(guard))
	_, err = io.ReadAll(conn)
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		t.Fatal("server kept the connection open past ReadHeaderTimeout")
	}
}

// TestServeMaxHeaderBytes checks that the server answers 431 to headers over
// MaxHeaderBytes and serves headers under it.
func TestServeMaxHeaderBytes(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Handle("GET /", func(w http.ResponseWriter, _ *http.Request) error { return nil })
	ln := listen(t)
	cfg := testConfig()
	cfg.MaxHeaderBytes = 1024
	serve(t, ln, r, cfg)

	// status sends a request with a header of n bytes and returns the status.
	status := func(n int) int {
		req, err := http.NewRequest("GET", "http://"+ln.Addr().String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("X-Pad", strings.Repeat("a", n))
		res, err := client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()

		return res.StatusCode
	}

	// Under the cap passes. Well over it gets 431: net/http reads some bytes
	// past the cap before it refuses, and 16 KiB is far under the 1 MB default.
	if got := status(512); got != http.StatusOK {
		t.Errorf("header under the cap = %d, want 200", got)
	}

	if got := status(16 << 10); got != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("header over the cap = %d, want 431", got)
	}
}

// TestServeFailed checks that Serve returns the error of a listener that
// fails, never nil or http.ErrServerClosed.
func TestServeFailed(t *testing.T) {
	// Close the listener before Serve starts.
	ln := listen(t)
	ln.Close()

	// Serve fails at once.
	r, _, _ := newRouter(t)
	result, _ := serve(t, ln, r, testConfig())
	if err := wait(t, result); err == nil {
		t.Error("Serve = nil, want the listener error")
	}
}
