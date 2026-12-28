package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/secrettest"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// problemBody is the RFC 9457 error body the router writes.
type problemBody struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Class     string `json:"class"`
	RequestID string `json:"request_id"`
}

// newRouter returns a router whose logger writes JSON lines to the returned
// buffer, and that logger.
func newRouter(t *testing.T) (*web.Router, *log.Logger, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	r, logger := testkit.LoggedRouter(t, &out)

	return r, logger, &out
}

// do sends one request through h and returns the recorded response.
func do(h http.Handler, method, target string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	maps.Copy(req.Header, header)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec
}

// logLines decodes every JSON line in out.
func logLines(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(out.Bytes()))
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}

		lines = append(lines, line)
	}

	return lines
}

// failedLine returns the one "request failed" line in out.
func failedLine(t *testing.T, out *bytes.Buffer) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range logLines(t, out) {
		if line["msg"] == "request failed" {
			found = append(found, line)
		}
	}

	if len(found) != 1 {
		t.Fatalf("got %d request failed lines, want 1; log:\n%s", len(found), out)
	}

	return found[0]
}

// checkProblem checks that rec is an RFC 9457 error with status and class,
// whose request id matches the response header and whose body never holds
// secret.
func checkProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, title, class, secret string) problemBody {
	t.Helper()

	// The status and the content type.
	if rec.Code != status {
		t.Errorf("status = %d, want %d", rec.Code, status)
	}

	mt, _, err := mime.ParseMediaType(rec.Header().Get("Content-Type"))
	if err != nil || mt != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", rec.Header().Get("Content-Type"))
	}

	// The body has exactly the five members.
	raw := rec.Body.Bytes()
	var members map[string]any
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatalf("body %q: %v", raw, err)
	}

	keys := slices.Sorted(maps.Keys(members))
	if want := []string{"class", "request_id", "status", "title", "type"}; !slices.Equal(keys, want) {
		t.Errorf("body members = %v, want %v", keys, want)
	}

	// Each member has its value.
	var body problemBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}

	want := problemBody{"about:blank", title, status, class, rec.Header().Get(web.RequestIDHeader)}
	if body != want {
		t.Errorf("body = %+v, want %+v", body, want)
	}

	if body.RequestID == "" {
		t.Error("request_id is empty")
	}

	// The error's text never reaches the client.
	if secret != "" && strings.Contains(string(raw), secret) {
		t.Errorf("body %s leaks %q", raw, secret)
	}

	return body
}

// TestErrorStatus checks each row of the error to status table, the body and
// the log line.
func TestErrorStatus(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		status int
		title  string
		class  string
		level  string
	}{
		{"invalid", problem.New(problem.Invalid, "secret: name too long"), 422, "Unprocessable Entity", "invalid", "INFO"},
		{"unauthenticated", problem.New(problem.Unauthenticated, "secret: no token"), 401, "Unauthorized", "unauthenticated", "INFO"},
		{"forbidden", problem.New(problem.Forbidden, "secret: not admin"), 403, "Forbidden", "forbidden", "INFO"},
		{"not found", problem.New(problem.NotFound, "secret: no order 7"), 404, "Not Found", "not found", "INFO"},
		{"conflict", problem.New(problem.Conflict, "secret: order closed"), 409, "Conflict", "conflict", "INFO"},
		{"unsupported media type", problem.New(problem.UnsupportedMediaType, "secret: text/plain"), 415, "Unsupported Media Type", "unsupported media type", "INFO"},
		{"unavailable", problem.New(problem.Unavailable, "secret: db down"), 503, "Service Unavailable", "unavailable", "ERROR"},
		{"bare class", problem.NotFound, 404, "Not Found", "not found", "INFO"},
		{"wrapped class", fmt.Errorf("secret: load order: %w", problem.New(problem.Conflict, "closed")), 409, "Conflict", "conflict", "INFO"},
		{"deadline", fmt.Errorf("secret: query: %w", context.DeadlineExceeded), 504, "Gateway Timeout", "timeout", "ERROR"},
		{"canceled", fmt.Errorf("secret: query: %w", context.Canceled), 499, "Client Closed Request", "canceled", "INFO"},
		{"plain error", errors.New("secret: boom"), 500, "Internal Server Error", "internal", "ERROR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Route a handler that fails with tt.err.
			r, _, out := newRouter(t)
			r.Handle("GET /orders/{id}", func(w http.ResponseWriter, _ *http.Request) error { return tt.err })

			// The response is the error body.
			rec := do(r, "GET", "/orders/7", nil)
			body := checkProblem(t, rec, tt.status, tt.title, tt.class, "secret")

			// One log line at the level, with its pairs.
			line := failedLine(t, out)
			if line["level"] != tt.level {
				t.Errorf("level = %v, want %s", line["level"], tt.level)
			}

			want := map[string]any{
				"method":     "GET",
				"path":       "/orders/7",
				"status":     float64(tt.status),
				"error":      tt.err.Error(),
				"request_id": body.RequestID,
			}
			for k, v := range want {
				if line[k] != v {
					t.Errorf("log %s = %v, want %v", k, line[k], v)
				}
			}

			if _, ok := line["stack"]; ok {
				t.Error("log has a stack without a panic")
			}

			if _, ok := line["response_started"]; ok {
				t.Error("log has response_started before any write")
			}
		})
	}
}

// TestErrorChain checks that the class is the first found in the chain, and
// that context errors win over a class.
func TestErrorChain(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		status int
		class  string
	}{
		{"first class of two", errors.Join(problem.New(problem.NotFound, "a"), problem.New(problem.Conflict, "b")), 404, "not found"},
		{"other order", errors.Join(problem.New(problem.Conflict, "b"), problem.New(problem.NotFound, "a")), 409, "conflict"},
		{"plain error first", errors.Join(errors.New("plain"), problem.New(problem.Forbidden, "c")), 403, "forbidden"},
		{"nested join", errors.Join(fmt.Errorf("outer: %w", errors.Join(errors.New("x"), problem.Invalid)), problem.Unavailable), 422, "invalid"},
		{"deadline before class", errors.Join(problem.New(problem.Invalid, "a"), context.DeadlineExceeded), 504, "timeout"},
		{"canceled before class", errors.Join(problem.New(problem.Unavailable, "a"), context.Canceled), 499, "canceled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _, _ := newRouter(t)
			r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { return tt.err })

			rec := do(r, "GET", "/x", nil)
			checkProblem(t, rec, tt.status, statusTitle(tt.status), tt.class, "")
		})
	}
}

// statusTitle returns the title the body carries for status.
func statusTitle(status int) string {
	if status == 499 {
		return "Client Closed Request"
	}

	return http.StatusText(status)
}

// TestNotFound checks the 404 for a path no route matches.
func TestNotFound(t *testing.T) {
	r, _, out := newRouter(t)
	r.Handle("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) error { return nil })

	// The response is the error body.
	rec := do(r, "GET", "/nowhere", nil)
	body := checkProblem(t, rec, 404, "Not Found", "not found", "")

	// It is logged at info with the request id.
	line := failedLine(t, out)
	if line["level"] != "INFO" || line["status"] != float64(404) || line["path"] != "/nowhere" || line["request_id"] != body.RequestID {
		t.Errorf("log line = %v", line)
	}
}

// TestMethodNotAllowed checks the 405 and its Allow header for a known path.
func TestMethodNotAllowed(t *testing.T) {
	// The Allow header ServeMux sets for the same routes.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("DELETE /items/{id}", func(http.ResponseWriter, *http.Request) {})
	allow := do(mux, "POST", "/items/7", nil).Header().Get("Allow")
	if allow == "" {
		t.Fatal("ServeMux set no Allow header")
	}

	// The router answers 405 with the same Allow header.
	r, _, out := newRouter(t)
	r.Handle("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) error { return nil })
	r.Handle("DELETE /items/{id}", func(w http.ResponseWriter, _ *http.Request) error { return nil })
	rec := do(r, "POST", "/items/7", nil)
	body := checkProblem(t, rec, 405, "Method Not Allowed", "method not allowed", "")
	if got := rec.Header().Get("Allow"); got != allow {
		t.Errorf("Allow = %q, want %q", got, allow)
	}

	// It is logged at info.
	line := failedLine(t, out)
	if line["level"] != "INFO" || line["status"] != float64(405) || line["method"] != "POST" || line["request_id"] != body.RequestID {
		t.Errorf("log line = %v", line)
	}
}

// generated matches an id from crypto/rand rand.Text.
var generated = regexp.MustCompile(`^[A-Z2-7]{26}$`)

// TestRequestID checks which request id the router keeps and where it shows.
func TestRequestID(t *testing.T) {
	long := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name string
		in   []string
		keep bool
	}{
		{"accepted", []string{"req-1.A_z"}, true},
		{"one char", []string{"x"}, true},
		{"64 chars", []string{long}, true},
		{"65 chars", []string{long + "a"}, false},
		{"space", []string{"bad id"}, false},
		{"slash", []string{"a/b"}, false},
		{"colon", []string{"a:b"}, false},
		{"non ascii", []string{"é"}, false},
		{"empty", []string{""}, false},
		{"missing", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Route a handler that reports its id and logs with its context.
			r, logger, out := newRouter(t)
			var seen string
			r.Handle("GET /x", func(w http.ResponseWriter, req *http.Request) error {
				seen = web.RequestID(req.Context())
				logger.Info(req.Context(), "inside")
				return nil
			})

			// Send the request with the header, if any.
			header := http.Header{}
			if tt.in != nil {
				header[web.RequestIDHeader] = tt.in
			}

			rec := do(r, "GET", "/x", header)
			got := rec.Header().Get(web.RequestIDHeader)

			// The id is the one sent, or a generated one.
			switch {
			case tt.keep && got != tt.in[0]:
				t.Errorf("id = %q, want %q", got, tt.in[0])
			case !tt.keep && !generated.MatchString(got):
				t.Errorf("id = %q, want a rand.Text id", got)
			}

			// The context and the handler's log line carry the same id.
			if seen != got {
				t.Errorf("RequestID(ctx) = %q, header %q", seen, got)
			}

			lines := logLines(t, out)
			if len(lines) != 1 || lines[0]["msg"] != "inside" || lines[0]["request_id"] != got {
				t.Errorf("log lines = %v, want one inside line with request_id %q", lines, got)
			}
		})
	}
}

// TestRequestIDUnique checks that each request without an id gets a new one.
func TestRequestIDUnique(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { return nil })

	seen := map[string]bool{}
	for range 20 {
		id := do(r, "GET", "/x", nil).Header().Get(web.RequestIDHeader)
		if seen[id] {
			t.Fatalf("id %q given twice", id)
		}

		seen[id] = true
	}
}

// TestRequestIDNoContext checks that a context without an id gives "".
func TestRequestIDNoContext(t *testing.T) {
	if got := web.RequestID(t.Context()); got != "" {
		t.Errorf("RequestID = %q, want empty", got)
	}
}

// TestPanic checks that a panic is answered 500 and logged with a stack.
func TestPanic(t *testing.T) {
	r, _, out := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { panic("secret: kaboom") })

	// The response is the internal error body.
	rec := do(r, "GET", "/x", nil)
	body := checkProblem(t, rec, 500, "Internal Server Error", "internal", "secret")

	// The line is at error, with a stack.
	line := failedLine(t, out)
	if line["level"] != "ERROR" || line["status"] != float64(500) || line["request_id"] != body.RequestID {
		t.Errorf("log line = %v", line)
	}

	if s, ok := line["stack"].(string); !ok || s == "" {
		t.Errorf("stack = %v, want a non-empty string", line["stack"])
	}

	if s, _ := line["error"].(string); !strings.Contains(s, "kaboom") {
		t.Errorf("error = %q, want the panic value", s)
	}
}

// TestSecretInFailure checks that a request that fails with a config.Secret,
// by a panic or an error, shows its text neither in the log nor in the answer.
func TestSecretInFailure(t *testing.T) {
	for name, v := range secrettest.Values() {
		for how, h := range map[string]web.Handler{
			"panic":       func(http.ResponseWriter, *http.Request) error { panic(v) },
			"error panic": func(http.ResponseWriter, *http.Request) error { panic(fmt.Errorf("start: %+v", v)) },
			"error":       func(http.ResponseWriter, *http.Request) error { return fmt.Errorf("start: %+v", v) },
		} {
			r, _, out := newRouter(t)
			r.Handle("GET /x", h)
			rec := do(r, "GET", "/x", nil)
			if got := out.String() + rec.Body.String(); rec.Code != 500 || secrettest.Shows(got) {
				t.Errorf("%s, %s: status %d, %s", how, name, rec.Code, got)
			}
		}
	}
}

// TestPanicInMiddleware checks that a panic in a middleware is recovered too.
func TestPanicInMiddleware(t *testing.T) {
	r, _, out := newRouter(t)
	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error { panic("in middleware") }
	})
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { return nil })

	rec := do(r, "GET", "/x", nil)
	checkProblem(t, rec, 500, "Internal Server Error", "internal", "")
	if _, ok := failedLine(t, out)["stack"].(string); !ok {
		t.Error("log line has no stack")
	}
}

// TestAbortHandler checks that http.ErrAbortHandler is panicked again, not
// answered.
func TestAbortHandler(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { panic(http.ErrAbortHandler) })

	// ServeHTTP panics with the same value.
	rec := httptest.NewRecorder()
	got := func() (v any) {
		defer func() { v = recover() }()
		r.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
		return nil
	}()
	if got != http.ErrAbortHandler {
		t.Fatalf("recovered %v, want http.ErrAbortHandler", got)
	}

	// Nothing was written.
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want none", rec.Body)
	}
}

// TestResponseStarted checks that an error after the handler wrote adds
// nothing to the response and logs response_started.
func TestResponseStarted(t *testing.T) {
	r, _, out := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, "partial")
		return errors.New("late failure")
	})

	// The response is what the handler wrote, nothing more.
	rec := do(r, "GET", "/x", nil)
	if rec.Code != http.StatusAccepted || rec.Body.String() != "partial" {
		t.Errorf("response = %d %q, want 202 partial", rec.Code, rec.Body)
	}

	if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}

	// The line says the response had started.
	line := failedLine(t, out)
	if line["response_started"] != true || line["error"] != "late failure" {
		t.Errorf("log line = %v", line)
	}
}

// TestSuccessNoLog checks that a request without an error writes no line.
func TestSuccessNoLog(t *testing.T) {
	r, _, out := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		io.WriteString(w, "ok")
		return nil
	})
	r.Handle("POST /empty", func(w http.ResponseWriter, _ *http.Request) error { return nil })

	if rec := do(r, "GET", "/x", nil); rec.Code != 200 || rec.Body.String() != "ok" {
		t.Errorf("GET = %d %q, want 200 ok", rec.Code, rec.Body)
	}

	if rec := do(r, "POST", "/empty", nil); rec.Code != 200 || rec.Body.Len() != 0 {
		t.Errorf("POST = %d %q, want 200 and no body", rec.Code, rec.Body)
	}

	if out.Len() != 0 {
		t.Errorf("log = %s, want nothing", out)
	}
}

// trace is a middleware that records name on the way in and out.
func trace(calls *[]string, name string) web.Middleware {
	return func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			*calls = append(*calls, name+">")
			err := next(w, r)
			*calls = append(*calls, "<"+name)
			return err
		}
	}
}

// TestMiddlewareOrder checks the order: global in Use order, groups outer
// first, route, handler, then back out in reverse.
func TestMiddlewareOrder(t *testing.T) {
	r, _, _ := newRouter(t)
	var calls []string

	// Build routes and middleware, with a Use after Handle.
	r.Use(trace(&calls, "g1"))
	api := r.Group("/api", trace(&calls, "api"))
	v1 := api.Group("/v1", trace(&calls, "v1"), trace(&calls, "v1b"))
	v1.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		calls = append(calls, "handler")
		return nil
	}, trace(&calls, "route1"), trace(&calls, "route2"))
	r.Use(trace(&calls, "g2"), trace(&calls, "g3"))

	// One request runs every layer once, in order.
	if rec := do(r, "GET", "/api/v1/x", nil); rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	want := []string{
		"g1>", "g2>", "g3>", "api>", "v1>", "v1b>", "route1>", "route2>", "handler",
		"<route2", "<route1", "<v1b", "<v1", "<api", "<g3", "<g2", "<g1",
	}
	if !slices.Equal(calls, want) {
		t.Errorf("calls = %v\nwant    %v", calls, want)
	}
}

// TestMiddlewareScope checks that group and route middleware stay with their
// routes while global middleware runs for all.
func TestMiddlewareScope(t *testing.T) {
	r, _, _ := newRouter(t)
	var calls []string
	ok := func(w http.ResponseWriter, _ *http.Request) error { return nil }

	// A root route, a group route and a route with its own middleware.
	r.Handle("GET /plain", ok)
	r.Group("/admin", trace(&calls, "admin")).Handle("GET /x", ok)
	r.Handle("GET /own", ok, trace(&calls, "own"))
	r.Use(trace(&calls, "g"))

	for _, tt := range []struct {
		path string
		want []string
	}{
		{"/plain", []string{"g>", "<g"}},
		{"/admin/x", []string{"g>", "admin>", "<admin", "<g"}},
		{"/own", []string{"g>", "own>", "<own", "<g"}},
	} {
		calls = nil
		if rec := do(r, "GET", tt.path, nil); rec.Code != 200 {
			t.Errorf("%s: status %d", tt.path, rec.Code)
		}

		if !slices.Equal(calls, tt.want) {
			t.Errorf("%s: calls = %v, want %v", tt.path, calls, tt.want)
		}
	}
}

// TestMiddlewareStops checks that a middleware returning an error without
// calling next stops the chain, and outer middleware sees that error.
func TestMiddlewareStops(t *testing.T) {
	r, _, out := newRouter(t)
	var calls []string
	var seen error

	// The global middleware records the error it sees.
	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			seen = next(w, req)
			return seen
		}
	})

	// The group middleware refuses the caller.
	deny := func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			calls = append(calls, "deny")
			return problem.New(problem.Unauthenticated, "no session")
		}
	}
	r.Group("/private", deny).Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		calls = append(calls, "handler")
		return nil
	}, trace(&calls, "route"))

	// The answer is 401 and nothing inside the group middleware ran.
	rec := do(r, "GET", "/private/x", nil)
	checkProblem(t, rec, 401, "Unauthorized", "unauthenticated", "no session")
	if !slices.Equal(calls, []string{"deny"}) {
		t.Errorf("calls = %v, want [deny]", calls)
	}

	if !errors.Is(seen, problem.Unauthenticated) {
		t.Errorf("global middleware saw %v", seen)
	}

	if line := failedLine(t, out); line["error"] != "no session" {
		t.Errorf("log error = %v", line["error"])
	}
}

// TestMiddlewareSeesHandlerError checks that middleware sees the handler's
// error and can change it.
func TestMiddlewareSeesHandlerError(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			if err := next(w, req); errors.Is(err, problem.NotFound) {
				return problem.New(problem.Conflict, "mapped")
			}

			return nil
		}
	})
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { return problem.NotFound })

	checkProblem(t, do(r, "GET", "/x", nil), 409, "Conflict", "conflict", "")
}

// TestBuiltinsOutermost checks that global middleware already sees the
// request id, so the built-ins wrap it.
func TestBuiltinsOutermost(t *testing.T) {
	r, _, _ := newRouter(t)
	var seen string
	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			seen = web.RequestID(req.Context())
			return next(w, req)
		}
	})
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error { return nil })

	rec := do(r, "GET", "/x", http.Header{web.RequestIDHeader: {"outer-1"}})
	if seen != "outer-1" || rec.Header().Get(web.RequestIDHeader) != "outer-1" {
		t.Errorf("middleware saw %q, header %q, want outer-1", seen, rec.Header().Get(web.RequestIDHeader))
	}
}

// TestGlobalOnUnmatched checks that global middleware runs for 404 and 405.
func TestGlobalOnUnmatched(t *testing.T) {
	r, _, _ := newRouter(t)
	var calls []string
	r.Handle("GET /items", func(w http.ResponseWriter, _ *http.Request) error { return nil })
	r.Use(trace(&calls, "g"))

	for _, tt := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/missing", 404},
		{"POST", "/items", 405},
	} {
		calls = nil
		if rec := do(r, tt.method, tt.path, nil); rec.Code != tt.status {
			t.Errorf("%s %s: status %d, want %d", tt.method, tt.path, rec.Code, tt.status)
		}

		if !slices.Equal(calls, []string{"g>", "<g"}) {
			t.Errorf("%s %s: calls = %v, want [g> <g]", tt.method, tt.path, calls)
		}
	}
}

// panics runs f and returns the text of its panic, failing when it does not
// panic.
func panics(t *testing.T, f func()) string {
	t.Helper()
	var v any
	func() {
		defer func() { v = recover() }()
		f()
	}()
	if v == nil {
		t.Fatal("no panic")
	}

	return fmt.Sprint(v)
}

// TestUseOnGroup checks that Use on a group panics.
func TestUseOnGroup(t *testing.T) {
	r, _, _ := newRouter(t)
	g := r.Group("/api")
	panics(t, func() { g.Use(func(next web.Handler) web.Handler { return next }) })

	// A nested group panics too.
	n := g.Group("/v1")
	panics(t, func() { n.Use(func(next web.Handler) web.Handler { return next }) })
}

// TestNewNilLogger checks that New fails without a logger.
func TestNewNilLogger(t *testing.T) {
	if _, err := web.New(web.DefaultConfig(), nil); err == nil {
		t.Error("New with a nil logger succeeded")
	}
}

// TestBadPrefix checks that a malformed group prefix panics, naming it.
func TestBadPrefix(t *testing.T) {
	for _, prefix := range []string{"api", "/api/", "api/", "//"} {
		t.Run(prefix, func(t *testing.T) {
			r, _, _ := newRouter(t)
			if msg := panics(t, func() { r.Group(prefix) }); !strings.Contains(msg, prefix) {
				t.Errorf("panic %q does not name %q", msg, prefix)
			}
		})
	}
}

// TestBadPattern checks that a pattern ServeMux refuses panics at Handle,
// naming it, at the root and in a group.
func TestBadPattern(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) error { return nil }
	for _, tt := range []struct {
		pattern string
		inGroup bool
	}{
		{"GET /x/{id", true},
		{"GET /x/{a}/{a}", true},
		{"GET /{$}x", true},
		{"GET /x/{bad-name}", true},
		{"GET x", false},
		{"", false},
	} {
		t.Run(tt.pattern, func(t *testing.T) {
			// At the root.
			r, _, _ := newRouter(t)
			if msg := panics(t, func() { r.Handle(tt.pattern, ok) }); !strings.Contains(msg, tt.pattern) {
				t.Errorf("panic %q does not name %q", msg, tt.pattern)
			}

			// In a group, where the path stays bad after the prefix.
			if tt.inGroup {
				g := r.Group("/api")
				panics(t, func() { g.Handle(tt.pattern, ok) })
			}
		})
	}
}

// TestGroupPrefix checks how prefixes join with patterns.
func TestGroupPrefix(t *testing.T) {
	for _, tt := range []struct {
		name     string
		route    func(r *web.Router, h web.Handler)
		method   string
		path     string
		pathID   string
		notFound string
	}{
		{"group", func(r *web.Router, h web.Handler) { r.Group("/api").Handle("GET /users/{id}", h) }, "GET", "/api/users/7", "7", "/users/7"},
		{"nested", func(r *web.Router, h web.Handler) { r.Group("/api").Group("/v1").Handle("GET /users/{id}", h) }, "GET", "/api/v1/users/9", "9", "/api/users/9"},
		{"slash prefix", func(r *web.Router, h web.Handler) { r.Group("/").Handle("GET /users/{id}", h) }, "GET", "/users/3", "3", "/api/users/3"},
		{"empty prefix", func(r *web.Router, h web.Handler) { r.Group("").Group("/api").Handle("GET /users/{id}", h) }, "GET", "/api/users/4", "4", "/users/4"},
		{"no method", func(r *web.Router, h web.Handler) { r.Group("/api").Handle("/users/{id}", h) }, "DELETE", "/api/users/5", "5", "/users/5"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Route a handler that writes its id.
			r, _, _ := newRouter(t)
			tt.route(r, func(w http.ResponseWriter, req *http.Request) error {
				io.WriteString(w, req.PathValue("id"))
				return nil
			})

			// The joined path reaches it.
			if rec := do(r, tt.method, tt.path, nil); rec.Code != 200 || rec.Body.String() != tt.pathID {
				t.Errorf("%s %s = %d %q, want 200 %q", tt.method, tt.path, rec.Code, rec.Body, tt.pathID)
			}

			// A path without the full prefix does not.
			if rec := do(r, tt.method, tt.notFound, nil); rec.Code != 404 {
				t.Errorf("%s %s = %d, want 404", tt.method, tt.notFound, rec.Code)
			}
		})
	}
}

// TestGroupSharesRoutes checks that routes added to a group before or after
// a root route are all served by the root router.
func TestGroupSharesRoutes(t *testing.T) {
	r, _, _ := newRouter(t)
	g := r.Group("/api")
	r.Handle("GET /a", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "a") })
	g.Handle("GET /b", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "b") })

	for _, path := range []string{"/a", "/api/b"} {
		if rec := do(r, "GET", path, nil); rec.Code != 200 {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
}

// TestJSON checks that JSON writes v with status 200 and the JSON content
// type.
func TestJSON(t *testing.T) {
	type order struct {
		ID    int      `json:"id"`
		Items []string `json:"items"`
	}

	// Route a handler that writes an order.
	r, _, out := newRouter(t)
	r.Handle("GET /orders/{id}", func(w http.ResponseWriter, _ *http.Request) error {
		return web.JSON(w, order{7, []string{"tea", "cake"}})
	})

	// The response is the order as JSON.
	rec := do(r, "GET", "/orders/7", nil)
	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}

	if mt, _, err := mime.ParseMediaType(rec.Header().Get("Content-Type")); err != nil || mt != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", rec.Header().Get("Content-Type"))
	}

	var got order
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}

	if got.ID != 7 || !slices.Equal(got.Items, []string{"tea", "cake"}) {
		t.Errorf("body = %+v", got)
	}

	if out.Len() != 0 {
		t.Errorf("log = %s, want nothing", out)
	}
}

// TestJSONError checks that JSON returns the error for a value it cannot
// encode.
func TestJSONError(t *testing.T) {
	if err := web.JSON(httptest.NewRecorder(), make(chan int)); err == nil {
		t.Error("JSON(chan) = nil, want an error")
	}
}

// TestDefaultConfig checks the defaults.
func TestDefaultConfig(t *testing.T) {
	want := web.Config{
		Addr:              ":4000",
		ReadHeaderTimeout: 5e9,
		MaxHeaderBytes:    64 << 10,
		Shutdown:          10e9,
		CORSMethods:       []string{"GET", "POST", "PUT", "PATCH", "DELETE"},
		CORSHeaders:       []string{"Content-Type", "Authorization"},
		CORSMaxAge:        2 * time.Hour,
		CORSExpose:        []string{"X-Request-Id", "Retry-After"},
	}
	if got := web.DefaultConfig(); !reflect.DeepEqual(got, want) {
		t.Errorf("DefaultConfig() = %+v, want %+v", got, want)
	}
}

// TestErrorKeepsHandlerHeaders checks that a header the handler set before
// it returned an error stays on the error response.
func TestErrorKeepsHandlerHeaders(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Handle("POST /orders", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Accept", "application/json")
		return problem.New(problem.UnsupportedMediaType, "secret: text/plain")
	})

	rec := do(r, "POST", "/orders", nil)
	checkProblem(t, rec, 415, "Unsupported Media Type", "unsupported media type", "secret")
	if got := rec.Header().Values("Accept"); len(got) != 1 || got[0] != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}
}
