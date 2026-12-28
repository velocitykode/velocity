package velocity

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/web"
)

// TestEvents checks that Events adds Before and After listeners for the
// app's life, logs an After listener's panic, and that Close removes them
// after running the waiting ones.
func TestEvents(t *testing.T) {
	type cfg struct {
		LogStack []string
		LogFile  string
	}

	file := filepath.Join(t.TempDir(), "app.log")
	a, err := newApp(cfg{LogStack: []string{"file"}, LogFile: file})
	if err != nil {
		t.Fatal(err)
	}

	// An After listener for failed requests, one that panics, and the
	// commands' events.
	var mu sync.Mutex
	var got []string
	keep := func(s string) {
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
	}

	a.Events(
		event.After(func(_ context.Context, e web.RequestFailed) { keep("failed " + e.Route) }),
		event.After(func(_ context.Context, e web.RequestHandled) { panic("boom") }),
		event.After(func(_ context.Context, e CommandStarted) { keep("started " + e.Name) }),
		event.After(func(_ context.Context, e CommandFinished) { keep("finished " + e.Name + " " + e.Error) }),
	)

	a.Web.Handle("GET /no", func(http.ResponseWriter, *http.Request) error { return errors.New("no") })
	a.Web.Handle("GET /ok", func(http.ResponseWriter, *http.Request) error { return nil })
	a.Web.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/no", nil))
	a.Web.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/ok", nil))

	fakeOut(t)
	run(t, a, []string{"fail"}, Command{Name: "fail", Run: func(context.Context, *App, Input) error { return context.Canceled }})

	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	if s := strings.Join(got, ", "); s != "failed GET /no, started fail, finished fail canceled" {
		t.Fatalf("got %s", s)
	}

	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(b), `level=ERROR msg="event: listener panicked" event=web.RequestHandled panic=boom`) {
		t.Fatalf("log = %s", b)
	}
}

// TestEventsPanic checks that a type that is no event panics, naming it.
func TestEventsPanic(t *testing.T) {
	a := &App{}
	defer func() {
		if v := recover(); v != "velocity: event: struct {} is not an event" {
			t.Fatalf("recover = %v", v)
		}
	}()

	a.Events(event.After(func(context.Context, struct{}) {}))
}

// TestEventsDropped checks that events a full queue dropped are a warning
// line at Close.
func TestEventsDropped(t *testing.T) {
	type cfg struct {
		LogStack []string
		LogFile  string
	}

	file := filepath.Join(t.TempDir(), "app.log")
	a, err := newApp(cfg{LogStack: []string{"file"}, LogFile: file})
	if err != nil {
		t.Fatal(err)
	}

	// The first event holds the listener while the queue fills.
	release := make(chan struct{})
	var once sync.Once
	a.Events(event.After(func(context.Context, CommandStarted) { once.Do(func() { <-release }) }))
	for range 3 * 4096 {
		commandStarted.Emit(t.Context(), CommandStarted{})
	}

	close(release)
	a.Close()

	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(b), `level=WARN msg="event: events not delivered" count=`) {
		t.Fatalf("log = %s", b)
	}
}
