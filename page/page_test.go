package page

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.vel.build/velocity/internal/jsonwire"
	"go.vel.build/velocity/internal/localpath"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// root is a small root page for tests.
const root = `<!DOCTYPE html><html><head>{{.Assets}}</head><body>{{.Page}}</body></html>`

// newEngine returns an engine from cfg, with root when cfg has none.
// metaJSON is a Bun metafile: entry resources/js/app.tsx imports CSS, a
// shared chunk and a lazy chunk, and admin.ts shares the chunk.
const metaJSON = `{"outputs": {
	"./app-vqjf04m1.js": {
		"imports": [
			{"path": "./chunks/lazy-s4tyev8f.js", "kind": "dynamic-import"},
			{"path": "./chunks/app-arrmkdt6.js", "kind": "import-statement"}
		],
		"entryPoint": "resources/js/app.tsx",
		"cssBundle": "./app-zbdka33z.css"
	},
	"./chunks/app-arrmkdt6.js": {"imports": []},
	"./admin-esjp0ypc.js": {
		"imports": [{"path": "./chunks/app-arrmkdt6.js", "kind": "import-statement"}],
		"entryPoint": "resources/js/admin.ts"
	},
	"./chunks/lazy-s4tyev8f.js": {
		"imports": [{"path": "./chunks/app-arrmkdt6.js", "kind": "import-statement"}],
		"entryPoint": "resources/js/lazy.ts"
	},
	"./app-zbdka33z.css": {"imports": [], "entryPoint": "resources/js/app.tsx"}
}}`

// meta writes metaJSON to a temp file and returns its path.
func meta(t testing.TB) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(path, []byte(metaJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func newEngine(t testing.TB, cfg Config) *Engine {
	t.Helper()

	if cfg.Root == "" {
		cfg.Root = root
	}

	e, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return e
}

// inertia returns a GET Inertia request for target with the engine's version.
func inertia(e *Engine, target string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set(headerInertia, "true")
	r.Header.Set(headerVersion, e.version)

	return r
}

// pageObject is the decoded page object.
type pageObject struct {
	Component string         `json:"component"`
	Props     map[string]any `json:"props"`
	URL       string         `json:"url"`
	Version   string         `json:"version"`
}

// decode decodes the page object in a JSON body.
func decode(t *testing.T, body string) pageObject {
	t.Helper()

	var pg pageObject
	if err := jsonwire.Unmarshal([]byte(body), &pg); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}

	return pg
}

// scriptJSON returns the content of the page object's script element.
func scriptJSON(t *testing.T, body string) string {
	t.Helper()

	const open = `type="application/json">`
	_, rest, ok := strings.Cut(body, open)
	if !ok {
		t.Fatalf("no page script in %q", body)
	}

	text, _, ok := strings.Cut(rest, "</script>")
	if !ok {
		t.Fatalf("page script not closed in %q", body)
	}

	return text
}

func TestNewRoot(t *testing.T) {
	tests := []struct {
		name, root string
	}{
		{"empty", ""},
		{"no page", `<head>{{.Assets}}</head>`},
		{"no assets", `<body>{{.Page}}</body>`},
		{"page twice", `{{.Assets}}{{.Page}}{{.Page}}`},
		{"assets twice", `{{.Assets}}{{.Assets}}{{.Page}}`},
		{"page in attribute", `{{.Assets}}<div title="{{.Page}}"></div>`},
		{"page in script", `{{.Assets}}<script>var p = {{.Page}}</script>`},
		{"page in textarea", `{{.Assets}}<textarea>{{.Page}}</textarea>`},
		{"assets in style", `<style>{{.Assets}}</style>{{.Page}}`},
		{"bad template", `{{.Assets}{{.Page}}`},
		{"unknown field", `{{.Assets}}{{.Page}}{{.Title}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A root with tt.root alone would get the default; use a space.
			cfg := Config{Root: tt.root}
			if _, err := New(cfg); err == nil {
				t.Fatalf("New(%q) = nil error", tt.root)
			}
		})
	}
}

func TestNewManifest(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{"no entry", Config{Manifest: meta(t)}},
		{"unknown entry", Config{Manifest: meta(t), Entry: "resources/js/nope.tsx"}},
		{"missing file", Config{Manifest: filepath.Join(t.TempDir(), "nope.json"), Entry: "resources/js/app.tsx"}},
		{"bad version", Config{Version: "1\r\nX-Evil: 1"}},
		{"bad shared", Config{Shared: Props{"c": make(chan int)}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.Root = root
			if _, err := New(tt.cfg); err == nil {
				t.Fatal("New = nil error")
			}
		})
	}
}

func TestVersion(t *testing.T) {
	// No manifest and no version means "1".
	if got := newEngine(t, Config{}).version; got != "1" {
		t.Errorf("version = %q, want 1", got)
	}

	// A manifest gives a hash of it.
	e := newEngine(t, Config{Manifest: meta(t), Entry: "resources/js/app.tsx"})
	if len(e.version) != 32 {
		t.Errorf("version = %q, want 32 hex digits", e.version)
	}

	// Version wins.
	e = newEngine(t, Config{Manifest: meta(t), Entry: "resources/js/app.tsx", Version: "v9"})
	if e.version != "v9" {
		t.Errorf("version = %q, want v9", e.version)
	}
}

func TestRenderHTML(t *testing.T) {
	e := newEngine(t, Config{
		Manifest:  meta(t),
		Entry:     "resources/js/app.tsx",
		AssetsURL: "/build/",
		Version:   "v1",
		RootID:    "root",
	})

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/users?page=2", nil)
	if err := e.Render(w, r, "Users/Index", Props{"count": 2}); err != nil {
		t.Fatal(err)
	}

	want := `<!DOCTYPE html><html><head>` +
		`<link rel="stylesheet" href="/build/app-zbdka33z.css">` + "\n" +
		`<link rel="modulepreload" href="/build/chunks/app-arrmkdt6.js">` + "\n" +
		`<script type="module" src="/build/app-vqjf04m1.js"></script>` +
		`</head><body>` +
		`<script data-page="root" type="application/json">` +
		`{"component":"Users/Index","props":{"count":2},"url":"/users?page=2","version":"v1"}` +
		`</script><div id="root"></div></body></html>`
	if got := w.Body.String(); got != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}

	if got := w.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}

	if got := w.Header().Get("Vary"); got != "X-Inertia" {
		t.Errorf("Vary = %q", got)
	}
}

// TestRenderStatus checks that RenderStatus answers a first visit and an
// Inertia visit with its status and the page, and refuses a status that
// cannot carry a page before it writes anything.
func TestRenderStatus(t *testing.T) {
	e := newEngine(t, Config{Version: "v1"})

	// A first visit gets the HTML page with the status.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/users/7/edit", nil)
	if err := e.RenderStatus(w, r, http.StatusForbidden, "Errors/Forbidden", Props{"back": "/users/7"}); err != nil {
		t.Fatal(err)
	}

	if w.Code != http.StatusForbidden || w.Header().Get("Content-Type") != "text/html; charset=utf-8" || !strings.Contains(w.Body.String(), `"component":"Errors/Forbidden"`) {
		t.Errorf("first visit = %d %q %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}

	// An Inertia visit gets the page object with the status and its headers.
	w = httptest.NewRecorder()
	if err := e.RenderStatus(w, inertia(e, "/users/7/edit"), http.StatusNotFound, "Errors/NotFound", Props{}); err != nil {
		t.Fatal(err)
	}

	if w.Code != http.StatusNotFound || w.Header().Get("X-Inertia") != "true" || decode(t, w.Body.String()).Component != "Errors/NotFound" {
		t.Errorf("Inertia visit = %d %q %s", w.Code, w.Header().Get("X-Inertia"), w.Body)
	}

	// A success status other than 200 passes too.
	w = httptest.NewRecorder()
	if err := e.RenderStatus(w, inertia(e, "/users"), http.StatusCreated, "Users/Show", Props{}); err != nil || w.Code != http.StatusCreated {
		t.Errorf("201 = %v, code %d", err, w.Code)
	}

	// A status that cannot carry a page is refused, and nothing is written.
	for _, status := range []int{0, 99, 100, 101, 204, 205, 301, 303, 399, 600} {
		w := httptest.NewRecorder()
		err := e.RenderStatus(w, inertia(e, "/users"), status, "Users/Index", Props{})
		if err == nil || err.Error() != fmt.Sprintf("page: status %d cannot carry a page", status) || w.Body.Len() != 0 || len(w.Header()) != 0 {
			t.Errorf("status %d = %v, body %q, header %v", status, err, w.Body, w.Header())
		}
	}
}

func TestRenderNonce(t *testing.T) {
	e := newEngine(t, Config{
		Manifest: meta(t),
		Entry:    "resources/js/app.tsx",
		Nonce:    func(r *http.Request) string { return r.Header.Get("N") },
	})

	// Every tag and the page script get the nonce.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("N", "abc+/123==")
	if err := e.Render(w, r, "Home", nil); err != nil {
		t.Fatal(err)
	}

	body := w.Body.String()
	if got := strings.Count(body, ` nonce="abc+/123=="`); got != 4 {
		t.Errorf("nonce count = %d, want 4 in %s", got, body)
	}

	// An empty nonce leaves the attribute out.
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	if err := e.Render(w, r, "Home", nil); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(w.Body.String(), "nonce") {
		t.Errorf("body has a nonce: %s", w.Body.String())
	}
}

// TestRenderWebNonce checks that without Config.Nonce a page served by web's
// router gets the nonce in the router's policy, on every tag and the script.
func TestRenderWebNonce(t *testing.T) {
	e := newEngine(t, Config{Manifest: meta(t), Entry: "resources/js/app.tsx"})
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	router, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	router.Handle("GET /", func(w http.ResponseWriter, r *http.Request) error {
		return e.Render(w, r, "Home", nil)
	})

	// Render through the router.
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))

	// The nonce in the policy is the one on the page.
	policy := w.Header().Get("Content-Security-Policy")
	_, rest, ok := strings.Cut(policy, "'nonce-")
	nonce, _, _ := strings.Cut(rest, "'")
	if !ok || len(nonce) != 24 {
		t.Fatalf("policy %q has no nonce", policy)
	}

	if got := strings.Count(w.Body.String(), ` nonce="`+nonce+`"`); got != 4 {
		t.Errorf("nonce count = %d, want 4 in %s", got, w.Body.String())
	}
}

func TestRenderNonceRefused(t *testing.T) {
	e := newEngine(t, Config{Nonce: func(*http.Request) string { return `x" onload="alert(1)` }})

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := e.Render(w, r, "Home", nil); err == nil {
		t.Fatal("Render = nil error")
	}

	if w.Body.Len() != 0 || len(w.Header()) != 0 {
		t.Errorf("wrote %v %q", w.Header(), w.Body.String())
	}
}

// evilJSON encodes itself as a string that would close a script element.
type evilJSON struct{}

// MarshalJSON returns the string unescaped.
func (evilJSON) MarshalJSON() ([]byte, error) {
	return []byte(`{"x":"</script><script>alert(1)</script>"}`), nil
}

// TestRenderXSS checks props can never close the script element they sit in.
func TestRenderXSS(t *testing.T) {
	e := newEngine(t, Config{Shared: Props{"s</script>": "</script><!--"}})

	evil := "</script><script>alert(1)</script><!-- \u2028\u2029 ' \" & > \x00 \xff"
	props := Props{
		"text":            evil,
		"</script><b>":    evil,
		"raw":             jsontext.Value(`"</script><!--\u2028"`),
		"marshaler":       evilJSON{},
		"nested":          map[string]any{"</SCRIPT>": []string{evil}},
		"always":          Always(evil),
		"lazy":            Lazy(func(context.Context) (any, error) { return evil, nil }),
		"<!--<script>":    1,
		"\u2028key\u2029": 2,
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/x?q=</script><script>alert(1)</script>", nil)
	if err := e.Render(w, r, "A</script><script>", props); err != nil {
		t.Fatal(err)
	}

	body := w.Body.String()
	text := scriptJSON(t, body)

	// Nothing in the JSON opens or closes a tag or a comment, or breaks a line.
	for _, bad := range []string{"<", ">", "\u2028", "\u2029"} {
		if strings.Contains(text, bad) {
			t.Errorf("page JSON has %q: %s", bad, text)
		}
	}

	// The body has the page script's </script> and nothing else.
	if got := strings.Count(strings.ToLower(body), "</script>"); got != 1 {
		t.Errorf("body has %d </script>, want 1: %s", got, body)
	}

	// The JSON still decodes to the props.
	pg := decode(t, text)
	if pg.Component != "A</script><script>" {
		t.Errorf("component = %q", pg.Component)
	}

	want := strings.ToValidUTF8(evil, "\ufffd")
	for _, name := range []string{"text", "</script><b>", "always", "lazy"} {
		if pg.Props[name] != want {
			t.Errorf("props[%q] = %q, want %q", name, pg.Props[name], want)
		}
	}

	if pg.Props["s</script>"] != "</script><!--" {
		t.Errorf("shared = %q", pg.Props["s</script>"])
	}

	if pg.URL != "/x?q=%3C/script%3E%3Cscript%3Ealert(1)%3C/script%3E" && !strings.HasPrefix(pg.URL, "/x?q=") {
		t.Errorf("url = %q", pg.URL)
	}
}

func TestAppendString(t *testing.T) {
	// appendString agrees with encoding/json on every case.
	for _, s := range []string{"", "plain", "a\"b\\c", "\n\r\t\b\f\x00\x1f", "<>&", "\u2028\u2029", "é漢🙂", "\xff\xfe", "a\xc3"} {
		want, _ := jsonwire.Marshal(s)
		if got := appendString(nil, s); string(got) != string(want) {
			t.Errorf("appendString(%q) = %s, want %s", s, got, want)
		}
	}
}

func TestRenderJSON(t *testing.T) {
	e := newEngine(t, Config{Version: "v1"})

	w := httptest.NewRecorder()
	w.Header().Set("Vary", "Origin")
	if err := e.Render(w, inertia(e, "/users/1"), "Users/Show", Props{"user": map[string]any{"id": 1}}); err != nil {
		t.Fatal(err)
	}

	want := `{"component":"Users/Show","props":{"user":{"id":1}},"url":"/users/1","version":"v1"}` + "\n"
	if got := w.Body.String(); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	h := w.Header()
	for k, v := range map[string]string{
		"Content-Type":           "application/json",
		"X-Inertia":              "true",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	} {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}

	if got := h.Values("Vary"); !reflect.DeepEqual(got, []string{"Origin", "X-Inertia"}) {
		t.Errorf("Vary = %q", got)
	}
}

func TestPartialReload(t *testing.T) {
	e := newEngine(t, Config{})

	var calls atomic.Int32
	count := func(v any) func(context.Context) (any, error) {
		return func(context.Context) (any, error) {
			calls.Add(1)
			return v, nil
		}
	}

	props := func() Props {
		return Props{
			"a":        1,
			"b":        2,
			"lazy":     Lazy(count("l")),
			"optional": Optional(count("o")),
			"always":   Always("x"),
		}
	}

	tests := []struct {
		name      string
		component string
		only      string
		except    string
		noInertia bool
		want      []string
		calls     int32
	}{
		{name: "full visit", want: []string{"a", "always", "b", "lazy"}, calls: 1},
		{name: "only", component: "C", only: "a", want: []string{"a", "always"}},
		{name: "only with spaces", component: "C", only: " a , lazy ,", want: []string{"a", "always", "lazy"}, calls: 1},
		{name: "only optional", component: "C", only: "optional", want: []string{"always", "optional"}, calls: 1},
		{name: "except", component: "C", except: "a,lazy", want: []string{"always", "b", "optional"}, calls: 1},
		{name: "except selects optional", component: "C", except: "a", want: []string{"always", "b", "lazy", "optional"}, calls: 2},
		{name: "except names optional", component: "C", except: "a,optional", want: []string{"always", "b", "lazy"}, calls: 1},
		{name: "only and except", component: "C", only: "a,b", except: "b", want: []string{"a", "always"}},
		{name: "always in except", component: "C", except: "always", want: []string{"a", "always", "b", "lazy", "optional"}, calls: 2},
		{name: "other component", component: "D", only: "a", want: []string{"a", "always", "b", "lazy"}, calls: 1},
		{name: "no names", component: "C", want: []string{"a", "always", "b", "lazy"}, calls: 1},
		{name: "not inertia", component: "C", only: "a", noInertia: true, want: []string{"a", "always", "b", "lazy"}, calls: 1},
		{name: "dotted name is not top level", component: "C", only: "a.b", want: []string{"always"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls.Store(0)

			r := inertia(e, "/c")
			if tt.noInertia {
				r.Header.Del(headerInertia)
			}

			if tt.component != "" {
				r.Header.Set(headerPartialComponent, tt.component)
			}

			if tt.only != "" {
				r.Header.Set(headerPartialData, tt.only)
			}

			if tt.except != "" {
				r.Header.Set(headerPartialExcept, tt.except)
			}

			w := httptest.NewRecorder()
			if err := e.Render(w, r, "C", props()); err != nil {
				t.Fatal(err)
			}

			body := w.Body.String()
			if tt.noInertia {
				body = scriptJSON(t, body)
			}

			var got []string
			for k := range decode(t, body).Props {
				got = append(got, k)
			}

			if !equalSet(got, tt.want) {
				t.Errorf("props = %v, want %v", got, tt.want)
			}

			if n := calls.Load(); n != tt.calls {
				t.Errorf("funcs called %d times, want %d", n, tt.calls)
			}
		})
	}
}

// equalSet reports whether a and b hold the same strings.
func equalSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	set := map[string]bool{}
	for _, s := range a {
		set[s] = true
	}

	for _, s := range b {
		if !set[s] {
			return false
		}
	}

	return true
}

// TestPartialCaps checks a partial header is read for at most maxNames names
// and maxNamesLen bytes.
func TestPartialCaps(t *testing.T) {
	// The name after the first maxNames is ignored.
	var list []string
	for i := range maxNames + 1 {
		list = append(list, fmt.Sprintf("p%d", i))
	}

	ns := parseNames(strings.Join(list, ","))
	if ns.n != maxNames || !ns.has("p63") || ns.has("p64") {
		t.Errorf("parseNames read %d names, has p63 %v, has p64 %v", ns.n, ns.has("p63"), ns.has("p64"))
	}

	// Bytes past maxNamesLen are ignored, and the name they cut is too.
	long := strings.Repeat("x", maxNamesLen-2) + ",target"
	if ns := parseNames(long); ns.n != 1 || ns.has("target") || ns.has("tar") {
		t.Errorf("parseNames(long) = %v", ns.v[:ns.n])
	}

	// A name that ends right at the cap is kept.
	exact := strings.Repeat("y", maxNamesLen-2) + ",a,b"
	if ns := parseNames(exact); !ns.has("a") || ns.has("b") {
		t.Errorf("parseNames(exact) = %v", ns.v[1:ns.n])
	}

	// A single name longer than the cap is ignored.
	if ns := parseNames(strings.Repeat("z", maxNamesLen+10)); ns.n != 0 {
		t.Errorf("parseNames(huge) read %d names", ns.n)
	}

	// A dotted name of up to 8 levels is kept, a deeper one is ignored.
	eight, nine := "a.b.c.d.e.f.g.h", "a.b.c.d.e.f.g.h.i"
	if ns := parseNames(eight + "," + nine + "," + strings.Repeat("x.", 1000) + "x"); ns.n != 1 || !ns.has(eight) {
		t.Errorf("parseNames(deep) = %v", ns.v[:ns.n])
	}

	// Over HTTP, a prop past the cap is not sent.
	e := newEngine(t, Config{})
	r := inertia(e, "/")
	r.Header.Set(headerPartialComponent, "C")
	r.Header.Set(headerPartialData, strings.Join(list, ","))

	w := httptest.NewRecorder()
	if err := e.Render(w, r, "C", Props{"p0": 0, "p64": 64}); err != nil {
		t.Fatal(err)
	}

	pg := decode(t, w.Body.String())
	if _, ok := pg.Props["p64"]; ok || pg.Props["p0"] == nil {
		t.Errorf("props = %v, want p0 alone", pg.Props)
	}
}

func TestSharedProps(t *testing.T) {
	var marshals atomic.Int32
	var perRequest atomic.Int32

	e := newEngine(t, Config{
		Shared: Props{
			"app":    "velocity",
			"name":   "shared",
			"count":  counter{&marshals},
			"always": Always("a"),
		},
		PerRequest: func(r *http.Request) (Props, error) {
			perRequest.Add(1)
			return Props{"name": "per-request", "user": r.Header.Get("U")}, nil
		},
	})

	for range 3 {
		r := inertia(e, "/")
		r.Header.Set("U", "ali")

		w := httptest.NewRecorder()
		if err := e.Render(w, r, "C", Props{"user": "page"}); err != nil {
			t.Fatal(err)
		}

		want := `{"component":"C","props":{"always":"a","app":"velocity","count":7,"name":"per-request","user":"page"},"url":"/","version":"1"}` + "\n"
		if got := w.Body.String(); got != want {
			t.Fatalf("body = %s, want %s", got, want)
		}
	}

	// Fixed shared props are encoded once, in New.
	if n := marshals.Load(); n != 1 {
		t.Errorf("shared prop encoded %d times, want 1", n)
	}

	if n := perRequest.Load(); n != 3 {
		t.Errorf("PerRequest called %d times, want 3", n)
	}

	// PerRequest is not called for a redirect.
	w := httptest.NewRecorder()
	if err := e.Redirect(w, inertia(e, "/"), "/x"); err != nil {
		t.Fatal(err)
	}

	if n := perRequest.Load(); n != 3 {
		t.Errorf("PerRequest called on redirect")
	}
}

// counter counts its encodings.
type counter struct{ n *atomic.Int32 }

// MarshalJSON counts the call.
func (c counter) MarshalJSON() ([]byte, error) {
	c.n.Add(1)
	return []byte("7"), nil
}

func TestRenderErrors(t *testing.T) {
	boom := problem.New(problem.Unavailable, "boom")

	tests := []struct {
		name  string
		cfg   Config
		props any
		comp  string
	}{
		{"per request", Config{PerRequest: func(*http.Request) (Props, error) { return nil, boom }}, nil, "C"},
		{"lazy", Config{}, Props{"x": Lazy(func(context.Context) (any, error) { return nil, boom })}, "C"},
		{"nil lazy", Config{}, Props{"x": Lazy(nil)}, "C"},
		{"bad value", Config{}, Props{"x": func() {}}, "C"},
		{"bad marshaler", Config{}, Props{"x": failing{}}, "C"},
		{"bad props type", Config{}, 42, "C"},
		{"empty component", Config{}, nil, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine(t, tt.cfg)

			for _, r := range []*http.Request{inertia(e, "/"), httptest.NewRequest(http.MethodGet, "/", nil)} {
				w := httptest.NewRecorder()
				err := e.Render(w, r, tt.comp, tt.props)
				if err == nil {
					t.Fatal("Render = nil error")
				}

				// Nothing is written, headers included.
				if w.Body.Len() != 0 || len(w.Header()) != 0 || w.Code != http.StatusOK {
					t.Errorf("wrote %d %v %q", w.Code, w.Header(), w.Body.String())
				}
			}
		})
	}

	// The cause stays in the chain, for the web package to answer with.
	e := newEngine(t, Config{})
	err := e.Render(httptest.NewRecorder(), inertia(e, "/"), "C", Props{"x": Lazy(func(context.Context) (any, error) { return nil, boom })})
	if !errors.Is(err, problem.Unavailable) {
		t.Errorf("err = %v, want problem.Unavailable in its chain", err)
	}
}

// failing fails to encode.
type failing struct{}

// MarshalJSON fails.
func (failing) MarshalJSON() ([]byte, error) { return nil, errors.New("no") }

// base is embedded in structProps.
type base struct {
	Title string `json:"title"`
	Shown int    `json:"shown"`
}

// structProps are struct props with each kind of field.
type structProps struct {
	base
	*extra
	Name     string `json:"name"`
	Shown    string `json:"shown"`
	Empty    string `json:"empty,omitempty"`
	Zero     int    `json:"zero,omitzero"`
	Skipped  string `json:"-"`
	Untagged int
	hidden   int
	Lazy     Prop `json:"lazy"`
	Optional Prop `json:"optional"`
	Nil      Prop `json:"nil"`
}

// extra is embedded by pointer in structProps.
type extra struct {
	More string `json:"more"`
}

func TestStructProps(t *testing.T) {
	e := newEngine(t, Config{})

	props := structProps{
		base:     base{Title: "t", Shown: 1},
		Name:     "n",
		Shown:    "outer",
		Skipped:  "s",
		Untagged: 3,
		hidden:   4,
		Lazy:     Lazy(func(context.Context) (any, error) { return "l", nil }),
		Optional: Optional(func(context.Context) (any, error) { return "o", nil }),
	}

	// A full visit gets each json field; a nil embedded pointer is skipped.
	for _, p := range []any{props, &props} {
		w := httptest.NewRecorder()
		if err := e.Render(w, inertia(e, "/"), "C", p); err != nil {
			t.Fatal(err)
		}

		want := `{"component":"C","props":{"Untagged":3,"lazy":"l","name":"n","nil":null,"shown":"outer","title":"t"},"url":"/","version":"1"}` + "\n"
		if got := w.Body.String(); got != want {
			t.Errorf("body = %s, want %s", got, want)
		}
	}

	// A partial reload picks fields by json name.
	props.extra = &extra{More: "m"}
	r := inertia(e, "/")
	r.Header.Set(headerPartialComponent, "C")
	r.Header.Set(headerPartialData, "optional,more")

	w := httptest.NewRecorder()
	if err := e.Render(w, r, "C", props); err != nil {
		t.Fatal(err)
	}

	want := `{"component":"C","props":{"more":"m","optional":"o"},"url":"/","version":"1"}` + "\n"
	if got := w.Body.String(); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	// A nil pointer is no props.
	w = httptest.NewRecorder()
	if err := e.Render(w, inertia(e, "/"), "C", (*structProps)(nil)); err != nil {
		t.Fatal(err)
	}
}

// redacted encodes itself without its secret.
type redacted struct {
	Name   string `json:"name"`
	Secret string `json:"secret"`
}

// MarshalJSON leaves the secret out.
func (r redacted) MarshalJSON() ([]byte, error) {
	return jsonwire.Marshal(map[string]string{"name": r.Name})
}

// redactedPtr encodes itself through a pointer method.
type redactedPtr struct{ Secret string }

// MarshalText leaves the secret out.
func (*redactedPtr) MarshalText() ([]byte, error) { return []byte("x"), nil }

// withRedacted gets MarshalJSON from its embedded field.
type withRedacted struct {
	redacted
	Extra string
}

// TestStructPropsEncodeThemselves checks a struct with its own encoding is
// refused, so its fields never leak past it.
func TestStructPropsEncodeThemselves(t *testing.T) {
	e := newEngine(t, Config{})

	for _, p := range []any{redacted{Secret: "s"}, &redacted{Secret: "s"}, redactedPtr{Secret: "s"}, withRedacted{Secret: "s"}} {
		w := httptest.NewRecorder()
		if err := e.Render(w, inertia(e, "/"), "C", p); err == nil {
			t.Errorf("Render(%T) = nil error", p)
		}

		if strings.Contains(w.Body.String(), "secret") || w.Body.Len() != 0 {
			t.Errorf("Render(%T) wrote %q", p, w.Body.String())
		}
	}

	// As a prop value, it encodes itself.
	w := httptest.NewRecorder()
	if err := e.Render(w, inertia(e, "/"), "C", Props{"u": redacted{Name: "n", Secret: "s"}}); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(w.Body.String(), `"s"`) {
		t.Errorf("secret sent: %s", w.Body.String())
	}
}

// left and right are embedded side by side in conflict.
type left struct {
	A string
	B string `json:"b"`
	C string
}

type right struct {
	A string
	B string
	C string `json:"C"`
}

// conflict has fields of the same name at one depth.
type conflict struct {
	left
	right
}

// TestStructPropsConflict checks same-depth names follow encoding/json:
// both untagged drop, one tagged wins.
func TestStructPropsConflict(t *testing.T) {
	e := newEngine(t, Config{})

	p := conflict{left{"la", "lb", "lc"}, right{"ra", "rb", "rc"}}
	w := httptest.NewRecorder()
	if err := e.Render(w, inertia(e, "/"), "C", p); err != nil {
		t.Fatal(err)
	}

	want, _ := jsonwire.Marshal(p)
	if got := decode(t, w.Body.String()).Props; fmt.Sprint(got) != fmt.Sprint(mustMap(t, want)) {
		t.Errorf("props = %v, want %s", got, want)
	}
}

// mustMap decodes a JSON object.
func mustMap(t *testing.T, b []byte) map[string]any {
	t.Helper()

	var m map[string]any
	if err := jsonwire.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}

	return m
}

func TestMiddleware(t *testing.T) {
	e := newEngine(t, Config{Version: "v2"})

	tests := []struct {
		name       string
		method     string
		inertia    bool
		version    string
		noVersion  bool
		handler    int
		wantStatus int
		wantCalled bool
	}{
		{name: "current version", method: "GET", inertia: true, version: "v2", handler: 200, wantStatus: 200, wantCalled: true},
		{name: "old version", method: "GET", inertia: true, version: "v1", wantStatus: 409},
		{name: "no version", method: "GET", inertia: true, noVersion: true, wantStatus: 409},
		{name: "old version on POST", method: "POST", inertia: true, version: "v1", handler: 200, wantStatus: 200, wantCalled: true},
		{name: "first visit", method: "GET", version: "v1", handler: 200, wantStatus: 200, wantCalled: true},
		{name: "PUT 302", method: "PUT", inertia: true, version: "v2", handler: 302, wantStatus: 303, wantCalled: true},
		{name: "PATCH 302", method: "PATCH", inertia: true, version: "v2", handler: 302, wantStatus: 303, wantCalled: true},
		{name: "DELETE 302", method: "DELETE", inertia: true, version: "v2", handler: 302, wantStatus: 303, wantCalled: true},
		{name: "DELETE 301", method: "DELETE", inertia: true, version: "v2", handler: 301, wantStatus: 301, wantCalled: true},
		{name: "POST 302", method: "POST", inertia: true, version: "v2", handler: 302, wantStatus: 302, wantCalled: true},
		{name: "GET 302", method: "GET", inertia: true, version: "v2", handler: 302, wantStatus: 302, wantCalled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			h := e.Middleware(func(w http.ResponseWriter, r *http.Request) error {
				called = true
				w.WriteHeader(tt.handler)

				return nil
			})

			r := httptest.NewRequest(tt.method, "/a?b=c", nil)
			if tt.inertia {
				r.Header.Set(headerInertia, "true")
			}

			if !tt.noVersion {
				r.Header.Set(headerVersion, tt.version)
			}

			w := httptest.NewRecorder()
			if err := h(w, r); err != nil {
				t.Fatal(err)
			}

			if w.Code != tt.wantStatus || called != tt.wantCalled {
				t.Errorf("status %d called %v, want %d %v", w.Code, called, tt.wantStatus, tt.wantCalled)
			}

			if got := w.Header().Values("Vary"); !reflect.DeepEqual(got, []string{"X-Inertia"}) {
				t.Errorf("Vary = %q", got)
			}

			if w.Code == http.StatusConflict {
				if got := w.Header().Get(headerLocation); got != "/a?b=c" {
					t.Errorf("X-Inertia-Location = %q", got)
				}

				if got := w.Header().Get(headerVersion); got != "v2" {
					t.Errorf("X-Inertia-Version = %q", got)
				}
			}
		})
	}
}

func TestMiddlewareVaryStar(t *testing.T) {
	e := newEngine(t, Config{})

	// A Vary of * already covers X-Inertia, so it stays alone.
	h := e.Middleware(func(w http.ResponseWriter, r *http.Request) error { return nil })
	w := httptest.NewRecorder()
	w.Header().Set("Vary", "*")
	if err := h(w, httptest.NewRequest(http.MethodGet, "/", nil)); err != nil {
		t.Fatal(err)
	}

	if got := w.Header().Values("Vary"); !reflect.DeepEqual(got, []string{"*"}) {
		t.Errorf("Vary = %q, want [*]", got)
	}
}

func TestMiddlewareKeepsWriter(t *testing.T) {
	e := newEngine(t, Config{})

	// The 303 writer still flushes, through http.ResponseController.
	h := e.Middleware(func(w http.ResponseWriter, r *http.Request) error {
		return http.NewResponseController(w).Flush()
	})

	r := httptest.NewRequest(http.MethodPut, "/", nil)
	w := httptest.NewRecorder()
	if err := h(w, r); err != nil {
		t.Fatal(err)
	}

	if !w.Flushed {
		t.Error("not flushed")
	}
}

// unwrapOnly is a middleware writer that has Unwrap but no Flush.
type unwrapOnly struct{ http.ResponseWriter }

// Unwrap returns the writer under it.
func (u unwrapOnly) Unwrap() http.ResponseWriter { return u.ResponseWriter }

func TestMiddlewareFlushesThroughUnwrap(t *testing.T) {
	e := newEngine(t, Config{})

	// The 303 writer flushes a writer under one that only unwraps.
	h := e.Middleware(func(w http.ResponseWriter, r *http.Request) error {
		w.(http.Flusher).Flush()
		return nil
	})

	w := httptest.NewRecorder()
	if err := h(unwrapOnly{w}, httptest.NewRequest(http.MethodPut, "/", nil)); err != nil {
		t.Fatal(err)
	}

	if !w.Flushed {
		t.Error("not flushed")
	}
}

func TestRedirect(t *testing.T) {
	e := newEngine(t, Config{})

	tests := []struct {
		method, path string
		want         int
	}{
		{"GET", "/", 302},
		{"POST", "/users/1?tab=a", 302},
		{"PUT", "/users/1", 303},
		{"PATCH", "/users/1", 303},
		{"DELETE", "/users", 303},
		{"GET", "/a/%2F%2Fevil.com", 302},
	}

	for _, tt := range tests {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(tt.method, "/", nil)
		if err := e.Redirect(w, r, tt.path); err != nil {
			t.Fatalf("Redirect(%q): %v", tt.path, err)
		}

		if w.Code != tt.want || w.Header().Get("Location") != tt.path {
			t.Errorf("%s Redirect(%q) = %d %q, want %d", tt.method, tt.path, w.Code, w.Header().Get("Location"), tt.want)
		}
	}
}

// refused are targets no redirect may send a client to.
var refused = []string{
	"",
	"users",
	"//evil.com",
	"///evil.com",
	"/\\evil.com",
	"\\\\evil.com",
	"/\\/evil.com",
	"https://evil.com",
	"https:evil.com",
	"javascript:alert(1)",
	"JavaScript:alert(1)",
	"data:text/html,<script>alert(1)</script>",
	"/a\r\nSet-Cookie: x=1",
	"/a\nb",
	"/a\rb",
	"/a\tb",
	"/a b",
	"/a\x00b",
	"/a\x7fb",
	"\t//evil.com",
	" /a",
	"/%2F%2Fevil.com",
	"/%2fevil.com",
	"/%5Cevil.com",
	"/%zz",
}

func TestRedirectRefused(t *testing.T) {
	e := newEngine(t, Config{})

	for _, path := range refused {
		w := httptest.NewRecorder()
		err := e.Redirect(w, httptest.NewRequest(http.MethodGet, "/", nil), path)
		if !errors.Is(err, errNotLocal) {
			t.Errorf("Redirect(%q) = %v, want errNotLocal", path, err)
		}

		if len(w.Header()) != 0 || w.Code != http.StatusOK || w.Body.Len() != 0 {
			t.Errorf("Redirect(%q) wrote %d %v", path, w.Code, w.Header())
		}
	}
}

func TestRedirectFragment(t *testing.T) {
	e := newEngine(t, Config{})

	// An Inertia visit gets 409 with X-Inertia-Redirect.
	w := httptest.NewRecorder()
	if err := e.Redirect(w, inertia(e, "/"), "/docs#install"); err != nil {
		t.Fatal(err)
	}

	if w.Code != http.StatusConflict || w.Header().Get(headerRedirect) != "/docs#install" || w.Header().Get("Location") != "" {
		t.Errorf("got %d %v", w.Code, w.Header())
	}

	// A prefetch and a first visit get a plain redirect.
	pre := inertia(e, "/")
	pre.Header.Set("Purpose", "prefetch")
	for _, r := range []*http.Request{pre, httptest.NewRequest(http.MethodGet, "/", nil)} {
		w := httptest.NewRecorder()
		if err := e.Redirect(w, r, "/docs#install"); err != nil {
			t.Fatal(err)
		}

		if w.Code != http.StatusFound || w.Header().Get("Location") != "/docs#install" {
			t.Errorf("got %d %v", w.Code, w.Header())
		}
	}
}

func TestLocation(t *testing.T) {
	e := newEngine(t, Config{AllowedHosts: []string{"pay.example.com", "Auth.Example.com:8443"}})

	allowed := []string{
		"/dashboard",
		"https://app.test/x",
		"http://APP.test/x",
		"https://pay.example.com/checkout?id=1",
		"https://pay.example.com:444/x",
		"https://auth.example.com:8443/login",
	}

	for _, target := range allowed {
		// An Inertia visit gets 409 with X-Inertia-Location.
		r := inertia(e, "/")
		r.Host = "app.test"

		w := httptest.NewRecorder()
		if err := e.Location(w, r, target); err != nil {
			t.Fatalf("Location(%q): %v", target, err)
		}

		if w.Code != http.StatusConflict || w.Header().Get(headerLocation) != target {
			t.Errorf("Location(%q) = %d %v", target, w.Code, w.Header())
		}

		// A first visit gets a redirect.
		r = httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = "app.test"

		w = httptest.NewRecorder()
		if err := e.Location(w, r, target); err != nil {
			t.Fatal(err)
		}

		if w.Code != http.StatusFound || w.Header().Get("Location") != target {
			t.Errorf("Location(%q) = %d %v", target, w.Code, w.Header())
		}
	}

	notAllowed := append([]string{
		"https://evil.com/",
		"https://app.test.evil.com/",
		"https://evil.com/?https://app.test",
		"https://app.test@evil.com/",
		"https://user:pass@app.test/",
		"https://auth.example.com:9999/",
		"ftp://app.test/",
		"//app.test/",
		"https:/app.test",
		"https://app.test\\@evil.com/",
		"https://app.test/\r\nX: 1",
		"https://app.test/\u2028",
	}, refused...)

	for _, target := range notAllowed {
		r := inertia(e, "/")
		r.Host = "app.test"

		w := httptest.NewRecorder()
		if err := e.Location(w, r, target); !errors.Is(err, errNotAllowed) {
			t.Errorf("Location(%q) = %v, want errNotAllowed", target, err)
		}

		if len(w.Header()) != 0 || w.Code != http.StatusOK {
			t.Errorf("Location(%q) wrote %d %v", target, w.Code, w.Header())
		}
	}
}

func TestBack(t *testing.T) {
	e := newEngine(t, Config{})

	tests := []struct {
		referer, want string
	}{
		{"https://app.test/users?page=2", "/users?page=2"},
		{"http://APP.TEST/a#frag", "/a"},
		{"https://app.test", "/"},
		{"", "/home"},
		{"/relative", "/home"},
		{"https://evil.com/users", "/home"},
		{"https://app.test.evil.com/", "/home"},
		{"https://app.test//evil.com/", "/home"},
		{"https://app.test/\\evil.com", "/home"},
		{"https://user@app.test/x", "/home"},
		{"javascript:alert(1)", "/home"},
		{"https://app.test/a\r\nX: 1", "/home"},
	}

	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = "app.test"
		if tt.referer != "" {
			r.Header["Referer"] = []string{tt.referer}
		}

		w := httptest.NewRecorder()
		if err := e.Back(w, r, "/home"); err != nil {
			t.Fatalf("Back(%q): %v", tt.referer, err)
		}

		if got := w.Header().Get("Location"); got != tt.want || w.Code != http.StatusFound {
			t.Errorf("Back with Referer %q = %d %q, want %q", tt.referer, w.Code, got, tt.want)
		}
	}

	// A bad fallback is refused.
	w := httptest.NewRecorder()
	if err := e.Back(w, httptest.NewRequest(http.MethodGet, "/", nil), "https://evil.com"); !errors.Is(err, errNotLocal) {
		t.Errorf("Back with bad fallback = %v", err)
	}
}

// TestNoControlBytesInHeaders checks no header a response sends has a
// control byte, whatever the request carries.
func TestNoControlBytesInHeaders(t *testing.T) {
	e := newEngine(t, Config{})

	check := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()

		for k, vs := range w.Header() {
			for _, v := range vs {
				if !validHeader(v) {
					t.Errorf("%s: header %s = %q", name, k, v)
				}
			}
		}
	}

	evil := "/a\r\nSet-Cookie: x=1"

	// Version mismatch on a URL with escaped control bytes.
	r := inertia(e, "/a%0d%0aSet-Cookie:%20x=1")
	r.Header.Set(headerVersion, "old")
	r.URL.RawQuery = "q=\r\nX: 1"

	w := httptest.NewRecorder()
	if err := e.Middleware(func(http.ResponseWriter, *http.Request) error { return nil })(w, r); err != nil {
		t.Fatal(err)
	}

	if w.Code != http.StatusConflict {
		t.Fatalf("status %d", w.Code)
	}

	if got := w.Header().Get(headerLocation); got != "/" {
		t.Errorf("X-Inertia-Location = %q, want /", got)
	}

	check("version", w)

	// A stale visit to a path that looks like another host gets a local path.
	for _, path := range []string{"//evil.com/x", "///evil.com", "/\\evil.com"} {
		r := inertia(e, "/")
		r.URL.Path = path
		r.Header.Set(headerVersion, "old")

		w := httptest.NewRecorder()
		if err := e.Middleware(func(http.ResponseWriter, *http.Request) error { return nil })(w, r); err != nil {
			t.Fatal(err)
		}

		if got := w.Header().Get(headerLocation); !localpath.OK(got) {
			t.Errorf("X-Inertia-Location for %q = %q, want a local path", path, got)
		}
	}

	// Redirect, Location and Back with control bytes.
	for _, f := range []func(w http.ResponseWriter, r *http.Request) error{
		func(w http.ResponseWriter, r *http.Request) error { return e.Redirect(w, r, evil) },
		func(w http.ResponseWriter, r *http.Request) error { return e.Location(w, r, evil) },
		func(w http.ResponseWriter, r *http.Request) error {
			return e.Location(w, r, "https://example.com"+evil)
		},
		func(w http.ResponseWriter, r *http.Request) error {
			r.Header["Referer"] = []string{"https://example.com" + evil}
			return e.Back(w, r, "/")
		},
	} {
		w := httptest.NewRecorder()
		f(w, inertia(e, "/"))
		check("redirect", w)
	}
}

// TestConcurrentRender renders from many goroutines, for the race detector.
func TestConcurrentRender(t *testing.T) {
	e := newEngine(t, Config{
		Manifest:   meta(t),
		Entry:      "resources/js/app.tsx",
		Shared:     Props{"app": "v"},
		PerRequest: func(*http.Request) (Props, error) { return Props{"n": 1}, nil },
		Nonce:      func(*http.Request) string { return "n0nce" },
	})

	var wg sync.WaitGroup
	errs := make([]error, 32)
	for i := range errs {
		wg.Go(func() {
			for range 20 {
				r := httptest.NewRequest(http.MethodGet, "/", nil)
				if i%2 == 0 {
					r = inertia(e, "/")
				}

				w := httptest.NewRecorder()
				if err := e.Render(w, r, "C", structProps{Name: fmt.Sprint(i)}); err != nil {
					errs[i] = err
					return
				}

				if !strings.Contains(w.Body.String(), fmt.Sprintf(`"name":"%d"`, i)) {
					errs[i] = fmt.Errorf("body %s lacks name %d", w.Body.String(), i)
					return
				}
			}
		})
	}

	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// TestWithRouter runs the engine behind a web.Router: a Render error becomes
// the router's error response, and a 302 after PUT becomes 303.
func TestWithRouter(t *testing.T) {
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	e := newEngine(t, Config{})
	rt, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	rt.Use(e.Middleware)
	rt.Handle("GET /fail", func(w http.ResponseWriter, r *http.Request) error {
		return e.Render(w, r, "C", Props{"x": Lazy(func(context.Context) (any, error) {
			return nil, problem.New(problem.NotFound, "no user")
		})})
	})
	rt.Handle("PUT /save", func(w http.ResponseWriter, r *http.Request) error {
		http.Redirect(w, r, "/done", http.StatusFound)
		return nil
	})

	// A failed render answers with the router's problem response.
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, inertia(e, "/fail"))
	if w.Code != http.StatusNotFound || w.Header().Get(headerInertia) != "" || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Errorf("fail = %d %v", w.Code, w.Header())
	}

	// A 302 after PUT reaches the client as 303.
	r := httptest.NewRequest(http.MethodPut, "/save", nil)
	r.Header.Set(headerInertia, "true")

	w = httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/done" {
		t.Errorf("save = %d %v", w.Code, w.Header())
	}
}

// dotUser is a struct prop with nested json names.
type dotUser struct {
	Name     string   `json:"name"`
	Email    string   `json:"email"`
	Password string   `json:"-"`
	Team     dotTeam  `json:"team"`
	Seen     selfJSON `json:"seen"`
}

// dotTeam is a struct nested in dotUser.
type dotTeam struct {
	ID   int    `json:"id"`
	Role string `json:"role"`
}

// selfJSON encodes itself as one string, hiding its fields.
type selfJSON struct{ Secret string }

// MarshalJSON encodes s as a fixed string.
func (selfJSON) MarshalJSON() ([]byte, error) { return []byte(`"hidden"`), nil }

// TestPartialDotted checks dotted names in X-Inertia-Partial-Data and
// X-Inertia-Partial-Except select and leave out nested keys of maps and
// struct props by json name, and that props left out are never computed.
func TestPartialDotted(t *testing.T) {
	e := newEngine(t, Config{Shared: Props{"app": map[string]any{"name": "Velocity", "env": "prod"}}})

	var calls atomic.Int32
	count := func(v any) func(context.Context) (any, error) {
		return func(context.Context) (any, error) {
			calls.Add(1)
			return v, nil
		}
	}

	props := func() Props {
		return Props{
			"auth":     map[string]any{"user": dotUser{Name: "ada", Email: "a@x", Password: "hunter2", Team: dotTeam{ID: 7, Role: "<admin>"}, Seen: selfJSON{Secret: "s3"}}, "token": "t"},
			"list":     []int{1, 2},
			"lazy":     Lazy(count(map[string]any{"a": 1, "b": 2})),
			"optional": Optional(count(map[string]any{"a": 1, "b": 2})),
			"always":   Always(map[string]any{"a": 1, "b": 2}),
		}
	}

	tests := []struct {
		name   string
		only   string
		except string
		want   string
		calls  int32
	}{
		{
			name: "only nested key",
			only: "auth.user.name",
			want: `{"always":{"a":1,"b":2},"auth":{"user":{"name":"ada"}}}`,
		},
		{
			name: "only struct by json name",
			only: "auth.user.team",
			want: `{"always":{"a":1,"b":2},"auth":{"user":{"team":{"id":7,"role":"\u003cadmin\u003e"}}}}`,
		},
		{
			name: "only two keys and a whole prop",
			only: "auth.token,auth.user.team.id,app",
			want: `{"always":{"a":1,"b":2},"app":{"env":"prod","name":"Velocity"},"auth":{"token":"t","user":{"team":{"id":7}}}}`,
		},
		{
			name: "whole name wins over its dotted names",
			only: "auth.user.name,auth",
			want: `{"always":{"a":1,"b":2},"auth":{"token":"t","user":{"name":"ada","email":"a@x","team":{"id":7,"role":"\u003cadmin\u003e"},"seen":"hidden"}}}`,
		},
		{
			name: "only into shared",
			only: "app.env",
			want: `{"always":{"a":1,"b":2},"app":{"env":"prod"}}`,
		},
		{
			name:  "only into lazy and optional",
			only:  "lazy.a,optional.b",
			want:  `{"always":{"a":1,"b":2},"lazy":{"a":1},"optional":{"b":2}}`,
			calls: 2,
		},
		{
			name: "only a missing key drops the prop",
			only: "auth.nope,list.0",
			want: `{"always":{"a":1,"b":2}}`,
		},
		{
			name: "only under a missing key keeps the rest",
			only: "auth.nope.x,auth.token",
			want: `{"always":{"a":1,"b":2},"auth":{"token":"t"}}`,
		},
		{
			name: "nested whole name wins over its dotted names",
			only: "auth.user,auth.user.name",
			want: `{"always":{"a":1,"b":2},"auth":{"user":{"name":"ada","email":"a@x","team":{"id":7,"role":"\u003cadmin\u003e"},"seen":"hidden"}}}`,
		},
		{
			name: "only never reads a hidden field",
			only: "auth.user.Password,auth.user.seen.Secret",
			want: `{"always":{"a":1,"b":2}}`,
		},
		{
			name: "always ignores dotted names",
			only: "always.a",
			want: `{"always":{"a":1,"b":2}}`,
		},
		{
			name:   "except nested key",
			except: "auth.user,app.env,lazy,optional",
			want:   `{"always":{"a":1,"b":2},"app":{"name":"Velocity"},"auth":{"token":"t"},"list":[1,2]}`,
		},
		{
			name:   "except into lazy and optional",
			except: "auth,app,list,lazy.a,optional.b",
			want:   `{"always":{"a":1,"b":2},"lazy":{"b":2},"optional":{"a":1}}`,
			calls:  2,
		},
		{
			name:   "except under a missing key leaves the prop",
			except: "auth.nope.x,app,lazy,optional,list",
			want:   `{"always":{"a":1,"b":2},"auth":{"token":"t","user":{"name":"ada","email":"a@x","team":{"id":7,"role":"\u003cadmin\u003e"},"seen":"hidden"}}}`,
		},
		{
			name:   "except a nested whole name wins over its dotted names",
			except: "auth.user,auth.user.name,app,lazy,optional,list",
			want:   `{"always":{"a":1,"b":2},"auth":{"token":"t"}}`,
		},
		{
			name:   "except into a value that is not an object",
			except: "auth,app,lazy,optional,list.0,always.a",
			want:   `{"always":{"a":1,"b":2},"list":[1,2]}`,
		},
		{
			name:   "only then except",
			only:   "auth",
			except: "auth.user.team,auth.token",
			want:   `{"always":{"a":1,"b":2},"auth":{"user":{"email":"a@x","name":"ada","seen":"hidden"}}}`,
		},
		{
			name:   "except a whole prop wins over only",
			only:   "auth.user.name",
			except: "auth",
			want:   `{"always":{"a":1,"b":2}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls.Store(0)

			// Render a partial reload.
			r := inertia(e, "/c")
			r.Header.Set(headerPartialComponent, "C")
			if tt.only != "" {
				r.Header.Set(headerPartialData, tt.only)
			}

			if tt.except != "" {
				r.Header.Set(headerPartialExcept, tt.except)
			}

			w := httptest.NewRecorder()
			if err := e.Render(w, r, "C", props()); err != nil {
				t.Fatal(err)
			}

			// Compare the props as sent.
			var pg struct {
				Props jsontext.Value `json:"props"`
			}

			if err := jsonwire.Unmarshal(w.Body.Bytes(), &pg); err != nil {
				t.Fatalf("decode %q: %v", w.Body.String(), err)
			}

			if got := string(pg.Props); got != tt.want {
				t.Errorf("props = %s\nwant    %s", got, tt.want)
			}

			if strings.Contains(w.Body.String(), "hunter2") || strings.Contains(w.Body.String(), "s3") {
				t.Errorf("a hidden field was sent: %s", w.Body.String())
			}

			if n := calls.Load(); n != tt.calls {
				t.Errorf("funcs called %d times, want %d", n, tt.calls)
			}
		})
	}
}

// TestPartialDottedHTML checks a pruned prop stays escaped for the root
// page's script element: dotted names apply only to Inertia visits, so the
// first visit sends every prop whole.
func TestPartialDottedHTML(t *testing.T) {
	e := newEngine(t, Config{})

	// A first visit with partial headers gets the whole prop.
	r := httptest.NewRequest(http.MethodGet, "/c", nil)
	r.Header.Set(headerPartialComponent, "C")
	r.Header.Set(headerPartialData, "auth.user")

	w := httptest.NewRecorder()
	if err := e.Render(w, r, "C", Props{"auth": map[string]any{"user": "</script>", "token": "t"}}); err != nil {
		t.Fatal(err)
	}

	body := w.Body.String()
	if strings.Contains(scriptJSON(t, body), "</script>") || !strings.Contains(body, `"token":"t"`) {
		t.Errorf("first visit body = %s", body)
	}

	// A partial reload keeps the escaping after it cuts the value.
	r = inertia(e, "/c")
	r.Header.Set(headerPartialComponent, "C")
	r.Header.Set(headerPartialData, "auth.user")

	w = httptest.NewRecorder()
	if err := e.Render(w, r, "C", Props{"auth": map[string]any{"user": "</script>\u2028", "token": "t"}}); err != nil {
		t.Fatal(err)
	}

	if got, want := w.Body.String(), `"props":{"auth":{"user":"\u003c/script\u003e\u2028"}}`; !strings.Contains(got, want) {
		t.Errorf("body = %s, want it to hold %s", got, want)
	}
}
