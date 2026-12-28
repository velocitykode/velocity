package page

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/jsonwire"
)

func TestManifestImportNotOutput(t *testing.T) {
	// Write a metafile whose entry imports a path it lists no output for.
	path := filepath.Join(t.TempDir(), "meta.json")
	m := `{"outputs": {
		"./app.js": {
			"imports": [
				{"path": "./gone.js", "kind": "import-statement"},
				{"path": "./chunk.js", "kind": "import-statement"}
			],
			"entryPoint": "resources/js/app.tsx"
		},
		"./chunk.js": {"imports": []}
	}}`
	if err := os.WriteFile(path, []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}

	// The page preloads the listed chunk and skips the missing one.
	e := newEngine(t, Config{Manifest: path, Entry: "resources/js/app.tsx", AssetsURL: "/build"})
	w := httptest.NewRecorder()
	if err := e.Render(w, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err != nil {
		t.Fatal(err)
	}

	body := w.Body.String()
	if !strings.Contains(body, "/build/chunk.js") || strings.Contains(body, "gone.js") {
		t.Errorf("body = %s, want chunk.js preloaded and no gone.js", body)
	}
}

// errWrite is the error failWriter gives.
var errWrite = errors.New("client gone")

// failWriter is a ResponseWriter whose writes fail.
type failWriter struct {
	header http.Header
}

func (f *failWriter) Header() http.Header { return f.header }

func (f *failWriter) Write([]byte) (int, error) { return 0, errWrite }

func (f *failWriter) WriteHeader(int) {}

func TestRenderHTMLWriteFails(t *testing.T) {
	// A first visit returns the error of the first write.
	e := newEngine(t, Config{})
	w := &failWriter{header: http.Header{}}
	if err := e.Render(w, httptest.NewRequest(http.MethodGet, "/", nil), "Home", Props{"a": 1}); !errors.Is(err, errWrite) {
		t.Errorf("Render = %v, want errWrite", err)
	}
}

func TestRenderBig(t *testing.T) {
	e := newEngine(t, Config{})

	// A prop over the pooled size, then many props, each render whole.
	big := strings.Repeat("x", maxPooled+1)
	many := Props{}
	for i := range 1100 {
		many[fmt.Sprintf("p%04d", i)] = i
	}

	for _, props := range []Props{{"big": big}, many, {"small": 1}} {
		w := httptest.NewRecorder()
		if err := e.Render(w, inertia(e, "/"), "C", props); err != nil {
			t.Fatal(err)
		}

		got := decode(t, w.Body.String()).Props
		if len(got) != len(props) {
			t.Fatalf("got %d props, want %d", len(got), len(props))
		}

		if v, ok := props["big"]; ok && got["big"] != v {
			t.Errorf("big prop is %d bytes, want %d", len(fmt.Sprint(got["big"])), len(big))
		}
	}
}

func TestRenderNonceAfterPad(t *testing.T) {
	// A nonce with bytes after its padding is refused before any write.
	e := newEngine(t, Config{Nonce: func(*http.Request) string { return "ab=c" }})
	w := httptest.NewRecorder()
	if err := e.Render(w, httptest.NewRequest(http.MethodGet, "/", nil), "Home", nil); err == nil || w.Body.Len() != 0 {
		t.Errorf("Render = %v, body %q; want an error and no body", err, w.Body)
	}
}

func TestRenderMapProps(t *testing.T) {
	// A plain map[string]any is props, as Props is.
	e := newEngine(t, Config{})
	w := httptest.NewRecorder()
	if err := e.Render(w, inertia(e, "/"), "C", map[string]any{"a": 1, "b": "x"}); err != nil {
		t.Fatal(err)
	}

	want := `{"component":"C","props":{"a":1,"b":"x"},"url":"/","version":"1"}` + "\n"
	if got := w.Body.String(); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// emptyKinds has omitempty fields of each kind omitempty reads. T is a
// struct, which omitempty never leaves out.
type emptyKinds[T any] struct {
	Struct T              `json:"struct,omitempty"`
	Int    int            `json:"int,omitempty"`
	Bool   bool           `json:"bool,omitempty"`
	Float  float64        `json:"float,omitempty"`
	Ptr    *int           `json:"ptr,omitempty"`
	Any    any            `json:"any,omitempty"`
	Map    map[string]int `json:"map,omitempty"`
	Array  [0]int         `json:"array,omitempty"`
	Func   func()         `json:"-"`
}

func TestStructPropsOmitEmpty(t *testing.T) {
	e := newEngine(t, Config{})
	n := 0
	for _, v := range []emptyKinds[dotTeam]{{}, {Int: 1, Bool: true, Float: 0.5, Ptr: &n, Any: 0, Map: map[string]int{"a": 1}, Struct: dotTeam{ID: 1}}} {
		// Render the struct and marshal it the encoding/json way.
		w := httptest.NewRecorder()
		if err := e.Render(w, inertia(e, "/"), "C", v); err != nil {
			t.Fatal(err)
		}

		var want map[string]any
		b, err := jsonwire.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}

		if err := jsonwire.Unmarshal(b, &want); err != nil {
			t.Fatal(err)
		}

		// The props are the fields encoding/json keeps.
		if got := decode(t, w.Body.String()).Props; !reflect.DeepEqual(got, want) {
			t.Errorf("props = %v, want %v", got, want)
		}
	}
}

func TestSeeOtherResponseController(t *testing.T) {
	// A handler behind Middleware sets its deadline on a PUT, through the
	// 303 writer to the server's.
	e := newEngine(t, Config{})
	h := e.Middleware(func(w http.ResponseWriter, _ *http.Request) error {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			return err
		}

		_, err := io.WriteString(w, "ok")

		return err
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			http.Error(w, err.Error(), 500)
		}
	}))
	defer srv.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || string(b) != "ok" {
		t.Errorf("got %d %q, %v; want 200 ok", resp.StatusCode, b, err)
	}
}

// loopA embeds loopB, which embeds loopA back.
type loopA struct {
	*loopB
	A int `json:"a"`
}

// loopB embeds loopA, so the walk meets loopA again one level down.
type loopB struct {
	*loopA
	B int `json:"b"`
}

func TestStructPropsEmbedLoop(t *testing.T) {
	// A struct embedding itself through another ends the walk, and the props
	// are the fields encoding/json keeps.
	e := newEngine(t, Config{})
	v := loopA{loopB: &loopB{B: 2}, A: 1}
	w := httptest.NewRecorder()
	if err := e.Render(w, inertia(e, "/"), "C", v); err != nil {
		t.Fatal(err)
	}

	b, err := jsonwire.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	var want map[string]any
	if err := jsonwire.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}

	if got := decode(t, w.Body.String()).Props; !reflect.DeepEqual(got, want) {
		t.Errorf("props = %v, want %v", got, want)
	}
}
