package trace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/internal/protowire"
	"go.vel.build/velocity/internal/secrettest"
	"go.vel.build/velocity/internal/span"
)

// capture keeps the spans a tracer exports, and fails with err.
type capture struct {
	mu      sync.Mutex
	spans   []SpanData
	batches int
	err     error
}

// Export keeps spans.
func (c *capture) Export(_ context.Context, spans []SpanData) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spans = append(c.spans, spans...)
	c.batches++

	return c.err
}

// got returns the spans kept so far.
func (c *capture) got() []SpanData {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.spans
}

// count returns the number of exports so far.
func (c *capture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.batches
}

// fail makes the next exports fail with err.
func (c *capture) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

// roots returns the names of the root spans kept.
func (c *capture) roots() []string {
	var names []string
	for _, s := range c.got() {
		if s.Parent == [8]byte{} {
			names = append(names, s.Name)
		}
	}

	return names
}

// newTracer returns a tracer on cfg that exports to a capture.
func newTracer(t *testing.T, cfg Config) (*Tracer, *capture) {
	t.Helper()
	c := &capture{}
	tr, err := New(cfg, c)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { tr.Close() })

	return tr, c
}

// request records a request trace named name, runs fn in it and ends it
// with status and code.
func request(tr *Tracer, name string, status int, code span.Code, fn func(ctx context.Context)) {
	ctx, r := tr.sink.Start(context.Background(), span.Request, "", "")
	r.Method, r.Pattern = "GET", name
	if fn != nil {
		fn(ctx)
	}

	tr.sink.Finish(r, status, code)
}

// all returns DefaultConfig with Send all and no rate cap.
func all() Config {
	cfg := DefaultConfig()
	cfg.Send, cfg.Rate = []string{"all"}, 0

	return cfg
}

// TestCheck checks that New refuses each bad setting, at once, and never
// prints a header's value.
func TestCheck(t *testing.T) {
	cfg := Config{
		Endpoint: "ftp://ada:pw9@collector?token=t9",
		Headers:  map[string]string{"bad name": "x", "Authorization": "Bearer s3cret\n", "X-Key~1": "ok", "": "x"},
		Send:     []string{"errors", "never", "errors"},
		Rate:     -1,
	}

	_, err := New(cfg, nil)
	if err == nil {
		t.Fatal("New took bad settings")
	}

	msg := err.Error()
	for _, want := range []string{"Endpoint=", "Headers=[secret] has a key that is not a header name", "Headers[Authorization]=[secret]", "Send[1]=\"never\"", "Send[2]=\"errors\" is listed twice", "Slow=0s", "Rate=-1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q:\n%s", want, msg)
		}
	}

	if strings.Contains(msg, "s3cret") || strings.Contains(msg, "bad name") || strings.Contains(msg, "pw9") || strings.Contains(msg, "t9") {
		t.Fatal("error shows a header")
	}

	// No Send at all, and endpoints that are not addresses.
	for _, ep := range []string{"http://", ":bad", "collector:4318"} {
		if _, err := New(Config{Endpoint: ep, Send: []string{"all"}, Slow: time.Second}, nil); err == nil {
			t.Errorf("New took Endpoint %q", ep)
		}
	}

	if _, err := New(Config{Slow: time.Second}, nil); err == nil || !strings.Contains(err.Error(), "Send=[] must be set") {
		t.Fatalf("New without Send: %v", err)
	}
}

// TestOff checks that no endpoint and no exporter turn tracing off.
func TestOff(t *testing.T) {
	tr, err := New(DefaultConfig(), nil)
	if tr != nil || err != nil {
		t.Fatalf("New = %v, %v; want nil, nil", tr, err)
	}

	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}

	if span.SinkOf(tr) != nil || span.SinkOf("x") != nil {
		t.Fatal("SinkOf found a sink without a tracer")
	}
}

// TestEndpoint checks that an endpoint starts the OTLP exporter.
func TestEndpoint(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Endpoint = "http://127.0.0.1:1"
	tr, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := tr.exp.(*otlp); !ok || span.SinkOf(tr) != tr.sink {
		t.Fatalf("exporter = %T", tr.exp)
	}

	if err := errors.Join(tr.Close(), tr.Close()); err != nil {
		t.Fatal(err)
	}
}

// TestSend checks which traces each Send rule keeps.
func TestSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// errors keeps a 5xx, a panic, a failed command, failed SQL, a
		// failed or 5xx HTTP call and a failed app span; not a 4xx, a failed
		// cache call or an ok request.
		cfg := DefaultConfig()
		cfg.Rate = 0
		tr, c := newTracer(t, cfg)
		request(tr, "ok", 200, span.OK, nil)
		request(tr, "notfound", 404, span.Failed, nil)
		request(tr, "fivexx", 503, span.Failed, nil)
		request(tr, "panic", 500, span.Panic, nil)
		request(tr, "cache", 200, span.OK, func(ctx context.Context) {
			span.Open(ctx, span.Cache, "get", "s", nil).Close(0, span.Failed)
		})
		request(tr, "sql", 200, span.OK, func(ctx context.Context) {
			span.Open(ctx, span.DB, "SELECT 1", "sqlite", nil).Close(0, span.Failed)
		})
		request(tr, "upstream", 200, span.OK, func(ctx context.Context) {
			span.Open(ctx, span.HTTP, "GET", "example.com", nil).Close(502, span.OK)
		})
		request(tr, "step", 200, span.OK, func(ctx context.Context) {
			_, end := Span(ctx, "billing.charge")
			end(errors.New("declined"))
		})
		cmd, r := tr.sink.Start(context.Background(), span.Command, "", "")
		r.Name = "db migrate"
		_ = cmd
		tr.sink.Finish(r, 0, span.Failed)

		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}

		want := "GET fivexx GET panic GET sql GET upstream GET step db migrate"
		if got := strings.Join(c.roots(), " "); got != want {
			t.Fatalf("sent %q, want %q", got, want)
		}

		// slow keeps a trace above Slow.
		cfg.Send = []string{"slow"}
		tr, c = newTracer(t, cfg)
		request(tr, "fast", 500, span.Failed, nil)
		request(tr, "slow", 200, span.OK, func(context.Context) { time.Sleep(2 * time.Second) })
		tr.Close()
		if got := strings.Join(c.roots(), " "); got != "GET slow" {
			t.Fatalf("slow sent %q", got)
		}

		if tr.counts().Sent != 1 {
			t.Fatalf("stats = %+v", tr.counts())
		}
	})
}

// TestRate checks that Rate caps the traces sent each second and counts
// the rest.
func TestRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := all()
		cfg.Rate = 2
		tr, c := newTracer(t, cfg)
		for range 5 {
			request(tr, "r", 200, span.OK, nil)
		}

		// Let the goroutine decide them; half a second later one more goes.
		time.Sleep(drainEvery)
		time.Sleep(500 * time.Millisecond)
		request(tr, "r", 200, span.OK, nil)
		time.Sleep(drainEvery)

		tr.Close()
		if s := tr.counts(); len(c.roots()) != 3 || s.Limited != 3 || s.Sent != 3 {
			t.Fatalf("sent %d, stats %+v", len(c.roots()), s)
		}
	})
}

// TestBatch checks that a full batch goes at the next drain, a part one
// after batchWait, and a failed export is counted and its traces reported
// by Close.
func TestBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, c := newTracer(t, all())

		// Two traces of 256 spans fill a batch.
		fill := func(ctx context.Context) {
			for range span.Cap {
				span.Open(ctx, span.Cache, "get", "s", nil).Close(1, span.OK)
			}
		}

		request(tr, "a", 200, span.OK, fill)
		request(tr, "b", 200, span.OK, fill)
		time.Sleep(drainEvery)
		synctest.Wait()
		if c.count() != 1 || len(c.got()) != 2*(span.Cap+1) {
			t.Fatalf("batches %d, spans %d", c.count(), len(c.got()))
		}

		// One small trace waits for the timer.
		request(tr, "c", 200, span.OK, nil)
		time.Sleep(drainEvery)
		request(tr, "d", 200, span.OK, nil)
		time.Sleep(drainEvery)
		synctest.Wait()
		if c.count() != 1 {
			t.Fatal("a part batch went before batchWait")
		}

		time.Sleep(batchWait)
		synctest.Wait()
		if c.count() != 2 {
			t.Fatalf("batches %d after batchWait", c.count())
		}

		// A failed export is counted, and Close reports its traces.
		down := errors.New("collector down")
		c.fail(down)
		request(tr, "e", 200, span.OK, nil)
		request(tr, "f", 200, span.OK, nil)
		err := tr.Close()
		e, ok := errors.AsType[*ExportError](err)
		if !ok || e.Traces != 2 || !errors.Is(err, down) || err.Error() != "trace: 2 traces not sent: collector down" || tr.counts().Failed < 1 {
			t.Fatalf("Close = %v, stats %+v", err, tr.counts())
		}
	})
}

// TestCloseDrains checks that Close takes the traces still queued.
func TestCloseDrains(t *testing.T) {
	c := &capture{}
	tr := &Tracer{sink: span.NewSink(64), cfg: all(), exp: c, stop: make(chan struct{}), done: make(chan struct{})}
	tr.ctx, tr.cancel = context.WithCancel(t.Context())
	defer tr.sink.Close()
	for range 50 {
		request(tr, "q", 200, span.OK, nil)
	}

	close(tr.stop)
	tr.run()
	if len(c.roots()) != 50 {
		t.Fatalf("sent %d of 50", len(c.roots()))
	}
}

// TestStats checks the dropped and late counts.
func TestStats(t *testing.T) {
	tr, _ := newTracer(t, all())
	before := tr.counts().Late

	// A span opened after its trace ended is late.
	ctx, r := tr.sink.Start(context.Background(), span.Request, "", "")
	tr.sink.Finish(r, 200, span.OK)
	span.Open(ctx, span.DB, "SELECT 1", "", nil)
	if tr.counts().Late != before+1 {
		t.Fatalf("stats = %+v", tr.counts())
	}

	// A full queue drops a trace.
	tr.sink.Dropped.Add(1)
	if tr.counts().Dropped != 1 {
		t.Fatalf("stats = %+v", tr.counts())
	}
}

// TestSpan checks app spans: their children, their pairs, and nothing
// outside a trace.
func TestSpan(t *testing.T) {
	// Outside a trace, Span records nothing.
	ctx := context.Background()
	got, end := Span(ctx, "x")
	end(errors.New("ignored"))
	if got != ctx {
		t.Fatal("Span changed an untraced context")
	}

	// Inside, a child goes under it, and Untraced records nothing.
	tr, c := newTracer(t, all())
	request(tr, "GET /", 200, span.OK, func(ctx context.Context) {
		ctx, end := Span(ctx, "billing.charge", "user.id", 7, "plan", "pro")
		defer end(nil)
		span.Open(ctx, span.DB, "SELECT 1", "postgres", nil).Close(0, span.OK)
		span.Open(Untraced(ctx), span.DB, "SELECT 2", "postgres", nil).Close(0, span.OK)

		// A step ended with an error is failed, by its kind only.
		_, declined := Span(ctx, "card")
		declined(errors.New("card 4242 declined"))
		_, slow := Span(ctx, "bank")
		slow(fmt.Errorf("bank: %w", context.DeadlineExceeded))
	})
	tr.Close()

	spans := c.got()
	if len(spans) != 5 {
		t.Fatalf("spans = %d, want 5", len(spans))
	}

	app, sql := spans[1], spans[2]
	if app.Name != "billing.charge" || app.Failed || sql.Parent != app.SpanID || app.Parent != spans[0].SpanID {
		t.Fatalf("app %+v sql %+v", app, sql)
	}

	card, bank := spans[3], spans[4]
	if !card.Failed || attr(card, "error.type").String() != "error" || !bank.Failed || attr(bank, "error.type").String() != "timeout" {
		t.Fatalf("card %+v bank %+v", card, bank)
	}

	for _, a := range card.Attrs {
		if strings.Contains(a.Value.String(), "4242") {
			t.Fatalf("card span sent the error message: %v", card.Attrs)
		}
	}

	if attr(app, "user.id").Int64() != 7 || attr(app, "plan").String() != "pro" {
		t.Fatalf("app attrs = %v", app.Attrs)
	}
}

// attr returns the value of key in s.
func attr(s SpanData, key string) slog.Value {
	for _, a := range s.Attrs {
		if a.Key == key {
			return a.Value
		}
	}

	return slog.Value{}
}

// TestSecret checks that no attribute, sent or handed to an exporter, shows
// the text of a config.Secret.
func TestSecret(t *testing.T) {
	for name, v := range secrettest.Values() {
		tr, c := newTracer(t, all())
		request(tr, "GET /", 200, span.OK, func(ctx context.Context) {
			_, end := Span(ctx, "pay", "v", v, slog.Group("g", "v", v))
			end(fmt.Errorf("failed: %v", v))
		})
		tr.Close()

		spans := c.got()
		var body protowire.Buffer
		newOTLP(all()).encode(&body, spans)
		if got := fmt.Sprintf("%+v %s", spans, body.Body()); secrettest.Shows(got) {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// TestBuild checks the name, kind and attributes of each span.
func TestBuild(t *testing.T) {
	tr, c := newTracer(t, all())
	ctx, r := tr.sink.Start(context.Background(), span.Request, "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", "k=v")
	r.Method, r.Path, r.Pattern, r.RequestID = "GET", "/users/7", "GET /users/{id}", "rid"
	span.Open(ctx, span.DB, "SELECT * FROM users WHERE id = 7 AND name = 'x'", "postgres", nil).Close(0, span.Failed)
	span.Open(ctx, span.Cache, "get", "users", nil).Close(1, span.OK)
	span.Open(ctx, span.Cache, "set", "users", nil).Close(0, span.OK)
	span.Open(ctx, span.HTTP, "POST", "api.example.com", nil).Close(503, span.OK)
	span.Open(ctx, span.HTTP, "GET", "down.example.com", nil).Close(0, span.Timeout)
	span.Open(ctx, span.Page, "Users/Show", "", nil).Close(0, span.OK)
	span.Open(ctx, span.App, "open", "", nil)
	for range span.Cap {
		span.Open(ctx, span.Cache, "get", "users", nil)
	}

	tr.sink.Finish(r, 500, span.Failed)
	tr.Close()

	spans := c.got()
	root := spans[0]
	if root.Name != "GET /users/{id}" || root.Kind != Server || !root.Failed || root.Parent != r.Remote || root.TraceState != "k=v" {
		t.Fatalf("root = %+v", root)
	}

	for k, want := range map[string]string{"http.request.method": "GET", "url.path": "/users/7", "http.route": "/users/{id}", "velocity.request_id": "rid", "error.type": "500"} {
		if got := attr(root, k).String(); got != want {
			t.Errorf("root %s = %q, want %q", k, got, want)
		}
	}

	if attr(root, "http.response.status_code").Int64() != 500 || attr(root, "velocity.trace.dropped_spans").Int64() != 7 {
		t.Fatalf("root attrs = %v", root.Attrs)
	}

	// Each child by kind.
	db, get, set, post, down, pg, open := spans[1], spans[2], spans[3], spans[4], spans[5], spans[6], spans[7]
	if db.Name != "SELECT" || db.Kind != Client || !db.Failed || attr(db, "db.system.name").String() != "postgresql" || attr(db, "db.query.text").String() != "SELECT * FROM users WHERE id = ? AND name = ?" || attr(db, "error.type").String() != "error" {
		t.Errorf("db = %+v", db)
	}

	if get.Name != "cache get" || !attr(get, "velocity.cache.hit").Bool() || attr(get, "velocity.cache.space").String() != "users" {
		t.Errorf("get = %+v", get)
	}

	if set.Name != "cache set" || attr(set, "velocity.cache.hit").Kind() != slog.KindAny {
		t.Errorf("set = %+v", set)
	}

	if post.Name != "POST" || !post.Failed || attr(post, "error.type").String() != "503" || attr(post, "server.address").String() != "api.example.com" {
		t.Errorf("post = %+v", post)
	}

	if !down.Failed || attr(down, "error.type").String() != "timeout" || attr(down, "http.response.status_code").Kind() != slog.KindAny {
		t.Errorf("down = %+v", down)
	}

	if pg.Name != "page Users/Show" || pg.Kind != Internal || attr(pg, "velocity.page.component").String() != "Users/Show" {
		t.Errorf("page = %+v", pg)
	}

	if open.Name != "open" || !attr(open, "velocity.span.unfinished").Bool() || !open.End.Equal(root.End) {
		t.Errorf("open = %+v", open)
	}
}

// TestRootNames checks the root's name for each kind of route, and a
// command's root.
func TestRootNames(t *testing.T) {
	for pattern, want := range map[string]string{"": "GET", "/x": "GET /x", "GET /x/{id}": "GET /x/{id}", "GET  /y": "GET  /y"} {
		if got := requestName("GET", pattern); got != want {
			t.Errorf("requestName(%q) = %q, want %q", pattern, got, want)
		}
	}

	tr, c := newTracer(t, all())
	_, r := tr.sink.Start(context.Background(), span.Command, "", "")
	r.Name = "db seed"
	tr.sink.Finish(r, 0, span.OK)
	_, r = tr.sink.Start(context.Background(), span.Request, "", "")
	r.Method = "GET"
	tr.sink.Finish(r, 500, span.Panic)
	tr.Close()

	spans := c.got()
	if spans[0].Name != "db seed" || spans[0].Kind != Internal || spans[0].Failed || attr(spans[0], "velocity.command").String() != "db seed" {
		t.Fatalf("command root = %+v", spans[0])
	}

	if spans[1].Name != "GET" || attr(spans[1], "error.type").String() != "panic" || attr(spans[1], "http.route").Kind() != slog.KindAny {
		t.Fatalf("request root = %+v", spans[1])
	}

	if dbSystem("sqlite") != "sqlite" {
		t.Fatal("dbSystem renamed sqlite")
	}
}

// TestJobRoot checks a job try's root and a push span: their kinds, names
// and attributes, and that a failed push keeps the trace under errors.
func TestJobRoot(t *testing.T) {
	cfg := DefaultConfig()
	tr, c := newTracer(t, cfg)

	// A try that timed out.
	_, r := tr.sink.Start(context.Background(), span.Job, "", "")
	r.Name, r.JobID, r.Attempt = "welcome_mail", 42, 3
	tr.sink.Finish(r, 0, span.Timeout)

	// A request whose push failed, though it answered 200.
	ctx, r := tr.sink.Start(context.Background(), span.Request, "", "")
	r.Method = "POST"
	span.Open(ctx, span.Push, "welcome_mail", "", nil).Close(0, span.Failed)
	tr.sink.Finish(r, 200, span.OK)
	tr.Close()

	spans := c.got()
	job := spans[0]
	if job.Name != "job welcome_mail" || job.Kind != Consumer || !job.Failed || attr(job, "velocity.job.name").String() != "welcome_mail" || attr(job, "velocity.job.id").Int64() != 42 || attr(job, "velocity.job.attempt").Int64() != 3 || attr(job, "error.type").String() != "timeout" {
		t.Fatalf("job root = %+v", job)
	}

	if len(spans) != 3 {
		t.Fatalf("got %d spans, want the job and the request with its push", len(spans))
	}

	push := spans[2]
	if push.Name != "push welcome_mail" || push.Kind != Producer || !push.Failed || attr(push, "velocity.job.name").String() != "welcome_mail" {
		t.Fatalf("push = %+v", push)
	}
}

// TestMailSpan checks a mail span: its kind, name and attributes, and that
// a failed send keeps the trace under errors.
func TestMailSpan(t *testing.T) {
	cfg := DefaultConfig()
	tr, c := newTracer(t, cfg)

	// A job try whose mail the server refused, and one sent by the log
	// driver.
	ctx, r := tr.sink.Start(context.Background(), span.Job, "", "")
	r.Name = "welcome_mail"
	span.Open(ctx, span.Mail, "smtp", "smtp.example.com", nil).Close(550, span.Failed)
	span.Open(ctx, span.Mail, "log", "", nil).Close(0, span.OK)
	tr.sink.Finish(r, 0, span.OK)
	tr.Close()

	spans := c.got()
	if len(spans) != 3 {
		t.Fatalf("got %d spans, want the job and its two mails", len(spans))
	}

	sent := spans[1]
	if sent.Name != "mail send" || sent.Kind != Client || !sent.Failed || attr(sent, "velocity.mail.driver").String() != "smtp" || attr(sent, "server.address").String() != "smtp.example.com" || attr(sent, "velocity.mail.reply_code").Int64() != 550 || attr(sent, "error.type").String() != "error" {
		t.Fatalf("smtp mail = %+v", sent)
	}

	logged := spans[2]
	if logged.Failed || attr(logged, "server.address").Kind() != slog.KindAny || attr(logged, "velocity.mail.reply_code").Kind() != slog.KindAny {
		t.Fatalf("log mail = %+v", logged)
	}
}

// TestPublishSpan checks a publish span: its kind, name and attributes, and
// that a failed publish keeps the trace under errors.
func TestPublishSpan(t *testing.T) {
	cfg := DefaultConfig()
	tr, c := newTracer(t, cfg)

	// A request that published one event the store refused, and one with
	// no event name.
	ctx, r := tr.sink.Start(context.Background(), span.Request, "", "")
	span.Open(ctx, span.Publish, "user.7", "order.updated", nil).Close(0, span.Failed)
	span.Open(ctx, span.Publish, "user.7", "", nil).Close(0, span.OK)
	tr.sink.Finish(r, 200, span.OK)
	tr.Close()

	spans := c.got()
	if len(spans) != 3 {
		t.Fatalf("got %d spans, want the request and its two publishes", len(spans))
	}

	failed := spans[1]
	if failed.Name != "sse publish" || failed.Kind != Producer || !failed.Failed || attr(failed, "velocity.sse.channel").String() != "user.7" || attr(failed, "velocity.sse.event").String() != "order.updated" || attr(failed, "error.type").String() != "error" {
		t.Fatalf("failed publish = %+v", failed)
	}

	if plain := spans[2]; plain.Failed || attr(plain, "velocity.sse.event").Kind() != slog.KindAny {
		t.Fatalf("plain publish = %+v", plain)
	}
}

// TestMessageRoot checks a WebSocket message's root: its kind, name and
// attributes, that a 4xx is the client's, and that a 5xx fails it.
func TestMessageRoot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Send, cfg.Rate = []string{"all"}, 0
	tr, c := newTracer(t, cfg)

	// A message the app refused as invalid, and one it failed on.
	_, r := tr.sink.Start(context.Background(), span.Message, "", "")
	r.Channel, r.Name = "chat", "say"
	tr.sink.Finish(r, 422, span.Failed)
	_, r = tr.sink.Start(context.Background(), span.Message, "", "")
	r.Channel, r.Name = "chat", "say"
	tr.sink.Finish(r, 500, span.Failed)
	tr.Close()

	spans := c.got()
	if len(spans) != 2 {
		t.Fatalf("got %d spans, want 2", len(spans))
	}

	refused, failed := spans[0], spans[1]
	if refused.Name != "websocket say" || refused.Kind != Consumer || refused.Failed || attr(refused, "velocity.websocket.channel").String() != "chat" || attr(refused, "velocity.websocket.event").String() != "say" || attr(refused, "velocity.websocket.status").Int64() != 422 {
		t.Fatalf("refused message = %+v", refused)
	}

	if !failed.Failed || attr(failed, "error.type").String() != "500" {
		t.Fatalf("failed message = %+v", failed)
	}
}

// TestAISpans checks an AI run streamed in its own root: the root is named
// by its caller and continues the request's trace, a model call is a
// client span with its end attributes, a run and a tool are internal, and
// a failed tool keeps the trace under errors.
func TestAISpans(t *testing.T) {
	tr, c := newTracer(t, DefaultConfig())

	// The request answers 200 at once; the run goes on under its own root.
	ctx, req := tr.sink.Start(context.Background(), span.Request, "", "")
	req.Method, req.Pattern = "POST", "/chat"
	p, s := span.Parent(ctx)
	tr.sink.Finish(req, 200, span.OK)

	rctx, run := tr.sink.Start(context.Background(), span.Run, p, s)
	run.Name = "ai stream"
	agent := span.Open(rctx, span.Agent, "invoke_agent support", "", []any{"gen_ai.agent.name", "support"})
	actx := span.With(rctx, agent)
	span.Open(actx, span.Model, "chat m", "", []any{"gen_ai.request.model", "m"}).Close(0, span.OK, "gen_ai.usage.input_tokens", 7)
	span.Open(actx, span.Tool, "execute_tool lookup", "", []any{"gen_ai.tool.name", "lookup"}).Close(0, span.Failed)
	agent.Close(0, span.OK)
	tr.sink.Finish(run, 0, span.OK)
	tr.Close()

	// Under errors only the run's trace is sent, for its failed tool.
	spans := c.got()
	if len(spans) != 4 {
		t.Fatalf("got %d spans, want the run root, the agent, the call and the tool", len(spans))
	}

	root, ag, call, tool := spans[0], spans[1], spans[2], spans[3]
	if root.Name != "ai stream" || root.Kind != Internal || root.Parent == [8]byte{} || attr(root, "velocity.command").Kind() != slog.KindAny {
		t.Fatalf("run root = %+v", root)
	}

	if ag.Kind != Internal || ag.Name != "invoke_agent support" || attr(ag, "gen_ai.agent.name").String() != "support" {
		t.Fatalf("agent = %+v", ag)
	}

	if call.Kind != Client || call.Name != "chat m" || attr(call, "gen_ai.usage.input_tokens").Int64() != 7 || attr(call, "gen_ai.request.model").String() != "m" {
		t.Fatalf("call = %+v", call)
	}

	if tool.Kind != Internal || !tool.Failed || attr(tool, "gen_ai.tool.name").String() != "lookup" {
		t.Fatalf("tool = %+v", tool)
	}
}

// TestMCPSpans checks an MCP request served over stdio is a Server root,
// one served inside an HTTP request a Server span, and one sent a Client
// span, each named and described by its caller.
func TestMCPSpans(t *testing.T) {
	tr, c := newTracer(t, all())

	// A stdio request's root, with the tool it ran.
	ctx, root := tr.sink.Start(context.Background(), span.MCP, "", "")
	root.Name, root.RequestID, root.Version = "tools/call deploy", `"a"`, "2026-07-28"
	span.Open(ctx, span.MCPCall, "tools/call search", "", []any{"mcp.method.name", "tools/call"}).Close(0, span.OK)
	tr.sink.Finish(root, 0, span.OK)

	// A stdio request that is not a tool call names no tool.
	_, list := tr.sink.Start(context.Background(), span.MCP, "", "")
	list.Name = "tools/list"
	tr.sink.Finish(list, 0, span.OK)

	// An HTTP request serving one.
	ctx, req := tr.sink.Start(context.Background(), span.Request, "", "")
	req.Method, req.Pattern = "POST", "POST /mcp"
	span.Open(ctx, span.MCP, "tools/list", "", []any{"mcp.method.name", "tools/list"}).Close(0, span.OK)
	tr.sink.Finish(req, 200, span.OK)
	tr.Close()

	spans := c.got()
	if len(spans) != 5 {
		t.Fatalf("got %d spans", len(spans))
	}

	if l := spans[2]; l.Name != "tools/list" || attr(l, "mcp.method.name").String() != "tools/list" || attr(l, "gen_ai.tool.name").Kind() != slog.KindAny || attr(l, "jsonrpc.request.id").Kind() != slog.KindAny {
		t.Fatalf("stdio list root = %+v", l)
	}

	if r := spans[0]; r.Kind != Server || r.Name != "tools/call deploy" || attr(r, "velocity.command").Kind() != slog.KindAny || attr(r, "mcp.method.name").String() != "tools/call" || attr(r, "gen_ai.tool.name").String() != "deploy" || attr(r, "jsonrpc.request.id").String() != `"a"` || attr(r, "mcp.protocol.version").String() != "2026-07-28" {
		t.Fatalf("stdio root = %+v", r)
	}

	if s := spans[1]; s.Kind != Client || s.Name != "tools/call search" || attr(s, "mcp.method.name").String() != "tools/call" {
		t.Fatalf("sent = %+v", s)
	}

	if s := spans[4]; s.Kind != Server || s.Name != "tools/list" || attr(s, "mcp.method.name").String() != "tools/list" {
		t.Fatalf("served in HTTP = %+v", s)
	}
}

// TestHeadersOverHTTP checks that Headers with a plain http Endpoint are
// refused unless the collector is on this machine.
func TestHeadersOverHTTP(t *testing.T) {
	for endpoint, ok := range map[string]bool{
		"http://collector:4318":  false,
		"http://10.0.0.5:4318":   false,
		"http://localhost:4318":  true,
		"http://127.0.0.1:4318":  true,
		"http://[::1]:4318":      true,
		"https://collector:4318": true,
	} {
		cfg := DefaultConfig()
		cfg.Endpoint, cfg.Headers = endpoint, map[string]string{"Authorization": "Bearer t"}
		tr, err := New(cfg, nil)
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "Headers") {
			t.Errorf("%s: %v", endpoint, err)
		}

		if tr != nil {
			tr.Close()
		}
	}
}
