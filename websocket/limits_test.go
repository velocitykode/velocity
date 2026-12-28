package websocket

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/sse"
)

// TestLeavePanic checks that a panic in the app's Leave still lets the
// connection go and Close return.
func TestLeavePanic(t *testing.T) {
	s := Socket{
		Join:  func(*http.Request, string) error { return nil },
		Leave: func(*http.Request, string) { panic("leave") },
	}
	r := newRig(t, nil, &s)
	c := r.dial(t)
	c.send(text(`{"type":"join","channel":"a"}`))
	c.read()
	c.nc.Close()
	waitFor(t, "the conn to finish", func() bool { return r.conns() == 0 })

	done := make(chan struct{})
	go func() { r.ws.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close blocked after a panic in Leave")
	}

	if !strings.Contains(r.log.String(), "websocket: Leave panicked") {
		t.Errorf("log = %s", r.log.String())
	}
}

// TestCloseBounded checks that Close returns after twice the close wait
// even while a Receive ignores its context.
func TestCloseBounded(t *testing.T) {
	old := closeWait
	closeWait = 50 * time.Millisecond
	t.Cleanup(func() { closeWait = old })

	release := make(chan struct{})
	started := make(chan struct{})
	s := Socket{
		Join: func(*http.Request, string) error { return nil },
		Receive: func(context.Context, *http.Request, Message) error {
			close(started)
			<-release

			return nil
		},
	}
	r := newRig(t, nil, &s)
	c := r.dial(t)
	c.send(text(`{"type":"join","channel":"a"}`))
	c.read()
	t.Cleanup(func() { close(release) })
	c.send(text(`{"type":"send","channel":"a","event":"hang"}`))
	<-started
	start := time.Now()
	r.ws.Close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Close took %s", d)
	}
}

// TestAnonymousPerAddress checks that one client address opens at most 20
// anonymous connections, and a signed-in user still gets in.
func TestAnonymousPerAddress(t *testing.T) {
	s := Socket{Join: func(*http.Request, string) error { return nil }}
	r := newRig(t, map[string]any{"WSMaxPerUser": 1, "WSMaxConns": 30}, &s)
	for i := range 20 {
		if err := r.client(t).Socket("/ws").Join("a"); err != nil {
			t.Fatalf("anonymous %d: %v", i+1, err)
		}
	}

	if code := r.client(t).Socket("/ws").Closed(); code != codeTryLater {
		t.Errorf("anonymous past the cap closed with %d", code)
	}

	if err := r.client(t).Header("X-User", "ada").Socket("/ws").Join("a"); err != nil {
		t.Errorf("signed-in user: %v", err)
	}
}

// TestReplayBudget checks that a replay of more than 100 events or more
// than 4 MiB sends reset in place of the events, also when SSEReplayMax
// lets the store hand back more.
func TestReplayBudget(t *testing.T) {
	for _, tt := range []struct {
		name  string
		max   int
		n     int
		size  int
		reset bool
	}{
		{"100 small", 100, 100, 10, false},
		{"101 small", 100, 101, 10, true},
		{"101 small, store keeps more", 500, 101, 10, true},
		{"64 big", 100, 64, sse.MaxData, false},
		{"65 big", 100, 65, sse.MaxData, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, map[string]any{"SSEReplayMax": tt.max}, nil)
			data := strings.Repeat("d", tt.size)
			for i := range tt.n {
				r.f.since = append(r.f.since, sse.Message{ID: strconvI(i + 1), Channel: "chat", Name: "old", Data: data})
			}

			// A reset comes alone, straight before joined.
			c := r.dial(t)
			c.send(text(`{"type":"join","channel":"chat","last":"0"}`))
			_, first := c.read()
			if strings.Contains(string(first), `"reset"`) != tt.reset {
				t.Fatalf("first frame = %.80s, want reset %v", first, tt.reset)
			}

			if tt.reset {
				if _, next := c.read(); !strings.Contains(string(next), `"joined"`) {
					t.Fatalf("after reset = %.80s, want joined", next)
				}
			}
		})
	}
}

// TestCredentialExpiry checks that a connection closes with 1001 once its
// credential expires.
func TestCredentialExpiry(t *testing.T) {
	r := newRig(t, nil, nil)
	ws := r.client(t).Header("X-User", "ada").Header("X-Expires", "200ms").Socket("/ws")
	if err := ws.Join("a"); err != nil {
		t.Fatal(err)
	}

	if code := ws.Closed(); code != codeGoingAway {
		t.Fatalf("closed with %d", code)
	}

	if e := waitClosed(t, r, reasonExpired); e.Code != codeGoingAway {
		t.Errorf("Closed = %+v", e)
	}
}

// TestMaxAgeSignedIn checks that a signed-in connection lives at most 15
// minutes, an anonymous one MaxAge.
func TestMaxAgeSignedIn(t *testing.T) {
	cfg := defaultSettings()
	if d := maxAge(cfg, "ada"); d != 15*time.Minute {
		t.Errorf("signed in = %s", d)
	}

	if d := maxAge(cfg, ""); d != time.Hour {
		t.Errorf("anonymous = %s", d)
	}

	cfg.MaxAge = time.Minute
	if d := maxAge(cfg, "ada"); d != time.Minute {
		t.Errorf("signed in, short MaxAge = %s", d)
	}
}

// TestReplayRate checks that a second join of one channel asking for a
// replay within a second is refused with 429, while other channels join at
// once, and that one after the gap is taken.
func TestReplayRate(t *testing.T) {
	r := newRig(t, nil, nil)
	c := r.dial(t)
	expect := func(frame, want string) {
		t.Helper()
		c.send(text(frame))
		if _, f := c.read(); !strings.Contains(string(f), want) {
			t.Fatalf("%s = %s, want %s", frame, f, want)
		}
	}

	expect(`{"type":"join","channel":"a","last":"1"}`, `"joined"`)
	expect(`{"type":"join","channel":"b","last":"1"}`, `"joined"`)
	c.send(text(`{"type":"leave","channel":"a"}`))
	<-r.left
	expect(`{"type":"join","channel":"a","last":"1"}`, `"status":429`)
	time.Sleep(replayGap)
	expect(`{"type":"join","channel":"a","last":"1"}`, `"joined"`)
}

// TestPendingBytes checks that a connection whose queued frames pass 1 MiB
// is dropped as slow, though its frame buffer has room.
func TestPendingBytes(t *testing.T) {
	r := newRig(t, nil, nil)
	server, client := net.Pipe()
	t.Cleanup(func() { client.Close() })
	c := newConn(r.ws, Socket{}, httptest.NewRequest(http.MethodGet, "/ws", nil), server, bufio.NewReader(server), "")
	for range 16 {
		c.queue(make([]byte, 64<<10))
	}

	if c.reason != "" || c.pending.Load() != maxPending {
		t.Fatalf("after 1 MiB: reason %q, pending %d", c.reason, c.pending.Load())
	}

	c.queue([]byte{1})
	if c.reason != reasonSlow {
		t.Fatalf("reason = %q", c.reason)
	}

	// A frame the writer takes frees its bytes, and the queue takes again.
	c.take(make([]byte, 64<<10))
	if c.pending.Load() != maxPending-64<<10 {
		t.Fatalf("pending = %d", c.pending.Load())
	}

	c.reason = ""
	c.out = make(chan []byte, 64)
	c.queue(make([]byte, 64<<10))
	if c.reason != "" || c.pending.Load() != maxPending {
		t.Fatalf("after take: reason %q, pending %d", c.reason, c.pending.Load())
	}
}

// TestReplayBudgetPerConn checks that new channel names buy no more replays than
// MaxJoins at once on a connection.
func TestReplayBudgetPerConn(t *testing.T) {
	r := newRig(t, map[string]any{"WSMaxJoins": 3}, nil)
	c := r.dial(t)
	for i, want := range []string{`"joined"`, `"joined"`, `"joined"`, `"status":429`} {
		c.send(text(`{"type":"join","channel":"c` + strconvI(i) + `","last":"1"}`))
		if _, f := c.read(); !strings.Contains(string(f), want) {
			t.Fatalf("join %d = %s, want %s", i, f, want)
		}
	}
}
