package ratelimit_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/ratelimit/memory"
	"go.vel.build/velocity/web"
)

// A *ratelimit.Limiter is a web.Limiter, though neither package imports the
// other.
var _ web.Limiter = (*ratelimit.Limiter)(nil)

// newLimiter returns a limiter of burst requests then one an hour, in its
// own memory store.
func newLimiter(t *testing.T, burst int) *ratelimit.Limiter {
	t.Helper()
	store, err := memory.New(100)
	if err != nil {
		t.Fatal(err)
	}

	lim, err := ratelimit.New(ratelimit.Config{Name: "test", Rate: 1, Per: time.Hour, Burst: burst}, store)
	if err != nil {
		t.Fatal(err)
	}

	return lim
}

// hit sends method path and returns the response.
func hit(r http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(method, path, nil))

	return rec
}

// ratelimit through web.Limit at global, group and route level, each
// limiter with its own store.
func TestRateLimitWeb(t *testing.T) {
	var logs bytes.Buffer
	logger, err := log.NewWriter(log.DefaultConfig(), &logs)
	if err != nil {
		t.Fatal(err)
	}

	ok := func(w http.ResponseWriter, r *http.Request) error { return web.JSON(w, "ok") }

	// Global: 8 requests; group: 3 on /api; route: 1 login.
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Use(web.Limit(newLimiter(t, 8), ratelimit.ClientIP))
	api := r.Group("/api", web.Limit(newLimiter(t, 3), ratelimit.ClientIP))
	api.Handle("GET /users", ok)
	api.Handle("POST /login", ok, web.Limit(newLimiter(t, 1), ratelimit.ClientIP))
	r.Handle("GET /", ok)

	// The route limit: one login, then 429 problem+json with an hour's
	// Retry-After, logged.
	if w := hit(r, "POST", "/api/login"); w.Code != 200 {
		t.Fatalf("first login: %d", w.Code)
	}

	w := hit(r, "POST", "/api/login")
	if w.Code != 429 || w.Header().Get("Retry-After") != "3600" || w.Header().Get("Content-Type") != "application/problem+json" ||
		!strings.Contains(logs.String(), "status=429") {
		t.Fatalf("second login: %d headers %v log %s", w.Code, w.Header(), logs.String())
	}

	// The group limit: 2 spent by the logins, so 1 more on /api.
	if w := hit(r, "GET", "/api/users"); w.Code != 200 {
		t.Fatalf("/api/users: %d", w.Code)
	}

	if w := hit(r, "GET", "/api/users"); w.Code != 429 {
		t.Fatalf("over the group limit: %d", w.Code)
	}

	// The global limit: 4 spent above, refused ones too, so 4 more on /,
	// then 429 on any path.
	for i := range 4 {
		if w := hit(r, "GET", "/"); w.Code != 200 {
			t.Fatalf("/ %d: %d", i, w.Code)
		}
	}

	if w := hit(r, "GET", "/"); w.Code != 429 {
		t.Fatalf("over the global limit: %d", w.Code)
	}
}

// Real requests on 127.0.0.1 through the router: a burst, then 429
// problem+json with Retry-After and the client's request id; a forged
// X-Forwarded-For does not escape the limit.
func TestRateLimitWebLive(t *testing.T) {
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("GET /", func(w http.ResponseWriter, r *http.Request) error { return web.JSON(w, "ok") },
		web.Limit(newLimiter(t, 3), ratelimit.ClientIP))
	srv := httptest.NewServer(r)
	defer srv.Close()

	// Send 10 requests, each with a new forged X-Forwarded-For.
	c := &http.Client{Timeout: 5 * time.Second}
	var codes []int
	for i := range 10 {
		req, err := http.NewRequest("GET", srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("X-Forwarded-For", "198.51.100."+strconv.Itoa(i))
		req.Header.Set(web.RequestIDHeader, "live-"+strconv.Itoa(i))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		codes = append(codes, resp.StatusCode)

		// Each refusal is problem+json naming the client's request id.
		if resp.StatusCode == 429 && (resp.Header.Get("Retry-After") != "3600" ||
			resp.Header.Get("Content-Type") != "application/problem+json" ||
			!strings.Contains(string(body), `"request_id":"live-`+strconv.Itoa(i)+`"`)) {
			t.Fatalf("refusal %d: headers %v body %s", i, resp.Header, body)
		}
	}

	if got := fmt.Sprint(codes); got != "[200 200 200 429 429 429 429 429 429 429]" {
		t.Fatalf("codes %s", got)
	}
}

// TestSharedStoreLimiters wires the direction's example with one memory
// store shared by an /api group limit and a stricter login limit: one login
// attempt must not lock the group.
func TestSharedStoreLimiters(t *testing.T) {
	store, err := memory.New(100_000)
	if err != nil {
		t.Fatal(err)
	}

	lim, _ := ratelimit.New(ratelimit.Config{Name: "api", Rate: 10, Per: time.Second, Burst: 20}, store)
	loginLim, _ := ratelimit.New(ratelimit.Config{Name: "login", Rate: 5, Per: time.Minute, Burst: 5}, store)

	// The group is limited, and the login route on top of it.
	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	api := r.Group("/api", web.Limit(lim, ratelimit.ClientIP))
	ok := func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "ok")
		return err
	}

	api.Handle("GET /items", ok)
	api.Handle("POST /login", ok, web.Limit(loginLim, ratelimit.ClientIP))

	// One login, then the group still answers.
	if w := hit(r, "POST", "/api/login"); w.Code != http.StatusOK {
		t.Fatalf("login: %d", w.Code)
	}

	if w := hit(r, "GET", "/api/items"); w.Code != http.StatusOK {
		t.Errorf("items after one login: %d Retry-After=%s; the limiters share the key", w.Code, w.Header().Get("Retry-After"))
	}
}
