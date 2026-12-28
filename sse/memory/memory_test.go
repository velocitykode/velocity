package memory_test

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/sse"
	_ "go.vel.build/velocity/sse/memory"
	"go.vel.build/velocity/webtest"
)

// rig is a hub on the memory driver, a client of its route GET /events,
// whose channels are the ch query, and the streams that opened.
type rig struct {
	hub    *sse.Hub
	c      *webtest.Client
	opened chan sse.Opened
}

// open returns a rig with the app's SSE fields.
func open(t *testing.T, fields map[string]any) *rig {
	t.Helper()

	all := map[string]any{"SSEDriver": "memory"}
	maps.Copy(all, fields)
	app := apptest.New(t, nil, all)
	hub, err := sse.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { hub.Close() })
	r := &rig{hub: hub, c: webtest.New(t, app.Web), opened: make(chan sse.Opened, 10)}
	app.Events(event.After(func(_ context.Context, e sse.Opened) { r.opened <- e }))
	app.Web.Handle("GET /events", hub.Stream(func(r *http.Request) ([]string, error) {
		return strings.Split(r.URL.Query().Get("ch"), ","), nil
	}))

	return r
}

// stream opens a stream on ch, with last as its Last-Event-ID unless "",
// and waits until it has opened.
func (r *rig) stream(t *testing.T, ch, last string) *webtest.Stream {
	t.Helper()

	c := r.c
	if last != "" {
		c = c.Header("Last-Event-ID", last)
	}

	s := c.Stream("/events?ch=" + ch)
	<-r.opened

	return s
}

// publish publishes an event named name on ch.
func (r *rig) publish(t *testing.T, ch, name string) {
	t.Helper()

	if err := r.hub.Publish(t.Context(), nil, ch, sse.Event{Name: name, Data: name}); err != nil {
		t.Fatal(err)
	}
}

// TestLive checks that a stream gets the events of its channels as they
// are published, numbered in order.
func TestLive(t *testing.T) {
	r := open(t, nil)
	s := r.stream(t, "a", "")
	r.publish(t, "b", "skip")
	r.publish(t, "a", "hello")
	if e := s.Next(); e.Name != "hello" || e.ID != "2" {
		t.Fatalf("event = %+v", e)
	}
}

// TestReplay checks a reconnect: the events after its last id on its
// channels, and a reset when the id is not a number, is not kept, or is
// followed by more than ReplayMax.
func TestReplay(t *testing.T) {
	r := open(t, map[string]any{"SSEReplayMax": 2})
	for _, ch := range []string{"a", "b", "a"} {
		r.publish(t, ch, "on-"+ch)
	}

	s := r.stream(t, "a", "1")
	if e := s.Next(); e.Name != "on-a" || e.ID != "3" {
		t.Fatalf("replayed %+v", e)
	}

	s.Close()
	for range 3 {
		r.publish(t, "a", "more")
	}

	for _, id := range []string{"x", "0", "99", "1"} {
		s := r.stream(t, "a", id)
		s.Next().Is("reset")
		s.Close()
	}
}

// TestKeep checks that events past Replay, and past 10,000, are no longer
// kept.
func TestKeep(t *testing.T) {
	r := open(t, map[string]any{"SSEReplay": 50 * time.Millisecond})
	r.publish(t, "a", "old")
	time.Sleep(80 * time.Millisecond)
	r.publish(t, "a", "new")
	s := r.stream(t, "a", "1")
	s.Next().Is("reset")
	s.Close()

	r = open(t, nil)
	for range 2001 {
		r.publish(t, "a", "many")
	}

	s = r.stream(t, "a", "1")
	s.Next().Is("reset")
	s.Close()
	s = r.stream(t, "a", "2")
	s.Next().Is("reset")
	s.Close()
}
