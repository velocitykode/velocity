package web_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/page"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// hdrDefaultCSP is the default policy, before {nonce} is filled in.
const hdrDefaultCSP = "script-src 'nonce-{nonce}' 'strict-dynamic'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

// hdrFixed are the default headers whose values never change per request.
var hdrFixed = map[string]string{
	"X-Content-Type-Options":       "nosniff",
	"X-Frame-Options":              "DENY",
	"Referrer-Policy":              "strict-origin-when-cross-origin",
	"Cross-Origin-Opener-Policy":   "same-origin",
	"Cross-Origin-Resource-Policy": "same-origin",
	"Strict-Transport-Security":    "max-age=63072000",
}

// hdrDenied are the features the default Permissions-Policy must deny.
var hdrDenied = []string{
	"accelerometer", "autoplay", "camera", "display-capture", "encrypted-media",
	"fullscreen", "geolocation", "gyroscope", "magnetometer", "microphone", "midi",
	"payment", "picture-in-picture", "publickey-credentials-get", "screen-wake-lock",
	"sync-xhr", "usb", "xr-spatial-tracking",
}

// hdrFields maps each Headers field to the header it sets.
var hdrFields = map[string]string{
	"ContentSecurityPolicy":     "Content-Security-Policy",
	"ContentTypeOptions":        "X-Content-Type-Options",
	"FrameOptions":              "X-Frame-Options",
	"ReferrerPolicy":            "Referrer-Policy",
	"PermissionsPolicy":         "Permissions-Policy",
	"CrossOriginOpenerPolicy":   "Cross-Origin-Opener-Policy",
	"CrossOriginResourcePolicy": "Cross-Origin-Resource-Policy",
	"StrictTransportSecurity":   "Strict-Transport-Security",
}

// hdrNonceRe finds the nonce in a policy.
var hdrNonceRe = regexp.MustCompile(`'nonce-([^']*)'`)

// hdrNonceAttrRe finds each nonce attribute in an HTML page.
var hdrNonceAttrRe = regexp.MustCompile(`\snonce="([^"]*)"`)

// hdrRouter returns a router that logs nowhere.
func hdrRouter(t *testing.T) *web.Router {
	t.Helper()
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

// hdrServe sends one request through h and returns the recorded response.
func hdrServe(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))

	return rec
}

// hdrCSPNonce returns the one nonce in a policy built from hdrDefaultCSP.
func hdrCSPNonce(t *testing.T, csp string) string {
	t.Helper()
	m := hdrNonceRe.FindAllStringSubmatch(csp, -1)
	if len(m) != 1 {
		t.Fatalf("Content-Security-Policy %q: want one nonce, got %d", csp, len(m))
	}

	return m[0][1]
}

// hdrCheckNonce fails unless n is 16 bytes in standard, padded base64.
func hdrCheckNonce(t *testing.T, n string) {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(n)
	if err != nil || len(b) != 16 || base64.StdEncoding.EncodeToString(b) != n {
		t.Errorf("nonce %q: want 16 bytes in standard base64 (err %v, %d bytes)", n, err, len(b))
	}
}

// hdrCheckDefaults fails unless rec carries every default header with its exact
// value, and returns the nonce in its policy.
func hdrCheckDefaults(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	h := rec.Header()

	// The fixed values.
	for name, want := range hdrFixed {
		if got := h.Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// Permissions-Policy denies every named feature.
	hdrCheckPermissions(t, h.Get("Permissions-Policy"))

	// The policy is the default with a fresh nonce.
	csp := h.Get("Content-Security-Policy")
	n := hdrCSPNonce(t, csp)
	hdrCheckNonce(t, n)
	if want := strings.ReplaceAll(hdrDefaultCSP, "{nonce}", n); csp != want {
		t.Errorf("Content-Security-Policy = %q, want %q", csp, want)
	}

	return n
}

// hdrCheckPermissions fails unless pp denies every feature in hdrDenied and
// allows none.
func hdrCheckPermissions(t *testing.T, pp string) {
	t.Helper()

	// Parse the list: name=allowlist, comma separated.
	got := map[string]string{}
	for item := range strings.SplitSeq(pp, ",") {
		name, allow, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			t.Errorf("Permissions-Policy %q: item %q has no =", pp, item)
			continue
		}

		got[name] = allow
	}

	// Every listed feature is denied.
	for name, allow := range got {
		if allow != "()" {
			t.Errorf("Permissions-Policy: %s=%s, want %s=()", name, allow, name)
		}
	}

	// Every named feature is listed.
	for _, name := range hdrDenied {
		if _, ok := got[name]; !ok {
			t.Errorf("Permissions-Policy %q: missing %s=()", pp, name)
		}
	}
}

// hdrPanic runs f and returns its panic message, or "" with no panic.
func hdrPanic(f func()) (msg string) {
	defer func() {
		if p := recover(); p != nil {
			msg = fmt.Sprint(p)
			if msg == "" {
				msg = "(empty panic)"
			}
		}
	}()

	f()

	return ""
}

// TestHeadersDefaultValues checks DefaultHeaders returns the spec's values.
func TestHeadersDefaultValues(t *testing.T) {
	h := web.DefaultHeaders()

	// Every value but Permissions-Policy is exact.
	want := web.Headers{
		ContentSecurityPolicy:     hdrDefaultCSP,
		ContentTypeOptions:        "nosniff",
		FrameOptions:              "DENY",
		ReferrerPolicy:            "strict-origin-when-cross-origin",
		PermissionsPolicy:         h.PermissionsPolicy,
		CrossOriginOpenerPolicy:   "same-origin",
		CrossOriginResourcePolicy: "same-origin",
		StrictTransportSecurity:   "max-age=63072000",
	}
	if h != want {
		t.Errorf("DefaultHeaders() = %+v, want %+v", h, want)
	}

	hdrCheckPermissions(t, h.PermissionsPolicy)
}

// TestHeadersOnEveryResponse checks every default header, with its exact
// value, is on a 200, a 404, a 405, a handler error and a panic.
func TestHeadersOnEveryResponse(t *testing.T) {
	r := hdrRouter(t)
	r.Handle("GET /ok", func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "ok")
		return err
	})
	r.Handle("GET /invalid", func(http.ResponseWriter, *http.Request) error {
		return problem.New(problem.Invalid, "bad input")
	})
	r.Handle("GET /fail", func(http.ResponseWriter, *http.Request) error {
		return errors.New("boom")
	})
	r.Handle("GET /panic", func(http.ResponseWriter, *http.Request) error {
		panic("boom")
	})

	cases := []struct {
		name, method, target string
		status               int
	}{
		{"200", http.MethodGet, "/ok", http.StatusOK},
		{"404", http.MethodGet, "/missing", http.StatusNotFound},
		{"405", http.MethodPost, "/ok", http.StatusMethodNotAllowed},
		{"error 422", http.MethodGet, "/invalid", http.StatusUnprocessableEntity},
		{"error 500", http.MethodGet, "/fail", http.StatusInternalServerError},
		{"panic", http.MethodGet, "/panic", http.StatusInternalServerError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := hdrServe(r, c.method, c.target)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}

			hdrCheckDefaults(t, rec)
		})
	}
}

// TestHeadersBeforeMiddleware checks global middleware sees the headers and
// the nonce already set, and that a request it rejects still gets them.
func TestHeadersBeforeMiddleware(t *testing.T) {
	r := hdrRouter(t)
	var seenFrame, seenNonce string
	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			seenFrame = w.Header().Get("X-Frame-Options")
			seenNonce = web.Nonce(req.Context())
			if req.URL.Path == "/reject" {
				return problem.New(problem.Invalid, "rejected")
			}

			return next(w, req)
		}
	})
	r.Handle("GET /ok", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	// The middleware sees the headers, and its nonce is the response's.
	rec := hdrServe(r, http.MethodGet, "/ok")
	n := hdrCheckDefaults(t, rec)
	if seenFrame != "DENY" {
		t.Errorf("middleware saw X-Frame-Options %q, want DENY", seenFrame)
	}

	if seenNonce != n {
		t.Errorf("middleware saw nonce %q, response policy has %q", seenNonce, n)
	}

	// A request the middleware rejects still gets every header.
	rec = hdrServe(r, http.MethodGet, "/reject")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", rec.Code)
	}

	hdrCheckDefaults(t, rec)
}

// TestHeadersHandlerOverride checks a handler or middleware can change or
// delete a header for its own response, and only for it.
func TestHeadersHandlerOverride(t *testing.T) {
	r := hdrRouter(t)
	r.Handle("GET /embed", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Del("Content-Security-Policy")
		w.Header().Del("Strict-Transport-Security")
		_, err := io.WriteString(w, "ok")

		return err
	})
	r.Handle("GET /mw", func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "ok")
		return err
	}, func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			w.Header().Set("Referrer-Policy", "no-referrer")
			return next(w, req)
		}
	})
	r.Handle("GET /plain", func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "ok")
		return err
	})

	// The handler's changes stand.
	rec := hdrServe(r, http.MethodGet, "/embed")
	if got := rec.Header().Values("X-Frame-Options"); len(got) != 1 || got[0] != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q, want [SAMEORIGIN]", got)
	}

	for _, name := range []string{"Content-Security-Policy", "Strict-Transport-Security"} {
		if _, ok := rec.Header()[name]; ok {
			t.Errorf("%s = %q, want it deleted", name, rec.Header().Values(name))
		}
	}

	// The route middleware's change stands.
	rec = hdrServe(r, http.MethodGet, "/mw")
	if got := rec.Header().Values("Referrer-Policy"); len(got) != 1 || got[0] != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want [no-referrer]", got)
	}

	// Another response keeps the defaults.
	hdrCheckDefaults(t, hdrServe(r, http.MethodGet, "/plain"))
}

// TestSetHeaders checks SetHeaders replaces every value, an empty value
// leaves its header out, and it applies after routes and middleware are
// added.
func TestSetHeaders(t *testing.T) {
	custom := web.Headers{
		ContentSecurityPolicy:     "default-src 'self'",
		ContentTypeOptions:        "nosniff",
		FrameOptions:              "SAMEORIGIN",
		ReferrerPolicy:            "no-referrer",
		PermissionsPolicy:         "camera=(self)",
		CrossOriginOpenerPolicy:   "same-origin-allow-popups",
		CrossOriginResourcePolicy: "cross-origin",
		StrictTransportSecurity:   "max-age=31536000; includeSubDomains; preload",
	}
	want := map[string]string{
		"Content-Security-Policy":      custom.ContentSecurityPolicy,
		"X-Content-Type-Options":       custom.ContentTypeOptions,
		"X-Frame-Options":              custom.FrameOptions,
		"Referrer-Policy":              custom.ReferrerPolicy,
		"Permissions-Policy":           custom.PermissionsPolicy,
		"Cross-Origin-Opener-Policy":   custom.CrossOriginOpenerPolicy,
		"Cross-Origin-Resource-Policy": custom.CrossOriginResourcePolicy,
		"Strict-Transport-Security":    custom.StrictTransportSecurity,
	}

	t.Run("replace", func(t *testing.T) {
		// Set the headers after a route and middleware are added.
		r := hdrRouter(t)
		r.Use(func(next web.Handler) web.Handler { return next })
		r.Handle("GET /", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusNoContent)
			return nil
		})
		r.SetHeaders(custom)

		// Every value is the new one, on a 200 and a 404.
		for _, target := range []string{"/", "/missing/x"} {
			rec := hdrServe(r, http.MethodGet, target)
			for name, v := range want {
				if got := rec.Header().Values(name); len(got) != 1 || got[0] != v {
					t.Errorf("%s: %s = %q, want [%q]", target, name, got, v)
				}
			}
		}
	})

	// Each field left empty leaves its header out; the rest stay.
	for field, header := range hdrFields {
		t.Run("empty "+field, func(t *testing.T) {
			h := custom
			reflect.ValueOf(&h).Elem().FieldByName(field).SetString("")

			r := hdrRouter(t)
			r.SetHeaders(h)
			r.Handle("GET /", func(w http.ResponseWriter, _ *http.Request) error {
				w.WriteHeader(http.StatusNoContent)
				return nil
			})

			for _, target := range []string{"/", "/missing/x"} {
				rec := hdrServe(r, http.MethodGet, target)
				if got, ok := rec.Header()[header]; ok {
					t.Errorf("%s: %s = %q, want it left out", target, header, got)
				}

				for name, v := range want {
					if name != header && rec.Header().Get(name) != v {
						t.Errorf("%s: %s = %q, want %q", target, name, rec.Header().Get(name), v)
					}
				}
			}
		})
	}

	// All empty: no security header at all, and no nonce.
	t.Run("all empty", func(t *testing.T) {
		r := hdrRouter(t)
		r.SetHeaders(web.Headers{})
		nonce := "unset"
		r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
			nonce = web.Nonce(req.Context())
			w.WriteHeader(http.StatusNoContent)
			return nil
		})

		rec := hdrServe(r, http.MethodGet, "/")
		for _, header := range hdrFields {
			if got, ok := rec.Header()[header]; ok {
				t.Errorf("%s = %q, want it left out", header, got)
			}
		}

		if nonce != "" {
			t.Errorf("Nonce = %q, want empty", nonce)
		}
	})
}

// TestSetHeadersGroupPanics checks SetHeaders on a group panics.
func TestSetHeadersGroupPanics(t *testing.T) {
	r := hdrRouter(t)
	g := r.Group("/api")

	if msg := hdrPanic(func() { g.SetHeaders(web.DefaultHeaders()) }); msg == "" {
		t.Error("SetHeaders on a group did not panic")
	}

	// A nested group panics too.
	if msg := hdrPanic(func() { g.Group("/v1").SetHeaders(web.Headers{}) }); msg == "" {
		t.Error("SetHeaders on a nested group did not panic")
	}
}

// TestSetHeadersControlBytes checks a CR, LF, NUL or other control byte in
// any field makes SetHeaders panic with a message naming the field.
func TestSetHeadersControlBytes(t *testing.T) {
	bad := map[string]string{
		"CR":             "a\rb",
		"LF":             "a\nb",
		"NUL":            "a\x00b",
		"CRLF injection": "x\r\nSet-Cookie: a=b",
		"SOH":            "a\x01b",
		"US":             "a\x1fb",
		"DEL":            "a\x7fb",
	}
	for field, header := range hdrFields {
		for name, v := range bad {
			t.Run(field+"/"+name, func(t *testing.T) {
				h := web.DefaultHeaders()
				reflect.ValueOf(&h).Elem().FieldByName(field).SetString(v)

				r := hdrRouter(t)
				msg := hdrPanic(func() { r.SetHeaders(h) })
				if msg == "" {
					t.Fatalf("SetHeaders with %s %q did not panic", field, v)
				}

				if !strings.Contains(msg, field) && !strings.Contains(msg, header) {
					t.Errorf("panic %q names neither %s nor %s", msg, field, header)
				}
			})
		}
	}

	// A control byte at the start or end counts too.
	for _, v := range []string{"\rDENY", "DENY\n", "DENY\x00"} {
		h := web.DefaultHeaders()
		h.FrameOptions = v
		if msg := hdrPanic(func() { hdrRouter(t).SetHeaders(h) }); msg == "" {
			t.Errorf("SetHeaders with FrameOptions %q did not panic", v)
		}
	}
}

// TestNonceFresh checks each request gets its own nonce, 16 random bytes in
// standard base64, equal to the one Nonce returns in the handler.
func TestNonceFresh(t *testing.T) {
	r := hdrRouter(t)
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		_, err := io.WriteString(w, web.Nonce(req.Context()))
		return err
	})

	const n = 500
	seen := make(map[string]bool, n)
	for range n {
		rec := hdrServe(r, http.MethodGet, "/")
		nonce := hdrCheckDefaults(t, rec)
		if got := rec.Body.String(); got != nonce {
			t.Fatalf("handler Nonce %q, policy nonce %q", got, nonce)
		}

		if seen[nonce] {
			t.Fatalf("nonce %q repeated", nonce)
		}

		seen[nonce] = true
	}

	// A context without a request has no nonce.
	if got := web.Nonce(context.Background()); got != "" {
		t.Errorf("Nonce(context.Background()) = %q, want empty", got)
	}
}

// TestNonceEveryPlaceholder checks every {nonce} in a policy gets the same
// value, the one Nonce returns.
func TestNonceEveryPlaceholder(t *testing.T) {
	const policy = "{nonce} script-src 'nonce-{nonce}'; style-src 'nonce-{nonce}'; report-to x{nonce}"

	h := web.DefaultHeaders()
	h.ContentSecurityPolicy = policy
	r := hdrRouter(t)
	r.SetHeaders(h)

	var nonce string
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		nonce = web.Nonce(req.Context())
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	rec := hdrServe(r, http.MethodGet, "/")
	hdrCheckNonce(t, nonce)
	if got, want := rec.Header().Get("Content-Security-Policy"), strings.ReplaceAll(policy, "{nonce}", nonce); got != want {
		t.Errorf("Content-Security-Policy = %q, want %q", got, want)
	}
}

// TestNonceWithoutPlaceholder checks a policy without {nonce} is sent as is
// and the request has no nonce.
func TestNonceWithoutPlaceholder(t *testing.T) {
	for _, policy := range []string{"default-src 'self'", "script-src 'nonce-fixed'", ""} {
		t.Run(policy, func(t *testing.T) {
			h := web.DefaultHeaders()
			h.ContentSecurityPolicy = policy
			r := hdrRouter(t)
			r.SetHeaders(h)

			nonce := "unset"
			r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
				nonce = web.Nonce(req.Context())
				w.WriteHeader(http.StatusNoContent)
				return nil
			})

			rec := hdrServe(r, http.MethodGet, "/")
			if nonce != "" {
				t.Errorf("Nonce = %q, want empty", nonce)
			}

			if got := rec.Header().Values("Content-Security-Policy"); policy == "" && len(got) != 0 || policy != "" && (len(got) != 1 || got[0] != policy) {
				t.Errorf("Content-Security-Policy = %q, want %q", got, policy)
			}
		})
	}
}

// TestNoStoreOnErrors checks every error response is Cache-Control: no-store,
// even when the handler set another value, and a 200 is left alone.
func TestNoStoreOnErrors(t *testing.T) {
	r := hdrRouter(t)
	r.Handle("GET /ok", func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "ok")
		return err
	})
	r.Handle("GET /cached", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=600")
		_, err := io.WriteString(w, "ok")

		return err
	})
	r.Handle("GET /invalid", func(http.ResponseWriter, *http.Request) error {
		return problem.New(problem.Invalid, "bad input")
	})
	r.Handle("GET /notfound", func(http.ResponseWriter, *http.Request) error {
		return problem.New(problem.NotFound, "no user")
	})
	r.Handle("GET /fail", func(http.ResponseWriter, *http.Request) error {
		return errors.New("boom")
	})
	r.Handle("GET /fail-cached", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=600")
		return errors.New("boom")
	})
	r.Handle("GET /deadline", func(http.ResponseWriter, *http.Request) error {
		return context.DeadlineExceeded
	})
	r.Handle("GET /panic", func(http.ResponseWriter, *http.Request) error {
		panic("boom")
	})

	// Every error response is no-store.
	errorCases := []struct {
		method, target string
		status         int
	}{
		{http.MethodGet, "/missing", http.StatusNotFound},
		{http.MethodDelete, "/ok", http.StatusMethodNotAllowed},
		{http.MethodGet, "/invalid", http.StatusUnprocessableEntity},
		{http.MethodGet, "/notfound", http.StatusNotFound},
		{http.MethodGet, "/fail", http.StatusInternalServerError},
		{http.MethodGet, "/fail-cached", http.StatusInternalServerError},
		{http.MethodGet, "/deadline", http.StatusGatewayTimeout},
		{http.MethodGet, "/panic", http.StatusInternalServerError},
	}
	for _, c := range errorCases {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := hdrServe(r, c.method, c.target)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}

			if got := rec.Header().Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
				t.Errorf("Cache-Control = %q, want [no-store]", got)
			}
		})
	}

	// A 200 is not forced: none by default, the handler's own kept.
	if got, ok := hdrServe(r, http.MethodGet, "/ok").Header()["Cache-Control"]; ok {
		t.Errorf("200: Cache-Control = %q, want none", got)
	}

	if got := hdrServe(r, http.MethodGet, "/cached").Header().Values("Cache-Control"); len(got) != 1 || got[0] != "public, max-age=600" {
		t.Errorf("200: Cache-Control = %q, want the handler's [public, max-age=600]", got)
	}
}

// TestHSTSOnPlainHTTP checks Strict-Transport-Security is sent on a request
// that came over plain HTTP.
func TestHSTSOnPlainHTTP(t *testing.T) {
	r := hdrRouter(t)
	r.Handle("GET /", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	if req.TLS != nil {
		t.Fatal("request has TLS state, want plain HTTP")
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if got := rec.Header().Values("Strict-Transport-Security"); len(got) != 1 || got[0] != "max-age=63072000" {
		t.Errorf("Strict-Transport-Security = %q, want [max-age=63072000]", got)
	}
}

// hdrPageRoot is a minimal root page for the page tests.
const hdrPageRoot = `<!DOCTYPE html><html><head>{{.Assets}}</head><body>{{.Page}}</body></html>`

// hdrPageMeta is a Bun metafile with one entry script and its stylesheet.
const hdrPageMeta = `{"outputs": {
	"./app-1.js": {"imports": [], "entryPoint": "resources/js/app.tsx", "cssBundle": "./app-1.css"},
	"./app-1.css": {"imports": [], "entryPoint": "resources/js/app.tsx"}
}}`

// hdrPageRouter returns a router that renders component Home at /, and
// writes the nonce the handler saw to the returned pointer.
func hdrPageRouter(t *testing.T, cfg page.Config) (*web.Router, *string) {
	t.Helper()

	// Write a Bun metafile: one entry script with a stylesheet.
	manifest := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(manifest, []byte(hdrPageMeta), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build the engine from it.
	cfg.Root = hdrPageRoot
	cfg.Manifest = manifest
	cfg.Entry = "resources/js/app.tsx"
	cfg.Version = "1"
	e, err := page.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Route / to the engine, keeping the handler's nonce.
	r := hdrRouter(t)
	seen := new(string)
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		*seen = web.Nonce(req.Context())
		return e.Render(w, req, "Home", page.Props{"a": 1})
	})

	return r, seen
}

// hdrAssetNonces returns the nonce of every asset tag in body, failing when an
// asset tag has none or there is no asset tag.
func hdrAssetNonces(t *testing.T, body string) []string {
	t.Helper()
	var nonces []string
	tags := regexp.MustCompile(`<(script|link)\s[^>]*>`).FindAllString(body, -1)
	for _, tag := range tags {
		if !strings.Contains(tag, " src=") && !strings.Contains(tag, " href=") {
			continue
		}

		m := hdrNonceAttrRe.FindStringSubmatch(tag)
		if m == nil {
			t.Errorf("asset tag %s has no nonce", tag)
			continue
		}

		nonces = append(nonces, m[1])
	}

	if len(nonces) == 0 {
		t.Fatalf("no asset tag in %q", body)
	}

	return nonces
}

// TestPageUsesWebNonce checks an engine without Config.Nonce puts web's nonce
// on its asset tags, and an engine with its own Nonce keeps its own.
func TestPageUsesWebNonce(t *testing.T) {
	t.Run("web nonce", func(t *testing.T) {
		r, seen := hdrPageRouter(t, page.Config{})

		// Two requests: each page carries its own response's nonce.
		var last string
		for range 2 {
			rec := hdrServe(r, http.MethodGet, "/")
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %q", rec.Code, rec.Body.String())
			}

			n := hdrCheckDefaults(t, rec)
			if *seen != n {
				t.Errorf("handler Nonce %q, policy nonce %q", *seen, n)
			}

			for _, got := range hdrAssetNonces(t, rec.Body.String()) {
				if got != n {
					t.Errorf("asset tag nonce %q, want %q", got, n)
				}
			}

			if n == last {
				t.Errorf("nonce %q repeated", n)
			}

			last = n
		}
	})

	t.Run("own nonce", func(t *testing.T) {
		const own = "b3duTm9uY2VWYWx1ZQ=="
		r, _ := hdrPageRouter(t, page.Config{Nonce: func(*http.Request) string { return own }})

		rec := hdrServe(r, http.MethodGet, "/")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %q", rec.Code, rec.Body.String())
		}

		webNonce := hdrCheckDefaults(t, rec)
		for _, got := range hdrAssetNonces(t, rec.Body.String()) {
			if got != own {
				t.Errorf("asset tag nonce %q, want the engine's own %q (web's is %q)", got, own, webNonce)
			}
		}
	})

	t.Run("no nonce in policy", func(t *testing.T) {
		r, _ := hdrPageRouter(t, page.Config{})
		h := web.DefaultHeaders()
		h.ContentSecurityPolicy = "default-src 'self'"
		r.SetHeaders(h)

		rec := hdrServe(r, http.MethodGet, "/")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %q", rec.Code, rec.Body.String())
		}

		if m := hdrNonceAttrRe.FindString(rec.Body.String()); m != "" {
			t.Errorf("page has %s, want no nonce attribute", m)
		}
	})
}

// TestNonceConcurrent checks 64 requests at once each get their own nonce,
// the same in the policy and in the handler.
func TestNonceConcurrent(t *testing.T) {
	r := hdrRouter(t)
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		_, err := io.WriteString(w, web.Nonce(req.Context()))
		return err
	})

	// Start every request together.
	const n = 64
	recs := make([]*httptest.ResponseRecorder, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			recs[i] = hdrServe(r, http.MethodGet, "/")
		})
	}

	close(start)
	wg.Wait()

	// Each response's policy nonce is the one its handler saw, and all differ.
	seen := make(map[string]bool, n)
	for i, rec := range recs {
		nonce := hdrCSPNonce(t, rec.Header().Get("Content-Security-Policy"))
		hdrCheckNonce(t, nonce)
		if got := rec.Body.String(); got != nonce {
			t.Errorf("request %d: handler Nonce %q, policy nonce %q", i, got, nonce)
		}

		if seen[nonce] {
			t.Errorf("request %d: nonce %q repeated", i, nonce)
		}

		seen[nonce] = true
	}
}
