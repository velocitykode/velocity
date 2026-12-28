package websocket

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/sse"
	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/webtest"
)

// TestOpenRefuses checks the settings Open refuses, naming each app field,
// and a nil hub.
func TestOpenRefuses(t *testing.T) {
	ctx := t.Context()
	app := apptest.New(t, nil, map[string]any{"SSEDriver": "wsfake"})
	next = &fake{listening: make(chan struct{})}
	hub, err := sse.Open(ctx, app)
	if err != nil {
		t.Fatal(err)
	}

	defer hub.Close()

	if _, err := Open(ctx, app, nil); err == nil || !strings.Contains(err.Error(), "nil sse hub") {
		t.Errorf("a nil hub = %v", err)
	}

	bad := apptest.New(t, nil, map[string]any{"WSPing": time.Duration(0), "WSMaxMessage": sse.MaxData + 1, "WSRate": 0})
	err = errorsOf(Open(ctx, bad, hub))
	for _, want := range []string{"WSPing", "WSMaxMessage", "WSRate", "must be at most sse.MaxData"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("bad settings = %v, want %s", err, want)
		}
	}

	typed := apptest.New(t, nil, map[string]any{"WSPing": "15s"})
	if err := errorsOf(Open(ctx, typed, hub)); !errors.Is(err, config.ErrDeclaration) {
		t.Errorf("a string WSPing = %v", err)
	}
}

// errorsOf returns the error of Open.
func errorsOf(_ *Hub, err error) error { return err }

// TestJSON checks Message.JSON.
func TestJSON(t *testing.T) {
	var v struct{ Text string }
	if err := (Message{Event: "say", Data: `{"Text":"hi"}`}).JSON(&v); err != nil || v.Text != "hi" {
		t.Errorf("JSON = %v, %+v", err, v)
	}

	if err := (Message{Event: "say", Data: "nope"}).JSON(&v); err == nil || !strings.Contains(err.Error(), "message say") {
		t.Errorf("JSON of bad data = %v", err)
	}
}

// TestRoundTrip checks a join, a send that the app publishes back through
// the sse hub, its ack, the event with its id, a leave, and the Leave
// callback when the connection ends.
func TestRoundTrip(t *testing.T) {
	r := newRig(t, nil, nil)
	s := r.client(t).Socket("/ws")
	if err := s.Join("chat"); err != nil {
		t.Fatal(err)
	}

	if err := s.Join("chat"); err != nil {
		t.Errorf("a second join = %v", err)
	}

	if err := s.Send("chat", "say", `{"text":"hi"}`); err != nil {
		t.Fatal(err)
	}

	if e := s.Next().Is("say"); e.Channel != "chat" || e.ID != "1" || e.Data != `{"text":"hi"}` {
		t.Errorf("event = %+v", e)
	}

	// Leave: no more events, and Leave runs.
	s.Join("room")
	s.Leave("chat")
	s.Leave("nowhere")
	if ch := <-r.left; ch != "chat" {
		t.Errorf("left %s", ch)
	}

	r.hub.Publish(t.Context(), nil, "chat", sse.Event{Name: "gone", Data: "x"})
	r.hub.Publish(t.Context(), nil, "room", sse.Event{Name: "here", Data: "y"})
	if e := s.Next(); e.Name != "here" {
		t.Errorf("after leave, event = %+v", e)
	}

	// Closing runs Leave for what is still joined, and reports the close.
	s.Close()
	if ch := <-r.left; ch != "room" {
		t.Errorf("left %s at close", ch)
	}

	if e := <-r.closed; e.Code != codeNormal || e.Reason != reasonClient || e.Received != 6 || e.Sent < 5 || e.Duration <= 0 {
		t.Errorf("closed = %+v", e)
	}
}

// TestRefusals checks every join and send the hub or the app refuses, each
// with its status, and the log of the app's own errors.
func TestRefusals(t *testing.T) {
	r := newRig(t, map[string]any{"WSMaxJoins": 2}, nil)
	s := r.client(t).Socket("/ws")
	for ch, want := range map[string]int{"deny": 403, "boom": 500, "Bad!": 422, strings.Repeat("a", 129): 422} {
		if err := s.Join(ch); status(err) != want {
			t.Errorf("join %q = %v, want %d", ch, err, want)
		}
	}

	s.Join("a")
	s.Join("b")
	if err := s.Join("c"); status(err) != 429 {
		t.Errorf("a join past WSMaxJoins = %v", err)
	}

	for _, tt := range []struct {
		ch, event string
		want      int
	}{
		{"a", "bad", 422},
		{"a", "Bad Name", 422},
		{"a", strings.Repeat("e", 65), 422},
		{"z", "say", 403},
	} {
		if err := s.Send(tt.ch, tt.event, "x"); status(err) != tt.want {
			t.Errorf("send %s on %s = %v, want %d", tt.event, tt.ch, err, tt.want)
		}
	}

	// The error carries the status's text and the class.
	err := s.Send("a", "bad", "x")
	if se, _ := errors.AsType[*webtest.SocketError](err); se == nil || se.Title != "Unprocessable Entity" || se.Class != "invalid" || err.Error() != "422 invalid" {
		t.Errorf("error = %#v", err)
	}

	log := r.log.String()
	if !hasLine(log, "websocket: message failed", `"status":500`, `"level":"ERROR"`, "boom") || !hasLine(log, "websocket: message failed", `"status":422`, `"level":"INFO"`) {
		t.Errorf("log lacks the failures:\n%s", log)
	}
}

// TestNoFuncs checks a Socket with no Join and no Receive, and a ref over
// 64 bytes, which is refused with no ref.
func TestNoFuncs(t *testing.T) {
	r := newRig(t, nil, &Socket{})
	s := r.client(t).Socket("/ws")
	if err := s.Join("a"); status(err) != 403 {
		t.Errorf("join with no Join = %v", err)
	}

	r2 := newRig(t, nil, &Socket{Join: func(*http.Request, string) error { return nil }})
	s2 := r2.client(t).Socket("/ws")
	s2.Join("a")
	if err := s2.Send("a", "say", "x"); status(err) != 403 {
		t.Errorf("send with no Receive = %v", err)
	}

	// A long ref gets an error with no ref, and no ack.
	c := r2.dial(t)
	c.send(text(`{"type":"join","channel":"a"}`))
	c.read()
	c.send(text(`{"type":"send","channel":"a","event":"say","ref":"` + strings.Repeat("r", 65) + `"}`))
	if _, p := c.read(); !strings.Contains(string(p), `"status":422`) || strings.Contains(string(p), `"ref"`) {
		t.Errorf("long ref = %s", p)
	}
}

// TestReplay checks a join with last: the replayed events, then joined,
// then the live events held meanwhile, without the ones replayed; a reset
// when the store no longer keeps last; and a failed replay.
func TestReplay(t *testing.T) {
	r := newRig(t, nil, nil)
	s := r.client(t).Socket("/ws")

	// Hold Since while two live events come: one replayed too, one not.
	old := replayGap
	replayGap = 0
	t.Cleanup(func() { replayGap = old })
	r.f.since = []sse.Message{{ID: "1", Channel: "chat", Name: "old", Data: "a"}}
	r.f.gate, r.f.entered = make(chan struct{}), make(chan struct{})
	done := make(chan error)
	go func() { done <- s.JoinSince("chat", "0") }()
	<-r.f.entered
	r.hub.Publish(t.Context(), nil, "chat", sse.Event{Name: "old", Data: "a"})
	r.hub.Publish(t.Context(), nil, "chat", sse.Event{Name: "new", Data: "b"})
	close(r.f.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"old", "new"} {
		if e := s.Next(); e.Name != want {
			t.Fatalf("event = %+v, want %s", e, want)
		}
	}

	r.hub.Publish(t.Context(), nil, "chat", sse.Event{Name: "live", Data: "c"})
	if e := s.Next(); e.Name != "live" || e.ID != "3" {
		t.Errorf("live = %+v", e)
	}

	// A reset when the store no longer keeps last.
	r.f.gate, r.f.since, r.f.sinceErr = nil, nil, sse.ErrGone
	if err := s.JoinSince("room", "9"); err != nil {
		t.Fatal(err)
	}

	if e := s.Next(); e.Name != "reset" || e.Channel != "room" {
		t.Errorf("reset = %+v", e)
	}

	// A replay that fails is a 503, and the channel is not joined.
	r.f.sinceErr = errors.New("down")
	if err := s.JoinSince("hall", "9"); status(err) != 503 {
		t.Errorf("failed replay = %v", err)
	}

	if err := s.Send("hall", "say", "x"); status(err) != 403 {
		t.Errorf("send after a failed replay = %v", err)
	}

	if !hasLine(r.log.String(), "websocket: replay failed", "down") {
		t.Errorf("log lacks the replay failure:\n%s", r.log)
	}
}

// TestReplayChunks checks a replay bigger than a chunk and than the
// buffer: it waits for the writer instead of dropping the connection.
func TestReplayChunks(t *testing.T) {
	r := newRig(t, map[string]any{"WSBuffer": 2}, nil)
	data := strings.Repeat("d", 30<<10)
	for i := range 10 {
		r.f.since = append(r.f.since, sse.Message{ID: strconvI(i), Channel: "chat", Name: "old", Data: data})
	}

	s := r.client(t).Socket("/ws")
	if err := s.JoinSince("chat", "0"); err != nil {
		t.Fatal(err)
	}

	for range 10 {
		s.Next().Is("old")
	}
}

// strconvI returns i in decimal.
func strconvI(i int) string { return strconv.Itoa(i) }

// TestReplayEnds checks a replay cut short when the connection ends while
// it waits on a full buffer.
func TestReplayEnds(t *testing.T) {
	r := newRig(t, map[string]any{"WSBuffer": 1}, nil)
	for i := range 5 {
		r.f.since = append(r.f.since, sse.Message{ID: strconvI(i), Channel: "chat", Name: "old", Data: strings.Repeat("d", 40<<10)})
	}

	// A client that never reads: the writer stalls, the buffer fills.
	c := r.dial(t)
	c.send(text(`{"type":"join","channel":"chat","last":"0"}`))
	time.Sleep(50 * time.Millisecond)
	r.cancel()
	c.nc.Close()
	c.ended()
}

// TestHeld checks that a joined channel's live events held during a
// replay past the buffer drop the connection.
func TestHeld(t *testing.T) {
	r := newRig(t, map[string]any{"WSBuffer": 1}, nil)
	c := r.dial(t)
	r.f.gate, r.f.entered = make(chan struct{}), make(chan struct{})
	c.send(text(`{"type":"join","channel":"chat","last":"0"}`))
	<-r.f.entered
	for range 3 {
		r.hub.Publish(t.Context(), nil, "chat", sse.Event{Name: "live", Data: "x"})
	}

	close(r.f.gate)
	if code := c.close(); code != 0 {
		t.Errorf("close code = %d, want none", code)
	}

	if e := <-r.closed; e.Reason != reasonSlow {
		t.Errorf("closed = %+v", e)
	}

	waitFor(t, "the slow line", func() bool { return strings.Contains(r.log.String(), "websocket: connection dropped: it fell behind") })
}

// TestHandshake checks the answers to a request that is not a WebSocket
// upgrade, a bad key, another site's page, and a writer that cannot hand
// over its connection.
func TestHandshake(t *testing.T) {
	r := newRig(t, nil, nil)
	for name, edit := range map[string]func(*http.Request){
		"no upgrade": func(q *http.Request) { q.Header.Del("Upgrade") },
		"no token":   func(q *http.Request) { q.Header.Set("Connection", "keep-alive") },
		"version 8":  func(q *http.Request) { q.Header.Set("Sec-WebSocket-Version", "8") },
		"HTTP/1.0":   func(q *http.Request) { q.ProtoMinor = 0 },
		"HTTP/2":     func(q *http.Request) { q.ProtoMajor = 2 },
		"bad key":    func(q *http.Request) { q.Header.Set("Sec-WebSocket-Key", "c2hvcnQ=") },
		"cross-site": func(q *http.Request) {
			q.Header.Set("Sec-Fetch-Site", "cross-site")
			q.Header.Set("Origin", "https://evil.example")
		},
		"no hijacker": func(*http.Request) {},
	} {
		req := upgrade("/ws")
		edit(req)
		rec := httptest.NewRecorder()
		r.app.Web.ServeHTTP(rec, req)
		want := map[string]int{"bad key": 400, "cross-site": 403, "no hijacker": 101}[name]
		if want == 0 {
			want = 426
			if rec.Header().Get("Sec-WebSocket-Version") != "13" || rec.Header().Get("Upgrade") != "websocket" {
				t.Errorf("%s: headers = %v", name, rec.Header())
			}
		}

		if rec.Code != want {
			t.Errorf("%s: status = %d, want %d", name, rec.Code, want)
		}
	}

	if !hasLine(r.log.String(), "websocket: hijack") {
		t.Errorf("log lacks the hijack failure:\n%s", r.log)
	}
}

// TestAccept checks the 101's headers (RFC 6455, 1.3's example key).
func TestAccept(t *testing.T) {
	r := newRig(t, nil, nil)
	req := upgrade("/ws")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	rec := httptest.NewRecorder()
	r.app.Web.ServeHTTP(rec, req)
	if h := rec.Header(); h.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" || h.Get("Upgrade") != "websocket" || h.Get("Connection") != "Upgrade" {
		t.Errorf("headers = %v", h)
	}
}

// TestLimits checks that a connection over WSMaxConns or WSMaxPerUser
// opens and closes with 1013, while another user's opens.
func TestLimits(t *testing.T) {
	r := newRig(t, map[string]any{"WSMaxPerUser": 1, "WSMaxConns": 2}, nil)
	ada := r.client(t).Header("X-User", "ada")
	ada.Socket("/ws").Join("a")
	if code := ada.Socket("/ws").Closed(); code != codeTryLater {
		t.Errorf("over WSMaxPerUser = %d", code)
	}

	bob := r.client(t).Header("X-User", "bob")
	if err := bob.Socket("/ws").Join("a"); err != nil {
		t.Errorf("another user = %v", err)
	}

	if code := r.client(t).Socket("/ws").Closed(); code != codeTryLater {
		t.Errorf("over WSMaxConns = %d", code)
	}

	for e := range 2 {
		_ = e
		if c := <-r.closed; c.Reason != reasonLimit || c.Code != codeTryLater {
			t.Errorf("closed = %+v", c)
		}
	}
}

// TestDrain checks that the end of Open's context closes every connection
// with 1001, refuses new ones with 1001, and that Close then returns.
func TestDrain(t *testing.T) {
	r := newRig(t, nil, nil)
	c := r.client(t)
	a, b := c.Socket("/ws"), c.Socket("/ws")
	a.Join("x")
	r.cancel()
	if ca, cb := a.Closed(), b.Closed(); ca != codeGoingAway || cb != codeGoingAway {
		t.Errorf("close codes = %d, %d", ca, cb)
	}

	if code := c.Socket("/ws").Closed(); code != codeGoingAway {
		t.Errorf("a connection during the drain = %d", code)
	}

	r.ws.Close()
	r.ws.Close()
}

// TestCloseDrops checks that Close drops a connection that never answers
// its close, after twice the close wait.
func TestCloseDrops(t *testing.T) {
	defer func(d time.Duration) { closeWait = d }(closeWait)
	closeWait = 20 * time.Millisecond
	r := newRig(t, nil, nil)
	c := r.dial(t)
	go func() {
		for {
			if _, _, err := serverFrame(c.br); err != nil {
				return
			}
		}
	}()

	start := time.Now()
	r.ws.Close()
	if d := time.Since(start); d > time.Second {
		t.Errorf("Close took %v", d)
	}

	c.ended()
}

// TestAge checks that a connection closes with 1001 at WSMaxAge, and the
// random part of the age.
func TestAge(t *testing.T) {
	r := newRig(t, map[string]any{"WSMaxAge": 50 * time.Millisecond}, nil)
	s := r.client(t).Socket("/ws")
	if code := s.Closed(); code != codeGoingAway {
		t.Errorf("close code = %d", code)
	}

	if e := <-r.closed; e.Reason != reasonAge || e.Duration < 50*time.Millisecond {
		t.Errorf("closed = %+v", e)
	}

	for range 1000 {
		if d := age(time.Hour); d < time.Hour || d > time.Hour+6*time.Minute {
			t.Fatalf("age(1h) = %v", d)
		}
	}
}

// TestRate checks that frames past WSRate and WSBurst close the
// connection with 1008, pings counted.
func TestRate(t *testing.T) {
	r := newRig(t, map[string]any{"WSRate": 1, "WSBurst": 2}, nil)
	c := r.dial(t)
	for range 3 {
		c.send(client(opPing, nil, true))
	}

	if code := c.close(); code != codePolicy {
		t.Errorf("close code = %d", code)
	}

	if e := <-r.closed; e.Reason != reasonRate {
		t.Errorf("closed = %+v", e)
	}
}

// TestPing checks that the hub pings, that a pong keeps the connection,
// and that one that sends nothing for twice WSPing is dropped.
func TestPing(t *testing.T) {
	r := newRig(t, map[string]any{"WSPing": 20 * time.Millisecond, "WSRate": 1000, "WSBurst": 1000}, nil)

	// webtest answers each ping: the connection lives past twice WSPing.
	s := r.client(t).Socket("/ws")
	time.Sleep(100 * time.Millisecond)
	if err := s.Join("a"); err != nil {
		t.Errorf("after pings, join = %v", err)
	}

	// A client that reads the pings and never answers is dropped.
	c := r.dial(t)
	if op, _ := c.read(); op != opPing {
		t.Errorf("op = %x, want a ping", op)
	}

	c.ended()
	waitClosed(t, r, reasonIdle)
}

// waitClosed waits up to 2s for a Closed event with reason.
func waitClosed(t *testing.T, r *rig, reason string) Closed {
	t.Helper()

	late := time.After(2 * time.Second)
	for {
		select {
		case e := <-r.closed:
			if e.Reason == reason {
				return e
			}
		case <-late:
			t.Fatalf("no close for %s", reason)
		}
	}
}

// TestWriteFails checks a connection whose write fails: a client gone
// while the hub writes.
func TestWriteFails(t *testing.T) {
	r := newRig(t, map[string]any{"WSPing": 10 * time.Millisecond}, nil)
	c := r.dial(t)
	c.nc.Close()
	c.ended()
	if e := <-r.closed; e.Reason != reasonWrite && e.Reason != reasonClient {
		t.Errorf("closed = %+v", e)
	}

}

// TestPanic checks that a Receive that panics closes the connection with
// 1011, ends its trace as a panic, and leaves the hub.
func TestPanic(t *testing.T) {
	r := newRig(t, nil, nil)
	s := r.client(t).Socket("/ws")
	s.Join("a")
	c := r.dial(t)
	c.send(text(`{"type":"join","channel":"a"}`))
	c.read()
	c.send(text(`{"type":"send","channel":"a","event":"panic"}`))
	if code := c.close(); code != codeInternal {
		t.Errorf("close code = %d", code)
	}

	c.ended()
	waitFor(t, "the hub to drop it", func() bool { return r.conns() == 1 })
	waitClosed(t, r, reasonPanic)
}

// TestTrace checks each message's own trace: its name, attributes and
// status, and that a 4xx is not a failure.
func TestTrace(t *testing.T) {
	r := newRig(t, nil, nil)
	s := r.client(t).Socket("/ws")
	s.Join("chat")
	s.Send("chat", "say", "x")
	s.Send("chat", "bad", "x")
	s.Close()
	r.ws.Close()
	r.app.Close()

	r.spans.mu.Lock()
	defer r.spans.mu.Unlock()

	var said, bad, upgrade bool
	for _, sd := range r.spans.list {
		switch sd.Name {
		case "websocket say":
			said = !sd.Failed && attrOf(sd, "velocity.websocket.channel") == "chat" && attrOf(sd, "velocity.websocket.status") == "200"
		case "websocket bad":
			bad = !sd.Failed && attrOf(sd, "velocity.websocket.status") == "422"
		case "GET /ws":
			upgrade = attrOf(sd, "http.response.status_code") == "101"
		}
	}

	if !said || !bad || !upgrade {
		t.Errorf("spans: say %v, bad %v, upgrade %v: %+v", said, bad, upgrade, r.spans.list)
	}
}

// attrOf returns the attribute key of sd as text.
func attrOf(sd trace.SpanData, key string) string {
	for _, a := range sd.Attrs {
		if a.Key == key {
			return a.Value.String()
		}
	}

	return ""
}

// TestClassify checks the status and class of each kind of error.
func TestClassify(t *testing.T) {
	for _, tt := range []struct {
		err    error
		status int
		class  string
	}{
		{nil, 200, ""},
		{context.DeadlineExceeded, 504, "timeout"},
		{context.Canceled, 499, "canceled"},
		{problem.New(problem.NotFound, "x"), 404, "not found"},
		{errors.New("x"), 500, "internal"},
	} {
		if s, c := classify(tt.err); s != tt.status || c != tt.class {
			t.Errorf("classify(%v) = %d, %s", tt.err, s, c)
		}
	}
}

// TestSlow checks that a live event to a connection whose buffer is full
// drops it.
func TestSlow(t *testing.T) {
	r := newRig(t, map[string]any{"WSBuffer": 1}, nil)
	c := r.dial(t)
	c.send(text(`{"type":"join","channel":"a"}`))
	waitFor(t, "the join", func() bool {
		r.ws.mu.Lock()
		defer r.ws.mu.Unlock()

		return len(r.ws.channels["a"]) == 1
	})

	for range 5 {
		r.hub.Publish(t.Context(), nil, "a", sse.Event{Name: "e", Data: strings.Repeat("x", 1000)})
	}

	c.ended()
	waitClosed(t, r, reasonSlow)
}

// TestAfterClose checks that data a browser sends after the server's
// close is dropped, and that the browser's close ends the connection.
func TestAfterClose(t *testing.T) {
	r := newRig(t, nil, nil)
	opens := make(chan Opened, 1)
	r.app.Events(event.After(func(_ context.Context, e Opened) { opens <- e }))
	c := r.dial(t)
	<-opens
	r.cancel()
	if code := c.close(); code != codeGoingAway {
		t.Fatalf("close code = %d", code)
	}

	c.send(append(text(`{"type":"join","channel":"a"}`), client(opClose, code2(1000), true)...))
	c.ended()
	if e := waitClosed(t, r, reasonShutdown); e.Received != 0 {
		t.Errorf("closed = %+v", e)
	}
}

// code2 returns a close payload of c.
func code2(c int) []byte { return []byte{byte(c >> 8), byte(c)} }

// TestTruncated checks a client that goes away inside a frame: in a
// control payload, a data payload, and each extended length.
func TestTruncated(t *testing.T) {
	r := newRig(t, nil, nil)
	for name, b := range map[string][]byte{
		"control payload": {0x89, 0x85, 1, 2, 3, 4, 'a'},
		"data payload":    {0x81, 0x85, 1, 2, 3, 4, 'a'},
		"16-bit length":   {0x81, 0xfe, 0},
		"64-bit length":   {0x81, 0xff, 0, 0, 0},
		"masking key":     {0x81, 0x85, 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			c := r.dial(t)
			c.nc.Write(b)
			c.nc.Close()
			c.ended()
		})
	}
}

// TestCloseWaits checks that Close drops a connection still busy in
// Receive past twice the close wait, and waits for it to return.
func TestCloseWaits(t *testing.T) {
	defer func(d time.Duration) { closeWait = d }(closeWait)
	closeWait = 20 * time.Millisecond
	hold, in := make(chan struct{}), make(chan struct{})
	r := newRig(t, nil, &Socket{
		Join:    func(*http.Request, string) error { return nil },
		Receive: func(context.Context, *http.Request, Message) error { close(in); <-hold; return nil },
	})
	c := r.dial(t)
	c.send(append(text(`{"type":"join","channel":"a"}`), text(`{"type":"send","channel":"a","event":"e"}`)...))
	<-in
	time.AfterFunc(100*time.Millisecond, func() { close(hold) })
	start := time.Now()
	r.ws.Close()
	if d := time.Since(start); d < 40*time.Millisecond {
		t.Errorf("Close returned after %v, before the Receive", d)
	}
}

// TestErrors checks the text of the read errors.
func TestErrors(t *testing.T) {
	if breach(codeProtocol, "x").Error() != "websocket: x" || (peerClose{}).Error() != "websocket: the client closed" {
		t.Error("error texts")
	}
}

// TestReplayLive checks that a replayed event the store passes live after
// the join is not sent again, and that what follows the last replayed one
// is.
func TestReplayLive(t *testing.T) {
	r := newRig(t, nil, nil)
	s := r.client(t).Socket("/ws")
	r.f.since = []sse.Message{{ID: "1", Channel: "chat", Name: "a"}, {ID: "2", Channel: "chat", Name: "b"}}
	if err := s.JoinSince("chat", "0"); err != nil {
		t.Fatal(err)
	}

	// The fake numbers live events from 1: 1 and 2 were replayed.
	for range 4 {
		r.hub.Publish(t.Context(), nil, "chat", sse.Event{Name: "x"})
	}

	for _, want := range []string{"a", "b", "x", "x"} {
		if e := s.Next(); e.Name != want || want == "x" && e.ID != "3" && e.ID != "4" {
			t.Fatalf("event = %+v, want %s", e, want)
		}
	}
}

// TestRequestCanceled checks that the end of the upgrade request's own
// context, which net/http cancels when a read through its reader fails,
// does not end the connection: only the hub does.
func TestRequestCanceled(t *testing.T) {
	r := newRig(t, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	c := r.dialCtx(t, ctx)
	cancel()
	time.Sleep(20 * time.Millisecond)
	c.send(text(`{"type":"join","channel":"a"}`))
	if _, p := c.read(); !strings.Contains(string(p), "joined") {
		t.Fatalf("after the request's context ended, join = %s", p)
	}
}

// TestOutlivesServerTimeouts checks that a socket keeps working past the
// server's read and write timeouts: the connection the hub takes over has
// no deadline left.
func TestOutlivesServerTimeouts(t *testing.T) {
	r := newRig(t, nil, nil)
	srv := httptest.NewUnstartedServer(r.app.Web)
	srv.Config.ReadTimeout = 100 * time.Millisecond
	srv.Config.WriteTimeout = 100 * time.Millisecond
	srv.Start()
	defer srv.Close()

	// Open the socket over a real connection.
	nc, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	defer nc.Close()
	req := upgrade("/ws")
	req.URL, req.RequestURI = &url.URL{Path: "/ws"}, ""
	req.Host = srv.Listener.Addr().String()
	if err := req.Write(nc); err != nil {
		t.Fatal(err)
	}

	c := &raw{t: t, nc: nc, br: bufio.NewReader(nc)}
	resp, err := http.ReadResponse(c.br, req)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade = %v, %v", resp, err)
	}

	// Idle past both timeouts, then join: the answer comes back.
	time.Sleep(400 * time.Millisecond)
	c.send(text(`{"type":"join","channel":"a"}`))
	if op, p := c.read(); op != opText || !strings.Contains(string(p), "joined") {
		t.Errorf("join = %x %s", op, p)
	}
}
