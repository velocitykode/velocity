package redis_test

import (
	"context"
	"crypto/rand"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/sse"
	_ "go.vel.build/velocity/sse/redis"
	"go.vel.build/velocity/webtest"
)

// redisURL is a real server to run the flow on too, such as
// redis://127.0.0.1:6379/15; without it, only the fake runs.
var redisURL = os.Getenv("REDIS_TEST_URL")

// streamID is an event id of the redis driver.
var streamID = regexp.MustCompile(`^[0-9]+-[0-9]+$`)

// rig is a hub on the redis driver, a client of its route GET /events,
// whose channels are the ch query, the streams that opened, and the log.
type rig struct {
	hub    *sse.Hub
	c      *webtest.Client
	opened chan sse.Opened
	log    string
}

// open returns a rig on the server url, under prefix, with the app's SSE
// fields.
func open(t *testing.T, url, prefix string, fields map[string]any) *rig {
	t.Helper()

	logFile := filepath.Join(t.TempDir(), "app.log")
	all := map[string]any{"SSEDriver": "redis", "SSEURL": config.NewSecret(url), "SSEPrefix": prefix, "SSEReplayMax": 1000, "SSEBuffer": 1000, "LogStack": []string{"file"}, "LogFile": logFile, "LogFormat": "json"}
	maps.Copy(all, fields)
	app := apptest.New(t, nil, all)
	hub, err := sse.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { hub.Close() })
	r := &rig{hub: hub, c: webtest.New(t, app.Web), opened: make(chan sse.Opened, 10), log: logFile}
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
	select {
	case <-r.opened:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not open")
	}

	return s
}

// publish publishes an event named name on ch.
func (r *rig) publish(t *testing.T, ch, name string) error {
	t.Helper()

	return r.hub.Publish(t.Context(), nil, ch, sse.Event{Name: name, Data: name})
}

// waitLog waits up to 5s for the log to hold text n times.
func (r *rig) waitLog(t *testing.T, text string, n int) {
	t.Helper()

	for range 500 {
		b, _ := os.ReadFile(r.log)
		if strings.Count(string(b), text) >= n {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	b, _ := os.ReadFile(r.log)
	t.Fatalf("log holds %q fewer than %d times:\n%s", text, n, b)
}

// servers runs fn on the fake, and on the real server when there is one.
func servers(t *testing.T, fn func(t *testing.T, url string)) {
	t.Run("fake", func(t *testing.T) { fn(t, "redis://"+startFake(t).addr) })
	t.Run("redis", func(t *testing.T) {
		if redisURL == "" {
			t.Skip("REDIS_TEST_URL is not set")
		}

		fn(t, redisURL)
	})
}

// prefix returns a prefix of its own for a test, so runs on one server
// never meet.
func prefix() string { return "ssetest" + strings.ToLower(rand.Text()[:8]) }

// TestFlow checks the driver end to end: a hub starts after the events
// already there, a stream gets the live events of its channels, and a
// reconnect gets what it missed, over more than a page, or a reset.
func TestFlow(t *testing.T) {
	servers(t, func(t *testing.T, url string) {
		p := prefix()
		first := open(t, url, p, nil)
		if err := first.publish(t, "a", "before"); err != nil {
			t.Fatal(err)
		}

		r := open(t, url, p, nil)
		s := r.stream(t, "a", "")
		for _, ch := range []string{"b", "a"} {
			if err := r.publish(t, ch, "live-"+ch); err != nil {
				t.Fatal(err)
			}
		}

		e := s.Next().Is("live-a")
		if !streamID.MatchString(e.ID) {
			t.Fatalf("id %q", e.ID)
		}

		// More than a page after the id, on two channels.
		for i := range 600 {
			if err := r.publish(t, []string{"a", "c"}[i%2], "m"+strconv.Itoa(i)); err != nil {
				t.Fatal(err)
			}
		}

		again := r.stream(t, "c", e.ID)
		for i := 1; i < 600; i += 2 {
			again.Next().Is("m" + strconv.Itoa(i))
		}

		again.Close()
		for _, id := range []string{"x", "1-x", "1-0"} {
			reset := r.stream(t, "a", id)
			reset.Next().Is("reset")
			reset.Close()
		}
	})
}

// TestOpenRefuses checks the URLs and prefixes Open refuses, naming the
// app field, and those it takes.
func TestOpenRefuses(t *testing.T) {
	for _, url := range []string{"", "%", "redis:opaque", "redis://h/?db=1", "redis://h/#x", "redis:///0", "http://h", "redis://ada@h", "redis://h/x", "redis://h/1x"} {
		_, err := sse.Open(t.Context(), apptest.New(t, nil, map[string]any{"SSEDriver": "redis", "SSEURL": config.NewSecret(url)}))
		if err == nil || !strings.Contains(err.Error(), "SSEURL") || strings.Contains(err.Error(), "ada") {
			t.Errorf("URL %q = %v", url, err)
		}
	}

	for _, p := range []string{"", "a b", "a:b"} {
		_, err := sse.Open(t.Context(), apptest.New(t, nil, map[string]any{"SSEDriver": "redis", "SSEURL": config.NewSecret("redis://h"), "SSEPrefix": p}))
		if err == nil || !strings.Contains(err.Error(), "SSEPrefix") {
			t.Errorf("prefix %q = %v", p, err)
		}
	}

	// A login and a database go to the server; a TLS URL opens too.
	f := startFake(t)
	r := open(t, "redis://ada:secret@"+f.addr+"/2", prefix(), nil)
	if err := r.publish(t, "a", "x"); err != nil {
		t.Fatal(err)
	}

	tls, err := sse.Open(t.Context(), apptest.New(t, nil, map[string]any{"SSEDriver": "redis", "SSEURL": config.NewSecret("rediss://127.0.0.1:1")}))
	if err != nil {
		t.Fatal(err)
	}

	tls.Close()
}

// TestFaults checks each reply the driver refuses or that fails: a failed
// publish, a Listen that fails at its start, at a read, on a reply of the
// wrong shape, and a replay that fails.
func TestFaults(t *testing.T) {
	f := startFake(t)
	f.block = 10 * time.Millisecond
	bad := "+OK\r\n"

	// Listen fails at its start, twice, then reads; its waits run out.
	f.set("XREVRANGE", "-ERR down\r\n", bad)
	r := open(t, "redis://"+f.addr, prefix(), nil)
	r.waitLog(t, "sse: listen failed", 2)
	s := r.stream(t, "a", "")

	// Each bad read fails Listen, which reads again from where it was.
	n := 2
	for _, reply := range []string{"-ERR down\r\n", bad, "*1\r\n*2\r\n$1\r\nk\r\n+OK\r\n", "*1\r\n*2\r\n$1\r\nk\r\n*1\r\n*1\r\n$1\r\nx\r\n", "*1\r\n*2\r\n$1\r\nk\r\n*1\r\n*2\r\n$3\r\n1-0\r\n*1\r\n$1\r\nc\r\n"} {
		f.set("XREAD", reply)
		n++
		r.waitLog(t, "sse: listen failed", n)
		if err := r.publish(t, "a", "after"); err != nil {
			t.Fatal(err)
		}

		s.Next().Is("after")
	}

	// A publish the server refuses fails.
	f.set("XADD", "-ERR full\r\n")
	if err := r.publish(t, "a", "x"); err == nil || !strings.Contains(err.Error(), "sse: publish to a: ") {
		t.Fatalf("publish = %v", err)
	}

	// A replay whose reads fail ends the stream; one of the wrong shape
	// is a reset.
	if err := r.publish(t, "a", "mark"); err != nil {
		t.Fatal(err)
	}

	id := s.Next().ID
	for _, replies := range [][]string{{"-ERR down\r\n"}, {"", "-ERR down\r\n"}, {"", bad}} {
		f.set("XRANGE", replies...)
		r.c.Header("Last-Event-ID", id).Stream("/events?ch=a").Ended()
	}

	f.set("XRANGE", bad)
	reset := r.stream(t, "a", id)
	reset.Next().Is("reset")

	// More than 2000 events of other channels after the id is a reset,
	// not an endless read.
	for range 2001 {
		if err := r.publish(t, "z", "noise"); err != nil {
			t.Fatal(err)
		}
	}

	far := r.stream(t, "a", id)
	far.Next().Is("reset")
}
