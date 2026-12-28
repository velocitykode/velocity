package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity/config"
)

func TestDiscoverKeyedByUsedToken(t *testing.T) {
	// The server takes only t2 and keeps its answer a minute: the first
	// token's 401 is told to the source, which lets the client resend.
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.H.Get("Authorization") != "Bearer t2" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		replyJSON(w, r.ID, map[string]any{"supportedVersions": []string{Latest}, "capabilities": map[string]any{}, "ttlMs": 60000})
	}

	c := connectTo(t, f, Token(&countingSource{allow: true}))
	if _, err := c.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}

	// The answer is kept under t2, the token it came with, and no other.
	_, two := c.sh.cache.get(tokenKey(config.NewSecret("t2")) + "\x00server/discover")
	_, one := c.sh.cache.get(tokenKey(config.NewSecret("t1")) + "\x00server/discover")
	_, three := c.sh.cache.get(tokenKey(config.NewSecret("t3")) + "\x00server/discover")
	if !two || one || three {
		t.Fatalf("kept under t1 %v, t2 %v, t3 %v", one, two, three)
	}

	// A token that cannot be read keeps nothing.
	bad := connectTo(t, f, Token(&countingSource{err: errors.New("no token")}))
	if _, err := bad.Discover(t.Context()); err == nil {
		t.Fatal("no error")
	}

	if n := len(bad.sh.cache.entries); n != 0 {
		t.Fatalf("kept %d entries", n)
	}
}

// childOf waits for the "child N" line in logs and returns N.
func childOf(t *testing.T, logs *lines) int {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, after, ok := strings.Cut(logs.String(), "child "); ok {
			pid, _ := strconv.Atoi(strings.TrimRightFunc(after[:strings.IndexAny(after, "\"\n")], func(r rune) bool { return r < '0' || r > '9' }))

			return pid
		}
	}

	t.Fatalf("no child: %s", logs)

	return 0
}

func TestStdioOrphanKilled(t *testing.T) {
	// The server exits on its own and leaves a child: Close still ends the
	// group.
	c, logs := spawn(t, "orphan", Configure(func(cfg *ClientConfig) { cfg.Grace = 20 * time.Millisecond }))
	for _, err := range c.sh.t.Send(t.Context(), Outgoing{Method: "notifications/initialized"}) {
		_ = err
	}

	pid := childOf(t, logs)
	<-c.sh.t.(*process).exited
	c.Close()
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d outlived Close", pid)
		}
	}
}

func TestStdioEndedLineNotSent(t *testing.T) {
	// A line whose ctx ended before the writer took it is not written.
	r, w := io.Pipe()
	p := &process{writes: make(chan pipeWrite), exited: make(chan struct{}), in: w}
	go p.writeIn()
	t.Cleanup(func() { close(p.exited); r.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	p.writes <- pipeWrite{ctx: ctx, b: []byte("x\n"), done: done}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("ended line = %v", err)
	}

	// A live one is written.
	go func() { _ = p.write(t.Context(), []byte("y")) }()
	b := make([]byte, 2)
	if _, err := io.ReadFull(r, b); err != nil || string(b) != "y\n" {
		t.Fatalf("read %q %v", b, err)
	}
}

func TestLegacyLockWaitEnds(t *testing.T) {
	// A waiter for a scope's initialize stops at its own ctx's end; the
	// lock is forgotten once the holder lets go.
	ss := newSessions(4)
	unlock, err := ss.lock(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := ss.lock(ctx, "s"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter = %v", err)
	}

	unlock()
	if n := len(ss.opening); n != 0 {
		t.Fatalf("%d locks left", n)
	}

	// A legacy call waiting on another's initialize ends with its ctx.
	c := connectTo(t, newOldServer("404"))
	hold, err := c.sh.sessions.lock(t.Context(), c.scope)
	if err != nil {
		t.Fatal(err)
	}

	defer hold()
	ctx, cancel = context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := c.session(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("session = %v", err)
	}
}

func TestDefaultPortsStripped(t *testing.T) {
	// :443 on https and :80 on http go, so the URL matches a token's
	// resource.
	for raw, want := range map[string]string{
		"https://mcp.test:443/mcp": "https://mcp.test/mcp",
		"http://mcp.internal:80/a": "http://mcp.internal/a",
		"http://mcp.internal:8080": "http://mcp.internal:8080",
	} {
		u, err := serverURL(raw, []string{"mcp.internal", "mcp.internal:8080"})
		if err != nil || u.String() != want {
			t.Errorf("%s = %v %v", raw, u, err)
		}
	}
}

func TestFinalProgressKept(t *testing.T) {
	// The note that reaches the total passes even within 100ms of the last.
	var th throttle
	var got []float64
	f := func(p ProgressNote) { got = append(got, p.Done) }
	th.pass(jsontext.Value(`{"progress":1,"total":3}`), f)
	th.pass(jsontext.Value(`{"progress":2,"total":3}`), f)
	th.pass(jsontext.Value(`{"progress":3,"total":3}`), f)
	th.pass(jsontext.Value(`{"progress":4}`), f)
	if len(got) != 2 || got[1] != 3 {
		t.Fatalf("passed %v", got)
	}

	// Only the first final note skips the throttle; a burst of them after
	// it is throttled like any other.
	for range 200 {
		th.pass(jsontext.Value(`{"progress":3,"total":3}`), f)
	}

	if len(got) != 2 {
		t.Fatalf("a burst of final notes passed %d more", len(got)-2)
	}
}
