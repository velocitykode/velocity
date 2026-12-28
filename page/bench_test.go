package page

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// discard is a ResponseWriter that drops the body and keeps one header map.
type discard struct{ h http.Header }

// Header returns the header map.
func (d *discard) Header() http.Header { return d.h }

// Write drops b.
func (d *discard) Write(b []byte) (int, error) { return len(b), nil }

// WriteHeader drops the status.
func (d *discard) WriteHeader(int) {}

// benchEngine is an engine with assets, shared props and a nonce.
func benchEngine(b *testing.B) *Engine {
	return newEngine(b, Config{
		Manifest: meta(b),
		Entry:    "resources/js/app.tsx",
		Shared:   Props{"app": map[string]any{"name": "Velocity", "env": "prod"}},
		PerRequest: func(r *http.Request) (Props, error) {
			return Props{"auth": map[string]any{"user": "ada", "id": 7}}, nil
		},
		Nonce: func(*http.Request) string { return "rAnd0mN0nce" },
	})
}

// benchProps are the props of a typical page.
type benchProps struct {
	Title string   `json:"title"`
	Users []string `json:"users"`
	Count int      `json:"count"`
	Stats Prop     `json:"stats"`
	Extra Prop     `json:"extra"`
}

// props returns the page's props.
func props() benchProps {
	return benchProps{
		Title: "Users",
		Users: []string{"ada", "grace", "linus", "ken", "rob"},
		Count: 5,
		Stats: Lazy(func(context.Context) (any, error) { return 42, nil }),
		Extra: Optional(func(context.Context) (any, error) { return "x", nil }),
	}
}

// run renders r with the engine until b.Loop ends.
func run(b *testing.B, e *Engine, r *http.Request) {
	w := &discard{h: http.Header{}}
	p := props()

	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		if err := e.Render(w, r, "Users/Index", p); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRenderHTML(b *testing.B) {
	e := benchEngine(b)
	run(b, e, httptest.NewRequest(http.MethodGet, "/users?page=2", nil))
}

func BenchmarkRenderJSON(b *testing.B) {
	e := benchEngine(b)
	run(b, e, inertia(e, "/users?page=2"))
}

func BenchmarkRenderPartial(b *testing.B) {
	e := benchEngine(b)
	r := inertia(e, "/users?page=2")
	r.Header.Set(headerPartialComponent, "Users/Index")
	r.Header.Set(headerPartialData, "users,extra")
	run(b, e, r)
}

func BenchmarkRenderJSONMap(b *testing.B) {
	e := benchEngine(b)
	r := inertia(e, "/users?page=2")
	w := &discard{h: http.Header{}}
	p := Props{"title": "Users", "users": []string{"ada", "grace", "linus", "ken", "rob"}, "count": 5}

	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		if err := e.Render(w, r, "Users/Index", p); err != nil {
			b.Fatal(err)
		}
	}
}
