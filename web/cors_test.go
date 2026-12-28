package web

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"slices"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/originhook"
	"go.vel.build/velocity/problem"
)

// The origins the CORS tests use.
const (
	// listed is the origin of the app's own frontend.
	listed = "https://app.example.com"
	// other is the origin of a site the app does not list.
	other = "https://evil.example"
)

// corsNames are the response headers of the CORS protocol (Fetch, 3.3.3).
var corsNames = []string{
	"Access-Control-Allow-Origin",
	"Access-Control-Allow-Credentials",
	"Access-Control-Allow-Methods",
	"Access-Control-Allow-Headers",
	"Access-Control-Max-Age",
	"Access-Control-Expose-Headers",
}

// corsRouter returns a router that lists listed with cfg's other settings,
// counts the runs of its routes and of its global middleware, and logs to
// buf.
func corsRouter(t *testing.T, cfg Origins) (r *Router, routes, global *int, buf *bytes.Buffer) {
	t.Helper()
	r, buf = newRouter(t)
	routes, global = new(int), new(int)
	r.Use(func(next Handler) Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			*global++
			return next(w, req)
		}
	})

	h := func(w http.ResponseWriter, req *http.Request) error {
		*routes++
		return ok(w, req)
	}
	for _, m := range []string{"GET", "POST", "PUT", "OPTIONS"} {
		r.Handle(m+" /items", h)
	}

	cfg.Trusted = []string{listed}
	r.Origins(cfg)

	return r, routes, global, buf
}

// checkNoCORS fails if rec has any CORS response header.
func checkNoCORS(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	for _, k := range corsNames {
		if v, ok := rec.Header()[k]; ok {
			t.Errorf("%s = %q, want none", k, v)
		}
	}
}

// checkVary fails unless Vary lists Origin once.
func checkVary(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Values("Vary"); !slices.Equal(got, []string{"Origin"}) {
		t.Errorf("Vary = %q, want [Origin]", got)
	}
}

// TestCORSOff checks that a router without listed origins sends no CORS
// headers and no Vary, and leaves a preflight to its routes, so browsers keep
// cross-origin answers from other pages (Fetch, 3.3.3 and 4.10).
func TestCORSOff(t *testing.T) {
	r, _ := newRouter(t)
	ran := 0
	r.Handle("GET /items", ok)
	r.Handle("OPTIONS /items", func(w http.ResponseWriter, req *http.Request) error {
		ran++
		return ok(w, req)
	})

	// A cross-origin read gets the answer without CORS headers.
	rec := do(r, "GET", "/items", "Origin", other)
	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}

	checkNoCORS(t, rec)
	if v := rec.Header().Values("Vary"); v != nil {
		t.Errorf("Vary = %q, want none", v)
	}

	// A preflight reaches the app's route.
	rec = do(r, "OPTIONS", "/items", "Origin", other, "Access-Control-Request-Method", "PUT")
	checkNoCORS(t, rec)
	if rec.Code != 200 || ran != 1 {
		t.Errorf("preflight = %d, route ran %d times, want 200 and 1", rec.Code, ran)
	}
}

// TestCORSSimple checks the headers of an answer that is not a preflight:
// only a listed origin is echoed, never *, and Vary: Origin is always there.
func TestCORSSimple(t *testing.T) {
	for _, tt := range []struct {
		name        string
		credentials bool
		header      []string
		origin      string
		creds       string
	}{
		{"listed", false, []string{"Origin", listed}, listed, ""},
		{"listed with credentials", true, []string{"Origin", listed}, listed, "true"},
		{"not listed", true, []string{"Origin", other}, "", ""},
		{"listed with a slash", true, []string{"Origin", listed + "/"}, "", ""},
		{"null", true, []string{"Origin", "null"}, "", ""},
		{"no origin", true, nil, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, routes, _, _ := corsRouter(t, Origins{Credentials: tt.credentials, Methods: []string{"PUT"}, Headers: []string{"X-Token"}})
			rec := do(r, "GET", "/items", tt.header...)

			// The route runs and the answer is shared only with tt.origin.
			if rec.Code != 200 || *routes != 1 {
				t.Errorf("status = %d, routes = %d, want 200 and 1", rec.Code, *routes)
			}

			checkVary(t, rec)
			h := rec.Header()
			if got := h.Values("Access-Control-Allow-Origin"); tt.origin == "" && got != nil || tt.origin != "" && !slices.Equal(got, []string{tt.origin}) {
				t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, tt.origin)
			}

			if got := h.Get("Access-Control-Allow-Credentials"); got != tt.creds {
				t.Errorf("Access-Control-Allow-Credentials = %q, want %q", got, tt.creds)
			}

			// The preflight headers stay off other answers (Fetch, 3.3.3).
			if h.Get("Access-Control-Allow-Methods") != "" || h.Get("Access-Control-Allow-Headers") != "" {
				t.Errorf("preflight headers on a simple answer: %v", h)
			}
		})
	}
}

// TestCORSPreflight checks that the router answers a preflight itself with
// 204, before global middleware and without the route, and with the methods
// and headers the app named (Fetch, 3.3.2 and 3.3.3).
func TestCORSPreflight(t *testing.T) {
	preflight := []string{"Origin", listed, "Access-Control-Request-Method", "PUT", "Access-Control-Request-Headers", "x-token"}
	for _, tt := range []struct {
		name            string
		cfg             Origins
		target          string
		header          []string
		origin, methods string
		headers, creds  string
	}{
		{"listed", Origins{Methods: []string{"PUT", "DELETE"}, Headers: []string{"Content-Type", "X-Token"}, Credentials: true}, "/items", preflight, listed, "PUT, DELETE", "Content-Type, X-Token", "true"},
		{"no methods or headers named", Origins{}, "/items", preflight, listed, "", "", ""},
		{"no route", Origins{Methods: []string{"PUT"}}, "/nowhere", preflight, listed, "PUT", "", ""},
		{"not listed", Origins{Methods: []string{"PUT"}}, "/items", []string{"Origin", other, "Access-Control-Request-Method", "PUT"}, "", "", "", ""},
		{"cross-site fetch metadata", Origins{Methods: []string{"PUT"}}, "/items", append([]string{"Sec-Fetch-Site", "cross-site"}, preflight...), listed, "PUT", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, routes, global, buf := corsRouter(t, tt.cfg)

			rec := do(r, "OPTIONS", tt.target, tt.header...)

			// An ok status, with nothing of the app run.
			if rec.Code != 204 || rec.Body.Len() != 0 {
				t.Errorf("preflight = %d %q, want 204 and no body", rec.Code, rec.Body)
			}

			if *routes+*global != 0 {
				t.Errorf("routes ran %d, global middleware %d, want none", *routes, *global)
			}

			// The CORS headers as named.
			checkVary(t, rec)
			h := rec.Header()
			for k, want := range map[string]string{
				"Access-Control-Allow-Origin":      tt.origin,
				"Access-Control-Allow-Methods":     tt.methods,
				"Access-Control-Allow-Headers":     tt.headers,
				"Access-Control-Allow-Credentials": tt.creds,
			} {
				if got := h.Values(k); want == "" && got != nil || want != "" && !slices.Equal(got, []string{want}) {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}

			// The security headers and the request id are there too.
			if h.Get(RequestIDHeader) == "" || h.Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("preflight misses the router's headers: %v", h)
			}

			if buf.Len() != 0 {
				t.Errorf("preflight logged: %s", buf)
			}
		})
	}
}

// TestCORSNotPreflight checks that an OPTIONS without
// Access-Control-Request-Method or without Origin is not a preflight
// (Fetch, 3.3.2), so its route runs.
func TestCORSNotPreflight(t *testing.T) {
	for _, header := range [][]string{
		{"Origin", listed},
		{"Access-Control-Request-Method", "PUT"},
	} {
		r, routes, global, _ := corsRouter(t, Origins{Methods: []string{"PUT"}})
		rec := do(r, "OPTIONS", "/items", header...)
		if rec.Code != 200 || *routes != 1 || *global != 1 {
			t.Errorf("%v: status %d, routes %d, global %d, want 200, 1, 1", header, rec.Code, *routes, *global)
		}

		if rec.Header().Get("Access-Control-Allow-Methods") != "" {
			t.Errorf("%v: Access-Control-Allow-Methods on an answer that is not a preflight", header)
		}
	}
}

// TestCORSWithCrossOriginCheck checks that a listed origin's writes pass the
// cross-origin check, and that an origin not listed is still refused.
func TestCORSWithCrossOriginCheck(t *testing.T) {
	r, routes, _, _ := corsRouter(t, Origins{Methods: []string{"PUT"}, Credentials: true})

	// A listed origin's write runs and can be read.
	for _, m := range []string{"POST", "PUT"} {
		*routes = 0
		rec := do(r, m, "/items", "Origin", listed, "Sec-Fetch-Site", "cross-site")
		if rec.Code != 200 || *routes != 1 || rec.Header().Get("Access-Control-Allow-Origin") != listed {
			t.Errorf("listed %s = %d, routes %d, headers %v", m, rec.Code, *routes, rec.Header())
		}
	}

	// Another origin's write is refused, without CORS headers.
	*routes = 0
	rec := do(r, "POST", "/items", "Origin", other, "Sec-Fetch-Site", "cross-site")
	if rec.Code != 403 || *routes != 0 {
		t.Errorf("other POST = %d, routes %d, want 403 and 0", rec.Code, *routes)
	}

	checkNoCORS(t, rec)
	checkVary(t, rec)
}

// TestCORSOnErrors checks that error answers to a listed origin carry the
// CORS headers, so its page can read the problem body (Fetch, 3.3.3: a
// shared answer may have any status).
func TestCORSOnErrors(t *testing.T) {
	r, _, _, _ := corsRouter(t, Origins{Credentials: true})
	r.Handle("GET /forbidden", func(w http.ResponseWriter, _ *http.Request) error { return problem.Forbidden })
	r.Handle("GET /panic", func(w http.ResponseWriter, _ *http.Request) error { panic("boom") })

	for _, tt := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/nowhere", 404},
		{"DELETE", "/items", 405},
		{"GET", "/forbidden", 403},
		{"GET", "/panic", 500},
	} {
		rec := do(r, tt.method, tt.path, "Origin", listed, "Sec-Fetch-Site", "cross-site")
		if rec.Code != tt.status || rec.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("%s %s = %d %q, want %d problem", tt.method, tt.path, rec.Code, rec.Header().Get("Content-Type"), tt.status)
		}

		if rec.Header().Get("Access-Control-Allow-Origin") != listed || rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
			t.Errorf("%s %s: CORS headers %v", tt.method, tt.path, rec.Header())
		}

		checkVary(t, rec)
	}
}

// TestCORSKeepsVary checks that Vary set before the router keeps its value
// and gains Origin.
func TestCORSKeepsVary(t *testing.T) {
	r, _, _, _ := corsRouter(t, Origins{})
	outer := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Vary", "Accept-Encoding")
		r.ServeHTTP(w, req)
	})

	rec := do(outer, "GET", "/items", "Origin", listed)
	if got := rec.Header().Values("Vary"); !slices.Equal(got, []string{"Accept-Encoding", "Origin"}) {
		t.Errorf("Vary = %q, want [Accept-Encoding Origin]", got)
	}
}

// TestCORSOwnValues checks that each answer owns its header values: a
// handler that changes one in place leaves the next answer as it was.
func TestCORSOwnValues(t *testing.T) {
	r, _ := newRouter(t)
	r.Handle("GET /items", func(w http.ResponseWriter, req *http.Request) error {
		w.Header()["Access-Control-Allow-Origin"][0] = "*"
		w.Header()["Vary"][0] = "*"
		return ok(w, req)
	})
	r.Origins(Origins{Trusted: []string{listed}})

	do(r, "GET", "/items", "Origin", listed)
	rec := do(r, "GET", "/nowhere", "Origin", listed)
	if rec.Header().Get("Access-Control-Allow-Origin") != listed {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", rec.Header().Get("Access-Control-Allow-Origin"), listed)
	}

	checkVary(t, rec)
}

// TestOriginsReplace checks that Origins copies its lists, that no origins turns
// CORS off, and that the trust it gave goes with it.
func TestOriginsReplace(t *testing.T) {
	r, _ := newRouter(t)
	r.Handle("POST /items", ok)

	// The router keeps its own copy of the origins.
	origins := []string{listed}
	r.Origins(Origins{Trusted: origins})
	origins[0] = other
	if rec := do(r, "POST", "/items", "Origin", listed, "Sec-Fetch-Site", "cross-site"); rec.Code != 200 || rec.Header().Get("Access-Control-Allow-Origin") != listed {
		t.Errorf("listed POST = %d %v", rec.Code, rec.Header())
	}

	// No origins: no CORS headers, and the old origin's writes are refused.
	r.Origins(Origins{})
	rec := do(r, "POST", "/items", "Origin", listed, "Sec-Fetch-Site", "cross-site")
	if rec.Code != 403 || rec.Header().Values("Vary") != nil {
		t.Errorf("after off: %d %v, want 403 without Vary", rec.Code, rec.Header())
	}

	checkNoCORS(t, rec)
}

// TestOriginsSerialized checks that origins in the form a browser sends
// them are taken and matched: an IP, a port that is not the default, and a
// scheme without a default port.
func TestOriginsSerialized(t *testing.T) {
	for _, o := range []string{"https://[::1]:3000", "http://[2001:db8::1]", "http://127.0.0.1:8080", "https://xn--bcher-kva.example", "https://app.example.com:8443", "chrome-extension://abcdef", "http://localhost:3000"} {
		r, _ := newRouter(t)
		r.Handle("GET /items", ok)
		r.Origins(Origins{Trusted: []string{o}})
		if got := do(r, "GET", "/items", "Origin", o).Header().Get("Access-Control-Allow-Origin"); got != o {
			t.Errorf("%s: Access-Control-Allow-Origin = %q", o, got)
		}
	}
}

// TestOriginsTwice checks that a second call replaces the whole policy: the
// first origins lose their trust and their CORS headers, and the methods are
// the second call's alone.
func TestOriginsTwice(t *testing.T) {
	r, _ := newRouter(t)
	r.Handle("POST /items", ok)
	r.Origins(Origins{Trusted: []string{listed}, Methods: []string{"PUT"}, Credentials: true})
	r.Origins(Origins{Trusted: []string{other}, Methods: []string{"DELETE"}})

	// The first origin is refused and gets no CORS headers.
	rec := do(r, "POST", "/items", "Origin", listed, "Sec-Fetch-Site", "cross-site")
	if rec.Code != 403 {
		t.Errorf("first origin POST = %d, want 403", rec.Code)
	}

	checkNoCORS(t, rec)

	// The second origin gets the second policy only.
	rec = do(r, "OPTIONS", "/items", "Origin", other, "Access-Control-Request-Method", "DELETE")
	h := rec.Header()
	if h.Get("Access-Control-Allow-Origin") != other || h.Get("Access-Control-Allow-Methods") != "DELETE" || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("second policy headers = %v", h)
	}
}

// TestOriginsPanics checks what Origins refuses, and that a refused call
// keeps the policy before it.
func TestOriginsPanics(t *testing.T) {
	r, _ := newRouter(t)
	r.Handle("GET /items", ok)
	r.Origins(Origins{Trusted: []string{listed}})

	for _, tt := range []struct {
		name string
		cfg  Origins
		want string
	}{
		{"wildcard origin", Origins{Trusted: []string{"*"}}, "scheme is required"},
		{"null origin", Origins{Trusted: []string{"null"}}, "scheme is required"},
		{"no scheme", Origins{Trusted: []string{"app.example.com"}}, "scheme is required"},
		{"no host", Origins{Trusted: []string{"https://"}}, "host is required"},
		{"trailing slash", Origins{Trusted: []string{listed + "/"}}, "path, query, and fragment"},
		{"control byte", Origins{Trusted: []string{listed + "\n"}}, "invalid origin"},
		{"upper-case host", Origins{Trusted: []string{"https://App.Example.com"}}, "not a serialized origin; write https://app.example.com"},
		{"upper-case scheme", Origins{Trusted: []string{"HTTPS://app.example.com"}}, "not a serialized origin; write https://app.example.com"},
		{"default https port", Origins{Trusted: []string{"https://app.example.com:443"}}, "not a serialized origin; write https://app.example.com"},
		{"default http port", Origins{Trusted: []string{"http://app.example.com:80"}}, "not a serialized origin; write http://app.example.com"},
		{"port with a leading zero", Origins{Trusted: []string{"https://app.example.com:08080"}}, "not a serialized origin; write https://app.example.com:8080"},
		{"empty port", Origins{Trusted: []string{"https://app.example.com:"}}, "not a serialized origin; write https://app.example.com"},
		{"port out of range", Origins{Trusted: []string{"https://app.example.com:65536"}}, "port 65536 is out of range"},
		{"wildcard host", Origins{Trusted: []string{"https://*.example.com"}}, "a * is not a wildcard"},
		{"userinfo", Origins{Trusted: []string{"https://u:p@app.example.com"}}, "not a serialized origin; write https://app.example.com"},
		{"trailing question mark", Origins{Trusted: []string{"https://app.example.com?"}}, "not a serialized origin; write https://app.example.com"},
		{"trailing hash", Origins{Trusted: []string{"https://app.example.com#"}}, "not a serialized origin; write https://app.example.com"},
		{"long ipv6", Origins{Trusted: []string{"https://[0:0:0:0:0:0:0:1]:3000"}}, "not a serialized origin; write https://[::1]:3000"},
		{"upper-case ipv6", Origins{Trusted: []string{"https://[::ABCD]"}}, "not a serialized origin; write https://[::abcd]"},
		{"ipv4 in brackets", Origins{Trusted: []string{"https://[127.0.0.1]"}}, "invalid IP-literal"},
		{"dotted ipv6 tail", Origins{Trusted: []string{"https://[::ffff:1.2.3.4]"}}, `host "::ffff:1.2.3.4" is not an IPv6 address`},
		{"huge port", Origins{Trusted: []string{"https://app.example.com:99999999999999999999"}}, "is out of range"},
		{"ipv6 zone", Origins{Trusted: []string{"https://[fe80::1%25en0]"}}, `host "fe80::1%en0" is not`},
		{"wildcard method", Origins{Trusted: []string{listed}, Methods: []string{"*"}}, `"*" is not a method`},
		{"two methods in one", Origins{Trusted: []string{listed}, Methods: []string{"PUT, DELETE"}}, `"PUT, DELETE" is not`},
		{"empty header", Origins{Trusted: []string{listed}, Headers: []string{""}}, `"" is not`},
		{"wildcard header", Origins{Trusted: []string{listed}, Headers: []string{"*"}}, `"*" is not`},
		{"wildcard expose", Origins{Trusted: []string{listed}, Expose: []string{"*"}}, `"*" is not`},
		{"bad expose", Origins{Trusted: []string{listed}, Expose: []string{"X Bad"}}, `"X Bad" is not`},
		{"negative max age", Origins{Trusted: []string{listed}, MaxAge: -time.Second}, "max age -1s is below zero"},
		{"max age not whole seconds", Origins{Trusted: []string{listed}, MaxAge: 1500 * time.Millisecond}, "max age 1.5s is not whole seconds"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if msg := panicMessage(func() { r.Origins(tt.cfg) }); !strings.HasPrefix(msg, "web: Origins") || !strings.Contains(msg, tt.want) {
				t.Errorf("panic = %q, want one with %q", msg, tt.want)
			}

			if got := do(r, "GET", "/items", "Origin", listed).Header().Get("Access-Control-Allow-Origin"); got != listed {
				t.Errorf("after the panic Access-Control-Allow-Origin = %q, want %q", got, listed)
			}
		})
	}

	// A group refuses it.
	g := r.Group("/api")
	if msg := panicMessage(func() { g.Origins(Origins{}) }); !strings.Contains(msg, "on a group") {
		t.Errorf("group panic = %q", msg)
	}
}

// TestCORSAllocs checks that a same-origin request and one without Origin
// allocate no more with CORS on than with it off, and logs what an allowed
// cross-origin request and a preflight cost.
func TestCORSAllocs(t *testing.T) {
	// allocs returns what one request to a router like TestAllocs's costs.
	allocs := func(on bool, method string, header ...string) float64 {
		r, _ := newRouter(t)
		r.Use(func(next Handler) Handler { return next })
		r.Group("/api", func(next Handler) Handler { return next }).Handle(method+" /users/{id}", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(204)
			return nil
		})
		if on {
			r.Origins(Origins{Trusted: []string{listed}, Methods: []string{"PUT"}, Headers: []string{"X-Token"}, Credentials: true, MaxAge: 2 * time.Hour, Expose: []string{RequestIDHeader}})
		}

		req := httptest.NewRequest(method, "/api/users/7", nil)
		req.Header.Set(RequestIDHeader, "abc")
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}

		w := httptest.NewRecorder()

		return testing.AllocsPerRun(100, func() { r.ServeHTTP(w, req) })
	}

	same := []string{"Origin", "http://example.com", "Sec-Fetch-Site", "same-origin"}
	cross := []string{"Origin", listed, "Sec-Fetch-Site", "cross-site"}
	preflight := []string{"Origin", listed, "Access-Control-Request-Method", "PUT"}
	for _, tt := range []struct {
		name, method string
		header       []string
	}{
		{"no origin GET", "GET", nil},
		{"same-origin POST", "POST", same},
		{"listed cross-origin POST", "POST", cross},
		{"preflight", "OPTIONS", preflight},
	} {
		off, on := allocs(false, tt.method, tt.header...), allocs(true, tt.method, tt.header...)
		t.Logf("%s: allocs off %v, on %v", tt.name, off, on)
		if on > off || on > maxAllocs {
			t.Errorf("%s: allocs on = %v, want at most off %v and %d", tt.name, on, off, maxAllocs)
		}
	}
}

// TestCORSAllocsFresh checks the same with a new recorder per request, as
// net/http gives each request new headers, so a header map that grows shows
// in the count: CORS on costs a request without Origin, or from the same
// origin, nothing more than CORS off.
func TestCORSAllocsFresh(t *testing.T) {
	// allocs returns what one request with a new recorder costs.
	allocs := func(on bool, method string, header ...string) float64 {
		r, _ := newRouter(t)
		r.Handle(method+" /users/{id}", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(204)
			return nil
		})
		if on {
			r.Origins(Origins{Trusted: []string{listed}, Methods: []string{"PUT"}, Headers: []string{"X-Token"}, Credentials: true, MaxAge: 2 * time.Hour, Expose: []string{RequestIDHeader}})
		}

		req := httptest.NewRequest(method, "/users/7", nil)
		req.Header.Set(RequestIDHeader, "abc")
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}

		return testing.AllocsPerRun(100, func() { r.ServeHTTP(httptest.NewRecorder(), req) })
	}

	for _, tt := range []struct {
		name, method string
		header       []string
		same         bool
	}{
		{"no origin GET", "GET", nil, true},
		{"no origin POST", "POST", nil, true},
		{"same-origin POST", "POST", []string{"Origin", "http://example.com", "Sec-Fetch-Site", "same-origin"}, true},
		{"listed cross-origin POST", "POST", []string{"Origin", listed, "Sec-Fetch-Site", "cross-site"}, false},
		{"preflight", "OPTIONS", []string{"Origin", listed, "Access-Control-Request-Method", "PUT"}, false},
	} {
		off, on := allocs(false, tt.method, tt.header...), allocs(true, tt.method, tt.header...)
		t.Logf("%s: allocs off %v, on %v", tt.name, off, on)
		if tt.same && on != off {
			t.Errorf("%s: allocs on = %v, want off's %v", tt.name, on, off)
		}
	}
}

// TestCORSMaxAgeExpose checks where Access-Control-Max-Age and
// Access-Control-Expose-Headers go (Fetch, 3.3.3): the max age, in whole
// seconds, only on a preflight, and the exposed headers on every other answer
// to a listed origin, errors too.
func TestCORSMaxAgeExpose(t *testing.T) {
	r, _, _, _ := corsRouter(t, Origins{Methods: []string{"PUT"}, MaxAge: 10 * time.Minute, Expose: []string{RequestIDHeader, "X-Total"}})
	for _, tt := range []struct {
		name, method, path string
		header             []string
		maxAge, expose     string
	}{
		{"preflight", "OPTIONS", "/items", []string{"Origin", listed, "Access-Control-Request-Method", "PUT"}, "600", ""},
		{"read", "GET", "/items", []string{"Origin", listed}, "", "X-Request-Id, X-Total"},
		{"write", "PUT", "/items", []string{"Origin", listed, "Sec-Fetch-Site", "cross-site"}, "", "X-Request-Id, X-Total"},
		{"error", "GET", "/nowhere", []string{"Origin", listed}, "", "X-Request-Id, X-Total"},
		{"not listed", "GET", "/items", []string{"Origin", other}, "", ""},
		{"not listed preflight", "OPTIONS", "/items", []string{"Origin", other, "Access-Control-Request-Method", "PUT"}, "", ""},
		{"no origin", "GET", "/items", nil, "", ""},
	} {
		h := do(r, tt.method, tt.path, tt.header...).Header()
		for k, want := range map[string]string{"Access-Control-Max-Age": tt.maxAge, "Access-Control-Expose-Headers": tt.expose} {
			if got := h.Values(k); want == "" && got != nil || want != "" && !slices.Equal(got, []string{want}) {
				t.Errorf("%s: %s = %q, want %q", tt.name, k, got, want)
			}
		}
	}

	// Zero MaxAge and nil Expose leave both headers out.
	r, _, _, _ = corsRouter(t, Origins{Methods: []string{"PUT"}})
	pre := do(r, "OPTIONS", "/items", "Origin", listed, "Access-Control-Request-Method", "PUT")
	get := do(r, "GET", "/items", "Origin", listed)
	if v := pre.Header().Values("Access-Control-Max-Age"); v != nil {
		t.Errorf("zero MaxAge: Access-Control-Max-Age = %q", v)
	}

	if v := get.Header().Values("Access-Control-Expose-Headers"); v != nil {
		t.Errorf("nil Expose: Access-Control-Expose-Headers = %q", v)
	}
}

// TestCORSVaryAfterSet checks that Origin is back in Vary when the status is
// written, whatever writes it, after a handler set Vary to something else.
func TestCORSVaryAfterSet(t *testing.T) {
	setVary := func(w http.ResponseWriter, v string) { w.Header().Set("Vary", v) }
	for _, tt := range []struct {
		name string
		h    Handler
		code int
		want []string
	}{
		{"status", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding")
			w.WriteHeader(201)
			return nil
		}, 201, []string{"Accept-Encoding", "Origin"}},
		{"implicit 200", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding")
			_, err := w.Write([]byte("ok"))
			return err
		}, 200, []string{"Accept-Encoding", "Origin"}},
		{"flush", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding")
			w.(http.Flusher).Flush()
			return nil
		}, 200, []string{"Accept-Encoding", "Origin"}},
		{"error", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding")
			return problem.Conflict
		}, 409, []string{"Accept-Encoding", "Origin"}},
		{"panic", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding")
			panic("boom")
		}, 500, []string{"Accept-Encoding", "Origin"}},
		{"cleared", func(w http.ResponseWriter, _ *http.Request) error {
			w.Header().Del("Vary")
			return nil
		}, 200, []string{"Origin"}},
		{"origin in a list", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding, origin")
			return nil
		}, 200, []string{"Accept-Encoding, origin"}},
		{"origin after a tab", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding,\tOrigin")
			return nil
		}, 200, []string{"Accept-Encoding,\tOrigin"}},
		{"origin after a no-break space", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "Accept-Encoding,\u00a0Origin")
			return nil
		}, 200, []string{"Accept-Encoding,\u00a0Origin", "Origin"}},
		{"star", func(w http.ResponseWriter, _ *http.Request) error {
			setVary(w, "*")
			return nil
		}, 200, []string{"*"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := newRouter(t)
			r.Handle("GET /x", tt.h)
			r.Origins(Origins{Trusted: []string{listed}})

			rec := do(r, "GET", "/x", "Origin", listed)
			if rec.Code != tt.code || !slices.Equal(rec.Header().Values("Vary"), tt.want) {
				t.Errorf("status %d, Vary %q, want %d and %q", rec.Code, rec.Header().Values("Vary"), tt.code, tt.want)
			}

			if rec.Header().Get("Access-Control-Allow-Origin") != listed {
				t.Errorf("Access-Control-Allow-Origin = %q", rec.Header().Get("Access-Control-Allow-Origin"))
			}
		})
	}

	// An answer the router makes for no route keeps Origin too, after global
	// middleware set Vary.
	r, _ := newRouter(t)
	r.Use(func(next Handler) Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			setVary(w, "Accept-Encoding")
			return next(w, req)
		}
	})
	r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error { return problem.Invalid })
	r.Origins(Origins{Trusted: []string{listed}})
	for _, tt := range []struct {
		method, path string
		code         int
	}{{"GET", "/x", 422}, {"GET", "/none", 404}, {"DELETE", "/x", 405}} {
		rec := do(r, tt.method, tt.path, "Origin", listed)
		if rec.Code != tt.code || !slices.Equal(rec.Header().Values("Vary"), []string{"Accept-Encoding", "Origin"}) {
			t.Errorf("%s %s: status %d, Vary %q, want %d and [Accept-Encoding Origin]", tt.method, tt.path, rec.Code, rec.Header().Values("Vary"), tt.code)
		}
	}

	// With CORS off, the handler's Vary stays as it set it.
	r, _ = newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		setVary(w, "Accept-Encoding")
		return problem.Conflict
	})
	if got := do(r, "GET", "/x", "Origin", listed).Header().Values("Vary"); !slices.Equal(got, []string{"Accept-Encoding"}) {
		t.Errorf("CORS off: Vary = %q, want [Accept-Encoding]", got)
	}
}

// serveTrace sends one request to h on a real server and returns the final
// response and the 1xx statuses the client saw before it.
func serveTrace(t *testing.T, h http.Handler, method, path string, header ...string) (*http.Response, []int) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	// Record each 1xx the client gets.
	var infos []int
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		infos = append(infos, code)
		return nil
	}}

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), method, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}

	// Read the final response.
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	io.Copy(io.Discard, res.Body)
	res.Body.Close()

	return res, infos
}

// TestCORSVaryEarlyHints checks that a 103 before the final status does not
// stop Origin coming back to Vary on the final answer.
func TestCORSVaryEarlyHints(t *testing.T) {
	for _, tt := range []struct {
		name string
		h    Handler
		vary []string
	}{
		{"set vary then write", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("Vary", "Accept-Encoding")
			_, err := w.Write([]byte("ok"))
			return err
		}, []string{"Accept-Encoding", "Origin"}},
		{"delete vary then nothing", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("Vary")
			return nil
		}, []string{"Origin"}},
		{"set vary then flush", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("Vary", "Accept-Encoding")
			return http.NewResponseController(w).Flush()
		}, []string{"Accept-Encoding", "Origin"}},
		{"set vary then status", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("Vary", "Accept-Encoding")
			w.WriteHeader(200)
			return nil
		}, []string{"Accept-Encoding", "Origin"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := newRouter(t)
			r.Handle("GET /x", tt.h)
			r.Origins(Origins{Trusted: []string{listed}})

			res, infos := serveTrace(t, r, "GET", "/x", "Origin", listed)
			if !slices.Equal(infos, []int{103}) || res.StatusCode != 200 {
				t.Errorf("1xx %v, final %d, want [103] and 200", infos, res.StatusCode)
			}

			if got := res.Header.Values("Vary"); !slices.Equal(got, tt.vary) || res.Header.Get("Access-Control-Allow-Origin") != listed {
				t.Errorf("Vary = %q, Access-Control-Allow-Origin = %q, want %q and %s", got, res.Header.Get("Access-Control-Allow-Origin"), tt.vary, listed)
			}
		})
	}
}

// TestEarlyHintsThenError checks that a 1xx does not count as an answer: an
// error after it still gets the error body and logs no response_started,
// while an error after a final status keeps that status and logs it.
func TestEarlyHintsThenError(t *testing.T) {
	for _, tt := range []struct {
		name    string
		h       Handler
		status  int
		started bool
	}{
		{"103 then error", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			return io.ErrUnexpectedEOF
		}, 500, false},
		{"103, 202 then error", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusAccepted)
			return io.ErrUnexpectedEOF
		}, 202, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, buf := newRouter(t)
			r.Handle("GET /x", tt.h)

			res, infos := serveTrace(t, r, "GET", "/x")
			if !slices.Equal(infos, []int{103}) || res.StatusCode != tt.status {
				t.Errorf("1xx %v, final %d, want [103] and %d", infos, res.StatusCode, tt.status)
			}

			if ct := res.Header.Get("Content-Type"); (ct == "application/problem+json") == tt.started {
				t.Errorf("Content-Type = %q with response started %v", ct, tt.started)
			}

			if ls := lines(t, buf); len(ls) != 1 || (ls[0]["response_started"] == true) != tt.started {
				t.Errorf("log lines = %v, want one with response_started %v", ls, tt.started)
			}
		})
	}
}

// TestSwitchingProtocolsStarts checks that 101, unlike other 1xx statuses,
// is a final answer: an error after it gets no error body.
func TestSwitchingProtocolsStarts(t *testing.T) {
	r, buf := newRouter(t)
	r.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusSwitchingProtocols)
		return io.ErrUnexpectedEOF
	})

	rec := do(r, "GET", "/x")
	if rec.Code != 101 || rec.Header().Get("Content-Type") == "application/problem+json" {
		t.Errorf("status %d, Content-Type %q, want 101 and no error body", rec.Code, rec.Header().Get("Content-Type"))
	}

	if ls := lines(t, buf); len(ls) != 1 || ls[0]["response_started"] != true {
		t.Errorf("log lines = %v, want one with response_started", ls)
	}
}

func TestOriginhookTrusted(t *testing.T) {
	// The hook reads the root router's trusted origins, none for a nil
	// router or one with none.
	r, _ := newRouter(t)
	if got := originhook.Trusted((*Router)(nil)); got != nil {
		t.Errorf("nil router = %v", got)
	}

	if got := originhook.Trusted(r); got != nil {
		t.Errorf("no origins = %v", got)
	}

	r.Origins(Origins{Trusted: []string{listed}})
	if got := originhook.Trusted(r); !slices.Equal(got, []string{listed}) {
		t.Errorf("origins = %v", got)
	}
}
