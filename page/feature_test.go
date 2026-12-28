package page_test

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/page"
	"go.vel.build/velocity/web"
)

// root is the root HTML page most tests use.
const root = `<!DOCTYPE html><html><head><meta charset="utf-8">{{.Assets}}</head><body>{{.Page}}</body></html>`

// fixtureJSON is a Bun metafile: entries resources/js/app.tsx and
// resources/js/admin.tsx share a chunk, app.tsx imports CSS and has a
// dynamic import.
const fixtureJSON = `{"outputs": {
	"./app-wv72w22e.js": {
		"imports": [
			{"path": "./Lazy-p1s3mnrv.js", "kind": "dynamic-import"},
			{"path": "./app-mewnn267.js", "kind": "import-statement"}
		],
		"entryPoint": "resources/js/app.tsx",
		"cssBundle": "./app-h2vdw3tp.css"
	},
	"./app-mewnn267.js": {"imports": []},
	"./admin-rmwt0qea.js": {
		"imports": [{"path": "./app-mewnn267.js", "kind": "import-statement"}],
		"entryPoint": "resources/js/admin.tsx"
	},
	"./Lazy-p1s3mnrv.js": {"imports": [], "entryPoint": "resources/js/pages/Lazy.ts"},
	"./app-h2vdw3tp.css": {"imports": [], "entryPoint": "resources/js/app.tsx"}
}}`

// fixture writes fixtureJSON to a temp file and returns its path.
func fixture(t testing.TB) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(path, []byte(fixtureJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// The files the fixture's app.tsx entry loads.
const (
	fixtureScript  = "app-wv72w22e.js"
	fixtureCSS     = "app-h2vdw3tp.css"
	fixtureShared  = "app-mewnn267.js"
	fixtureLazy    = "Lazy-p1s3mnrv.js"
	fixtureAdmin   = "admin-rmwt0qea.js"
	fixtureEntry   = "resources/js/app.tsx"
	testVersion    = "v-test"
	requestHost    = "example.com"
	inertiaHeader  = "X-Inertia"
	versionHeader  = "X-Inertia-Version"
	locationHeader = "X-Inertia-Location"
)

// pageObject is the Inertia page object.
type pageObject struct {
	Component  string         `json:"component"`
	Props      map[string]any `json:"props"`
	URL        string         `json:"url"`
	Version    string         `json:"version"`
	MergeProps []string       `json:"mergeProps"`
}

// newEngine builds an engine from cfg, filling Root and Version when empty.
func newEngine(t *testing.T, cfg page.Config) *page.Engine {
	t.Helper()

	if cfg.Root == "" {
		cfg.Root = root
	}

	if cfg.Version == "" && cfg.Manifest == "" {
		cfg.Version = testVersion
	}

	e, err := page.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return e
}

// newRouter returns a router with e's middleware and the given routes.
func newRouter(t *testing.T, e *page.Engine, routes map[string]web.Handler) *web.Router {
	t.Helper()
	r := testkit.Router(t)
	r.Use(e.Middleware)
	for pattern, h := range routes {
		r.Handle(pattern, h)
	}

	return r
}

// renderRoute returns a handler that renders component with props.
func renderRoute(e *page.Engine, component string, props func() any) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		return e.Render(w, r, component, props())
	}
}

// do sends one request through h and returns the recorded response.
func do(h http.Handler, method, target string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	maps.Copy(req.Header, header)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec
}

// inertia returns the headers of an Inertia visit with version v.
func inertia(v string) http.Header {
	return http.Header{
		inertiaHeader: {"true"},
		versionHeader: {v},
	}
}

// partial returns the headers of a partial reload of component.
func partial(v, component, only, except string) http.Header {
	h := inertia(v)
	h.Set("X-Inertia-Partial-Component", component)
	if only != "" {
		h.Set("X-Inertia-Partial-Data", only)
	}

	if except != "" {
		h.Set("X-Inertia-Partial-Except", except)
	}

	return h
}

// decodeJSON decodes an Inertia JSON response, failing on anything else.
func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) pageObject {
	t.Helper()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %q", rec.Code, rec.Body.String())
	}

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}

	var pg pageObject
	if err := json.Unmarshal(rec.Body.Bytes(), &pg); err != nil {
		t.Fatalf("decode page object: %v; body %q", err, rec.Body.String())
	}

	return pg
}

// tag is one start tag of an HTML document.
type tag struct {
	name  string
	attrs map[string]string
	// text is the raw text of a script or style element.
	text string
}

// parseTags returns the start tags of doc the way a browser tokenizes them:
// attribute values are unquoted and their character references decoded, and
// a script or style element runs to the first case-insensitive closing tag.
func parseTags(doc string) []tag {
	var tags []tag
	i := 0
	for i < len(doc) {
		// Find the next markup.
		j := strings.IndexByte(doc[i:], '<')
		if j < 0 {
			break
		}

		i += j

		// Skip comments.
		if strings.HasPrefix(doc[i:], "<!--") {
			end := strings.Index(doc[i+4:], "-->")
			if end < 0 {
				break
			}

			i += 4 + end + 3
			continue
		}

		// Skip anything that does not open an element.
		if i+1 >= len(doc) || !isLetter(doc[i+1]) {
			i++
			continue
		}

		t, next := parseTag(doc, i+1)
		i = next

		// Take the raw text of a script or style element.
		if t.name == "script" || t.name == "style" {
			end := strings.Index(strings.ToLower(doc[i:]), "</"+t.name)
			if end < 0 {
				end = len(doc) - i
			}

			t.text = doc[i : i+end]
			i += end
		}

		tags = append(tags, t)
	}

	return tags
}

// parseTag reads a start tag whose name starts at i and returns it and the
// index after its '>'.
func parseTag(doc string, i int) (tag, int) {
	// Read the name.
	start := i
	for i < len(doc) && !isSpace(doc[i]) && doc[i] != '>' && doc[i] != '/' {
		i++
	}

	t := tag{name: strings.ToLower(doc[start:i]), attrs: map[string]string{}}

	// Read the attributes.
	for i < len(doc) {
		for i < len(doc) && (isSpace(doc[i]) || doc[i] == '/') {
			i++
		}

		if i >= len(doc) {
			break
		}

		if doc[i] == '>' {
			return t, i + 1
		}

		nameStart := i
		for i < len(doc) && !isSpace(doc[i]) && doc[i] != '=' && doc[i] != '>' && doc[i] != '/' {
			i++
		}

		name := strings.ToLower(doc[nameStart:i])
		for i < len(doc) && isSpace(doc[i]) {
			i++
		}

		value := ""
		if i < len(doc) && doc[i] == '=' {
			i++
			for i < len(doc) && isSpace(doc[i]) {
				i++
			}

			switch {
			case i < len(doc) && (doc[i] == '"' || doc[i] == '\''):
				q := doc[i]
				end := strings.IndexByte(doc[i+1:], q)
				if end < 0 {
					end = len(doc) - i - 1
				}

				value = doc[i+1 : i+1+end]
				i += end + 2
			default:
				vs := i
				for i < len(doc) && !isSpace(doc[i]) && doc[i] != '>' {
					i++
				}

				value = doc[vs:i]
			}
		}

		if _, dup := t.attrs[name]; !dup {
			t.attrs[name] = html.UnescapeString(value)
		}
	}

	return t, len(doc)
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// pageScript returns the script element that holds the page object for the
// root element rootID, failing unless there is exactly one, and exactly one
// element with that id.
func pageScript(t *testing.T, doc, rootID string) tag {
	t.Helper()

	var scripts []tag
	roots := 0
	for _, tg := range parseTags(doc) {
		if tg.name == "script" && tg.attrs["data-page"] == rootID {
			scripts = append(scripts, tg)
		}

		if tg.attrs["id"] == rootID {
			roots++
		}
	}

	if len(scripts) != 1 {
		t.Fatalf("found %d <script data-page=%q> elements, want 1; doc %q", len(scripts), rootID, doc)
	}

	if roots != 1 {
		t.Fatalf("found %d elements with id %q, want 1; doc %q", roots, rootID, doc)
	}

	if ty := scripts[0].attrs["type"]; ty != "application/json" {
		t.Fatalf("page script type = %q, want application/json", ty)
	}

	return scripts[0]
}

// pageFromHTML returns the page object a browser reads from a first visit.
func pageFromHTML(t *testing.T, rec *httptest.ResponseRecorder, rootID string) pageObject {
	t.Helper()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %q", rec.Code, rec.Body.String())
	}

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}

	s := pageScript(t, rec.Body.String(), rootID)

	var pg pageObject
	if err := json.Unmarshal([]byte(s.text), &pg); err != nil {
		t.Fatalf("decode page object: %v; script text %q", err, s.text)
	}

	return pg
}

// normalize returns v as it reads back from JSON.
func normalize(t *testing.T, v any) map[string]any {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}

	return m
}

// varyTokens returns every token of the response's Vary headers.
func varyTokens(h http.Header) []string {
	var out []string
	for _, v := range h.Values("Vary") {
		for tok := range strings.SplitSeq(v, ",") {
			out = append(out, strings.ToLower(strings.TrimSpace(tok)))
		}
	}

	return out
}

// spyWriter is a ResponseWriter that records whether anything was written.
type spyWriter struct {
	header http.Header
	wrote  bool
}

func (s *spyWriter) Header() http.Header {
	if s.header == nil {
		s.header = http.Header{}
	}

	return s.header
}

func (s *spyWriter) Write(b []byte) (int, error) {
	s.wrote = true

	return len(b), nil
}

func (s *spyWriter) WriteHeader(int) { s.wrote = true }

// keys returns the sorted keys of m.
func keys(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}

// TestFirstVisitHTML checks a first visit gets the HTML page with the page
// object in the protocol's script element and the entry's asset tags.
func TestFirstVisitHTML(t *testing.T) {
	e := newEngine(t, page.Config{Manifest: fixture(t), Entry: fixtureEntry, AssetsURL: "/build", Version: testVersion})
	r := newRouter(t, e, map[string]web.Handler{
		"GET /users": renderRoute(e, "Users/Index", func() any { return page.Props{"users": []string{"ann", "bob"}, "n": 2} }),
	})

	// Visit without X-Inertia.
	rec := do(r, http.MethodGet, "/users?page=2", nil)
	pg := pageFromHTML(t, rec, "app")

	// Check the page object.
	if pg.Component != "Users/Index" || pg.URL != "/users?page=2" || pg.Version != testVersion {
		t.Errorf("page object = %+v", pg)
	}

	want := map[string]any{"users": []any{"ann", "bob"}, "n": float64(2)}
	for k, v := range want {
		if !reflect.DeepEqual(pg.Props[k], v) {
			t.Errorf("props[%q] = %v, want %v", k, pg.Props[k], v)
		}
	}

	// Check the protocol headers: no X-Inertia on HTML, Vary on both.
	if rec.Header().Get(inertiaHeader) != "" {
		t.Errorf("HTML response has X-Inertia header")
	}

	if !slices.Contains(varyTokens(rec.Header()), "x-inertia") {
		t.Errorf("Vary = %q, want X-Inertia", rec.Header().Values("Vary"))
	}

	// Check the asset tags.
	var scripts, styles, preloads []string
	for _, tg := range parseTags(rec.Body.String()) {
		switch {
		case tg.name == "script" && tg.attrs["src"] != "":
			if tg.attrs["type"] != "module" {
				t.Errorf("script %q type = %q, want module", tg.attrs["src"], tg.attrs["type"])
			}

			scripts = append(scripts, tg.attrs["src"])
		case tg.name == "link" && tg.attrs["rel"] == "stylesheet":
			styles = append(styles, tg.attrs["href"])
		case tg.name == "link" && tg.attrs["rel"] == "modulepreload":
			preloads = append(preloads, tg.attrs["href"])
		}
	}

	if !slices.Equal(scripts, []string{"/build/" + fixtureScript}) {
		t.Errorf("scripts = %q, want the entry script only", scripts)
	}

	if !slices.Equal(styles, []string{"/build/" + fixtureCSS}) {
		t.Errorf("stylesheets = %q", styles)
	}

	if !slices.Contains(preloads, "/build/"+fixtureShared) {
		t.Errorf("modulepreloads = %q, want the shared chunk", preloads)
	}

	for _, p := range preloads {
		if strings.HasSuffix(p, fixtureAdmin) || strings.HasSuffix(p, fixtureScript) {
			t.Errorf("modulepreload %q: another entry or the entry itself", p)
		}
	}

	// The asset tags go where {{.Assets}} is: in the head.
	body := rec.Body.String()
	if head := body[:strings.Index(body, "</head>")]; !strings.Contains(head, fixtureScript) || strings.Contains(head, `data-page=`) {
		t.Errorf("head = %q, want the asset tags and not the page", head)
	}
}

// TestAssetsURL checks AssetsURL is joined to the built file names, and
// empty means "/".
func TestAssetsURL(t *testing.T) {
	for _, tc := range []struct{ assets, want string }{
		{"", "/" + fixtureScript},
		{"/", "/" + fixtureScript},
		{"/build", "/build/" + fixtureScript},
		{"/build/", "/build/" + fixtureScript},
		{"/static/js", "/static/js/" + fixtureScript},
	} {
		t.Run(tc.assets, func(t *testing.T) {
			e := newEngine(t, page.Config{Manifest: fixture(t), Entry: fixtureEntry, AssetsURL: tc.assets, Version: testVersion})
			rec := httptest.NewRecorder()
			if err := e.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err != nil {
				t.Fatal(err)
			}

			var srcs []string
			for _, tg := range parseTags(rec.Body.String()) {
				if tg.name == "script" && tg.attrs["src"] != "" {
					srcs = append(srcs, tg.attrs["src"])
				}
			}

			if !slices.Equal(srcs, []string{tc.want}) {
				t.Errorf("script srcs = %q, want %q", srcs, tc.want)
			}
		})
	}
}

// TestNoManifestNoAssets checks an engine without a manifest writes no
// asset tags.
func TestNoManifestNoAssets(t *testing.T) {
	e := newEngine(t, page.Config{})
	rec := httptest.NewRecorder()
	if err := e.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err != nil {
		t.Fatal(err)
	}

	for _, tg := range parseTags(rec.Body.String()) {
		if tg.name == "link" || (tg.name == "script" && tg.attrs["src"] != "") {
			t.Errorf("asset tag %v without a manifest", tg)
		}
	}
}

// TestManifestFromFS checks the metafile is read from FS when it is set,
// and that Manifest names a path inside it.
func TestManifestFromFS(t *testing.T) {
	fsys := fstest.MapFS{"build/meta.json": {Data: []byte(fixtureJSON)}}
	e := newEngine(t, page.Config{FS: fsys, Manifest: "build/meta.json", Entry: fixtureEntry, AssetsURL: "/build"})
	rec := httptest.NewRecorder()
	if err := e.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err != nil {
		t.Fatal(err)
	}

	// The entry script comes from the metafile in FS.
	var scripts []string
	for _, tg := range parseTags(rec.Body.String()) {
		if tg.name == "script" && tg.attrs["src"] != "" {
			scripts = append(scripts, tg.attrs["src"])
		}
	}

	if !slices.Equal(scripts, []string{"/build/" + fixtureScript}) {
		t.Errorf("scripts = %q, want the entry script", scripts)
	}

	// A path missing from FS fails New, even when it exists on disk.
	_, err := page.New(page.Config{FS: fsys, Manifest: fixture(t), Entry: fixtureEntry})
	if err == nil {
		t.Error("New with a Manifest missing from FS: no error")
	}
}

// TestRootID checks the page script and the mount element use RootID.
func TestRootID(t *testing.T) {
	e := newEngine(t, page.Config{RootID: "spa"})
	rec := httptest.NewRecorder()
	if err := e.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), "Home", page.Props{"a": 1}); err != nil {
		t.Fatal(err)
	}

	pg := pageFromHTML(t, rec, "spa")
	if pg.Component != "Home" {
		t.Errorf("component = %q", pg.Component)
	}

	// Check no element mounts on the default id.
	for _, tg := range parseTags(rec.Body.String()) {
		if tg.attrs["id"] == "app" || tg.attrs["data-page"] == "app" {
			t.Errorf("tag %v uses the default id", tg)
		}
	}
}

// TestInertiaVisitJSON checks an Inertia visit gets the page object as JSON
// with the protocol's headers.
func TestInertiaVisitJSON(t *testing.T) {
	e := newEngine(t, page.Config{Manifest: fixture(t), Entry: fixtureEntry, Version: testVersion})
	r := newRouter(t, e, map[string]web.Handler{
		"GET /events/{id}": renderRoute(e, "Event", func() any { return page.Props{"event": map[string]any{"id": 80, "title": "Birthday"}} }),
	})

	rec := do(r, http.MethodGet, "/events/80?tab=info", inertia(testVersion))
	pg := decodeJSON(t, rec)

	// Check the fields.
	if pg.Component != "Event" || pg.URL != "/events/80?tab=info" || pg.Version != testVersion {
		t.Errorf("page object = %+v", pg)
	}

	want := map[string]any{"id": float64(80), "title": "Birthday"}
	if !reflect.DeepEqual(pg.Props["event"], want) {
		t.Errorf("props.event = %v, want %v", pg.Props["event"], want)
	}

	// Check the headers.
	if got := rec.Header().Get(inertiaHeader); got != "true" {
		t.Errorf("X-Inertia = %q, want true", got)
	}

	if !slices.Contains(varyTokens(rec.Header()), "x-inertia") {
		t.Errorf("Vary = %q, want X-Inertia", rec.Header().Values("Vary"))
	}

	// The JSON is the page object alone, not HTML.
	if strings.Contains(rec.Body.String(), "<script") {
		t.Errorf("JSON response holds HTML: %q", rec.Body.String())
	}
}

// TestPropsAlwaysObject checks nil props and empty Props encode as an
// object, as the protocol requires.
func TestPropsAlwaysObject(t *testing.T) {
	e := newEngine(t, page.Config{})
	for name, props := range map[string]any{"nil": nil, "empty": page.Props{}} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			maps.Copy(req.Header, inertia(testVersion))

			rec := httptest.NewRecorder()
			if err := e.Render(rec, req, "Home", props); err != nil {
				t.Fatal(err)
			}

			var raw map[string]jsontext.Value
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}

			if p := strings.TrimSpace(string(raw["props"])); !strings.HasPrefix(p, "{") {
				t.Errorf("props = %s, want an object", p)
			}
		})
	}
}

// TestRenderRefusesOtherPropsTypes checks props that are neither Props nor
// a struct are an error and nothing is written.
func TestRenderRefusesOtherPropsTypes(t *testing.T) {
	e := newEngine(t, page.Config{})
	for _, props := range []any{42, "text", []string{"a"}} {
		w := &spyWriter{}
		err := e.Render(w, httptest.NewRequest(http.MethodGet, "/", nil), "Home", props)
		if err == nil {
			t.Errorf("Render(%T) = nil, want an error", props)
		}

		if w.wrote {
			t.Errorf("Render(%T) wrote a response", props)
		}
	}
}

// TestCacheControl checks Inertia JSON responses carry a restrictive
// Cache-Control that no handler can loosen, and error responses to Inertia
// visits never keep a permissive one.
func TestCacheControl(t *testing.T) {
	e := newEngine(t, page.Config{})
	r := newRouter(t, e, map[string]web.Handler{
		"GET /plain": renderRoute(e, "Home", func() any { return nil }),
		"GET /loose": func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "public, max-age=3600")

			return e.Render(w, r, "Home", nil)
		},
		"GET /fail": func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "public, max-age=3600")

			return errors.New("boom")
		},
	})

	for _, path := range []string{"/plain", "/loose", "/fail"} {
		t.Run(path, func(t *testing.T) {
			rec := do(r, http.MethodGet, path, inertia(testVersion))
			cc := strings.ToLower(strings.Join(rec.Header().Values("Cache-Control"), ","))

			// Refuse a permissive policy.
			if strings.Contains(cc, "public") || strings.Contains(cc, "max-age=3600") {
				t.Errorf("Cache-Control = %q, want no permissive directive", cc)
			}

			// A rendered Inertia JSON response says it must not be reused.
			if path != "/fail" && !strings.Contains(cc, "no-store") && !strings.Contains(cc, "no-cache") && !strings.Contains(cc, "private") {
				t.Errorf("Cache-Control = %q, want no-store, no-cache or private", cc)
			}
		})
	}
}

// TestVary checks every response says it varies by X-Inertia, keeping the
// Vary values earlier middleware set.
func TestVary(t *testing.T) {
	e := newEngine(t, page.Config{})

	logger, err := log.NewWriter(log.Config{Format: "json", Level: "error"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Add("Vary", "Origin")

			return next(w, r)
		}
	}, e.Middleware)
	r.Handle("GET /home", renderRoute(e, "Home", func() any { return nil }))
	r.Handle("POST /save", func(w http.ResponseWriter, r *http.Request) error { return e.Redirect(w, r, "/home") })

	for _, tc := range []struct {
		name, method, path string
		header             http.Header
	}{
		{"html", http.MethodGet, "/home", nil},
		{"json", http.MethodGet, "/home", inertia(testVersion)},
		{"conflict", http.MethodGet, "/home", inertia("stale")},
		{"redirect", http.MethodPost, "/save", inertia(testVersion)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(r, tc.method, tc.path, tc.header)
			vary := varyTokens(rec.Header())
			if !slices.Contains(vary, "x-inertia") || !slices.Contains(vary, "origin") {
				t.Errorf("Vary = %q, want Origin and X-Inertia", rec.Header().Values("Vary"))
			}
		})
	}
}

// TestVersionMismatch checks a stale Inertia GET gets 409 with
// X-Inertia-Location and never reaches the handler, while other methods
// and matching versions do.
func TestVersionMismatch(t *testing.T) {
	var calls, perRequest atomic.Int64
	e := newEngine(t, page.Config{
		PerRequest: func(*http.Request) (page.Props, error) {
			perRequest.Add(1)

			return nil, nil
		},
	})

	h := func(w http.ResponseWriter, r *http.Request) error {
		calls.Add(1)

		return e.Render(w, r, "Users", nil)
	}

	r := newRouter(t, e, map[string]web.Handler{"/users": h})

	t.Run("stale GET", func(t *testing.T) {
		calls.Store(0)
		perRequest.Store(0)

		rec := do(r, http.MethodGet, "/users?page=3", inertia("old"))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", rec.Code)
		}

		// X-Inertia-Location reloads the same URL.
		loc, err := url.Parse(rec.Header().Get(locationHeader))
		if err != nil || loc.RequestURI() != "/users?page=3" || (loc.Host != "" && loc.Host != requestHost) {
			t.Errorf("X-Inertia-Location = %q, want the request URL", rec.Header().Get(locationHeader))
		}

		// A control response carries no X-Inertia header.
		if rec.Header().Get(inertiaHeader) != "" {
			t.Errorf("409 carries X-Inertia")
		}

		if calls.Load() != 0 || perRequest.Load() != 0 {
			t.Errorf("handler ran %d times, PerRequest %d times; want 0", calls.Load(), perRequest.Load())
		}
	})

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run("stale "+method, func(t *testing.T) {
			calls.Store(0)

			rec := do(r, method, "/users", inertia("old"))
			if rec.Code == http.StatusConflict || calls.Load() != 1 {
				t.Errorf("status = %d, handler ran %d times; want no 409 and one run", rec.Code, calls.Load())
			}
		})
	}

	t.Run("matching GET", func(t *testing.T) {
		if pg := decodeJSON(t, do(r, http.MethodGet, "/users", inertia(testVersion))); pg.Component != "Users" {
			t.Errorf("component = %q", pg.Component)
		}
	})

	t.Run("first visit ignores version", func(t *testing.T) {
		rec := do(r, http.MethodGet, "/users", http.Header{versionHeader: {"old"}})
		pageFromHTML(t, rec, "app")
	})
}

// TestMiddlewareSeeOther checks the middleware turns a handler's 302 into
// 303 after PUT, PATCH and DELETE, and leaves it after GET and POST.
func TestMiddlewareSeeOther(t *testing.T) {
	e := newEngine(t, page.Config{})
	r := newRouter(t, e, map[string]web.Handler{
		"/found": func(w http.ResponseWriter, r *http.Request) error {
			http.Redirect(w, r, "/next", http.StatusFound)

			return nil
		},
		"/moved": func(w http.ResponseWriter, r *http.Request) error {
			http.Redirect(w, r, "/next", http.StatusMovedPermanently)

			return nil
		},
	})

	for method, want := range map[string]int{
		http.MethodGet:    http.StatusFound,
		http.MethodPost:   http.StatusFound,
		http.MethodPut:    http.StatusSeeOther,
		http.MethodPatch:  http.StatusSeeOther,
		http.MethodDelete: http.StatusSeeOther,
	} {
		t.Run(method, func(t *testing.T) {
			rec := do(r, method, "/found", inertia(testVersion))
			if rec.Code != want || rec.Header().Get("Location") != "/next" {
				t.Errorf("status = %d Location %q, want %d /next", rec.Code, rec.Header().Get("Location"), want)
			}

			// Other redirect codes are left alone.
			if rec := do(r, method, "/moved", inertia(testVersion)); rec.Code != http.StatusMovedPermanently {
				t.Errorf("301 became %d", rec.Code)
			}
		})
	}
}

// TestRedirect checks Redirect answers 303 after PUT, PATCH and DELETE and
// 302 otherwise, to the local path.
func TestRedirect(t *testing.T) {
	e := newEngine(t, page.Config{})
	for method, want := range map[string]int{
		http.MethodGet:    http.StatusFound,
		http.MethodPost:   http.StatusFound,
		http.MethodPut:    http.StatusSeeOther,
		http.MethodPatch:  http.StatusSeeOther,
		http.MethodDelete: http.StatusSeeOther,
	} {
		for _, hdr := range []http.Header{nil, inertia(testVersion)} {
			req := httptest.NewRequest(method, "/form", nil)
			maps.Copy(req.Header, hdr)

			rec := httptest.NewRecorder()
			if err := e.Redirect(rec, req, "/users/7?tab=a"); err != nil {
				t.Fatalf("%s: %v", method, err)
			}

			if rec.Code != want || rec.Header().Get("Location") != "/users/7?tab=a" {
				t.Errorf("%s inertia=%v: status %d Location %q, want %d", method, hdr != nil, rec.Code, rec.Header().Get("Location"), want)
			}
		}
	}
}

// offSite reports whether a browser could follow loc away from
// requestHost, or loc could break a header.
func offSite(loc string) bool {
	if strings.ContainsAny(loc, "\\") || strings.HasPrefix(loc, "//") {
		return true
	}

	for _, c := range []byte(loc) {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}

	u, err := url.Parse(loc)
	if err != nil {
		return true
	}

	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return true
	}

	return u.Host != "" && u.Host != requestHost
}

// TestRedirectRefusesNonLocal checks Redirect refuses anything but a local
// path, writing nothing.
func TestRedirectRefusesNonLocal(t *testing.T) {
	e := newEngine(t, page.Config{})
	for _, target := range []string{
		"https://evil.com/",
		"http://example.com/x",
		"//evil.com/",
		"///evil.com/",
		"/\\evil.com",
		"\\\\evil.com",
		"\\/evil.com",
		"/a\\b",
		"javascript:alert(1)",
		"JavaScript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"/a\r\nSet-Cookie: x=y",
		"/a\nLocation: https://evil.com",
		"/a\rb",
		"/a\x00b",
		"/a\tb",
		"/a\x7fb",
		"/\x1b",
	} {
		w := &spyWriter{}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		if err := e.Redirect(w, req, target); err == nil {
			t.Errorf("Redirect(%q) = nil, want an error", target)
		}

		if w.wrote || w.Header().Get("Location") != "" {
			t.Errorf("Redirect(%q) wrote a response or Location %q", target, w.Header().Get("Location"))
		}
	}
}

// TestLocation checks Location sends Inertia visits a 409 with
// X-Inertia-Location and others a redirect, for the own host, relative
// paths and AllowedHosts.
func TestLocation(t *testing.T) {
	e := newEngine(t, page.Config{AllowedHosts: []string{"pay.example.net"}})
	for _, target := range []string{
		"/dashboard",
		"http://example.com/x?y=1",
		"https://pay.example.net/checkout?id=1",
	} {
		t.Run(target, func(t *testing.T) {
			// Inertia visit: 409 and the location for the client.
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			maps.Copy(req.Header, inertia(testVersion))

			rec := httptest.NewRecorder()
			if err := e.Location(rec, req, target); err != nil {
				t.Fatal(err)
			}

			if rec.Code != http.StatusConflict || rec.Header().Get(locationHeader) != target {
				t.Errorf("Inertia: status %d X-Inertia-Location %q, want 409 %q", rec.Code, rec.Header().Get(locationHeader), target)
			}

			if rec.Header().Get(inertiaHeader) != "" {
				t.Errorf("409 carries X-Inertia")
			}

			// Plain visit: a redirect.
			rec = httptest.NewRecorder()
			if err := e.Location(rec, httptest.NewRequest(http.MethodGet, "/", nil), target); err != nil {
				t.Fatal(err)
			}

			if rec.Code != http.StatusFound && rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != target {
				t.Errorf("plain: status %d Location %q, want a redirect to %q", rec.Code, rec.Header().Get("Location"), target)
			}
		})
	}

	// After PUT the plain redirect is 303.
	rec := httptest.NewRecorder()
	if err := e.Location(rec, httptest.NewRequest(http.MethodPut, "/", nil), "/dashboard"); err != nil {
		t.Fatal(err)
	}

	if rec.Code != http.StatusSeeOther {
		t.Errorf("Location after PUT = %d, want 303", rec.Code)
	}
}

// TestLocationRefuses checks Location refuses hosts not allowed, unsafe
// schemes and control bytes, writing nothing.
func TestLocationRefuses(t *testing.T) {
	e := newEngine(t, page.Config{AllowedHosts: []string{"pay.example.net"}})
	for _, target := range []string{
		"https://evil.com/",
		"//evil.com/x",
		"https://pay.example.net.evil.com/",
		"https://evilpay.example.net/",
		"https://pay.example.net@evil.com/",
		"https://example.com@evil.com/",
		"/\\evil.com",
		"https:\\\\evil.com",
		"javascript:alert(1)",
		"data:text/html,x",
		"vbscript:msgbox(1)",
		"https://example.com/a\r\nSet-Cookie: x=y",
		"/a\nb",
		"/a\x00b",
		"https://pay.example.net/\x7f",
	} {
		for _, hdr := range []http.Header{nil, inertia(testVersion)} {
			w := &spyWriter{}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			maps.Copy(req.Header, hdr)

			if err := e.Location(w, req, target); err == nil {
				t.Errorf("Location(%q) = nil, want an error", target)
			}

			if w.wrote || w.Header().Get("Location") != "" || w.Header().Get(locationHeader) != "" {
				t.Errorf("Location(%q) wrote a response or a location header", target)
			}
		}
	}
}

// TestBack checks Back follows a same-site Referer and falls back to the
// fallback for anything else.
func TestBack(t *testing.T) {
	e := newEngine(t, page.Config{AllowedHosts: []string{"pay.example.net"}})
	for _, tc := range []struct {
		name, referer string
		// want is the path and query to land on.
		want string
	}{
		{"same site", "http://example.com/users?page=2", "/users?page=2"},
		{"missing", "", "/home"},
		{"foreign", "https://evil.com/x", "/home"},
		{"suffix host", "http://example.com.evil.com/x", "/home"},
		{"userinfo", "http://example.com@evil.com/x", "/home"},
		{"scheme relative", "//evil.com/x", "/home"},
		{"javascript", "javascript:alert(1)", "/home"},
		{"malformed", "http://[::1", "/home"},
		{"garbage", "%%%", "/home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for method, status := range map[string]int{http.MethodGet: http.StatusFound, http.MethodPut: http.StatusSeeOther} {
				req := httptest.NewRequest(method, "/form", nil)
				if tc.referer != "" {
					req.Header.Set("Referer", tc.referer)
				}

				rec := httptest.NewRecorder()
				if err := e.Back(rec, req, "/home"); err != nil {
					t.Fatal(err)
				}

				loc := rec.Header().Get("Location")
				u, err := url.Parse(loc)
				if rec.Code != status || err != nil || offSite(loc) || u.RequestURI() != tc.want {
					t.Errorf("%s: status %d Location %q, want %d to %q", method, rec.Code, loc, status, tc.want)
				}
			}
		})
	}
}

// TestBackNeverLeavesSite checks Back never sends a client away or puts
// control bytes in a header, even with a hostile Referer or fallback.
func TestBackNeverLeavesSite(t *testing.T) {
	e := newEngine(t, page.Config{})
	for _, tc := range []struct{ referer, fallback string }{
		{"http://example.com/\\evil.com", "/home"},
		{"http://example.com/a\r\nSet-Cookie: x=y", "/home"},
		{"http://example.com/a\x00", "/home"},
		{"", "https://evil.com/"},
		{"", "//evil.com"},
		{"", "/\\evil.com"},
		{"", "/a\r\nX: y"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/form", nil)
		if tc.referer != "" {
			req.Header["Referer"] = []string{tc.referer}
		}

		// An error is fine; a response must stay on the site.
		rec := httptest.NewRecorder()
		err := e.Back(rec, req, tc.fallback)
		if loc := rec.Header().Get("Location"); err == nil && offSite(loc) {
			t.Errorf("Back(referer %q, fallback %q) Location %q leaves the site", tc.referer, tc.fallback, loc)
		}
	}
}

// propsRoute is a handler with a counter for each computed prop.
type propsRoute struct {
	lazy, optional atomic.Int64
}

// handler renders component Dashboard with a plain, a Lazy, an Optional
// and an Always prop.
func (p *propsRoute) handler(e *page.Engine) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		return e.Render(w, r, "Dashboard", page.Props{
			"plain": "p",
			"other": "o",
			"lazy": page.Lazy(func(ctx context.Context) (any, error) {
				p.lazy.Add(1)
				if web.RequestID(ctx) == "" {
					return nil, errors.New("Lazy got a context without the request")
				}

				return "l", nil
			}),
			"optional": page.Optional(func(context.Context) (any, error) {
				p.optional.Add(1)

				return "op", nil
			}),
			"always": page.Always("a"),
		})
	}
}

// TestPartialReloads checks only, except, a different component, Always,
// Optional and Lazy on partial reloads, and that props left out are never
// computed.
func TestPartialReloads(t *testing.T) {
	e := newEngine(t, page.Config{Shared: page.Props{"shared": "s"}})
	p := &propsRoute{}
	r := newRouter(t, e, map[string]web.Handler{"GET /dash": p.handler(e)})

	for _, tc := range []struct {
		name   string
		header http.Header
		want   []string
		// lazy and optional are the times each is computed.
		lazy, optional int64
	}{
		{"full visit", inertia(testVersion), []string{"always", "lazy", "other", "plain", "shared"}, 1, 0},
		{"only", partial(testVersion, "Dashboard", "plain", ""), []string{"always", "plain"}, 0, 0},
		{"only lazy", partial(testVersion, "Dashboard", "lazy,plain", ""), []string{"always", "lazy", "plain"}, 1, 0},
		{"only optional", partial(testVersion, "Dashboard", "optional", ""), []string{"always", "optional"}, 0, 1},
		{"only shared", partial(testVersion, "Dashboard", "shared", ""), []string{"always", "shared"}, 0, 0},
		{"except", partial(testVersion, "Dashboard", "", "lazy,shared"), []string{"always", "optional", "other", "plain"}, 0, 1},
		{"except always", partial(testVersion, "Dashboard", "", "always"), []string{"always", "lazy", "optional", "other", "plain", "shared"}, 1, 1},
		{"only and except", partial(testVersion, "Dashboard", "plain,lazy", "lazy"), []string{"always", "plain"}, 0, 0},
		{"other component", partial(testVersion, "Settings", "plain", "lazy"), []string{"always", "lazy", "other", "plain", "shared"}, 1, 0},
		{"unknown names", partial(testVersion, "Dashboard", "nope,,", ""), []string{"always"}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.lazy.Store(0)
			p.optional.Store(0)

			pg := decodeJSON(t, do(r, http.MethodGet, "/dash", tc.header))
			got := keys(pg.Props)
			got = slices.DeleteFunc(got, func(k string) bool { return k == "errors" })
			if !slices.Equal(got, tc.want) {
				t.Errorf("props = %q, want %q", got, tc.want)
			}

			if p.lazy.Load() != tc.lazy || p.optional.Load() != tc.optional {
				t.Errorf("lazy ran %d, optional %d; want %d, %d", p.lazy.Load(), p.optional.Load(), tc.lazy, tc.optional)
			}

			// Computed values arrive resolved.
			for k, v := range map[string]string{"lazy": "l", "optional": "op", "always": "a"} {
				if got, ok := pg.Props[k]; ok && got != v {
					t.Errorf("props[%q] = %v, want %q", k, got, v)
				}
			}
		})
	}

	// A first visit never computes an Optional prop.
	p.optional.Store(0)
	pg := pageFromHTML(t, do(r, http.MethodGet, "/dash", nil), "app")
	if _, ok := pg.Props["optional"]; ok || p.optional.Load() != 0 {
		t.Errorf("first visit: optional present or computed")
	}

	if pg.Props["lazy"] != "l" {
		t.Errorf("first visit: lazy = %v, want l", pg.Props["lazy"])
	}
}

// TestPartialHeadersCapped checks huge partial headers are capped, not
// read whole: names past the cap are ignored and nothing breaks.
func TestPartialHeadersCapped(t *testing.T) {
	e := newEngine(t, page.Config{})
	p := &propsRoute{}
	r := newRouter(t, e, map[string]web.Handler{"GET /dash": p.handler(e)})

	// 1 MiB of names, the one real name last.
	junk := strings.Repeat("x,", 1<<19)

	t.Run("only", func(t *testing.T) {
		pg := decodeJSON(t, do(r, http.MethodGet, "/dash", partial(testVersion, "Dashboard", junk+"plain,lazy", "")))
		if _, ok := pg.Props["plain"]; ok {
			t.Errorf("a name 1 MiB into X-Inertia-Partial-Data was read")
		}

		if pg.Props["always"] != "a" || p.lazy.Load() != 0 {
			t.Errorf("props = %v, lazy ran %d times", pg.Props, p.lazy.Load())
		}
	})

	t.Run("except", func(t *testing.T) {
		pg := decodeJSON(t, do(r, http.MethodGet, "/dash", partial(testVersion, "Dashboard", "", junk+"plain")))
		if pg.Props["plain"] != "p" {
			t.Errorf("a name 1 MiB into X-Inertia-Partial-Except was read")
		}
	})

	t.Run("many distinct names", func(t *testing.T) {
		var b strings.Builder
		for i := range 100_000 {
			fmt.Fprintf(&b, "n%d,", i)
		}

		b.WriteString("plain")
		pg := decodeJSON(t, do(r, http.MethodGet, "/dash", partial(testVersion, "Dashboard", b.String(), "")))
		if _, ok := pg.Props["plain"]; ok {
			t.Errorf("the 100001st name of X-Inertia-Partial-Data was read")
		}
	})

	t.Run("reset", func(t *testing.T) {
		h := partial(testVersion, "Dashboard", "plain", "")
		h.Set("X-Inertia-Reset", junk)
		if pg := decodeJSON(t, do(r, http.MethodGet, "/dash", h)); pg.Props["plain"] != "p" {
			t.Errorf("props = %v", pg.Props)
		}
	})
}

// TestReset checks a prop named in X-Inertia-Reset comes back whole and is
// not marked for merging.
func TestReset(t *testing.T) {
	e := newEngine(t, page.Config{})
	r := newRouter(t, e, map[string]web.Handler{
		"GET /feed": renderRoute(e, "Feed", func() any { return page.Props{"items": []int{1, 2, 3}, "title": "t"} }),
	})

	h := partial(testVersion, "Feed", "items", "")
	h.Set("X-Inertia-Reset", "items")
	pg := decodeJSON(t, do(r, http.MethodGet, "/feed", h))

	if !reflect.DeepEqual(pg.Props["items"], []any{float64(1), float64(2), float64(3)}) {
		t.Errorf("items = %v", pg.Props["items"])
	}

	if _, ok := pg.Props["title"]; ok {
		t.Errorf("title sent on a partial reload of items")
	}

	if slices.Contains(pg.MergeProps, "items") {
		t.Errorf("mergeProps = %q, a reset prop is replaced, not merged", pg.MergeProps)
	}
}

// userProps are struct props: the json names are the prop names.
type userProps struct {
	Name     string    `json:"name"`
	Email    string    `json:"email"`
	Password string    `json:"-"`
	Count    int       // no tag: the field name
	Stats    page.Prop `json:"stats"`
	Extra    page.Prop `json:"extra"`
	Flag     page.Prop `json:"flag"`
	secret   string
}

// newUserProps returns struct props whose computed fields bump lazy and
// optional.
func newUserProps(name string, lazy, optional *atomic.Int64) userProps {
	return userProps{
		Name:     name,
		Email:    name + "@example.com",
		Password: "hunter2",
		Count:    3,
		Stats: page.Lazy(func(context.Context) (any, error) {
			lazy.Add(1)

			return map[string]int{"posts": 9}, nil
		}),
		Extra: page.Optional(func(context.Context) (any, error) {
			optional.Add(1)

			return "x", nil
		}),
		Flag:   page.Always(true),
		secret: "s",
	}
}

// TestStructProps checks struct props use their json names, skip "-" and
// unexported fields, and take part in partial reloads.
func TestStructProps(t *testing.T) {
	var lazy, optional atomic.Int64
	e := newEngine(t, page.Config{})
	r := newRouter(t, e, map[string]web.Handler{
		"GET /me": func(w http.ResponseWriter, r *http.Request) error {
			return e.Render(w, r, "Profile", newUserProps("ann", &lazy, &optional))
		},
	})

	// Full visit.
	pg := decodeJSON(t, do(r, http.MethodGet, "/me", inertia(testVersion)))
	want := map[string]any{
		"name":  "ann",
		"email": "ann@example.com",
		"Count": float64(3),
		"stats": map[string]any{"posts": float64(9)},
		"flag":  true,
	}

	for k, v := range want {
		if !reflect.DeepEqual(pg.Props[k], v) {
			t.Errorf("props[%q] = %v, want %v", k, pg.Props[k], v)
		}
	}

	for _, k := range []string{"Password", "-", "secret", "extra", "Name", "Stats"} {
		if _, ok := pg.Props[k]; ok {
			t.Errorf("props has %q", k)
		}
	}

	if strings.Contains(do(r, http.MethodGet, "/me", nil).Body.String(), "hunter2") {
		t.Errorf("a json:\"-\" field reached the HTML")
	}

	// Partial reload by json name.
	lazy.Store(0)
	pg = decodeJSON(t, do(r, http.MethodGet, "/me", partial(testVersion, "Profile", "name,extra", "")))
	if got := keys(pg.Props); !slices.Equal(slices.DeleteFunc(got, func(k string) bool { return k == "errors" }), []string{"extra", "flag", "name"}) {
		t.Errorf("partial props = %q, want extra flag name", got)
	}

	if lazy.Load() != 0 || optional.Load() != 1 {
		t.Errorf("lazy ran %d, optional %d; want 0, 1", lazy.Load(), optional.Load())
	}
}

// TestSharedProps checks Shared and PerRequest props reach every page, a
// page's own prop wins, and PerRequest sees the request.
func TestSharedProps(t *testing.T) {
	e := newEngine(t, page.Config{
		Shared: page.Props{"app": "vel", "user": "shared"},
		PerRequest: func(r *http.Request) (page.Props, error) {
			return page.Props{"path": r.URL.Path, "flash": "perreq"}, nil
		},
	})

	r := newRouter(t, e, map[string]web.Handler{
		"GET /a": renderRoute(e, "A", func() any { return page.Props{"user": "page", "flash": "page"} }),
		"GET /b": renderRoute(e, "B", func() any {
			return struct {
				User string `json:"user"`
			}{"struct"}
		}),
	})

	for _, tc := range []struct {
		path string
		want map[string]any
	}{
		{"/a", map[string]any{"app": "vel", "user": "page", "path": "/a", "flash": "page"}},
		{"/b", map[string]any{"app": "vel", "user": "struct", "path": "/b", "flash": "perreq"}},
	} {
		for _, hdr := range []http.Header{nil, inertia(testVersion)} {
			rec := do(r, http.MethodGet, tc.path, hdr)

			var pg pageObject
			if hdr == nil {
				pg = pageFromHTML(t, rec, "app")
			} else {
				pg = decodeJSON(t, rec)
			}

			for k, v := range tc.want {
				if pg.Props[k] != v {
					t.Errorf("%s inertia=%v: props[%q] = %v, want %v", tc.path, hdr != nil, k, pg.Props[k], v)
				}
			}
		}
	}
}

// countingJSON counts its encodings.
type countingJSON struct{ n *atomic.Int64 }

func (c countingJSON) MarshalJSON() ([]byte, error) {
	c.n.Add(1)

	return []byte(`"fixed"`), nil
}

// TestSharedEncodedOnce checks fixed Shared props are not encoded again
// per request.
func TestSharedEncodedOnce(t *testing.T) {
	var n atomic.Int64
	e := newEngine(t, page.Config{Shared: page.Props{"cfg": countingJSON{&n}}})
	r := newRouter(t, e, map[string]web.Handler{"GET /": renderRoute(e, "Home", func() any { return nil })})

	// Render once, then several times more.
	if pg := decodeJSON(t, do(r, http.MethodGet, "/", inertia(testVersion))); pg.Props["cfg"] != "fixed" {
		t.Fatalf("props.cfg = %v", pg.Props["cfg"])
	}

	before := n.Load()
	for range 5 {
		do(r, http.MethodGet, "/", inertia(testVersion))
		do(r, http.MethodGet, "/", nil)
	}

	if n.Load() != before {
		t.Errorf("Shared encoded %d more times over 10 renders, want 0", n.Load()-before)
	}
}

// TestPerRequestOnlyForPages checks PerRequest runs only when a page is
// rendered: never for a redirect, a Location, Back or an error.
func TestPerRequestOnlyForPages(t *testing.T) {
	var n atomic.Int64
	e := newEngine(t, page.Config{
		PerRequest: func(*http.Request) (page.Props, error) {
			n.Add(1)

			return page.Props{}, nil
		},
	})

	r := newRouter(t, e, map[string]web.Handler{
		"POST /redirect": func(w http.ResponseWriter, r *http.Request) error { return e.Redirect(w, r, "/x") },
		"GET /location":  func(w http.ResponseWriter, r *http.Request) error { return e.Location(w, r, "/x") },
		"POST /back":     func(w http.ResponseWriter, r *http.Request) error { return e.Back(w, r, "/x") },
		"GET /error":     func(http.ResponseWriter, *http.Request) error { return errors.New("boom") },
		"GET /page":      renderRoute(e, "Page", func() any { return nil }),
	})

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/redirect"},
		{http.MethodGet, "/location"},
		{http.MethodPost, "/back"},
		{http.MethodGet, "/error"},
	} {
		for _, hdr := range []http.Header{nil, inertia(testVersion)} {
			do(r, tc.method, tc.path, hdr)
		}
	}

	if n.Load() != 0 {
		t.Errorf("PerRequest ran %d times without a page", n.Load())
	}

	do(r, http.MethodGet, "/page", inertia(testVersion))
	do(r, http.MethodGet, "/page", nil)
	if n.Load() != 2 {
		t.Errorf("PerRequest ran %d times for 2 pages, want 2", n.Load())
	}
}

// TestRenderErrors checks errors from PerRequest and Lazy props are
// returned and nothing is written, on first visits and Inertia visits.
func TestRenderErrors(t *testing.T) {
	errPer := errors.New("per request failed")
	errLazy := errors.New("lazy failed")

	failing := newEngine(t, page.Config{
		PerRequest: func(*http.Request) (page.Props, error) { return nil, errPer },
	})
	plain := newEngine(t, page.Config{})
	lazyProps := page.Props{"ok": "fine", "bad": page.Lazy(func(context.Context) (any, error) { return nil, errLazy })}

	for _, tc := range []struct {
		name  string
		e     *page.Engine
		props any
		want  error
	}{
		{"PerRequest", failing, page.Props{"ok": "fine"}, errPer},
		{"Lazy", plain, lazyProps, errLazy},
	} {
		for _, hdr := range []http.Header{nil, inertia(testVersion)} {
			t.Run(fmt.Sprintf("%s inertia=%v", tc.name, hdr != nil), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				maps.Copy(req.Header, hdr)

				w := &spyWriter{}
				err := tc.e.Render(w, req, "Home", tc.props)
				if !errors.Is(err, tc.want) {
					t.Errorf("Render = %v, want %v", err, tc.want)
				}

				if w.wrote {
					t.Errorf("Render wrote a response before failing")
				}
			})
		}
	}

	// Through the router the error becomes the router's error response.
	r := newRouter(t, plain, map[string]web.Handler{"GET /": renderRoute(plain, "Home", func() any { return lazyProps })})
	rec := do(r, http.MethodGet, "/", nil)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("status %d body %q, want the 500 problem response", rec.Code, rec.Body.String())
	}

	// A Lazy prop left out by a partial reload cannot fail the page.
	rec = do(r, http.MethodGet, "/", partial(testVersion, "Home", "ok", ""))
	if pg := decodeJSON(t, rec); pg.Props["ok"] != "fine" {
		t.Errorf("props = %v", pg.Props)
	}
}

// TestNonce checks the request's nonce is on every asset tag and every
// inline script, differs per request, and that a nonce outside CSP's
// grammar is refused.
func TestNonce(t *testing.T) {
	e := newEngine(t, page.Config{
		Manifest:  fixture(t),
		Entry:     fixtureEntry,
		AssetsURL: "/build",
		Version:   testVersion,
		Nonce:     func(r *http.Request) string { return r.Header.Get("Test-Nonce") },
	})
	r := newRouter(t, e, map[string]web.Handler{"GET /": renderRoute(e, "Home", func() any { return page.Props{"a": 1} })})

	// Count the tags of a plain render to compare with a hostile nonce.
	baseline := parseTags(do(r, http.MethodGet, "/", http.Header{"Test-Nonce": {"n0"}}).Body.String())

	// A nonce outside CSP's base64 grammar is refused: the page is not rendered.
	for _, nonce := range []string{`x" onload="alert(1)`, `x'><script>alert(1)</script>`} {
		rec := do(r, http.MethodGet, "/", http.Header{"Test-Nonce": {nonce}})
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "alert(1)") {
			t.Errorf("nonce %q: status %d body %q, want 500 without the nonce", nonce, rec.Code, rec.Body.String())
		}
	}

	for _, nonce := range []string{"n1", "n2", "bm9uY2U+/w=="} {
		t.Run(nonce, func(t *testing.T) {
			rec := do(r, http.MethodGet, "/", http.Header{"Test-Nonce": {nonce}})
			tags := parseTags(rec.Body.String())

			// A hostile nonce adds no tag and no attribute.
			if len(tags) != len(baseline) {
				t.Fatalf("got %d tags, want %d; body %q", len(tags), len(baseline), rec.Body.String())
			}

			for _, tg := range tags {
				if _, ok := tg.attrs["onload"]; ok {
					t.Errorf("tag %v gained an onload attribute", tg)
				}

				isAsset := tg.name == "script" && tg.attrs["src"] != "" ||
					tg.name == "link" && (tg.attrs["rel"] == "stylesheet" || tg.attrs["rel"] == "modulepreload")
				inlineScript := tg.name == "script" && tg.attrs["src"] == "" && tg.attrs["type"] != "application/json"
				if (isAsset || inlineScript) && tg.attrs["nonce"] != nonce {
					t.Errorf("tag %s %v: nonce %q, want %q", tg.name, tg.attrs, tg.attrs["nonce"], nonce)
				}
			}

			// The page object still decodes.
			pageFromHTML(t, rec, "app")
		})
	}

	// Without Nonce no tag has one.
	plain := newEngine(t, page.Config{Manifest: fixture(t), Entry: fixtureEntry, Version: testVersion})
	rec := httptest.NewRecorder()
	if err := plain.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err != nil {
		t.Fatal(err)
	}

	for _, tg := range parseTags(rec.Body.String()) {
		if _, ok := tg.attrs["nonce"]; ok {
			t.Errorf("tag %v has a nonce without Config.Nonce", tg)
		}
	}
}

// hostile are strings that try to leave the page script or a JS string.
var hostile = []string{
	"</script><script>alert(1)</script>",
	"</SCRIPT ><img src=x onerror=alert(1)>",
	"</script\t>",
	"<!--<script>",
	"<!-- -->",
	"<script>",
	`"'><svg onload=alert(1)>`,
	"&lt;/script&gt;&amp;",
	"line\u2028sep\u2029par",
	"]]><![CDATA[",
	"\\\"</script>",
	"\x00\x1f",
}

// TestEmbeddingXSS checks props, the URL and the component can never break
// out of the page script, and the page object a browser decodes equals the
// props exactly.
func TestEmbeddingXSS(t *testing.T) {
	e := newEngine(t, page.Config{Manifest: fixture(t), Entry: fixtureEntry, Version: testVersion})

	// Put every hostile string in a value, a key and a nested value.
	props := page.Props{"list": hostile}
	for i, s := range hostile {
		props[fmt.Sprintf("v%d", i)] = s
		props[s] = i
		props[fmt.Sprintf("n%d", i)] = map[string]any{"deep": []any{s, map[string]string{s: s}}}
	}

	render := func(target, component string, props page.Props) (string, pageObject) {
		rec := httptest.NewRecorder()
		if err := e.Render(rec, httptest.NewRequest(http.MethodGet, target, nil), component, props); err != nil {
			t.Fatal(err)
		}

		return rec.Body.String(), pageFromHTML(t, rec, "app")
	}

	baseDoc, _ := render("/", "Home", page.Props{"safe": "x"})
	target := `/search?q=</script><script>alert(1)</script>&r="'<!--`
	doc, pg := render(target, "Pages/</script>", props)

	// Same elements as a harmless page: nothing broke out.
	names := func(doc string) []string {
		var out []string
		for _, tg := range parseTags(doc) {
			out = append(out, tg.name)
		}

		return out
	}

	if got, want := names(doc), names(baseDoc); !slices.Equal(got, want) {
		t.Fatalf("elements = %q, want %q; doc %q", got, want, doc)
	}

	// The script text holds nothing that ends or escapes the element, and
	// no raw line separators.
	text := pageScript(t, doc, "app").text
	for _, bad := range []string{"</script", "<!--", "<script", "\u2028", "\u2029"} {
		if strings.Contains(strings.ToLower(text), bad) {
			t.Errorf("page script holds %q", bad)
		}
	}

	// The decoded page object is exact.
	if !reflect.DeepEqual(pg.Props, normalize(t, props)) {
		t.Errorf("decoded props differ from the props")
	}

	if pg.Component != "Pages/</script>" {
		t.Errorf("component = %q", pg.Component)
	}

	if u, err := url.Parse(pg.URL); err != nil || u.Query().Get("q") != "</script><script>alert(1)</script>" {
		t.Errorf("url = %q, want the request URL", pg.URL)
	}
}

// TestRootTemplateErrors checks New refuses a Root without exactly one
// {{.Assets}} and one {{.Page}}, or that does not parse or run.
func TestRootTemplateErrors(t *testing.T) {
	for name, rt := range map[string]string{
		"empty":           "",
		"no assets":       `<html><body>{{.Page}}</body></html>`,
		"no page":         `<html><head>{{.Assets}}</head></html>`,
		"two assets":      `<html><head>{{.Assets}}{{.Assets}}</head><body>{{.Page}}</body></html>`,
		"two pages":       `<html><head>{{.Assets}}</head><body>{{.Page}}{{.Page}}</body></html>`,
		"page in a range": `<html><head>{{.Assets}}</head><body>{{range .Pages}}{{.}}{{end}}</body></html>`,
		"syntax":          `<html><head>{{.Assets}}</head><body>{{.Page}</body></html>`,
		"unknown field":   `<html><head>{{.Assets}}</head><body>{{.Page}}{{.Nope}}</body></html>`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := page.Config{Root: rt, Version: testVersion}
			if rt == "" {
				// newEngine would fill an empty Root; call New directly.
				if _, err := page.New(cfg); err == nil {
					t.Errorf("New with an empty Root = nil error")
				}

				return
			}

			if _, err := page.New(cfg); err == nil {
				t.Errorf("New(%q) = nil error", rt)
			}
		})
	}
}

// TestManifestErrors checks New refuses a Manifest without Entry, one it
// cannot read or parse, and an Entry the metafile lacks.
func TestManifestErrors(t *testing.T) {
	dir := t.TempDir()
	malformed := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(malformed, []byte(`{"outputs": {`), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, cfg := range map[string]page.Config{
		"no entry":      {Manifest: fixture(t)},
		"missing file":  {Manifest: filepath.Join(dir, "nope.json"), Entry: fixtureEntry},
		"a directory":   {Manifest: dir, Entry: fixtureEntry},
		"malformed":     {Manifest: malformed, Entry: fixtureEntry},
		"unknown entry": {Manifest: fixture(t), Entry: "resources/js/nope.tsx"},
		"chunk entry":   {Manifest: fixture(t), Entry: fixtureShared},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.Root = root
			if _, err := page.New(cfg); err == nil {
				t.Errorf("New(%+v) = nil error", cfg)
			}
		})
	}
}

// versionOf returns the version a first visit to e reports.
func versionOf(t *testing.T, e *page.Engine) string {
	t.Helper()

	rec := httptest.NewRecorder()
	if err := e.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err != nil {
		t.Fatal(err)
	}

	return pageFromHTML(t, rec, "app").Version
}

// TestVersion checks Version is used as given, defaults to "1" without a
// manifest, and otherwise to a stable hash of the manifest that changes
// with it.
func TestVersion(t *testing.T) {
	t.Run("given", func(t *testing.T) {
		e := newEngine(t, page.Config{Manifest: fixture(t), Entry: fixtureEntry, Version: "abc"})
		if v := versionOf(t, e); v != "abc" {
			t.Errorf("version = %q, want abc", v)
		}
	})

	t.Run("no manifest", func(t *testing.T) {
		e, err := page.New(page.Config{Root: root})
		if err != nil {
			t.Fatal(err)
		}

		if v := versionOf(t, e); v != "1" {
			t.Errorf("version = %q, want 1", v)
		}
	})

	t.Run("manifest hash", func(t *testing.T) {
		// Each fixture is a fresh copy, so it can change.
		path := fixture(t)
		cfg := page.Config{Manifest: path, Entry: fixtureEntry}
		v1 := versionOf(t, newEngine(t, cfg))
		v2 := versionOf(t, newEngine(t, cfg))
		if v1 == "" || v1 == "1" || v1 != v2 {
			t.Fatalf("versions = %q, %q; want one stable hash", v1, v2)
		}

		// A new build renames the entry script.
		changed := strings.ReplaceAll(fixtureJSON, fixtureScript, "app-zzzzzzzz.js")
		if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}

		e := newEngine(t, cfg)
		if v3 := versionOf(t, e); v3 == v1 || v3 == "" {
			t.Errorf("version after the manifest changed = %q, was %q", v3, v1)
		}

		// The new engine answers with its own version and refuses the old.
		r := newRouter(t, e, map[string]web.Handler{"GET /": renderRoute(e, "Home", func() any { return nil })})
		if rec := do(r, http.MethodGet, "/", inertia(v1)); rec.Code != http.StatusConflict {
			t.Errorf("old version: status %d, want 409", rec.Code)
		}
	})
}

// TestConcurrentRenders checks one engine renders many requests at once,
// with struct props, shared props and partial reloads, each getting its
// own props.
func TestConcurrentRenders(t *testing.T) {
	var lazy, optional atomic.Int64
	e := newEngine(t, page.Config{
		Manifest: fixture(t),
		Entry:    fixtureEntry,
		Version:  testVersion,
		Shared:   page.Props{"app": "vel"},
		PerRequest: func(r *http.Request) (page.Props, error) {
			return page.Props{"who": r.URL.Query().Get("u")}, nil
		},
		Nonce: func(r *http.Request) string { return "n-" + r.URL.Query().Get("u") },
	})

	r := newRouter(t, e, map[string]web.Handler{
		"GET /me": func(w http.ResponseWriter, r *http.Request) error {
			return e.Render(w, r, "Profile", newUserProps(r.URL.Query().Get("u"), &lazy, &optional))
		},
	})

	const n = 64
	errs := make([]error, n)

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			u := fmt.Sprintf("user%d", i)
			var hdr http.Header
			switch i % 3 {
			case 1:
				hdr = inertia(testVersion)
			case 2:
				hdr = partial(testVersion, "Profile", "name,who", "")
			}

			rec := do(r, http.MethodGet, "/me?u="+u, hdr)

			var pg pageObject
			body := rec.Body.String()
			if hdr == nil {
				for _, tg := range parseTags(body) {
					if tg.name == "script" && tg.attrs["data-page"] == "app" {
						if err := json.Unmarshal([]byte(tg.text), &pg); err != nil {
							errs[i] = err
							return
						}
					}
				}
			} else if err := json.Unmarshal(rec.Body.Bytes(), &pg); err != nil {
				errs[i] = fmt.Errorf("%s: %w", body, err)
				return
			}

			if pg.Props["name"] != u || pg.Props["who"] != u {
				errs[i] = fmt.Errorf("request %s got props %v", u, pg.Props)
			}
		})
	}

	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		t.Error(err)
	}
}

// TestMiddlewareStreams checks the middleware does not buffer: a handler's
// flushed bytes reach the client while the handler still runs, on an
// Inertia visit.
func TestMiddlewareStreams(t *testing.T) {
	e := newEngine(t, page.Config{})
	release := make(chan struct{})
	r := newRouter(t, e, map[string]web.Handler{
		"GET /stream": func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Content-Type", "text/plain")
			io.WriteString(w, "first\n")
			if err := http.NewResponseController(w).Flush(); err != nil {
				return err
			}

			// Hold until the client has read the first line.
			select {
			case <-release:
			case <-r.Context().Done():
				return r.Context().Err()
			}

			io.WriteString(w, "second\n")

			return nil
		},
	})

	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	// The deadline only bounds a broken run; it is not synchronization.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}

	maps.Copy(req.Header, inertia(testVersion))
	resp, err := srv.Client().Do(req)
	if err != nil {
		close(release)
		t.Fatalf("no response while the handler runs: %v", err)
	}
	defer resp.Body.Close()

	// Read the first line before the handler finishes.
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	close(release)
	if err != nil || line != "first\n" {
		t.Fatalf("first line = %q, %v", line, err)
	}

	rest, _ := io.ReadAll(br)
	if string(rest) != "second\n" {
		t.Errorf("rest = %q", rest)
	}
}

// TestDefaultConfig checks that the defaults with a Root are what New gives
// a Config with only a Root, and that each call returns its own.
func TestDefaultConfig(t *testing.T) {
	cfg := page.DefaultConfig()
	if cfg.RootID != "app" || cfg.AssetsURL != "/" || cfg.Root != "" {
		t.Fatalf("DefaultConfig = %+v", cfg)
	}

	if _, err := page.New(cfg); err == nil || !strings.Contains(err.Error(), "page: Root is empty") {
		t.Errorf("no Root = %v", err)
	}

	// render returns the first visit's HTML of an engine on cfg.
	render := func(cfg page.Config) string {
		cfg.Root = `<html><head>{{.Assets}}</head><body>{{.Page}}</body></html>`
		cfg.Manifest, cfg.Entry = fixture(t), fixtureEntry
		e, err := page.New(cfg)
		if err != nil {
			t.Fatal(err)
		}

		w := httptest.NewRecorder()
		if err := e.Render(w, httptest.NewRequest("GET", "/", nil), "Home", nil); err != nil {
			t.Fatal(err)
		}

		return w.Body.String()
	}

	if got, want := render(page.DefaultConfig()), render(page.Config{}); got != want || !strings.Contains(got, `id="app"`) {
		t.Errorf("defaults render %s, want %s", got, want)
	}

	cfg.RootID = "other"
	if page.DefaultConfig().RootID != "app" {
		t.Error("a change reached the next DefaultConfig")
	}
}
