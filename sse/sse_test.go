package sse

import (
	"bufio"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/webtest"
)

// init registers the fake driver, which opens the store a test sets.
func init() { Register(fakeDriver{}) }

// next is the store the fake driver opens; openErr, when set, is its error.
var (
	next    *fake
	openErr error
)

// fakeDriver opens next.
type fakeDriver struct{}

// Name returns fake.
func (fakeDriver) Name() string { return "fake" }

// Open returns next, or openErr.
func (fakeDriver) Open(context.Context, Config) (Store, error) {
	if openErr != nil {
		return nil, openErr
	}

	return next, nil
}

// fake is a store in memory that a test steers: Publish hands each message
// to Listen's fn at once.
type fake struct {
	mu sync.Mutex
	// fn is Listen's; listening is closed once Listen has it.
	fn        func(Message)
	listening chan struct{}
	once      sync.Once
	// fails is the Listen calls left to fail.
	fails int
	// seq numbers the messages.
	seq int
	// pubErr, sinceErr and closeErr are the errors of Publish, Since and
	// Close; since is what Since returns.
	pubErr, sinceErr, closeErr error
	since                      []Message
	// asked is the last id Since was given.
	asked string
}

// newFake returns a fake store.
func newFake() *fake { return &fake{listening: make(chan struct{})} }

// Publish numbers m and hands it to Listen.
func (f *fake) Publish(_ context.Context, m Message) error {
	f.mu.Lock()
	if f.pubErr != nil {
		f.mu.Unlock()
		return f.pubErr
	}

	f.seq++
	m.ID = strconv.Itoa(f.seq)
	fn := f.fn
	f.mu.Unlock()
	fn(m)

	return nil
}

// Listen fails while fails is above zero, then keeps fn until ctx is done.
func (f *fake) Listen(ctx context.Context, fn func(Message)) error {
	f.mu.Lock()
	if f.fails > 0 {
		f.fails--
		f.mu.Unlock()

		return errors.New("store down")
	}

	f.fn = fn
	f.mu.Unlock()
	f.once.Do(func() { close(f.listening) })
	<-ctx.Done()

	return nil
}

// Since records last and returns since, or sinceErr.
func (f *fake) Since(_ context.Context, last string, _ []string, _ int) ([]Message, error) {
	f.asked = last

	return f.since, f.sinceErr
}

// Close returns closeErr.
func (f *fake) Close() error { return f.closeErr }

// logFile is an app's log file, read whole.
type logFile string

// String returns what the app wrote to it.
func (l logFile) String() string {
	b, _ := os.ReadFile(string(l))
	return string(b)
}

// logged returns the fields of an app that logs JSON lines to a file, and
// the file.
func logged(t *testing.T) (map[string]any, logFile) {
	f := filepath.Join(t.TempDir(), "app.log")
	return map[string]any{"LogStack": []string{"file"}, "LogFile": f, "LogFormat": "json"}, logFile(f)
}

// users is an auth driver that takes the user from X-User.
type users struct{}

// Authenticate returns X-User, or no user.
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

// rig is a hub on a fake store, its app, and the log.
type rig struct {
	hub *Hub
	app *velocity.App
	f   *fake
	log logFile
	// cancel ends the context Open was given.
	cancel context.CancelFunc
}

// newRig opens a hub on a new fake store with the app's SSE fields, and
// adds the route GET /events, whose channels are the ch query: deny
// answers 403. It waits until the hub listens.
func newRig(t *testing.T, fields map[string]any) *rig {
	t.Helper()

	// Build the app, logging to a file.
	all, l := logged(t)
	all["SSEDriver"] = "fake"
	maps.Copy(all, fields)
	app := apptest.New(t, nil, all)

	// Open the hub on a new fake store.
	f := newFake()
	next = f
	ctx, cancel := context.WithCancel(t.Context())
	h, err := Open(ctx, app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { h.Close() })
	<-f.listening

	// Add the route.
	app.Web.Use(auth.Middleware(users{}))
	app.Web.Handle("GET /events", h.Stream(func(r *http.Request) ([]string, error) {
		switch q := r.URL.Query().Get("ch"); q {
		case "deny":
			return nil, problem.New(problem.Forbidden, "not yours")
		case "":
			return nil, nil
		default:
			return strings.Split(q, ","), nil
		}
	}))

	return &rig{hub: h, app: app, f: f, log: l, cancel: cancel}
}

// publish publishes data as an event named name on ch, failing t on an
// error.
func (r *rig) publish(t *testing.T, ch, name, data string) {
	t.Helper()

	if err := r.hub.Publish(t.Context(), nil, ch, Event{Name: name, Data: data}); err != nil {
		t.Fatal(err)
	}
}

// streams returns the streams open on the hub.
func (r *rig) streams() []*stream {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()

	all := map[*stream]bool{}
	for _, ss := range r.hub.channels {
		for s := range ss {
			all[s] = true
		}
	}

	return slices.Collect(maps.Keys(all))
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

// TestJSON checks JSON's event and its error.
func TestJSON(t *testing.T) {
	e, err := JSON("order.updated", map[string]int{"id": 7})
	if err != nil || e.Name != "order.updated" || e.Data != `{"id":7}` {
		t.Fatalf("JSON = %+v, %v", e, err)
	}

	if _, err := JSON("bad", make(chan int)); err == nil || !strings.HasPrefix(err.Error(), "sse: event bad: ") {
		t.Fatalf("JSON of a chan = %v", err)
	}
}

// TestOpenRefuses checks each setting Open refuses, naming the app field: a
// field of the wrong type, bad values, no driver, an unknown driver, a
// store that will not open and the database driver without a database.
func TestOpenRefuses(t *testing.T) {
	ctx := t.Context()
	open := func(fields map[string]any) error {
		_, err := Open(ctx, apptest.New(t, nil, fields))
		return err
	}

	if err := open(map[string]any{"SSEDriver": "fake", "SSEBuffer": "64"}); !errors.Is(err, config.ErrDeclaration) || !strings.Contains(err.Error(), "field SSEBuffer") {
		t.Errorf("a string SSEBuffer = %v", err)
	}

	bad := map[string]any{"SSEDriver": "fake", "SSEHeartbeat": time.Duration(0), "SSEReplay": -time.Second, "SSEMaxStreams": 0, "SSEBuffer": 0, "SSEMaxAge": time.Duration(0)}
	err := open(bad)
	for _, want := range []string{"SSEHeartbeat", "SSEReplay", "SSEMaxStreams", "SSEBuffer", "SSEMaxAge"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("bad settings = %v, want %s", err, want)
		}
	}

	if err := open(nil); err == nil || !strings.Contains(err.Error(), "SSEDriver") || !strings.Contains(err.Error(), "must be set") {
		t.Errorf("no SSEDriver = %v", err)
	}

	if err := open(map[string]any{"SSEDriver": "redis"}); !errors.Is(err, ErrNoDriver) || !strings.Contains(err.Error(), `import _ "go.vel.build/velocity/sse/redis"`) {
		t.Errorf("redis not imported = %v", err)
	}

	openErr = errors.New("boom")
	err = open(map[string]any{"SSEDriver": "fake"})
	openErr = nil
	if err == nil || err.Error() != "sse: driver fake: boom" {
		t.Errorf("a store that will not open = %v", err)
	}

	if err := open(map[string]any{"SSEDriver": "database"}); err == nil || !strings.Contains(err.Error(), "needs the app's database: set DB_URL") {
		t.Errorf("database driver with no database = %v", err)
	}

	if !strings.Contains(strings.Join(testkit.Imported("sse"), ","), "database") {
		t.Errorf("Drivers = %q", testkit.Imported("sse"))
	}
}

// TestPublishRefuses checks every event Publish refuses before it sends,
// and the store's error.
func TestPublishRefuses(t *testing.T) {
	r := newRig(t, nil)
	for _, tc := range []struct {
		ch   string
		e    Event
		want string
	}{
		{"", Event{}, `sse: channel "" must be 1 to 128 bytes`},
		{strings.Repeat("a", 129), Event{}, "must be 1 to 128 bytes"},
		{"User.1", Event{}, "may hold only a-z, 0-9, _, ., : and -"},
		{"u", Event{Name: strings.Repeat("n", 65)}, "is over 64 bytes"},
		{"u", Event{Name: "a\nid: 9"}, "holds a CR, LF or NUL"},
		{"u", Event{Name: "reset"}, "sse: event name reset is the hub's own"},
		{"u", Event{Name: "big", Data: strings.Repeat("x", MaxData+1)}, "over MaxData 65536"},
		{"u", Event{Name: "bin", Data: "\xff"}, "sse: event bin data is not UTF-8"},
	} {
		if err := r.hub.Publish(t.Context(), nil, tc.ch, tc.e); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Publish(%q, %+v) = %v, want %q", tc.ch, tc.e.Name, err, tc.want)
		}
	}

	r.f.pubErr = errors.New("full")
	if err := r.hub.Publish(t.Context(), nil, "u", Event{}); err == nil || err.Error() != "sse: publish to u: full" {
		t.Errorf("Publish on a failing store = %v", err)
	}
}

// TestStream checks a stream end to end: the headers, the retry, each
// event on its channels only, the Opened, Published and Closed events,
// and the end when the client goes.
func TestStream(t *testing.T) {
	r := newRig(t, nil)
	got := make(chan any, 10)
	r.app.Events(
		event.After(func(_ context.Context, e Opened) { got <- e }),
		event.After(func(_ context.Context, e Published) { got <- e }),
		event.After(func(_ context.Context, e Closed) { got <- e }),
	)

	c := webtest.New(t, r.app.Web)
	s := c.Stream("/events?ch=user.1,org.2,user.1")
	if h := s.Header(); h.Get("Cache-Control") != "no-store" || h.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers = %v", h)
	}

	waitFor(t, "the stream to join", func() bool { return len(r.streams()) == 1 })
	r.publish(t, "user.2", "other", "not yours")
	r.publish(t, "org.2", "order.updated", "line one\nline two")
	e := s.Next().Is("order.updated")
	if e.Data != "line one\nline two" || e.ID != "2" {
		t.Fatalf("event = %+v", e)
	}

	if retry := s.Retry(); retry < 3*time.Second || retry > 6*time.Second {
		t.Errorf("retry = %v, want 3s to 6s", retry)
	}

	s.Close()
	waitFor(t, "the stream to leave", func() bool { return len(r.streams()) == 0 && r.hub.open == 0 })

	// The stream's events and the two publishes.
	var seen []string
	for range 4 {
		var e any
		select {
		case e = <-got:
		case <-time.After(2 * time.Second):
			t.Fatalf("events so far: %q", seen)
		}

		switch e := e.(type) {
		case Opened:
			seen = append(seen, "opened "+strconv.Itoa(e.Channels))
		case Published:
			seen = append(seen, "published "+e.Channel)
		case Closed:
			seen = append(seen, "closed "+e.Reason+" "+strconv.Itoa(e.Sent))
		}
	}

	slices.Sort(seen)
	if strings.Join(seen, ", ") != "closed client 1, opened 2, published org.2, published user.2" {
		t.Errorf("events = %q", seen)
	}
}

// TestStreamAnswers checks the answers that are not a stream: no channels,
// the channels func's error, and a bad channel name.
func TestStreamAnswers(t *testing.T) {
	r := newRig(t, nil)
	c := webtest.New(t, r.app.Web)
	c.Get("/events").Status(http.StatusNoContent)
	c.Get("/events?ch=deny").Problem(http.StatusForbidden)
	c.Get("/events?ch=Bad").Problem(http.StatusInternalServerError)

	defer func() {
		if p := recover(); p != "sse: Stream with a nil channels func" {
			t.Errorf("Stream(nil) panicked with %v", p)
		}
	}()

	r.hub.Stream(nil)
}

// TestReplay checks a reconnect: what it missed, then live events without
// the ones already replayed, and a reset for each case it cannot get
// them.
func TestReplay(t *testing.T) {
	r := newRig(t, nil)
	c := webtest.New(t, r.app.Web).Header("Last-Event-ID", "1")
	r.f.since = []Message{{ID: "2", Channel: "user.1", Name: "a", Data: "x"}, {ID: "3", Channel: "user.1", Name: "b", Data: "y"}}
	s := c.Stream("/events?ch=user.1")
	waitFor(t, "the stream to join", func() bool { return len(r.streams()) == 1 })

	// The fake numbers live events from 1: 2 and 3 were replayed.
	for range 3 {
		r.publish(t, "user.1", "live", "z")
	}

	for _, want := range []string{"a", "b", "live"} {
		if e := s.Next(); e.Name != want || (want == "live" && e.ID != "1") {
			t.Fatalf("event = %+v, want %s", e, want)
		}
	}

	// A reset when the id is too long, gone or followed by too many.
	reset := func(c *webtest.Client) {
		t.Helper()
		s := c.Stream("/events?ch=user.1")
		s.Next().Is("reset")
		s.Close()
	}

	reset(webtest.New(t, r.app.Web).Header("Last-Event-ID", strings.Repeat("9", 129)))
	r.f.since, r.f.sinceErr = nil, ErrGone
	reset(c)
	r.f.since, r.f.sinceErr = make([]Message, 501), nil
	reset(c)

	// A store that fails ends the stream, as the request's error.
	r.f.since, r.f.sinceErr = nil, errors.New("down")
	c.Stream("/events?ch=user.1").Ended()
	if !strings.Contains(r.log.String(), "sse: replay: down") {
		t.Errorf("log lacks the replay error:\n%s", r.log)
	}

	// With replay off, every reconnect gets a reset.
	off := newRig(t, map[string]any{"SSEReplay": time.Duration(0)})
	reset(webtest.New(t, off.app.Web).Header("Last-Event-ID", "1"))
}

// TestLimits checks that a stream over MaxStreams, or over MaxPerUser for
// its user, gets a 200 with a long retry and ends, while another user's
// opens.
func TestLimits(t *testing.T) {
	r := newRig(t, map[string]any{"SSEMaxStreams": 2, "SSEMaxPerUser": 1})
	c := webtest.New(t, r.app.Web)
	ada := c.Header("X-User", "ada").Stream("/events?ch=user.ada")

	// A client has its answer before the hub counts the stream.
	joined := func(n int) {
		t.Helper()
		waitFor(t, strconv.Itoa(n)+" open streams", func() bool { return len(r.streams()) == n })
	}
	joined(1)

	limited := func(c *webtest.Client) {
		t.Helper()
		s := c.Stream("/events?ch=user.x")
		s.Ended()
		if s.Retry() < limitWait || s.Retry() > 2*limitWait {
			t.Errorf("retry = %v, want 30s to 60s", s.Retry())
		}
	}

	limited(c.Header("X-User", "ada"))
	bob := c.Header("X-User", "bob").Stream("/events?ch=user.bob")
	joined(2)
	limited(c)

	// Closing frees the user's place.
	ada.Close()
	bob.Close()
	joined(0)
	c.Header("X-User", "ada").Stream("/events?ch=user.ada").Close()
}

// TestDrain checks that the end of Open's context ends every stream, and
// that a stream asked for after it gets the normal retry and ends.
func TestDrain(t *testing.T) {
	r := newRig(t, nil)
	reasons := make(chan string, 2)
	r.app.Events(event.After(func(_ context.Context, e Closed) { reasons <- e.Reason }))
	c := webtest.New(t, r.app.Web)
	s := c.Stream("/events?ch=a,b")
	waitFor(t, "the stream to join", func() bool { return len(r.streams()) == 1 })

	r.cancel()
	s.Ended()
	late := c.Stream("/events?ch=a")
	late.Ended()
	if late.Retry() < 3*time.Second || late.Retry() > 6*time.Second {
		t.Errorf("retry after the drain = %v", late.Retry())
	}

	if a, b := <-reasons, <-reasons; a != "shutdown" || b != "shutdown" {
		t.Errorf("reasons = %s, %s", a, b)
	}
}

// TestSlow checks that a stream the hub ends for falling behind ends with
// a line, and that send ends a stream whose buffer is full.
func TestSlow(t *testing.T) {
	r := newRig(t, nil)
	s := webtest.New(t, r.app.Web).Stream("/events?ch=a")
	waitFor(t, "the stream to join", func() bool { return len(r.streams()) == 1 })
	r.streams()[0].end(reasonSlow)
	s.Ended()
	if !strings.Contains(r.log.String(), "sse: stream closed: it fell behind") {
		t.Errorf("log lacks the slow line:\n%s", r.log)
	}

	full := &stream{ch: make(chan Message, 1), done: make(chan struct{})}
	full.send(Message{})
	full.send(Message{})
	<-full.done
	if full.reason != reasonSlow {
		t.Errorf("reason = %s", full.reason)
	}
}

// TestHeartbeat checks the heartbeat on an idle stream over a real
// connection, whose writes each get a deadline.
func TestHeartbeat(t *testing.T) {
	r := newRig(t, map[string]any{"SSEHeartbeat": 20 * time.Millisecond})
	srv := httptest.NewServer(r.app.Web)
	defer srv.Close()

	res, err := http.Get(srv.URL + "/events?ch=a")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	br := bufio.NewReader(res.Body)
	for _, want := range []string{"retry: ", "", ":"} {
		l, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(l, want) {
			t.Fatalf("line = %q, %v, want %q", l, err, want)
		}
	}
}

// TestMaxAge checks that a stream ends at its age, and that the browser
// can then reconnect for what it missed.
func TestMaxAge(t *testing.T) {
	r := newRig(t, map[string]any{"SSEMaxAge": 200 * time.Millisecond})
	closed := make(chan Closed, 1)
	r.app.Events(event.After(func(_ context.Context, e Closed) { closed <- e }))
	c := webtest.New(t, r.app.Web)
	s := c.Stream("/events?ch=a")
	waitFor(t, "the stream to join", func() bool { return len(r.streams()) == 1 })
	r.publish(t, "a", "one", "1")
	first := s.Next()
	s.Ended()
	if e := <-closed; e.Reason != "age" || e.Duration < 200*time.Millisecond || e.Sent != 1 {
		t.Errorf("closed = %+v", e)
	}

	// The reconnect asks for, and gets, what came after the last event.
	r.f.since = []Message{{ID: "2", Channel: "a", Name: "two", Data: "2"}}
	again := c.Header("Last-Event-ID", first.ID).Stream("/events?ch=a")
	if e := again.Next(); e.ID != "2" || e.Name != "two" || r.f.asked != first.ID {
		t.Errorf("replayed = %+v after %q, want after %q", e, r.f.asked, first.ID)
	}
}

// TestAge checks the random part of a stream's age.
func TestAge(t *testing.T) {
	for range 1000 {
		if d := age(time.Hour); d < time.Hour || d > time.Hour+6*time.Minute {
			t.Fatalf("age(1h) = %v", d)
		}
	}
}

// TestListenFails checks that the hub logs a failed Listen and runs it
// again, and that Close stops the wait between tries.
func TestListenFails(t *testing.T) {
	defer func(d time.Duration) { retryWait = d }(retryWait)
	retryWait = time.Millisecond

	// Open waits for Listen, so the failure has run by then.
	fields, l := logged(t)
	fields["SSEDriver"] = "fake"
	app := apptest.New(t, nil, fields)
	next = newFake()
	next.fails = 1
	h, err := Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	<-next.listening
	if !strings.Contains(l.String(), `"msg":"sse: listen failed; trying again"`) || !strings.Contains(l.String(), "store down") {
		t.Errorf("log = %s", l)
	}

	// Close returns the store's error, and the same once more.
	next.closeErr = errors.New("close failed")
	if err := h.Close(); err == nil || h.Close() != err {
		t.Errorf("Close = %v", err)
	}

	// A hub closed while it waits to try again.
	retryWait = time.Hour
	next = newFake()
	next.fails = 1
	h, _ = Open(t.Context(), app)
	waitFor(t, "the failure", func() bool { return strings.Count(l.String(), "listen failed") == 2 })
	h.Close()
}

// errWriter is a ResponseWriter whose step, write, deadline or flush,
// fails.
type errWriter struct {
	httptest.ResponseRecorder
	fail string
	// onWrite, when set, runs before each write.
	onWrite func()
}

// Write fails when fail is write.
func (w *errWriter) Write(b []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
	}

	if w.fail == "write" {
		return 0, errors.New("broken pipe")
	}

	return w.ResponseRecorder.Write(b)
}

// SetWriteDeadline fails when fail is deadline.
func (w *errWriter) SetWriteDeadline(time.Time) error {
	if w.fail == "deadline" {
		return errors.New("no deadline")
	}

	return nil
}

// FlushError fails when fail is flush.
func (w *errWriter) FlushError() error {
	if w.fail == "flush" {
		return errors.New("no flush")
	}

	return nil
}

// TestWriteFails checks that a failed first write, deadline or flush ends
// the stream with its error, a failed later write too, and that a write
// after the client went is no error.
func TestWriteFails(t *testing.T) {
	r := newRig(t, nil)
	opens := make(chan Opened, 1)
	r.app.Events(event.After(func(_ context.Context, e Opened) { opens <- e }))
	h := r.hub.Stream(func(*http.Request) ([]string, error) { return []string{"a"}, nil })
	req := httptest.NewRequest("GET", "/", nil)
	for _, fail := range []string{"write", "deadline", "flush"} {
		if err := h(&errWriter{ResponseRecorder: *httptest.NewRecorder(), fail: fail}, req); err == nil || !strings.HasPrefix(err.Error(), "sse: write: ") {
			t.Errorf("%s fails = %v", fail, err)
		}
	}

	// A replay past one chunk is written before it goes on, and its
	// write can fail too.
	big := strings.Repeat("x", 40<<10)
	r.f.since = []Message{{ID: "2", Data: big}, {ID: "3", Data: big}, {ID: "4", Data: big}}
	last := req.Clone(req.Context())
	last.Header.Set("Last-Event-ID", "1")
	rec := &errWriter{ResponseRecorder: *httptest.NewRecorder(), fail: "write"}
	if err := h(rec, last); err == nil || err.Error() != "sse: write: broken pipe" {
		t.Errorf("replay write = %v", err)
	}

	ok := httptest.NewRecorder()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h(ok, last.WithContext(ctx)) }()
	<-opens
	stop()
	if err := <-done; err != nil || strings.Count(ok.Body.String(), "id: ") != 3 {
		t.Errorf("replay of 3 big events = %v, %d ids", err, strings.Count(ok.Body.String(), "id: "))
	}

	// A stream the hub ends during a replay stops before its next chunk.
	r.f.since = append(r.f.since, Message{ID: "5", Data: big}, Message{ID: "6", Data: big})
	ending := &errWriter{ResponseRecorder: *httptest.NewRecorder()}
	ending.onWrite = func() {
		for _, s := range r.streams() {
			s.end(reasonShutdown)
		}
	}

	if err := h(ending, last); err != nil || strings.Count(ending.Body.String(), "id: ") != 2 {
		t.Errorf("replay ended midway = %v, %d ids", err, strings.Count(ending.Body.String(), "id: "))
	}

	r.f.since = nil

	// A later write fails.
	w := &errWriter{ResponseRecorder: *httptest.NewRecorder()}
	errc := make(chan error, 1)
	go func() { errc <- h(w, req) }()
	<-opens
	w.fail = "write"
	r.publish(t, "a", "x", "y")
	if err := <-errc; err == nil || err.Error() != "sse: write: broken pipe" {
		t.Errorf("later write = %v", err)
	}

	// The client went: no error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h(&errWriter{ResponseRecorder: *httptest.NewRecorder(), fail: "write"}, req.WithContext(ctx)); err != nil {
		t.Errorf("write after the client went = %v", err)
	}
}

// TestEncode checks that data cannot start a field of its own, whatever
// its line ends, and the fields of an event.
func TestEncode(t *testing.T) {
	got := string(encode(nil, "7", Event{Name: "note", Data: "a\r\nid: 99\revent: evil\n\ndata: x"}))
	want := "id: 7\nevent: note\ndata: a\ndata: id: 99\ndata: event: evil\ndata: \ndata: data: x\n\n"
	if got != want {
		t.Errorf("encode = %q, want %q", got, want)
	}

	if got := string(encode(nil, "", Event{})); got != "data: \n\n" {
		t.Errorf("empty event = %q", got)
	}

	for range 100 {
		ms, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(string(retry(nil, time.Second)), "retry: "), "\n\n"))
		if ms < 1000 || ms > 2000 {
			t.Fatalf("retry = %d", ms)
		}
	}
}

// TestTable checks sse table: it writes the migration files for the
// database driver, says there is nothing to write for another, and
// refuses a bad field.
func TestTable(t *testing.T) {
	run := func(fields map[string]any, args ...string) error {
		app := apptest.New(t, nil, fields)
		app.Commands(Commands()...)
		old := os.Args
		defer func() { os.Args = old }()
		os.Args = append([]string{"shop"}, args...)

		return app.Run(t.Context())
	}

	dir := t.TempDir()
	if err := run(map[string]any{"SSEDriver": "database"}, "sse", "table", "--dir", dir); err != nil {
		t.Fatal(err)
	}

	files, _ := filepath.Glob(filepath.Join(dir, "*.sql"))
	if len(files) != 2 || !strings.HasSuffix(files[0], "0001_sse_events_1.postgres.sql") {
		t.Fatalf("files = %q", files)
	}

	other := t.TempDir()
	if err := run(map[string]any{"SSEDriver": "redis"}, "sse", "table", "--dir", other); err != nil {
		t.Fatal(err)
	}

	if files, _ := filepath.Glob(filepath.Join(other, "*")); len(files) != 0 {
		t.Fatalf("files for redis = %q", files)
	}

	if err := run(map[string]any{"SSEDriver": "database", "SSEPoll": "fast"}, "sse", "table"); !errors.Is(err, config.ErrDeclaration) {
		t.Fatalf("a string SSEPoll = %v", err)
	}
}

// TestWatch checks that a watcher gets every event delivered, on any
// channel, until it stops, and that a nil func panics.
func TestWatch(t *testing.T) {
	r := newRig(t, nil)
	got := make(chan Message, 4)
	stop := r.hub.Watch(func(m Message) { got <- m })
	r.publish(t, "a", "one", "1")
	r.publish(t, "b", "two", "2")
	if a, b := <-got, <-got; a.Channel != "a" || a.Name != "one" || b.Channel != "b" || b.Data != "2" {
		t.Errorf("watched %+v, %+v", a, b)
	}

	stop()
	stop()
	r.publish(t, "a", "three", "3")
	if len(got) != 0 {
		t.Errorf("a stopped watcher got %+v", <-got)
	}

	defer func() {
		if recover() == nil {
			t.Error("Watch(nil) did not panic")
		}
	}()
	r.hub.Watch(nil)
}

// TestSince checks what Since returns: the store's events, ErrGone for a
// reconnect that cannot be replayed, and the store's error.
func TestSince(t *testing.T) {
	r := newRig(t, nil)
	ctx := t.Context()
	r.f.since = []Message{{ID: "2", Channel: "a", Name: "x"}}
	if msgs, err := r.hub.Since(ctx, "1", []string{"a"}); err != nil || len(msgs) != 1 || r.f.asked != "1" {
		t.Errorf("Since = %+v, %v after %q", msgs, err, r.f.asked)
	}

	if _, err := r.hub.Since(ctx, strings.Repeat("9", 129), []string{"a"}); !errors.Is(err, ErrGone) {
		t.Errorf("a long id = %v, want ErrGone", err)
	}

	r.f.since, r.f.sinceErr = nil, ErrGone
	if _, err := r.hub.Since(ctx, "1", []string{"a"}); !errors.Is(err, ErrGone) {
		t.Errorf("a gone id = %v", err)
	}

	r.f.sinceErr = errors.New("down")
	if _, err := r.hub.Since(ctx, "1", []string{"a"}); err == nil || err.Error() != "down" {
		t.Errorf("a failed store = %v", err)
	}
}
