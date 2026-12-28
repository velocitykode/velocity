package web_test

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.vel.build/velocity/web"
)

// evil is the origin of another site's page.
const evil = "https://evil.example"

// crossSite returns the headers a browser sends with a write from another
// site's page: Sec-Fetch-Site, or only Origin in a browser too old for it.
func crossSite() map[string]http.Header {
	return map[string]http.Header{
		"sec-fetch-site cross-site": {"Sec-Fetch-Site": {"cross-site"}, "Origin": {evil}},
		"sec-fetch-site same-site":  {"Sec-Fetch-Site": {"same-site"}, "Origin": {"https://other.example.com"}},
		"origin only":               {"Origin": {evil}},
	}
}

// TestCrossOriginRefused checks that a cross-origin browser write gets the
// 403 error body, never reaches the route, and logs one line like the other
// refusals, without the client's Origin.
func TestCrossOriginRefused(t *testing.T) {
	for name, h := range crossSite() {
		for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
			t.Run(name+" "+method, func(t *testing.T) {
				// Route a write that must not run.
				r, _, out := newRouter(t)
				ran := false
				r.Handle(method+" /items", func(w http.ResponseWriter, _ *http.Request) error {
					ran = true
					return nil
				})

				// The answer is the 403 error body.
				rec := do(r, method, "/items", h)
				body := checkProblem(t, rec, 403, "Forbidden", "cross origin", "")
				if ran {
					t.Error("the route ran for a cross-origin write")
				}

				// One info line with the pairs every refusal has.
				line := failedLine(t, out)
				want := map[string]any{
					"level":      "INFO",
					"method":     method,
					"path":       "/items",
					"status":     float64(403),
					"request_id": body.RequestID,
				}
				for k, v := range want {
					if line[k] != v {
						t.Errorf("log %s = %v, want %v", k, line[k], v)
					}
				}

				if e, _ := line["error"].(string); !strings.HasPrefix(e, "web: cross-origin request refused: ") {
					t.Errorf("log error = %q", e)
				}

				// The client's Origin never reaches the log.
				if strings.Contains(out.String(), "example") {
					t.Errorf("log holds the client's origin:\n%s", out)
				}
			})
		}
	}
}

// TestCrossOriginLogLikeOthers checks that the refusal's log line has the
// same keys as a 404's: no client data the other refusals do not log.
func TestCrossOriginLogLikeOthers(t *testing.T) {
	// keys returns the keys of the one failed line of a request.
	keys := func(method, path string, h http.Header) []string {
		r, _, out := newRouter(t)
		r.Handle("POST /items", func(w http.ResponseWriter, _ *http.Request) error { return nil })
		do(r, method, path, h)

		return slices.Sorted(maps.Keys(failedLine(t, out)))
	}

	refused := keys("POST", "/items", http.Header{"Sec-Fetch-Site": {"cross-site"}, "Origin": {evil}})
	missing := keys("POST", "/nowhere", nil)
	if !slices.Equal(refused, missing) {
		t.Errorf("refusal log keys = %v, want the 404's %v", refused, missing)
	}
}

// TestCrossOriginHeaders checks that the refusal carries the same headers as
// a 404: the request id, the security headers and no-store.
func TestCrossOriginHeaders(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Handle("POST /items", func(w http.ResponseWriter, _ *http.Request) error { return nil })

	refused := do(r, "POST", "/items", http.Header{"Sec-Fetch-Site": {"cross-site"}, web.RequestIDHeader: {"csrf-1"}})
	missing := do(r, "POST", "/nowhere", nil)

	// The same header names.
	got, want := slices.Sorted(maps.Keys(refused.Header())), slices.Sorted(maps.Keys(missing.Header()))
	if !slices.Equal(got, want) {
		t.Errorf("refusal headers = %v, want the 404's %v", got, want)
	}

	// The same values, but for the request id and the policy's nonce.
	for k := range missing.Header() {
		if k == web.RequestIDHeader || k == "Content-Security-Policy" {
			continue
		}

		if g, w := refused.Header().Values(k), missing.Header().Values(k); !slices.Equal(g, w) {
			t.Errorf("%s = %q, want %q", k, g, w)
		}
	}

	// The client's request id is kept.
	if id := refused.Header().Get(web.RequestIDHeader); id != "csrf-1" {
		t.Errorf("request id = %q, want csrf-1", id)
	}

	hdrCheckDefaults(t, refused)
}

// TestCrossOriginAllowed checks what passes: safe methods from anywhere, and
// writes from the same origin, a typed URL, or a client that is not a
// browser.
func TestCrossOriginAllowed(t *testing.T) {
	cross := http.Header{"Sec-Fetch-Site": {"cross-site"}, "Origin": {evil}}
	for _, tt := range []struct {
		name, method string
		header       http.Header
	}{
		{"cross-site GET", "GET", cross},
		{"cross-site HEAD", "HEAD", cross},
		{"cross-site OPTIONS", "OPTIONS", cross},
		{"same-origin POST", "POST", http.Header{"Sec-Fetch-Site": {"same-origin"}, "Origin": {"http://example.com"}}},
		{"typed URL POST", "POST", http.Header{"Sec-Fetch-Site": {"none"}}},
		{"origin matches host", "DELETE", http.Header{"Origin": {"http://example.com"}}},
		{"no browser headers", "PUT", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _, out := newRouter(t)
			ran := false
			r.Handle(tt.method+" /items", func(w http.ResponseWriter, _ *http.Request) error {
				ran = true
				w.WriteHeader(204)
				return nil
			})

			// httptest requests have Host example.com.
			rec := do(r, tt.method, "/items", tt.header)
			if rec.Code != 204 || !ran {
				t.Errorf("status = %d, ran = %v, want 204 and the route", rec.Code, ran)
			}

			if out.Len() != 0 {
				t.Errorf("log for a passed request:\n%s", out)
			}
		})
	}
}

// TestCrossOriginChain checks where the check runs: before any middleware,
// so a refused write runs no app code.
func TestCrossOriginChain(t *testing.T) {
	r, _, _ := newRouter(t)
	var calls []string
	var seen int
	r.Use(trace(&calls, "g"), func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			err := next(w, req)
			if err != nil {
				seen++
			}

			return err
		}
	})
	r.Group("/api", trace(&calls, "api")).Handle("POST /items", func(w http.ResponseWriter, _ *http.Request) error {
		calls = append(calls, "handler")
		return nil
	}, trace(&calls, "route"))

	// A refused write runs no middleware.
	rec := do(r, "POST", "/api/items", http.Header{"Sec-Fetch-Site": {"cross-site"}})
	checkProblem(t, rec, 403, "Forbidden", "cross origin", "")
	if len(calls) != 0 || seen != 0 {
		t.Errorf("calls = %v, errors seen = %d, want none", calls, seen)
	}

	// A same-origin write runs every layer.
	calls = nil
	if rec := do(r, "POST", "/api/items", http.Header{"Sec-Fetch-Site": {"same-origin"}}); rec.Code != 200 {
		t.Errorf("same-origin status = %d, want 200", rec.Code)
	}

	if want := []string{"g>", "api>", "route>", "handler", "<route", "<api", "<g"}; !slices.Equal(calls, want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
}

// TestCrossOriginAfterGlobalRewrite checks that the check runs again on the
// method global middleware leaves, so a method override cannot slip a write
// past it.
func TestCrossOriginAfterGlobalRewrite(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			if m := req.Header.Get("X-HTTP-Method-Override"); m != "" {
				req.Method = m
			}

			return next(w, req)
		}
	})
	r.Handle("DELETE /items", func(w http.ResponseWriter, _ *http.Request) error { return nil })

	h := http.Header{"Sec-Fetch-Site": {"cross-site"}, "X-Http-Method-Override": {"DELETE"}}
	checkProblem(t, do(r, "GET", "/items", h), 403, "Forbidden", "cross origin", "")
}

// TestCrossOriginUnmatched checks the refusal against the 404 and 405: a
// cross-origin write is refused before routing, and a safe method or a
// same-origin write still gets the 404 or 405.
func TestCrossOriginUnmatched(t *testing.T) {
	cross := http.Header{"Sec-Fetch-Site": {"cross-site"}}
	same := http.Header{"Sec-Fetch-Site": {"same-origin"}}
	for _, tt := range []struct {
		name, method, path string
		header             http.Header
		status             int
		class              string
	}{
		{"cross-site write, no route", "POST", "/nowhere", cross, 403, "cross origin"},
		{"cross-site write, other method", "DELETE", "/items", cross, 403, "cross origin"},
		{"cross-site read, no route", "GET", "/nowhere", cross, 404, "not found"},
		{"same-origin write, no route", "POST", "/nowhere", same, 404, "not found"},
		{"same-origin write, other method", "DELETE", "/items", same, 405, "method not allowed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _, _ := newRouter(t)
			r.Handle("GET /items", func(w http.ResponseWriter, _ *http.Request) error { return nil })

			rec := do(r, tt.method, tt.path, tt.header)
			checkProblem(t, rec, tt.status, statusTitle(tt.status), tt.class, "")

			// Only the 405 lists the methods the path takes.
			if allow := rec.Header().Get("Allow"); (tt.status == 405) != (allow != "") {
				t.Errorf("Allow = %q on a %d", allow, tt.status)
			}
		})
	}
}

// TestCrossOriginServe checks the refusal over a real connection, with the
// Host the client sends, and that MaxHeaderBytes still answers 431 first.
func TestCrossOriginServe(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Handle("POST /items", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(204)
		return nil
	})
	ln := listen(t)
	cfg := testConfig()
	cfg.MaxHeaderBytes = 1024
	serve(t, ln, r, cfg)
	base := "http://" + ln.Addr().String()

	// post sends a write with origin and a header of pad bytes, and returns
	// the status and body.
	post := func(origin string, pad int) (int, string) {
		req, err := http.NewRequest("POST", base+"/items", nil)
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Origin", origin)
		req.Header.Set("X-Pad", strings.Repeat("a", pad))
		res, err := client().Do(req)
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

	// The same origin passes, another is refused with the error body.
	if code, _ := post(base, 1); code != 204 {
		t.Errorf("same-origin POST = %d, want 204", code)
	}

	if code, body := post(evil, 1); code != 403 || !strings.Contains(body, `"class":"cross origin"`) {
		t.Errorf("cross-origin POST = %d %s, want 403 and the error body", code, body)
	}

	// Headers well over the cap get 431 from net/http before the check.
	if code, _ := post(evil, 16<<10); code != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("cross-origin POST over the cap = %d, want 431", code)
	}
}

// TestCrossOriginAllocs checks that the check costs a write no allocation:
// a same-origin POST allocates what a GET on the same router does.
func TestCrossOriginAllocs(t *testing.T) {
	r, _, _ := newRouter(t)
	h := func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(204)
		return nil
	}
	r.Handle("GET /items", h)
	r.Handle("POST /items", h)

	// allocs returns what one request with method allocates.
	allocs := func(method string) float64 {
		req := httptest.NewRequest(method, "/items", nil)
		req.Header.Set(web.RequestIDHeader, "abc")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Origin", "http://example.com")
		w := httptest.NewRecorder()

		return testing.AllocsPerRun(100, func() { r.ServeHTTP(w, req) })
	}

	get, post := allocs("GET"), allocs("POST")
	t.Logf("allocs per request: GET %v, POST %v", get, post)
	if post != get {
		t.Errorf("POST allocs = %v, want the GET's %v", post, get)
	}
}

// TestCrossOriginAllocsFresh checks the same with a new recorder per
// request, so a header map that grows shows in the count.
func TestCrossOriginAllocsFresh(t *testing.T) {
	r, _, _ := newRouter(t)
	h := func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(204)
		return nil
	}
	r.Handle("GET /items", h)
	r.Handle("POST /items", h)

	// allocs returns what one request with method and a new recorder costs.
	allocs := func(method string) float64 {
		req := httptest.NewRequest(method, "/items", nil)
		req.Header.Set(web.RequestIDHeader, "abc")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Origin", "http://example.com")

		return testing.AllocsPerRun(100, func() { r.ServeHTTP(httptest.NewRecorder(), req) })
	}

	get, post := allocs("GET"), allocs("POST")
	t.Logf("allocs per request: GET %v, POST %v", get, post)
	if post != get {
		t.Errorf("POST allocs = %v, want the GET's %v", post, get)
	}
}

// TestCrossOriginUpgrade checks CrossOrigin: a GET from another site's
// page is refused as a write would be, while the app's own page, a trusted
// origin and a client that is not a browser pass, in a router and outside
// one.
func TestCrossOriginUpgrade(t *testing.T) {
	r, _, _ := newRouter(t)
	r.Origins(web.Origins{Trusted: []string{"https://app.example"}})
	got := map[string]error{}
	r.Handle("GET /ws", func(w http.ResponseWriter, req *http.Request) error {
		got[req.Header.Get("X-Case")] = web.CrossOrigin(req)
		w.WriteHeader(204)

		return nil
	})

	cases := map[string]http.Header{
		"own":     {"Sec-Fetch-Site": {"same-origin"}, "Origin": {"http://example.com"}},
		"trusted": {"Sec-Fetch-Site": {"cross-site"}, "Origin": {"https://app.example"}},
		"plain":   nil,
	}
	maps.Copy(cases, crossSite())
	for name, h := range cases {
		h = h.Clone()
		if h == nil {
			h = http.Header{}
		}

		h.Set("X-Case", name)
		do(r, "GET", "/ws", h)
	}

	for name, err := range got {
		bad := name != "own" && name != "trusted" && name != "plain"
		if bad != (err != nil) || bad && !strings.Contains(err.Error(), "cross-origin request refused") {
			t.Errorf("%s: CrossOrigin = %v", name, err)
		}
	}

	if len(got) != len(cases) {
		t.Errorf("ran %d cases, want %d", len(got), len(cases))
	}

	// Outside a router no origin is trusted.
	req := httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Origin", "https://app.example")
	if err := web.CrossOrigin(req); err == nil {
		t.Error("CrossOrigin outside a router trusted another origin")
	}

	if err := web.CrossOrigin(httptest.NewRequest("GET", "/ws", nil)); err != nil {
		t.Errorf("CrossOrigin outside a router, no browser headers = %v", err)
	}
}
