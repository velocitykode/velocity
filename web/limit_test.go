package web

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeLimiter admits n requests per key, then refuses with wait; a non-nil
// err fails every call, with ok as given.
type fakeLimiter struct {
	n    int
	wait time.Duration
	ok   bool
	err  error
	seen map[string]int
}

// Allow counts key.
func (f *fakeLimiter) Allow(_ context.Context, key string) (bool, time.Duration, error) {
	if f.err != nil {
		return f.ok, 0, f.err
	}

	f.seen[key]++
	if f.seen[key] > f.n {
		return false, f.wait, nil
	}

	return true, 0, nil
}

// newFake returns a fakeLimiter of n requests per key.
func newFake(n int, wait time.Duration) *fakeLimiter {
	return &fakeLimiter{n: n, wait: wait, seen: map[string]int{}}
}

// byPath keys requests by their path.
func byPath(r *http.Request) string { return r.URL.Path }

// Limit works at global, group and route level; a refusal is 429
// problem+json with Retry-After, the request id and the security headers,
// and is logged like any error.
func TestLimit(t *testing.T) {
	r, buf := newRouter(t)
	r.Use(Limit(newFake(5, time.Second), func(*http.Request) string { return "all" }))
	api := r.Group("/api", Limit(newFake(2, 1500*time.Millisecond), byPath))
	api.Handle("GET /users", ok)
	api.Handle("POST /login", ok, Limit(newFake(1, time.Minute), byPath))

	// The route limit: one login, then 429 for a minute.
	if w := do(r, "POST", "/api/login"); w.Code != 200 {
		t.Fatalf("first login: %d", w.Code)
	}

	w := do(r, "POST", "/api/login", RequestIDHeader, "r1")
	h := w.Header()
	if w.Code != 429 || h.Get("Retry-After") != "60" || h.Get("Content-Type") != "application/problem+json" ||
		h.Get(RequestIDHeader) != "r1" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("second login: %d headers %v", w.Code, h)
	}

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["class"] != "too many requests" || body["status"] != float64(429) || body["request_id"] != "r1" {
		t.Fatalf("second login body %s", w.Body)
	}

	l := lines(t, buf)
	if len(l) != 1 || l[0]["status"] != float64(429) || l[0]["error"] != "web: over the rate limit" {
		t.Fatalf("log %v", l)
	}

	// The group limit: two on /api/users, then 429 with 1.5s sent as 2.
	for range 2 {
		do(r, "GET", "/api/users")
	}

	if w := do(r, "GET", "/api/users"); w.Code != 429 || w.Header().Get("Retry-After") != "2" {
		t.Fatalf("group: %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}

	// The global limit: five spent above, so even a request no route takes
	// is refused.
	if w := do(r, "GET", "/nowhere"); w.Code != 429 {
		t.Fatalf("global: %d", w.Code)
	}
}

// A failed limiter answers 503 and logs its error at ERROR, with ok true
// too, and a limiter's own timeout is 503, not 504; a request already gone
// or past its deadline answers 499 or 504 and still logs the limiter's error.
func TestLimitFails(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /down", ok, Limit(&fakeLimiter{err: errors.New("store down")}, byPath))
	r.Handle("GET /slow", ok, Limit(&fakeLimiter{err: context.DeadlineExceeded}, byPath))
	r.Handle("GET /odd", ok, Limit(&fakeLimiter{ok: true, err: errors.New("odd")}, byPath))
	r.Handle("GET /fine", ok, Limit(newFake(1, time.Second), byPath))

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	late, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	for _, c := range []struct {
		path string
		ctx  context.Context
		code int
		log  string
	}{
		{"/down", t.Context(), 503, `"level":"ERROR"`},
		{"/slow", t.Context(), 503, "deadline exceeded"},
		{"/odd", t.Context(), 503, "odd"},
		{"/down", gone, 499, "limiter: store down"},
		{"/down", late, 504, "limiter: store down"},
		{"/slow", gone, 499, "limiter: context deadline exceeded"},
		{"/fine", gone, 200, ""},
		{"/fine", gone, 429, "over the rate limit"},
	} {
		buf.Reset()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", c.path, nil).WithContext(c.ctx))
		if w.Code != c.code || !strings.Contains(buf.String(), c.log) {
			t.Fatalf("%s: %d, want %d; log %s", c.path, w.Code, c.code, buf)
		}
	}
}

// TestAllow checks that a handler that counts with Allow under a key from
// the body goes on under the limit, then gets 429 with Retry-After, and 503
// when the limiter fails.
func TestAllow(t *testing.T) {
	r, _ := newRouter(t)
	lim := newFake(1, 1500*time.Millisecond)
	r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
		var in struct{ Email string }
		if err := json.UnmarshalRead(req.Body, &in); err != nil {
			return err
		}

		if err := Allow(w, req, lim, in.Email); err != nil {
			return err
		}

		return JSON(w, "welcome")
	})
	r.Handle("GET /down", func(w http.ResponseWriter, req *http.Request) error {
		return Allow(w, req, &fakeLimiter{err: errors.New("store down")}, "all")
	})

	// The first try for an email goes on, the second is refused, and
	// another email still goes on.
	for _, c := range []struct {
		email string
		code  int
		retry string
	}{{"ada@example.test", 200, ""}, {"ada@example.test", 429, "2"}, {"bob@example.test", 200, ""}} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/login", strings.NewReader(`{"Email":"`+c.email+`"}`)))
		if w.Code != c.code || w.Header().Get("Retry-After") != c.retry {
			t.Errorf("%s: %d Retry-After %q, want %d %q", c.email, w.Code, w.Header().Get("Retry-After"), c.code, c.retry)
		}
	}

	// A failing limiter answers 503.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/down", nil))
	if w.Code != 503 {
		t.Errorf("down: %d, want 503", w.Code)
	}
}

// Limit refuses a nil Limiter or key.
func TestLimitNil(t *testing.T) {
	for _, f := range []func(){
		func() { Limit(nil, byPath) },
		func() { Limit(newFake(1, 0), nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()

			f()
		}()
	}
}

// retryAfter is delay-seconds rounded up, and 0 for no wait.
func TestRetryAfter(t *testing.T) {
	cases := map[time.Duration]string{
		-time.Second:             "0",
		0:                        "0",
		1:                        "1",
		time.Second:              "1",
		time.Second + 1:          "2",
		time.Duration(1<<63 - 1): "9223372037",
	}
	for d, want := range cases {
		if got := retryAfter(d); got != want {
			t.Errorf("retryAfter(%d) = %s, want %s", d, got, want)
		}
	}
}
