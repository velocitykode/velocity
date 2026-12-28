package page_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/page"
	"go.vel.build/velocity/web"
)

// TestTrace checks that a render is a span named by its component, failed
// when the render fails.
func TestTrace(t *testing.T) {
	e := newEngine(t, page.Config{})
	tr, spans := testkit.Tracer(t)
	r := newRouter(t, e, map[string]web.Handler{
		"GET /users": func(w http.ResponseWriter, req *http.Request) error {
			return e.Render(w, req, "Users/Index", page.Props{"n": 1})
		},
		"GET /bad": func(w http.ResponseWriter, req *http.Request) error {
			return e.Render(w, req, "", nil)
		},
	})
	r.Trace(tr)

	for _, p := range []string{"/users", "/bad"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
	}

	got := spans.Wait(t, tr)
	ok := testkit.Find(t, got, "page Users/Index")
	bad := testkit.Find(t, got, "page ")
	if ok.Failed || testkit.Attr(ok, "velocity.page.component").String() != "Users/Index" || !bad.Failed {
		t.Fatalf("ok %+v, bad %+v", ok, bad)
	}

	if ok.Parent != testkit.Find(t, got, "GET /users").SpanID {
		t.Fatal("render span is not under the request")
	}

}
