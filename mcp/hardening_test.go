package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/web"
)

// whoHeader is a middleware that acts as X-Who names: kind:id:via, a user
// for kind user, a service for kind service.
func whoHeader(next web.Handler) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		parts := strings.SplitN(r.Header.Get("X-Who"), ":", 3)
		c := auth.Caller{Kind: parts[0], ID: parts[1], Via: parts[2]}
		user := parts[1]
		if c.Kind == auth.KindService {
			user = "svc"
		}

		return next(w, r.WithContext(authctx.With(r.Context(), user, c, nil)))
	}
}

// ownerRouter is httpServer's router with whoHeader in place of the token.
func ownerRouter(t *testing.T, s *Server) *web.Router {
	t.Helper()
	cfg := web.DefaultConfig()
	cfg.TrustedOrigins = []string{trustedOrigin}
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})
	r, err := web.New(cfg, lg)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("POST /mcp", s.Handler(), whoHeader)

	return r
}

// as sets X-Who on r.
func who(r *http.Request, v string) *http.Request { r.Header.Set("X-Who", v); return r }

func TestOwnerCaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newServer(t, map[string]any{"WebTrustedOrigins": []string{trustedOrigin}, "MCPMaxInFlight": 1, "MCPMaxPerUser": 1, "MCPMaxStreams": 3})
		release := make(chan struct{})
		hold := Tool{Name: "hold", Run: func(context.Context, ai.ToolCall) (any, error) { <-release; return "ok", nil }}
		if err := s.Tools(hold); err != nil {
			t.Fatal(err)
		}

		router := ownerRouter(t, s)
		holdOn := func(v string) {
			go do(router, who(mcpReq("tools/call", `"name":"hold"`, "hold"), v))
		}

		// Two keys of one user share the user's one slot.
		holdOn("user:u1:apikey:k1")
		synctest.Wait()
		if w := do(router, who(mcpReq("tools/list", "", ""), "user:u1:apikey:k2")); w.code() != http.StatusTooManyRequests {
			t.Fatalf("second key = %d", w.code())
		}

		// An agent acting for u1 counts as u1 too.
		if w := do(router, who(mcpReq("tools/list", "", ""), "agent:bot:oauth")); w.code() != 200 {
			t.Fatalf("agent of nobody = %d", w.code())
		}

		// Two services, and two credentials of one service, each have their own.
		holdOn("service:s1:apikey:a")
		synctest.Wait()
		for _, v := range []string{"service:s2:apikey:b", "service:s1:apikey:c"} {
			if w := do(router, who(mcpReq("tools/list", "", ""), v)); w.code() != 200 {
				t.Fatalf("%s = %d", v, w.code())
			}
		}

		// MaxStreams bounds the process's listens across owners.
		for i, v := range []string{"user:a:x", "user:b:x", "user:c:x"} {
			go do(router, who(listenReq(`{}`), v))
			synctest.Wait()
			_ = i
		}

		if w := do(router, who(listenReq(`{}`), "user:d:x")); w.code() != http.StatusTooManyRequests || !strings.Contains(w.text(), "too many listens") {
			t.Fatalf("past MaxStreams = %d %s", w.code(), w.text())
		}

		close(release)
		s.Close()
		synctest.Wait()
	})
}

// expiring is an auth driver whose identity's Detail expires at exp.
type expiring struct{ exp time.Time }

func (expiring) Challenge() string                          { return "Bearer" }
func (expiring) Authenticate(*http.Request) (string, error) { return "u1", nil }
func (d expiring) Identify(*http.Request) (auth.Identity, error) {
	return auth.Identity{User: "u1", Caller: auth.Caller{Kind: auth.KindAgent, ID: "bot", For: "u1", Via: "oauth"}, Detail: struct{ Expires time.Time }{d.exp}}, nil
}

func TestListenExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A credential that expires before ListenAge ends the listen then.
		s, _ := newServer(t, map[string]any{"WebTrustedOrigins": []string{trustedOrigin}})
		cfg := web.DefaultConfig()
		lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})
		router, _ := web.New(cfg, lg)
		router.Handle("POST /mcp", s.Handler(), auth.Middleware(expiring{time.Now().Add(5 * time.Minute)}))
		start := time.Now()
		w := do(router, listenReq(`{"toolsListChanged":true}`))
		if ev := w.events(t); time.Since(start) != 5*time.Minute || !strings.Contains(ev[len(ev)-1], `"reason":"listen reached its age limit"`) {
			t.Fatalf("after %v: %v", time.Since(start), ev)
		}
	})

	// The expiry comes from an Expires or ExpiresAt time of the Detail.
	at := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		detail any
		want   time.Time
	}{
		{struct{ Expires time.Time }{at}, at},
		{&struct{ ExpiresAt time.Time }{at}, at},
		{struct{ Expires string }{"soon"}, time.Time{}},
		{struct{ Name string }{"x"}, time.Time{}},
		{"text", time.Time{}},
		{(*struct{ Expires time.Time })(nil), time.Time{}},
	} {
		var got time.Time
		h := auth.Middleware(detailDriver{c.detail})(func(_ http.ResponseWriter, r *http.Request) error {
			got = expiryOf(r.Context())

			return nil
		})
		if err := h(newSink(), httpReq()); err != nil || !got.Equal(c.want) {
			t.Errorf("%T: expiry %v %v, want %v", c.detail, got, err, c.want)
		}
	}
}

// detailDriver lets in u1 with detail.
type detailDriver struct{ detail any }

func (detailDriver) Challenge() string                          { return "" }
func (detailDriver) Authenticate(*http.Request) (string, error) { return "u1", nil }
func (d detailDriver) Identify(*http.Request) (auth.Identity, error) {
	return auth.Identity{User: "u1", Detail: d.detail}, nil
}

// httpReq is a bare POST.
func httpReq() *http.Request {
	r, _ := http.NewRequest(http.MethodPost, "http://example.com/mcp", nil)

	return r
}

func TestOpenCtxEndsListens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The app's shutdown, ending Open's ctx, ends a listen with its
		// notice.
		lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})
		ctx, cancel := context.WithCancel(t.Context())
		s, err := Open(ctx, apptest.New(t, lg, map[string]any{"MCPRate": 0}))
		if err != nil {
			t.Fatal(err)
		}

		w := newSink()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = s.Handler()(w, listenReq(`{"toolsListChanged":true}`))
		}()
		synctest.Wait()
		cancel()
		<-done
		if ev := w.events(t); !strings.Contains(ev[len(ev)-1], `"reason":"server shutting down"`) {
			t.Fatalf("events = %v", ev)
		}
	})
}

func TestHTTPClientGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := httpServer(t, nil)
		if err := s.Tools(napTool); err != nil {
			t.Fatal(err)
		}

		// A client that leaves mid-stream is no failure of the handler.
		ctx, cancel := context.WithCancel(t.Context())
		w := newSink()
		r := mcpReq("tools/call", `"name":"nap"`, "nap").WithContext(ctx)
		time.AfterFunc(20*time.Second, func() {
			w.mu.Lock()
			w.fail = errors.New("client gone")
			w.mu.Unlock()
			cancel()
		})
		if err := s.Handler()(w, r); err != nil {
			t.Fatalf("client gone = %v", err)
		}

		// A stalled reader: the heartbeat's write waits until Write, then
		// fails, and the call is cancelled.
		st := &stallSink{sink: newSink()}
		start := time.Now()
		err := s.Handler()(st, mcpReq("tools/call", `"name":"nap"`, "nap"))
		if !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != 25*time.Second {
			t.Fatalf("stalled = %v after %v", err, time.Since(start))
		}
	})
}

// stallSink is a sink whose writes wait for their deadline and fail.
type stallSink struct {
	*sink
	dl time.Time
}

func (s *stallSink) SetWriteDeadline(t time.Time) error { s.dl = t; return nil }

func (s *stallSink) Write([]byte) (int, error) {
	time.Sleep(time.Until(s.dl))

	return 0, os.ErrDeadlineExceeded
}

func TestHTTPTraceAndLegacy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The request's trace ends when its stream starts.
		s, router := httpServer(t, map[string]any{"MCPLegacy": false})
		tr, spans := testkit.Tracer(t)
		router.Trace(tr)
		go do(router, listenReq(`{}`))
		synctest.Wait()
		got := spans.Wait(t, tr)
		testkit.Find(t, got, "POST /mcp")

		// With MCPLegacy off a 2025 client is refused.
		r, _ := http.NewRequest(http.MethodPost, "http://example.com/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer tok-0123456789abcdef0123456789abcdef")
		r.Header.Set(headerVersion, "2025-11-25")
		if w := do(router, r); w.code() != 400 || !strings.Contains(w.text(), "-32022") {
			t.Fatalf("legacy off = %d %s", w.code(), w.text())
		}

		s.Close()
		synctest.Wait()
	})
}

// stdioMetaLine is a request line whose _meta carries traceparent and
// tracestate.
func stdioMetaLine(id, method, traceparent, tracestate string) string {
	tp, _ := jsontextQuote(traceparent)
	ts, _ := jsontextQuote(tracestate)

	return `{"jsonrpc":"2.0","id":` + id + `,"method":"` + method + `","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"traceparent":` + tp + `,"tracestate":` + ts + "}}}\n"
}

// jsontextQuote quotes s as JSON.
func jsontextQuote(s string) (string, error) {
	b, err := jsontext.AppendQuote(nil, s)

	return string(b), err
}

func TestStdioRoots(t *testing.T) {
	s, _ := newServer(t, nil)
	tr, spans := testkit.Tracer(t)
	s.src = probe.SourceOf(tr)
	refuse := func(web.Handler) web.Handler {
		return func(http.ResponseWriter, *http.Request) error { return errors.New("no") }
	}

	panics := func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			if strings.Contains(r.Header.Get("Authorization"), "x") {
				return next(w, r)
			}

			panic("middleware fell over")
		}
	}

	parent := "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

	// A valid traceparent and tracestate are continued; a bad tracestate
	// is dropped; a bad traceparent starts a new trace.
	runStdio(t, s, stdioMetaLine("1", "tools/list", parent, "k=v"))
	runStdio(t, s, stdioMetaLine("2", "prompts/list", parent, "k=v\r\nX: y"))
	runStdio(t, s, stdioMetaLine("3", "resources/list", "00-bad", "k=v"))

	// A request the middleware refuses, or one of an unknown method, is a
	// named root; a middleware panic still ends its root.
	runStdio(t, s, stdioLine(`"r"`, "tools/list", ""), refuse)
	runStdio(t, s, stdioLine("4", "nope", ""))
	if out := runStdio(t, s, stdioLine("5", "server/discover", ""), panics); !strings.Contains(out, "-32603") {
		t.Fatalf("panic reply = %s", out)
	}

	got := spans.Wait(t, tr)
	list := testkit.Find(t, got, "tools/list")
	if list.TraceState != "k=v" || list.Parent == [8]byte{} {
		t.Fatalf("continued = %+v", list)
	}

	if p := testkit.Find(t, got, "prompts/list"); p.TraceState != "" || p.Parent == [8]byte{} {
		t.Fatalf("bad tracestate = %+v", p)
	}

	if r := testkit.Find(t, got, "resources/list"); r.Parent != [8]byte{} {
		t.Fatalf("bad traceparent = %+v", r)
	}

	refused := 0
	for _, sd := range got {
		if sd.Name == "tools/list" && testkit.Attr(sd, "jsonrpc.request.id").String() == "r" && sd.Failed {
			refused++
		}
	}

	if refused != 1 {
		t.Fatal("no named root for the refused request")
	}

	if n := testkit.Find(t, got, "nope"); testkit.Attr(n, "jsonrpc.request.id").String() != "4" {
		t.Fatalf("unknown method root = %+v", n)
	}

	if d := testkit.Find(t, got, "server/discover"); !d.Failed {
		t.Fatalf("panicked root = %+v", d)
	}
}

// panicErr is an error whose Unwrap panics.
type panicErr struct{}

func (panicErr) Error() string { return "panic err" }
func (panicErr) Unwrap() error { panic("no unwrap") }

func TestServePanicEndsSpan(t *testing.T) {
	// A panic in serve after its span opened ends the span, then goes on.
	d, _ := newTest(t, map[string]route{"tools/list": {run: failing(panicErr{})}})
	tr, spans := testkit.Tracer(t)
	ctx, root := probe.Begin(t.Context(), probe.SourceOf(tr), probe.Request, "", "")
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("no panic")
			}
		}()
		d.serve(ctx, modernReq(t, "tools/list", ""), "", &recorder{})
	}()
	root.End("", 500, probe.Panic)
	if sd := testkit.Find(t, spans.Wait(t, tr), "tools/list"); !sd.Failed {
		t.Fatalf("span = %+v", sd)
	}
}
