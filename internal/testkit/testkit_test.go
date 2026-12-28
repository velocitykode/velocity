package testkit

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/registry"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// fakeT is a testing.TB that records a Fatal and stops its goroutine.
type fakeT struct {
	testing.TB
	failed bool
}

func (f *fakeT) Helper() {}

func (f *fakeT) Fatal(...any) { f.failed = true; runtime.Goexit() }

func (f *fakeT) Fatalf(string, ...any) { f.failed = true; runtime.Goexit() }

// fails reports whether fn calls Fatal on the fake.
func fails(t *testing.T, fn func(tb testing.TB)) bool {
	f := &fakeT{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	<-done

	return f.failed
}

// TestRouter checks that LoggedRouter logs JSON lines to w.
func TestRouter(t *testing.T) {
	var buf bytes.Buffer
	r, logger := LoggedRouter(t, &buf)
	r.Handle("GET /", func(http.ResponseWriter, *http.Request) error { return problem.Forbidden })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	logger.Debug(t.Context(), "debug line")
	if !strings.Contains(buf.String(), `"msg":"debug line"`) {
		t.Errorf("logs = %s", buf.String())
	}

	if Router(t) == nil {
		t.Error("Router = nil")
	}
}

// TestWantProblem checks that WantProblem passes a matching problem and
// fails a wrong status, class or body.
func TestWantProblem(t *testing.T) {
	r := Router(t)
	r.Handle("GET /", func(http.ResponseWriter, *http.Request) error { return problem.Forbidden })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	WantProblem(t, w, http.StatusForbidden, "forbidden")

	for _, tt := range []struct {
		status int
		class  string
	}{{http.StatusNotFound, "forbidden"}, {http.StatusForbidden, "not found"}} {
		if !fails(t, func(tb testing.TB) { WantProblem(tb, w, tt.status, tt.class) }) {
			t.Errorf("WantProblem(%d, %q) passed", tt.status, tt.class)
		}
	}
}

// TestKeyring checks that Keyring gives a working keyring.
func TestKeyring(t *testing.T) {
	k := Keyring(t)
	s, err := k.Encrypt("test", []byte("hi"))
	if err != nil {
		t.Fatal(err)
	}

	if got, err := k.Decrypt("test", s); err != nil || string(got) != "hi" {
		t.Errorf("Decrypt = %q, %v", got, err)
	}
}

// TestFakeClock checks that FakeClock moves only when told and restores the
// hook after the test.
func TestFakeClock(t *testing.T) {
	now := time.Now
	t.Run("fake", func(t *testing.T) {
		c := FakeClock(t, &now)
		start := now()
		c.Add(time.Minute)
		if got := now(); got.Sub(start) != time.Minute || !got.Equal(c.T) {
			t.Errorf("now = %s after a minute from %s", got, start)
		}
	})

	if now().Year() < 2026 {
		t.Errorf("now not restored: %s", now())
	}
}

// TestCheck checks that check fails t on an error only.
func TestCheck(t *testing.T) {
	if fails(t, func(tb testing.TB) { check(tb, nil) }) || !fails(t, func(tb testing.TB) { check(tb, problem.Forbidden) }) {
		t.Error("check failed on nil, or passed an error")
	}
}

// TestErrOf checks that ErrOf drops the value.
func TestErrOf(t *testing.T) {
	if err := ErrOf(1, problem.Forbidden); err != problem.Forbidden {
		t.Errorf("ErrOf = %v", err)
	}
}

// TestTracer checks that Tracer's spans come back from Wait, that Find
// fails on a missing name, and that Attr reads an attribute.
func TestTracer(t *testing.T) {
	r := Router(t)
	tr, spans := Tracer(t)
	r.Trace(tr)
	r.Handle("GET /", func(http.ResponseWriter, *http.Request) error { return nil })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	got := spans.Wait(t, tr)
	root := Find(t, got, "GET /")
	if Attr(root, "url.path").String() != "/" || Attr(root, "none").Kind() != slog.KindAny {
		t.Fatalf("root = %+v", root)
	}

	if !fails(t, func(tb testing.TB) { Find(tb, got, "missing") }) {
		t.Fatal("Find passed a missing span")
	}
}

// TestEvents checks that Events adds listeners, that Got keeps what they
// get, and that the returned func runs the waiting ones.
func TestEvents(t *testing.T) {
	r := Router(t)
	r.Handle("GET /", func(http.ResponseWriter, *http.Request) error { return nil })

	var got Got[web.RequestHandled]
	stop := Events(t, got.Listener())
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	stop()

	if list := got.List(); len(list) != 1 || list[0].Route != "GET /" {
		t.Fatalf("got %+v", list)
	}

	if !fails(t, func(tb testing.TB) { Events(tb, new(Got[struct{}]).Listener()) }) {
		t.Fatal("Events took a type that is no event")
	}
}

// TestImported checks the drivers of a service, and how the error of one it
// does not have ends.
func TestImported(t *testing.T) {
	r := registry.New[int]("test-imported")
	r.Add("b", 1)
	r.Add("a", 2)
	if got := Imported("test-imported"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("Imported = %q", got)
	}

	if got := Imported("test-other"); got != nil {
		t.Errorf("no such service = %q", got)
	}

	if _, err := r.Find("c", errors.New("none")); !strings.HasSuffix(err.Error(), NoDriver("test-imported")) {
		t.Errorf("Find = %v, want the end %q", err, NoDriver("test-imported"))
	}
}
