package websocket

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/sse"
	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/webtest"
)

// init registers the fake sse driver, which opens the store a test sets.
func init() { sse.Register(fakeDriver{}) }

// fakeDriver opens next.
type fakeDriver struct{}

// next is the store fakeDriver opens next.
var next *fake

// Name returns wsfake.
func (fakeDriver) Name() string { return "wsfake" }

// Open returns next.
func (fakeDriver) Open(context.Context, sse.Config) (sse.Store, error) { return next, nil }

// fake is an sse store in memory whose Since a test sets, and can hold.
type fake struct {
	mu sync.Mutex
	// fn is Listen's; listening is closed once Listen has it.
	fn        func(sse.Message)
	listening chan struct{}
	once      sync.Once
	// seq numbers the messages.
	seq int
	// since and sinceErr are what Since returns; when gate is set, Since
	// signals entered and waits for gate first.
	since    []sse.Message
	sinceErr error
	gate     chan struct{}
	entered  chan struct{}
}

// Publish numbers m and hands it to Listen.
func (f *fake) Publish(_ context.Context, m sse.Message) error {
	f.mu.Lock()
	f.seq++
	m.ID = strconv.Itoa(f.seq)
	fn := f.fn
	f.mu.Unlock()
	fn(m)

	return nil
}

// Listen keeps fn until ctx is done.
func (f *fake) Listen(ctx context.Context, fn func(sse.Message)) error {
	f.mu.Lock()
	f.fn = fn
	f.mu.Unlock()
	f.once.Do(func() { close(f.listening) })
	<-ctx.Done()

	return nil
}

// Since returns since or sinceErr, after gate when it is set.
func (f *fake) Since(context.Context, string, []string, int) ([]sse.Message, error) {
	if f.gate != nil {
		f.entered <- struct{}{}
		<-f.gate
	}

	return f.since, f.sinceErr
}

// Close does nothing.
func (f *fake) Close() error { return nil }

// logFile is an app's log file, read whole.
type logFile string

// String returns what the app wrote to it.
func (l logFile) String() string {
	b, _ := os.ReadFile(string(l))
	return string(b)
}

// users is an auth driver that takes the user from X-User.
type users struct{}

// Authenticate returns X-User, or no user. X-Expires, a duration, says
// when the credential stops working, as a JWT's exp would.
func (users) Authenticate(r *http.Request) (string, error) {
	if u := r.Header.Get("X-User"); u != "" {
		if d, err := time.ParseDuration(r.Header.Get("X-Expires")); err == nil {
			authctx.Expires(r.Context(), time.Now().Add(d))
		}

		return u, nil
	}

	return "", auth.ErrNoUser
}

// Challenge names no scheme.
func (users) Challenge() string { return "" }

// spans keeps the spans the app's tracer exports.
type spans struct {
	mu   sync.Mutex
	list []trace.SpanData
}

// Export keeps spans.
func (s *spans) Export(_ context.Context, sd []trace.SpanData) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.list = append(s.list, sd...)

	return nil
}

// rig is a websocket hub on a fake store, with the route GET /ws.
type rig struct {
	app *velocity.App
	hub *sse.Hub
	ws  *Hub
	f   *fake
	log logFile
	// spans are the app's traces; left gets each channel Leave ran for;
	// closed gets each Closed event.
	spans  *spans
	left   chan string
	closed chan Closed
	// cancel ends the context Open was given.
	cancel context.CancelFunc
}

// socket is the rig's Socket: Join refuses deny (403) and boom (500);
// Receive publishes echo back to its channel, refuses bad (422) and
// panics on panic.
func (r *rig) socket() Socket {
	return Socket{
		Join: func(_ *http.Request, ch string) error {
			switch ch {
			case "deny":
				return problem.New(problem.Forbidden, "not yours")
			case "boom":
				return errors.New("boom")
			}

			return nil
		},
		Receive: func(ctx context.Context, _ *http.Request, m Message) error {
			switch m.Event {
			case "bad":
				return problem.New(problem.Invalid, "bad")
			case "panic":
				panic("receive")
			}

			return r.hub.Publish(ctx, nil, m.Channel, sse.Event{Name: m.Event, Data: m.Data})
		},
		Leave: func(_ *http.Request, ch string) { r.left <- ch },
	}
}

// newRig opens a websocket hub on a new fake store with the app's WS and
// SSE fields, traced, and adds the route GET /ws with s, or the rig's own
// Socket when s is nil.
func newRig(t *testing.T, fields map[string]any, s *Socket) *rig {
	t.Helper()

	// Build the app, logging to a file and tracing every message.
	lf := filepath.Join(t.TempDir(), "app.log")
	all := map[string]any{"LogStack": []string{"file"}, "LogFile": lf, "LogFormat": "json", "SSEDriver": "wsfake", "TraceSend": []string{"all"}, "TraceRate": 0}
	maps.Copy(all, fields)
	app := apptest.New(t, nil, all)
	r := &rig{app: app, log: logFile(lf), spans: &spans{}, left: make(chan string, 16), closed: make(chan Closed, 16)}
	app.Trace(r.spans)
	app.Events(event.After(func(_ context.Context, e Closed) { r.closed <- e }))

	// Open the sse hub on a new fake store, then the websocket hub.
	r.f = &fake{listening: make(chan struct{})}
	next = r.f
	ctx, cancel := context.WithCancel(t.Context())
	r.cancel = cancel
	hub, err := sse.Open(ctx, app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { hub.Close() })
	<-r.f.listening
	ws, err := Open(ctx, app, hub)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { ws.Close() })
	r.hub, r.ws = hub, ws

	// Add the route.
	if s == nil {
		def := r.socket()
		s = &def
	}

	app.Web.Use(auth.Middleware(users{}))
	app.Web.Handle("GET /ws", ws.Handler(*s))

	return r
}

// client returns a webtest client of the rig's app.
func (r *rig) client(t *testing.T) *webtest.Client { return webtest.New(t, r.app.Web) }

// conns returns how many connections are open.
func (r *rig) conns() int {
	r.ws.mu.Lock()
	defer r.ws.mu.Unlock()

	return len(r.ws.conns)
}

// waitFor waits up to 2s for cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for range 200 {
		if cond() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("waited 2s for %s", what)
}

// status returns the status of a *webtest.SocketError, or 0.
func status(err error) int {
	if se, ok := errors.AsType[*webtest.SocketError](err); ok {
		return se.Status
	}

	return 0
}

// raw is a connection to the rig's route over an in-memory pipe, spoken
// frame by frame.
type raw struct {
	t  *testing.T
	nc net.Conn
	br *bufio.Reader
	// done is closed when the handler returns.
	done chan struct{}
}

// hijacker is a ResponseWriter over the server's end of a pipe.
type hijacker struct {
	*httptest.ResponseRecorder
	nc net.Conn
}

// Hijack hands over the server's end.
func (h hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.nc, bufio.NewReadWriter(bufio.NewReader(h.nc), bufio.NewWriter(h.nc)), nil
}

// dial upgrades GET /ws over a pipe, with header added, and returns the
// client's end once the app switched protocols.
func (r *rig) dial(t *testing.T, header ...string) *raw {
	t.Helper()

	return r.dialCtx(t, context.Background(), header...)
}

// dialCtx is dial with the request's context ctx.
func (r *rig) dialCtx(t *testing.T, ctx context.Context, header ...string) *raw {
	t.Helper()

	req := upgrade("/ws").WithContext(ctx)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}

	server, client := net.Pipe()
	rec := httptest.NewRecorder()
	c := &raw{t: t, nc: client, br: bufio.NewReader(client), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		r.app.Web.ServeHTTP(hijacker{rec, server}, req)
	}()

	t.Cleanup(func() {
		client.Close()
		<-c.done
	})
	waitFor(t, "the upgrade", func() bool { return r.conns() > 0 || isDone(c.done) })

	return c
}

// isDone reports whether ch is closed.
func isDone(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// upgrade returns a WebSocket upgrade of path.
func upgrade(path string) *http.Request {
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")))
	req.Header.Set("Sec-WebSocket-Version", "13")

	return req
}

// send writes b as it is.
func (c *raw) send(b []byte) {
	c.t.Helper()

	go c.nc.Write(b)
}

// read returns the next frame's opcode and payload, waiting up to 2s.
func (c *raw) read() (byte, []byte) {
	c.t.Helper()

	_ = c.nc.SetReadDeadline(time.Now().Add(2 * time.Second))
	op, p, err := serverFrame(c.br)
	if err != nil {
		c.t.Fatalf("read a frame: %v", err)
	}

	return op, p
}

// serverFrame reads one server frame.
func serverFrame(br *bufio.Reader) (byte, []byte, error) {
	var h [8]byte
	if _, err := io.ReadFull(br, h[:2]); err != nil {
		return 0, nil, err
	}

	op, n := h[0]&0x0F, uint64(h[1]&0x7F)
	switch n {
	case 126:
		if _, err := io.ReadFull(br, h[:2]); err != nil {
			return 0, nil, err
		}

		n = uint64(binary.BigEndian.Uint16(h[:2]))
	case 127:
		if _, err := io.ReadFull(br, h[:]); err != nil {
			return 0, nil, err
		}

		n = binary.BigEndian.Uint64(h[:])
	}

	p := make([]byte, n)
	_, err := io.ReadFull(br, p)

	return op, p, err
}

// close reads frames until a close and returns its code, 1005 for none,
// or 0 when the connection ends first.
func (c *raw) close() int {
	c.t.Helper()

	_ = c.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		op, p, err := serverFrame(c.br)
		switch {
		case err != nil:
			return 0
		case op != opClose:
			continue
		case len(p) < 2:
			return codeNoStatus
		}

		return int(binary.BigEndian.Uint16(p))
	}
}

// ended waits up to 2s for the handler to return.
func (c *raw) ended() {
	c.t.Helper()

	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		c.t.Fatal("the handler did not return")
	}
}

// client returns frame of op and payload p from a client, masked when m.
func client(op byte, p []byte, m bool) []byte {
	b := frame(nil, op, p)
	if !m {
		return b
	}

	// Set MASK, insert the key after the length, and mask the payload.
	hl := len(b) - len(p)
	key := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	out := append([]byte{}, b[:hl]...)
	out[1] |= 0x80
	out = append(out, key[:]...)
	q := append([]byte{}, p...)
	mask(q, key)

	return append(out, q...)
}

// text returns a masked client text frame of s.
func text(s string) []byte { return client(opText, []byte(s), true) }

// hasLine reports whether the log holds a line with each of words.
func hasLine(log string, words ...string) bool {
	for l := range strings.SplitSeq(log, "\n") {
		ok := true
		for _, w := range words {
			ok = ok && strings.Contains(l, w)
		}

		if ok && l != "" {
			return true
		}
	}

	return false
}
