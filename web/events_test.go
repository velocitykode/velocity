package web_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// TestEvents checks RequestHandled and RequestFailed: route, status, class
// and panic, and that no request makes an event without a listener.
func TestEvents(t *testing.T) {
	r := testkit.Router(t)
	r.Handle("GET /users/{id}", func(w http.ResponseWriter, _ *http.Request) error { return nil })
	r.Handle("GET /gone", func(http.ResponseWriter, *http.Request) error { return problem.NotFound })
	r.Handle("GET /fail", func(http.ResponseWriter, *http.Request) error { return errors.New("boom") })
	r.Handle("GET /panic", func(http.ResponseWriter, *http.Request) error { panic("oops") })
	send := func(path string) {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}

	send("/users/1")

	var handled testkit.Got[web.RequestHandled]
	var failed testkit.Got[web.RequestFailed]
	stop := testkit.Events(t, handled.Listener(), failed.Listener())
	for _, p := range []string{"/users/7", "/gone", "/fail", "/panic"} {
		send(p)
	}
	stop()

	h := handled.List()
	if len(h) != 1 || h[0].Method != "GET" || h[0].Path != "/users/7" || h[0].Route != "GET /users/{id}" || h[0].Status != 200 || h[0].Duration <= 0 {
		t.Fatalf("handled %+v", h)
	}

	f := failed.List()
	if len(f) != 3 || f[0].Status != 404 || f[0].Class != "not found" || f[0].Panic || f[1].Status != 500 || f[1].Class != "internal" || !f[2].Panic || f[2].Route != "GET /panic" {
		t.Fatalf("failed %+v", f)
	}
}
