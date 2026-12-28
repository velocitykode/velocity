package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
)

// newRouter returns a router whose log lines, as JSON, go to the buffer.
func newRouter(t *testing.T) (*Router, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	logger, err := log.NewWriter(log.Config{Format: "json", Level: "debug"}, &buf)
	if err != nil {
		t.Fatal(err)
	}

	r, err := New(DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	return r, &buf
}

// do sends a request to h and returns the response.
func do(h http.Handler, method, target string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	return w
}

// lines decodes the JSON log lines in buf.
func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}

		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}

		out = append(out, m)
	}

	return out
}

// ok answers 200 with "ok".
func ok(w http.ResponseWriter, _ *http.Request) error {
	_, err := io.WriteString(w, "ok")
	return err
}

// TestNewNilLogger checks that New refuses a nil logger.
func TestNewNilLogger(t *testing.T) {
	if r, err := New(DefaultConfig(), nil); r != nil || err == nil || err.Error() != "web: Logger is nil" {
		t.Errorf("New with a nil logger = %v, %v", r, err)
	}
}

// TestNewChecks checks that New names each bad Config value as a
// SettingError and that it trusts cfg's origins.
func TestNewChecks(t *testing.T) {
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		edit func(*Config)
		want string
	}{
		{func(c *Config) { c.Addr = "" }, `web: Addr="" must be set`},
		{func(c *Config) { c.ReadHeaderTimeout, c.Shutdown = 0, -time.Second }, "web: ReadHeaderTimeout=0s must be above zero\nweb: Shutdown=-1s must be above zero"},
		{func(c *Config) { c.MaxHeaderBytes = 0 }, "web: MaxHeaderBytes=0 must be above zero"},
		{func(c *Config) { c.TrustedOrigins = []string{"https://a.example/"} }, `web: TrustedOrigins="https://a.example/" is refused: invalid origin "https://a.example/": path, query, and fragment are not allowed`},
		{func(c *Config) { c.CORSMethods = []string{"*"} }, `web: CORSMethods="*" is refused: "*" is not a method or header name`},
		{func(c *Config) { c.CORSMaxAge = 1500 * time.Millisecond }, "web: CORSMaxAge=1.5s is refused: max age 1.5s is not whole seconds"},
	} {
		cfg := DefaultConfig()
		tt.edit(&cfg)
		r, err := New(cfg, logger)
		if _, ok := errors.AsType[*config.SettingError](err); !ok || r != nil || err.Error() != tt.want {
			t.Errorf("New = %v, %v; want the SettingError %s", r, err, tt.want)
		}
	}

	// A trusted origin's preflight gets the CORS answer.
	cfg := DefaultConfig()
	cfg.TrustedOrigins = []string{"https://app.example"}
	r, err := New(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("PUT /x", ok)
	req := httptest.NewRequest("OPTIONS", "/x", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "PUT")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("preflight Allow-Origin = %q", got)
	}
}

// TestGroup checks that groups join their prefixes in front of the path.
func TestGroup(t *testing.T) {
	r, _ := newRouter(t)
	api := r.Group("/api")
	api.Handle("GET /users/{id}", func(w http.ResponseWriter, req *http.Request) error {
		_, err := io.WriteString(w, req.Pattern+" "+req.PathValue("id"))
		return err
	})
	api.Group("/v2").Handle("GET /items", ok)
	r.Group("/").Handle("GET /root", ok)
	r.Group("").Group("/").Handle("GET /empty", ok)
	r.Group("/{tenant}").Handle("POST example.com/x", ok)

	for _, tt := range []struct {
		method, target string
		status         int
		body           string
	}{
		{"GET", "/api/users/7", 200, "GET /api/users/{id} 7"},
		{"GET", "/users/7", 404, ""},
		{"GET", "/api/v2/items", 200, "ok"},
		{"GET", "/root", 200, "ok"},
		{"GET", "/empty", 200, "ok"},
		{"POST", "http://example.com/acme/x", 200, "ok"},
	} {
		w := do(r, tt.method, tt.target)
		if w.Code != tt.status || tt.body != "" && w.Body.String() != tt.body {
			t.Errorf("%s %s = %d %q, want %d %q", tt.method, tt.target, w.Code, w.Body, tt.status, tt.body)
		}
	}
}

// TestPanics checks the panics for a misused router, each naming its cause.
func TestPanics(t *testing.T) {
	r, _ := newRouter(t)
	r.Handle("GET /taken", ok)
	for _, tt := range []struct {
		name string
		f    func()
		want string
	}{
		{"no leading slash", func() { r.Group("api") }, `web: Group prefix "api" must start with / and not end with /`},
		{"trailing slash", func() { r.Group("/api/") }, `web: Group prefix "/api/" must start with / and not end with /`},
		{"bad pattern", func() { r.Group("/api").Handle("GET /{bad", ok) }, `GET /api/{bad`},
		{"no path", func() { r.Handle("GET", ok) }, `"GET"`},
		{"conflict", func() { r.Handle("GET /taken", ok) }, `GET /taken`},
		{"nil handler", func() { r.Handle("GET /nil", nil) }, `web: nil handler for GET /nil`},
		{"Use on a group", func() { r.Group("/api").Use() }, `web: Use on a group`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if p := fmt.Sprint(recover()); !strings.Contains(p, tt.want) {
					t.Errorf("panic = %s, want it to contain %s", p, tt.want)
				}
			}()

			tt.f()
		})
	}
}

// mark returns middleware that adds name to got on the way in and out.
func mark(got *[]string, name string) Middleware {
	return func(next Handler) Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			*got = append(*got, name)
			err := next(w, r)
			*got = append(*got, "/"+name)

			return err
		}
	}
}

// TestMiddlewareOrder checks global, group, route, handler on the way in and
// the reverse on the way out, with Use called after Handle too.
func TestMiddlewareOrder(t *testing.T) {
	var got []string
	r, _ := newRouter(t)
	r.Use(mark(&got, "g1"))
	outer := r.Group("/a", mark(&got, "outer"))
	inner := outer.Group("/b", mark(&got, "inner"))
	inner.Handle("GET /c", func(w http.ResponseWriter, _ *http.Request) error {
		got = append(got, "handler")
		return nil
	}, mark(&got, "r1"), mark(&got, "r2"))
	r.Use(mark(&got, "g2"))

	do(r, "GET", "/a/b/c")
	want := "g1 g2 outer inner r1 r2 handler /r2 /r1 /inner /outer /g2 /g1"
	if s := strings.Join(got, " "); s != want {
		t.Errorf("order = %s\nwant    %s", s, want)
	}
}

// TestMiddlewareStops checks that a middleware returning an error without
// calling next stops the chain, and its error picks the response.
func TestMiddlewareStops(t *testing.T) {
	r, _ := newRouter(t)
	called := false
	deny := func(Handler) Handler {
		return func(http.ResponseWriter, *http.Request) error { return problem.Unauthenticated }
	}
	r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error {
		called = true
		return nil
	}, deny)

	if w := do(r, "GET", "/x"); w.Code != 401 || called {
		t.Errorf("status %d, handler called %v", w.Code, called)
	}
}

// TestErrors checks the status, body and log line for each kind of error.
func TestErrors(t *testing.T) {
	for _, tt := range []struct {
		err    error
		status int
		class  string
		title  string
		level  string
	}{
		{problem.New(problem.Invalid, "bad email"), 422, "invalid", "Unprocessable Entity", "INFO"},
		{fmt.Errorf("load: %w", problem.New(problem.NotFound, "no user")), 404, "not found", "Not Found", "INFO"},
		{problem.Unauthenticated, 401, "unauthenticated", "Unauthorized", "INFO"},
		{problem.Forbidden, 403, "forbidden", "Forbidden", "INFO"},
		{problem.Conflict, 409, "conflict", "Conflict", "INFO"},
		{problem.Unavailable, 503, "unavailable", "Service Unavailable", "ERROR"},
		{fmt.Errorf("db: %w", context.DeadlineExceeded), 504, "timeout", "Gateway Timeout", "ERROR"},
		{context.Canceled, 499, "canceled", "Client Closed Request", "INFO"},
		{fmt.Errorf("%w: %w", problem.Unavailable, context.Canceled), 499, "canceled", "Client Closed Request", "INFO"},
		{errors.New("secret detail"), 500, "internal", "Internal Server Error", "ERROR"},
	} {
		t.Run(tt.class, func(t *testing.T) {
			r, buf := newRouter(t)
			r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error { return tt.err })
			w := do(r, "GET", "/x?q=1", RequestIDHeader, "abc")

			// Check the response.
			want := fmt.Sprintf(`{"type":"about:blank","title":%q,"status":%d,"class":%q,"request_id":"abc"}`+"\n", tt.title, tt.status, tt.class)
			if w.Code != tt.status || w.Body.String() != want || w.Header().Get("Content-Type") != "application/problem+json" {
				t.Errorf("got %d %s %s\nwant %d %s", w.Code, w.Header().Get("Content-Type"), w.Body, tt.status, want)
			}

			// Check the log line.
			ls := lines(t, buf)
			if len(ls) != 1 {
				t.Fatalf("log lines = %v", ls)
			}

			l := ls[0]
			if l["msg"] != "request failed" || l["level"] != tt.level || l["method"] != "GET" || l["path"] != "/x" ||
				l["status"] != float64(tt.status) || l["error"] != tt.err.Error() || l["request_id"] != "abc" || l["stack"] != nil {
				t.Errorf("log line = %v", l)
			}
		})
	}
}

// TestSuccessNoLog checks that a successful request writes no log line.
func TestSuccessNoLog(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /x", ok)
	if w := do(r, "GET", "/x"); w.Code != 200 || buf.Len() != 0 {
		t.Errorf("status %d, log %s", w.Code, buf)
	}
}

// TestNoRoute checks 404 and 405 go through global middleware and answer the
// error body, with the Allow header ServeMux sets.
func TestNoRoute(t *testing.T) {
	r, buf := newRouter(t)
	var seen []error
	r.Use(func(next Handler) Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			err := next(w, req)
			seen = append(seen, err)

			return err
		}
	})
	r.Handle("GET /users", ok)
	r.Handle("POST /users", ok)

	// No route.
	w := do(r, "GET", "/nope", RequestIDHeader, "n1")
	want := `{"type":"about:blank","title":"Not Found","status":404,"class":"not found","request_id":"n1"}` + "\n"
	if w.Code != 404 || w.Body.String() != want || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Errorf("404: %d %s", w.Code, w.Body)
	}

	// Wrong method.
	w = do(r, "DELETE", "/users", RequestIDHeader, "n2")
	want = `{"type":"about:blank","title":"Method Not Allowed","status":405,"class":"method not allowed","request_id":"n2"}` + "\n"
	if w.Code != 405 || w.Body.String() != want || w.Header().Get("Allow") != "GET, HEAD, POST" {
		t.Errorf("405: %d %s Allow=%q", w.Code, w.Body, w.Header().Get("Allow"))
	}

	// The middleware saw both errors, and both were logged at info.
	if len(seen) != 2 || !errors.Is(seen[0], problem.NotFound) || !errors.Is(seen[1], errMethodNotAllowed) {
		t.Errorf("middleware saw %v", seen)
	}

	ls := lines(t, buf)
	if len(ls) != 2 || ls[0]["status"] != 404.0 || ls[1]["status"] != 405.0 || ls[1]["level"] != "INFO" || ls[1]["request_id"] != "n2" {
		t.Errorf("log lines = %v", ls)
	}
}

// TestNoRouteCustomPage checks that global middleware can answer a 404 itself.
func TestNoRouteCustomPage(t *testing.T) {
	r, buf := newRouter(t)
	r.Use(func(next Handler) Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			if err := next(w, req); !errors.Is(err, problem.NotFound) {
				return err
			}

			w.WriteHeader(404)
			_, err := io.WriteString(w, "custom")

			return err
		}
	})

	if w := do(r, "GET", "/nope"); w.Code != 404 || w.Body.String() != "custom" || buf.Len() != 0 {
		t.Errorf("got %d %q, log %s", w.Code, w.Body, buf)
	}
}

// TestRedirect checks that the mux's redirects to a clean path answer with
// a Location alone, over a real connection: no HTML reaches an API client.
func TestRedirect(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /dir/", ok)
	r.Handle("/me", ok)
	r.Handle("GET /own", func(w http.ResponseWriter, req *http.Request) error {
		http.Redirect(w, req, "/me", http.StatusTemporaryRedirect)

		return nil
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	for _, c := range []struct{ method, path, location string }{
		{"GET", "/dir", "/dir/"},
		{"GET", "/dir?q=1", "/dir/?q=1"},
		{"HEAD", "/dir", "/dir/"},
		{"GET", "//me", "/me"},
		{"POST", "//me", "/me"},
		{"GET", "/a/../me", "/me"},
		{"GET", "//unknown", "/unknown"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), c.method, srv.URL+c.path, nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}

		if res.StatusCode != http.StatusTemporaryRedirect || res.Header.Get("Location") != c.location {
			t.Errorf("%s %s = %d to %q, want 307 to %q", c.method, c.path, res.StatusCode, res.Header.Get("Location"), c.location)
		}

		if ct, set := res.Header["Content-Type"]; set || len(body) != 0 {
			t.Errorf("%s %s answers %q as %q, want no body", c.method, c.path, body, ct)
		}
	}

	if buf.Len() != 0 {
		t.Errorf("log = %s", buf)
	}

	// A handler's own redirect is the app's answer and stays as it is.
	if w := do(r, "GET", "/own"); w.Code != http.StatusTemporaryRedirect || w.Header().Get("Content-Type") == "" || w.Body.Len() == 0 {
		t.Errorf("own redirect = %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
}

// TestPanic checks that a panic answers 500 and logs its stack.
func TestPanic(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error { panic("boom") })
	w := do(r, "GET", "/x")

	if w.Code != 500 || !strings.Contains(w.Body.String(), `"class":"internal"`) || strings.Contains(w.Body.String(), "boom") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}

	ls := lines(t, buf)
	if len(ls) != 1 || ls[0]["error"] != "panic: boom" || ls[0]["level"] != "ERROR" || !strings.Contains(fmt.Sprint(ls[0]["stack"]), "web_test.go") {
		t.Errorf("log lines = %v", ls)
	}
}

// TestAbortHandler checks that http.ErrAbortHandler is panicked again.
func TestAbortHandler(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error { panic(http.ErrAbortHandler) })
	defer func() {
		if p := recover(); p != http.ErrAbortHandler || buf.Len() != 0 {
			t.Errorf("panic = %v, log %s", p, buf)
		}
	}()

	do(r, "GET", "/x")
}

// TestResponseStarted checks that an error after the handler wrote adds
// nothing to the response and marks the log line.
func TestResponseStarted(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(202)
		io.WriteString(w, "partial")

		return problem.Conflict
	})
	w := do(r, "GET", "/x")

	if w.Code != 202 || w.Body.String() != "partial" {
		t.Errorf("got %d %q", w.Code, w.Body)
	}

	ls := lines(t, buf)
	if len(ls) != 1 || ls[0]["response_started"] != true || ls[0]["status"] != 409.0 {
		t.Errorf("log lines = %v", ls)
	}
}

// TestRequestID checks which request ids are kept, and that the id reaches
// the header, the context and every log line written with the context.
func TestRequestID(t *testing.T) {
	long := strings.Repeat("a", 64)
	for _, tt := range []struct {
		in   string
		kept bool
	}{
		{"abc-DEF_1.2", true},
		{long, true},
		{"", false},
		{long + "a", false},
		{"a b", false},
		{"a/b", false},
		{"é", false},
	} {
		t.Run(tt.in, func(t *testing.T) {
			r, buf := newRouter(t)
			var inCtx string
			r.Handle("GET /x", func(_ http.ResponseWriter, req *http.Request) error {
				inCtx = RequestID(req.Context())
				r.logger.Info(req.Context(), "inside")

				return nil
			})
			w := do(r, "GET", "/x", RequestIDHeader, tt.in)

			// The same id is in the header, the context and the log line.
			id := w.Header().Get(RequestIDHeader)
			if tt.kept && id != tt.in || !tt.kept && (len(id) != 26 || !validID(id)) {
				t.Errorf("id = %q", id)
			}

			if ls := lines(t, buf); inCtx != id || len(ls) != 1 || ls[0]["request_id"] != id {
				t.Errorf("context %q, log %v, header %q", inCtx, ls, id)
			}
		})
	}

	if id := RequestID(t.Context()); id != "" {
		t.Errorf("RequestID without a request = %q", id)
	}
}

// TestJSON checks the header, status and body JSON writes, and that it writes
// nothing for a value it cannot encode.
func TestJSON(t *testing.T) {
	w := httptest.NewRecorder()
	if err := JSON(w, map[string]int{"a": 1}); err != nil {
		t.Fatal(err)
	}

	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != `{"a":1}`+"\n" {
		t.Errorf("got %d %s %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}

	// A bad value is an error, and the router answers it.
	r, _ := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { return JSON(w, func() {}) })
	if w := do(r, "GET", "/x"); w.Code != 500 || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Errorf("got %d %s %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
}

// TestJSONStatus checks the header, status and body JSONStatus writes, and
// that it writes nothing for a value it cannot encode.
func TestJSONStatus(t *testing.T) {
	// A value goes out with the status asked for.
	w := httptest.NewRecorder()
	if err := JSONStatus(w, http.StatusCreated, map[string]int{"id": 7}); err != nil {
		t.Fatal(err)
	}

	if w.Code != 201 || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != `{"id":7}`+"\n" {
		t.Errorf("got %d %s %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}

	// A bad value is an error, and the router answers it.
	r, _ := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		return JSONStatus(w, http.StatusCreated, func() {})
	})
	if w := do(r, "GET", "/x"); w.Code != 500 || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Errorf("got %d %s %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
}

// unwrapOnly is a middleware writer that has Unwrap but no Flush.
type unwrapOnly struct{ http.ResponseWriter }

// Unwrap returns the writer under it.
func (u unwrapOnly) Unwrap() http.ResponseWriter { return u.ResponseWriter }

// TestFlushThroughUnwrap checks that a flush reaches a writer under one that
// only unwraps.
func TestFlushThroughUnwrap(t *testing.T) {
	r, _ := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		w.(http.Flusher).Flush()
		return nil
	})

	rec := httptest.NewRecorder()
	r.ServeHTTP(unwrapOnly{rec}, httptest.NewRequest("GET", "/x", nil))
	if !rec.Flushed {
		t.Error("not flushed")
	}
}

// TestFlush checks that a handler can stream: w is an http.Flusher, each
// flush reaches the client, and a flush starts the response.
func TestFlush(t *testing.T) {
	r, buf := newRouter(t)
	next := make(chan struct{})
	r.Handle("GET /stream", func(w http.ResponseWriter, _ *http.Request) error {
		f, ok := w.(http.Flusher)
		if !ok {
			return errors.New("not a flusher")
		}

		io.WriteString(w, "one\n")
		f.Flush()
		<-next
		io.WriteString(w, "two\n")

		return nil
	})
	r.Handle("GET /flushed", func(w http.ResponseWriter, _ *http.Request) error {
		w.(http.Flusher).Flush()
		return problem.Conflict
	})
	srv := httptest.NewServer(r)
	defer srv.Close()

	// Read the first chunk before the handler writes the second.
	resp, err := http.Get(srv.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body := bufio.NewReader(resp.Body)
	if line, err := body.ReadString('\n'); err != nil || line != "one\n" {
		t.Fatalf("first chunk = %q, %v", line, err)
	}

	close(next)
	if rest, err := io.ReadAll(body); err != nil || string(rest) != "two\n" {
		t.Errorf("second chunk = %q, %v", rest, err)
	}

	// An error after a flush adds no body and marks the log line.
	resp, err = http.Get(srv.URL + "/flushed")
	if err != nil {
		t.Fatal(err)
	}

	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(b) != 0 {
		t.Errorf("after flush: %d %q", resp.StatusCode, b)
	}

	if ls := lines(t, buf); len(ls) != 1 || ls[0]["response_started"] != true || ls[0]["status"] != 409.0 {
		t.Errorf("log lines = %v", ls)
	}
}

// maxAllocs is the most one matched request allocates in the router: 10, and
// 11 with -race on Linux, where crypto/rand moves the nonce's bytes to the
// heap.
const maxAllocs = 11

// TestAllocs checks what one matched request with a path value allocates.
func TestAllocs(t *testing.T) {
	r, _ := newRouter(t)
	r.Use(func(next Handler) Handler { return next })
	r.Group("/api", func(next Handler) Handler { return next }).Handle("GET /users/{id}", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(204)
		return nil
	})
	req := httptest.NewRequest("GET", "/api/users/7", nil)
	req.Header.Set(RequestIDHeader, "abc")
	w := httptest.NewRecorder()

	// The router itself: response, context value, log pair, request copy,
	// the mux's path values, and the policy with the request's nonce.
	n := testing.AllocsPerRun(100, func() { r.ServeHTTP(w, req) })
	t.Logf("allocs per request: %v", n)
	if n > maxAllocs {
		t.Errorf("allocs per request = %v, want at most %d", n, maxAllocs)
	}
}

// BenchmarkRouter measures one matched request with a path value, with the
// default headers and with a policy that has no nonce.
func BenchmarkRouter(b *testing.B) {
	noNonce := DefaultHeaders()
	noNonce.ContentSecurityPolicy = "default-src 'self'"

	for _, bc := range []struct {
		name    string
		headers Headers
	}{{"default", DefaultHeaders()}, {"no-nonce", noNonce}} {
		b.Run(bc.name, func(b *testing.B) {
			logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
			r, err := New(DefaultConfig(), logger)
			if err != nil {
				b.Fatal(err)
			}

			r.SetHeaders(bc.headers)
			r.Handle("GET /users/{id}", func(w http.ResponseWriter, _ *http.Request) error {
				w.WriteHeader(204)
				return nil
			})
			req := httptest.NewRequest("GET", "/users/7", nil)
			w := httptest.NewRecorder()
			b.ReportAllocs()

			for b.Loop() {
				r.ServeHTTP(w, req)
			}
		})
	}
}

// pipeListener is a listener whose connections are in-memory pipes.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

// newPipeListener returns an open pipe listener.
func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// Accept returns the next connection Dial made.
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops Accept.
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr returns a placeholder address.
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// get sends a GET over a new pipe connection and returns the response status
// and body.
func (l *pipeListener) get(path string) (int, string, error) {
	client, server := net.Pipe()
	defer client.Close()

	l.conns <- server
	if _, err := io.WriteString(client, "GET "+path+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		return 0, "", err
	}

	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)

	return resp.StatusCode, string(b), err
}

// TestServe checks that Serve answers, lets a running request finish at
// shutdown and returns nil.
func TestServe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		ctx, cancel := context.WithCancel(t.Context())
		started := make(chan struct{})
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			time.Sleep(3 * time.Second)
			io.WriteString(w, "done")
		})

		// Start the server.
		errc := make(chan error, 1)
		go func() { errc <- Serve(ctx, ln, h, Config{ReadHeaderTimeout: time.Second, Shutdown: 10 * time.Second}) }()

		// Start a slow request, then shut down while it runs.
		type result struct {
			status int
			body   string
			err    error
		}
		res := make(chan result, 1)
		go func() {
			status, body, err := ln.get("/")
			res <- result{status, body, err}
		}()
		<-started
		cancel()

		// The request finishes and Serve returns nil.
		if r := <-res; r.err != nil || r.status != 200 || r.body != "done" {
			t.Errorf("response = %+v", r)
		}

		if err := <-errc; err != nil {
			t.Errorf("Serve = %v", err)
		}
	})
}

// TestServeShutdownLimit checks that Serve returns the error when running
// requests outlast cfg.Shutdown.
func TestServeShutdownLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		ctx, cancel := context.WithCancel(t.Context())
		started, release := make(chan struct{}), make(chan struct{})
		h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(started)
			<-release
		})

		// Start the server and a request that does not end.
		errc := make(chan error, 1)
		go func() { errc <- Serve(ctx, ln, h, Config{ReadHeaderTimeout: time.Second, Shutdown: 2 * time.Second}) }()
		go ln.get("/")
		<-started

		// Shut down: Serve gives up after 2s.
		begin := time.Now()
		cancel()
		if err := <-errc; !errors.Is(err, context.DeadlineExceeded) || err.Error() != "web: shutdown: context deadline exceeded" || time.Since(begin) != 2*time.Second {
			t.Errorf("Serve = %v after %v", err, time.Since(begin))
		}

		close(release)
	})
}

// failListener is a listener whose Accept fails.
type failListener struct{}

// Accept returns an error that stops the server.
func (failListener) Accept() (net.Conn, error) { return nil, errors.New("accept broke") }

// Close does nothing.
func (failListener) Close() error { return nil }

// Addr returns a placeholder address.
func (failListener) Addr() net.Addr { return &net.TCPAddr{} }

// TestServeFails checks that Serve returns the error of a failed server.
func TestServeFails(t *testing.T) {
	err := Serve(t.Context(), failListener{}, http.NotFoundHandler(), DefaultConfig())
	if err == nil || err.Error() != "accept broke" {
		t.Errorf("Serve = %v", err)
	}
}

// TestDefaultConfig checks the defaults, and that each call returns its own
// lists.
func TestDefaultConfig(t *testing.T) {
	want := Config{":4000", 5 * time.Second, 64 << 10, 10 * time.Second, nil, []string{"GET", "POST", "PUT", "PATCH", "DELETE"}, []string{"Content-Type", "Authorization"}, false, 2 * time.Hour, []string{"X-Request-Id", "Retry-After"}, nil}
	if got := DefaultConfig(); !reflect.DeepEqual(got, want) {
		t.Errorf("DefaultConfig() = %+v", got)
	}

	DefaultConfig().CORSMethods[0] = "X"
	if got := DefaultConfig().CORSMethods[0]; got != "GET" {
		t.Errorf("a changed default leaks into the next: %q", got)
	}
}
