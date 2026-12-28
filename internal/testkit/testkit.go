// Package testkit holds the helpers the framework's tests share. Only tests
// import it.
package testkit

import (
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/registry"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/web"
)

// Router returns a router on web's defaults that logs nowhere.
func Router(t testing.TB) *web.Router {
	t.Helper()
	r, _ := LoggedRouter(t, io.Discard)

	return r
}

// LoggedRouter returns a router on web's defaults and its logger, which
// writes JSON lines from level debug to w.
func LoggedRouter(t testing.TB, w io.Writer) (*web.Router, *log.Logger) {
	t.Helper()

	// Log to w.
	logger, err := log.NewWriter(log.Config{Format: "json", Level: "debug"}, w)
	check(t, err)

	// Build the router.
	r, err := web.New(web.DefaultConfig(), logger)
	check(t, err)

	return r, logger
}

// WantProblem fails t unless w holds a problem response with status and
// class.
func WantProblem(t testing.TB, w *httptest.ResponseRecorder, status int, class string) {
	t.Helper()

	// Check the status first.
	if w.Code != status {
		t.Fatalf("status = %d, want %d; body %s", w.Code, status, w.Body)
	}

	// The body names the same status and the class.
	var body struct {
		Status int    `json:"status"`
		Class  string `json:"class"`
	}

	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Status != status || body.Class != class {
		t.Fatalf("body = %s (%v), want status %d class %q", w.Body, err, status, class)
	}
}

// Keyring returns a keyring on a fresh key.
func Keyring(t testing.TB) *crypt.Keyring {
	t.Helper()
	k, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	check(t, err)

	return k
}

// Clock is a fake time that moves only when the test says.
type Clock struct {
	// T is the time it shows.
	T time.Time
}

// Add moves the clock by d.
func (c *Clock) Add(d time.Duration) { c.T = c.T.Add(d) }

// FakeClock points *now, a package's clock hook, at a Clock that starts at
// a fixed time, and restores it at cleanup. Tests that use it do not run in
// parallel.
func FakeClock(t testing.TB, now *func() time.Time) *Clock {
	t.Helper()
	c := &Clock{T: time.Unix(1_800_000_000, 0)}
	old := *now
	*now = func() time.Time { return c.T }
	t.Cleanup(func() { *now = old })

	return c
}

// Spans keeps the spans a tracer exports.
type Spans struct {
	// mu guards list.
	mu sync.Mutex
	// list is the spans, in export order.
	list []trace.SpanData
}

// Export keeps a copy of spans.
func (s *Spans) Export(_ context.Context, spans []trace.SpanData) error {
	s.mu.Lock()
	s.list = append(s.list, spans...)
	s.mu.Unlock()

	return nil
}

// Tracer returns a tracer that sends every trace to Spans. Closing it sends
// what waits; Spans.Wait does that.
func Tracer(t testing.TB) (*trace.Tracer, *Spans) {
	t.Helper()
	s := &Spans{}
	cfg := trace.DefaultConfig()
	cfg.Send, cfg.Rate = []string{"all"}, 0
	tr, err := trace.New(cfg, s)
	check(t, err)
	t.Cleanup(func() { tr.Close() })

	return tr, s
}

// Wait closes tr, which sends what waits, and returns the spans.
func (s *Spans) Wait(t testing.TB, tr *trace.Tracer) []trace.SpanData {
	t.Helper()
	check(t, tr.Close())
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.list
}

// Find returns the first span named name, or fails t.
func Find(t testing.TB, spans []trace.SpanData, name string) trace.SpanData {
	t.Helper()
	i := slices.IndexFunc(spans, func(sd trace.SpanData) bool { return sd.Name == name })
	if i < 0 {
		t.Fatalf("no span %q in %d spans", name, len(spans))
	}

	return spans[i]
}

// Attr returns the value of the attribute key of sd, or the zero value.
func Attr(sd trace.SpanData, key string) slog.Value {
	for _, a := range sd.Attrs {
		if a.Key == key {
			return a.Value
		}
	}

	return slog.Value{}
}

// ErrOf returns the error of a call that also returns a value, such as a
// session Store's Save.
func ErrOf[T any](_ T, err error) error { return err }

// check fails t when err is not nil.
func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Events adds evs as an app would, and returns the func that closes them,
// which runs the After listeners still waiting. Cleanup closes them too.
func Events(t testing.TB, evs ...event.Event) func() {
	t.Helper()
	ls := make([]probe.Listener, len(evs))
	for i, e := range evs {
		ls[i] = probe.ListenerOf(e)
	}

	b, err := probe.Attach(ls, func(string, ...any) {}, func(string, ...any) {})
	check(t, err)
	t.Cleanup(b.Close)

	return b.Close
}

// Got keeps the events of type T an After listener gets.
type Got[T any] struct {
	// mu guards list.
	mu sync.Mutex
	// list is the events, in order.
	list []T
}

// Listener returns the After listener that keeps each event.
func (g *Got[T]) Listener() event.Event {
	return event.After(func(_ context.Context, e T) {
		g.mu.Lock()
		g.list = append(g.list, e)
		g.mu.Unlock()
	})
}

// List returns the events kept so far.
func (g *Got[T]) List() []T {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.list)
}

// Imported returns the drivers the test binary registered for service, such
// as cache, sorted.
func Imported(service string) []string {
	for _, svc := range registry.All() {
		if svc.Name == service {
			return svc.Drivers
		}
	}

	return nil
}

// NoDriver returns how the error of a driver service does not have ends.
func NoDriver(service string) string {
	return "import a driver package for it; imported: " + strings.Join(Imported(service), ", ")
}
