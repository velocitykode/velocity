package web

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// securityHeaders maps each header name to its Headers field.
var securityHeaders = map[string]func(Headers) string{
	"Content-Security-Policy":      func(h Headers) string { return h.ContentSecurityPolicy },
	"X-Content-Type-Options":       func(h Headers) string { return h.ContentTypeOptions },
	"X-Frame-Options":              func(h Headers) string { return h.FrameOptions },
	"Referrer-Policy":              func(h Headers) string { return h.ReferrerPolicy },
	"Permissions-Policy":           func(h Headers) string { return h.PermissionsPolicy },
	"Cross-Origin-Opener-Policy":   func(h Headers) string { return h.CrossOriginOpenerPolicy },
	"Cross-Origin-Resource-Policy": func(h Headers) string { return h.CrossOriginResourcePolicy },
	"Strict-Transport-Security":    func(h Headers) string { return h.StrictTransportSecurity },
}

// checkNonce fails unless nonce is 16 bytes in standard base64.
func checkNonce(t *testing.T, nonce string) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(nonce)
	if err != nil || len(raw) != 16 {
		t.Errorf("nonce %q: %d bytes, err %v; want 16 bytes of standard base64", nonce, len(raw), err)
	}
}

// TestHeadersDefault checks every kind of response gets each default header,
// with the request's nonce in the policy.
func TestHeadersDefault(t *testing.T) {
	r, _ := newRouter(t)

	// Keep the nonce each handler sees.
	var seen string
	r.Use(func(next Handler) Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			seen = Nonce(req.Context())
			return next(w, req)
		}
	})
	r.Handle("GET /ok", ok)
	r.Handle("GET /fail", func(http.ResponseWriter, *http.Request) error { return errors.New("broke") })
	r.Handle("GET /panic", func(http.ResponseWriter, *http.Request) error { panic("boom") })

	// Send each kind of request.
	want := DefaultHeaders()
	for _, tc := range []struct{ method, path string }{
		{"GET", "/ok"}, {"GET", "/nope"}, {"POST", "/ok"}, {"GET", "/fail"}, {"GET", "/panic"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			seen = ""
			w := do(r, tc.method, tc.path)

			checkNonce(t, seen)
			for name, field := range securityHeaders {
				wantVal := strings.ReplaceAll(field(want), nonceMark, seen)
				if got := w.Header().Values(name); len(got) != 1 || got[0] != wantVal {
					t.Errorf("%s = %q, want %q", name, got, wantVal)
				}
			}
		})
	}
}

// TestHeadersPermissionsPolicy checks the policy denies the features the
// spec names, each as name=().
func TestHeadersPermissionsPolicy(t *testing.T) {
	got := map[string]bool{}
	for d := range strings.SplitSeq(DefaultHeaders().PermissionsPolicy, ", ") {
		name, allow, found := strings.Cut(d, "=")
		if !found || allow != "()" {
			t.Errorf("directive %q, want name=()", d)
		}

		got[name] = true
	}

	for _, name := range []string{
		"accelerometer", "autoplay", "camera", "display-capture", "encrypted-media", "fullscreen",
		"geolocation", "gyroscope", "magnetometer", "microphone", "midi", "payment", "picture-in-picture",
		"publickey-credentials-get", "screen-wake-lock", "sync-xhr", "usb", "xr-spatial-tracking",
	} {
		if !got[name] {
			t.Errorf("Permissions-Policy has no %s", name)
		}
	}
}

// TestHeadersNonce checks a nonce is fresh per request, the same at each {nonce},
// and absent when the policy has none.
func TestHeadersNonce(t *testing.T) {
	r, _ := newRouter(t)
	r.SetHeaders(Headers{ContentSecurityPolicy: "script-src 'nonce-{nonce}'; style-src 'nonce-{nonce}'"})

	var nonce string
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		nonce = Nonce(req.Context())
		return nil
	})

	// Every {nonce} gets the request's nonce.
	w := do(r, "GET", "/")
	checkNonce(t, nonce)
	want := fmt.Sprintf("script-src 'nonce-%s'; style-src 'nonce-%s'", nonce, nonce)
	if got := w.Header().Get("Content-Security-Policy"); got != want {
		t.Errorf("policy = %q, want %q", got, want)
	}

	// The next request gets another.
	first := nonce
	do(r, "GET", "/")
	if nonce == first {
		t.Errorf("nonce %q used twice", nonce)
	}

	// A policy without {nonce} is sent as is, and makes no nonce.
	r.SetHeaders(Headers{ContentSecurityPolicy: "default-src 'self'"})
	w = do(r, "GET", "/")
	if nonce != "" {
		t.Errorf("Nonce = %q without {nonce}", nonce)
	}

	if got := w.Header().Get("Content-Security-Policy"); got != "default-src 'self'" {
		t.Errorf("policy = %q", got)
	}

	// Outside the router there is no nonce.
	if got := Nonce(t.Context()); got != "" {
		t.Errorf("Nonce outside the router = %q", got)
	}
}

// TestHeadersNonceUnique checks concurrent requests get distinct nonces.
func TestHeadersNonceUnique(t *testing.T) {
	r, _ := newRouter(t)

	var mu sync.Mutex
	seen := map[string]bool{}
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		mu.Lock()
		defer mu.Unlock()
		seen[Nonce(req.Context())] = true

		return nil
	})

	// Send requests from several goroutines.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				do(r, "GET", "/")
			}
		})
	}

	wg.Wait()

	if len(seen) != 400 {
		t.Errorf("%d distinct nonces for 400 requests", len(seen))
	}
}

// TestHeadersEmpty checks an empty value leaves its header out.
func TestHeadersEmpty(t *testing.T) {
	r, _ := newRouter(t)
	r.SetHeaders(Headers{FrameOptions: "SAMEORIGIN"})
	r.Handle("GET /", ok)

	w := do(r, "GET", "/")
	for name := range securityHeaders {
		got, has := w.Header()[name]
		switch {
		case name == "X-Frame-Options" && (len(got) != 1 || got[0] != "SAMEORIGIN"):
			t.Errorf("%s = %q, want SAMEORIGIN", name, got)
		case name != "X-Frame-Options" && has:
			t.Errorf("%s = %q, want none", name, got)
		}
	}
}

// TestHeadersOverride checks middleware and a handler can change or delete
// the headers for their own response.
func TestHeadersOverride(t *testing.T) {
	r, _ := newRouter(t)
	r.Use(func(next Handler) Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			return next(w, req)
		}
	})
	r.Handle("GET /{$}", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Del("Content-Security-Policy")
		w.Header().Add("Referrer-Policy", "no-referrer")
		w.Header()["Permissions-Policy"][0] = "camera=(self)"
		w.WriteHeader(204)

		return nil
	})

	// The response has what they set.
	w := do(r, "GET", "/")
	if got := w.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q", got)
	}

	if _, has := w.Header()["Content-Security-Policy"]; has {
		t.Error("Content-Security-Policy not deleted")
	}

	if got := w.Header().Values("Referrer-Policy"); len(got) != 2 || got[1] != "no-referrer" {
		t.Errorf("Referrer-Policy = %q", got)
	}

	// The next response still gets the defaults: each owns its values.
	want := DefaultHeaders()
	w = do(r, "GET", "/nope")
	if got := w.Header().Get("Permissions-Policy"); got != want.PermissionsPolicy {
		t.Errorf("Permissions-Policy after a handler changed its own = %q", got)
	}

	if got := w.Header().Values("Referrer-Policy"); len(got) != 1 || got[0] != want.ReferrerPolicy {
		t.Errorf("Referrer-Policy after a handler added one = %q", got)
	}
}

// TestHeadersPanics checks a control byte in any field, and a group,
// panic with the field named.
func TestHeadersPanics(t *testing.T) {
	r, _ := newRouter(t)

	// Name each field and the byte that must be refused.
	fields := map[string]func(*Headers, string){
		"ContentSecurityPolicy":     func(h *Headers, v string) { h.ContentSecurityPolicy = v },
		"ContentTypeOptions":        func(h *Headers, v string) { h.ContentTypeOptions = v },
		"FrameOptions":              func(h *Headers, v string) { h.FrameOptions = v },
		"ReferrerPolicy":            func(h *Headers, v string) { h.ReferrerPolicy = v },
		"PermissionsPolicy":         func(h *Headers, v string) { h.PermissionsPolicy = v },
		"CrossOriginOpenerPolicy":   func(h *Headers, v string) { h.CrossOriginOpenerPolicy = v },
		"CrossOriginResourcePolicy": func(h *Headers, v string) { h.CrossOriginResourcePolicy = v },
		"StrictTransportSecurity":   func(h *Headers, v string) { h.StrictTransportSecurity = v },
	}

	for field, set := range fields {
		for _, bad := range []string{"\r", "\n", "\x00", "\t", "\x7f", "\x1b"} {
			t.Run(fmt.Sprintf("%s/%q", field, bad), func(t *testing.T) {
				h := DefaultHeaders()
				set(&h, "a"+bad+"Set-Cookie: x=1")
				msg := panicMessage(func() { r.SetHeaders(h) })
				if !strings.Contains(msg, field) {
					t.Errorf("panic %q, want it to name %s", msg, field)
				}
			})
		}
	}

	// A group refuses SetHeaders.
	if msg := panicMessage(func() { r.Group("/g").SetHeaders(DefaultHeaders()) }); !strings.Contains(msg, "group") {
		t.Errorf("group panic = %q", msg)
	}

	// A refused call keeps the headers that were set.
	r.Handle("GET /", ok)
	if got := do(r, "GET", "/").Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options after a refused SetHeaders = %q", got)
	}
}

// panicMessage returns what f panics with, or "".
func panicMessage(f func()) (msg string) {
	defer func() {
		if p := recover(); p != nil {
			msg = fmt.Sprint(p)
		}
	}()

	f()

	return ""
}

// TestHeadersErrorNoStore checks error responses carry Cache-Control: no-store and
// a success does not.
func TestHeadersErrorNoStore(t *testing.T) {
	r, _ := newRouter(t)
	r.Handle("GET /ok", ok)
	r.Handle("GET /fail", func(http.ResponseWriter, *http.Request) error { return errors.New("broke") })
	r.Handle("GET /panic", func(http.ResponseWriter, *http.Request) error { panic("boom") })

	// Each error gets no-store.
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/nope", 404}, {"POST", "/ok", 405}, {"GET", "/fail", 500}, {"GET", "/panic", 500},
	} {
		w := do(r, tc.method, tc.path)
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: %d Cache-Control %q, want %d no-store", tc.method, tc.path, w.Code, w.Header().Get("Cache-Control"), tc.status)
		}
	}

	// A success leaves caching to the handler.
	if got := do(r, "GET", "/ok").Header().Get("Cache-Control"); got != "" {
		t.Errorf("success Cache-Control = %q", got)
	}
}

// TestHeadersAllocsNoNonce checks a policy without {nonce} costs no allocation more
// than the router does without headers.
func TestHeadersAllocsNoNonce(t *testing.T) {
	r, _ := newRouter(t)
	h := DefaultHeaders()
	h.ContentSecurityPolicy = "default-src 'self'"
	r.SetHeaders(h)
	r.Handle("GET /users/{id}", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(204)
		return nil
	})
	req := httptest.NewRequest("GET", "/users/7", nil)
	req.Header.Set(RequestIDHeader, "abc")
	w := httptest.NewRecorder()

	// The headers live in the response state, so they add nothing.
	n := testing.AllocsPerRun(100, func() { r.ServeHTTP(w, req) })
	t.Logf("allocs per request: %v", n)
	if n > 9 {
		t.Errorf("allocs per request = %v, want at most 9", n)
	}
}
