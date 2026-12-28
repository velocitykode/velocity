package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/ssewire"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/web"
)

// trustedOrigin is the page origin the transport tests trust.
const trustedOrigin = "https://app.example.com"

// sink is a response many goroutines may watch: it keeps the status,
// headers and body, flushes, counts write deadlines, and fails its writes
// once fail is set.
type sink struct {
	mu        sync.Mutex
	h         http.Header
	status    int
	body      bytes.Buffer
	fail      error
	deadlines int
}

func newSink() *sink { return &sink{h: http.Header{}} }

func (s *sink) Header() http.Header { return s.h }

func (s *sink) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == 0 {
		s.status = http.StatusOK
	}

	if s.fail != nil {
		return 0, s.fail
	}

	return s.body.Write(b)
}

func (s *sink) WriteHeader(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == 0 {
		s.status = status
	}
}

func (s *sink) Flush() {}

func (s *sink) SetWriteDeadline(time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadlines++

	return nil
}

// text returns the body so far.
func (s *sink) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.body.String()
}

// code returns the status so far.
func (s *sink) code() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.status
}

// events returns the data of each event in the body.
func (s *sink) events(t *testing.T) []string {
	t.Helper()
	d := ssewire.NewDecoder(strings.NewReader(s.text()), 1<<20)
	var out []string
	for {
		e, err := d.Next()
		if err != nil {
			return out
		}

		out = append(out, e.Data)
	}
}

// httpServer opens a server trusting trustedOrigin, with fields, on a
// router whose MCP route needs the token "tok-0123456789abcdef0123456789abcdef" for user u1.
func httpServer(t *testing.T, fields map[string]any, opts ...Option) (*Server, *web.Router) {
	t.Helper()
	all := map[string]any{"WebTrustedOrigins": []string{trustedOrigin}}
	maps.Copy(all, fields)

	s, _ := newServer(t, all, opts...)
	cfg := web.DefaultConfig()
	cfg.TrustedOrigins = []string{trustedOrigin}
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, io.Discard)
	r, err := web.New(cfg, lg)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("POST /mcp", s.Handler(), auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "u1")), auth.Required)

	return s, r
}

// mcpReq returns a modern POST of method with fields, its headers
// mirrored, name as Mcp-Name when set, accepting JSON and event streams.
func mcpReq(method, fields, name string) *http.Request {
	p := "{" + modernMeta(`{}`)
	if fields != "" {
		p += "," + fields
	}

	r := httptest.NewRequest(http.MethodPost, "http://example.com/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, p+"}")))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Authorization", "Bearer tok-0123456789abcdef0123456789abcdef")
	r.Header.Set(headerVersion, Latest)
	r.Header.Set(headerMethod, method)
	if name != "" {
		r.Header.Set(headerName, name)
	}

	return r
}

// do serves r on h and returns the response.
func do(h http.Handler, r *http.Request) *sink {
	w := newSink()
	h.ServeHTTP(w, r)

	return w
}

func TestHTTPStatuses(t *testing.T) {
	s, router := httpServer(t, map[string]any{"MCPMaxMessage": 2000})
	scoped := Func("scoped", "", echo)
	scoped.Scopes = []string{"apps:write"}
	if err := s.Tools(Func("echo", "", echo), scoped); err != nil {
		t.Fatal(err)
	}

	with := func(r *http.Request, f func(r *http.Request)) *http.Request { f(r); return r }
	legacy := func(body, version string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://example.com/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer tok-0123456789abcdef0123456789abcdef")
		if version != "" {
			r.Header.Set(headerVersion, version)
		}

		return r
	}

	for _, c := range []struct {
		name   string
		r      *http.Request
		status int
		body   string
	}{
		{"tools/list", mcpReq("tools/list", "", ""), 200, `"tools":[`},
		{"tools/call", mcpReq("tools/call", `"name":"echo","arguments":{"text":"hi"}`, "echo"), 200, `hi`},
		{"base64 name", mcpReq("tools/call", `"name":"echo"`, "=?base64?"+base64.StdEncoding.EncodeToString([]byte("echo"))+"?="), 200, `"resultType":"complete"`},
		{"trusted origin", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Set("Origin", trustedOrigin) }), 200, `"tools"`},
		{"origin equal to host", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Set("Origin", "http://example.com") }), 403, `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"origin not allowed"}}`},
		{"null origin", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Set("Origin", "null") }), 403, ``},
		{"two origins", with(mcpReq("tools/list", "", ""), func(r *http.Request) {
			r.Header.Add("Origin", trustedOrigin)
			r.Header.Add("Origin", trustedOrigin)
		}), 403, `-32600`},
		{"content type", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }), 415, ``},
		{"no content type", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Del("Content-Type") }), 415, ``},
		{"too long", mcpReq("tools/list", `"x":"`+strings.Repeat("a", 3000)+`"`, ""), 400, `message too long`},
		{"parse error", legacy(`{`, ""), 400, `-32700`},
		{"notification", legacy(`{"jsonrpc":"2.0","method":"notifications/cancelled"}`, ""), 202, ``},
		{"unknown method", mcpReq("nope", "", ""), 404, `-32601`},
		{"legacy unknown method", legacy(`{"jsonrpc":"2.0","id":1,"method":"nope"}`, "2025-11-25"), 200, `-32601`},
		{"legacy tools/list", legacy(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "2025-06-18"), 200, `"tools":[`},
		{"version header", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Set(headerVersion, "2025-11-25") }), 400, `header mismatch: MCP-Protocol-Version`},
		{"no version header", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Del(headerVersion) }), 400, `-32020`},
		{"method header", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Set(headerMethod, "tools/call") }), 400, `header mismatch: Mcp-Method`},
		{"no name header", mcpReq("tools/call", `"name":"echo"`, ""), 400, `header mismatch: Mcp-Name`},
		{"name header", mcpReq("resources/read", `"uri":"app://a"`, "app://b"), 400, `Mcp-Name`},
		{"bad base64 name", mcpReq("tools/call", `"name":"echo"`, "=?base64?!!?="), 400, `Mcp-Name`},
		{"read named by its name", mcpReq("resources/read", `"name":"x","uri":"app://a"`, "x"), 400, `header mismatch: Mcp-Name`},
		{"read named by its uri", mcpReq("resources/read", `"name":"x","uri":"app://a"`, "app://a"), 400, `resource not found`},
		{"call named by a uri", mcpReq("tools/call", `"name":"echo","uri":"app://x"`, "app://x"), 400, `header mismatch: Mcp-Name`},
		{"call named by its name", mcpReq("tools/call", `"name":"echo","uri":"app://x"`, "echo"), 200, `"resultType":"complete"`},
		{"two names", with(mcpReq("tools/call", `"name":"echo"`, "echo"), func(r *http.Request) { r.Header.Add(headerName, "echo") }), 400, `header mismatch: Mcp-Name`},
		{"two methods", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Add(headerMethod, "tools/list") }), 400, `header mismatch: Mcp-Method`},
		{"two versions", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Add(headerVersion, Latest) }), 400, `header mismatch: MCP-Protocol-Version`},
		{"listen without event streams", with(mcpReq("subscriptions/listen", `"notifications":{}`, ""), func(r *http.Request) { r.Header.Set("Accept", "application/json") }), 400, `needs Accept: text/event-stream`},
		{"no token", with(mcpReq("tools/list", "", ""), func(r *http.Request) { r.Header.Del("Authorization") }), 401, ``},
		{"scope", mcpReq("tools/call", `"name":"scoped"`, "scoped"), 403, `insufficient scope`},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := do(router, c.r)
			if w.code() != c.status || !strings.Contains(w.text(), c.body) {
				t.Fatalf("= %d %s, want %d %q", w.code(), w.text(), c.status, c.body)
			}

			if c.status == 200 && w.h.Get("Content-Type") != "application/json" {
				t.Fatalf("content type %q", w.h.Get("Content-Type"))
			}
		})
	}

	// The handler itself refuses a null origin, which the router may pass
	// on another route.
	w := newSink()
	r := mcpReq("tools/list", "", "")
	r.Header.Set("Origin", "null")
	if err := s.Handler()(w, r); err != nil || w.code() != 403 || !strings.Contains(w.text(), "-32600") {
		t.Fatalf("null origin = %v %d %s", err, w.code(), w.text())
	}

	// A body that cannot be read is the handler's error.
	r = mcpReq("tools/list", "", "")
	r.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := s.Handler()(newSink(), r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("unreadable body = %v", err)
	}

	// GET is the router's 405.
	if w := do(router, httptest.NewRequest(http.MethodGet, "http://example.com/mcp", nil)); w.code() != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", w.code())
	}

	// Session and Last-Event-ID headers are ignored and never echoed.
	r = mcpReq("tools/list", "", "")
	r.Header.Set("Mcp-Session-Id", "s1")
	r.Header.Set("Last-Event-ID", "9")
	if w := do(router, r); w.code() != 200 || w.h.Get("Mcp-Session-Id") != "" {
		t.Fatalf("session = %d %v", w.code(), w.h)
	}
}

// progressTool sends two progress notices, then answers.
var progressTool = Tool{Name: "prog", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
	_ = Progress(ctx, 1, 2, "half")
	_ = Progress(ctx, 2, 2, "all")

	return "done", nil
}}

func TestHTTPStream(t *testing.T) {
	s, router := httpServer(t, nil)
	if err := s.Tools(progressTool); err != nil {
		t.Fatal(err)
	}

	// The first notice switches the reply to an event stream.
	r := mcpReq("tools/call", `"name":"prog"`, "prog")
	r.Body = io.NopCloser(strings.NewReader(strings.Replace(bodyOf(t, r), `clientCapabilities":{}`, `clientCapabilities":{},"progressToken":"p1"`, 1)))
	w := do(router, r)
	ev := w.events(t)
	if w.h.Get("Content-Type") != "text/event-stream" || w.h.Get("X-Accel-Buffering") != "no" || len(ev) != 3 || !strings.Contains(ev[0], `"progress":1`) || !strings.Contains(ev[2], `done`) {
		t.Fatalf("stream = %v %s", w.h, w.text())
	}

	// A client that takes no event stream gets JSON, the notices dropped.
	r = mcpReq("tools/call", `"name":"prog"`, "prog")
	r.Body = io.NopCloser(strings.NewReader(strings.Replace(bodyOf(t, r), `clientCapabilities":{}`, `clientCapabilities":{},"progressToken":"p1"`, 1)))
	r.Header.Set("Accept", "application/json")
	w = do(router, r)
	if w.h.Get("Content-Type") != "application/json" || strings.Contains(w.text(), "progress") || !strings.Contains(w.text(), "done") {
		t.Fatalf("json = %v %s", w.h, w.text())
	}
}

// bodyOf reads r's body, leaving it read.
func bodyOf(t *testing.T, r *http.Request) string {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// napTool sleeps 40s, which the heartbeat passes twice.
var napTool = Tool{Name: "nap", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
	select {
	case <-time.After(40 * time.Second):
		return "rested", nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}}

func TestHTTPHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, router := httpServer(t, nil)
		if err := s.Tools(napTool); err != nil {
			t.Fatal(err)
		}

		// A quiet call becomes an event stream at the first heartbeat.
		w := do(router, mcpReq("tools/call", `"name":"nap"`, "nap"))
		if w.h.Get("Content-Type") != "text/event-stream" || strings.Count(w.text(), ":\n") < 2 || !strings.Contains(w.text(), "rested") || w.deadlines < 3 {
			t.Fatalf("heartbeat = %v %q, %d deadlines", w.h, w.text(), w.deadlines)
		}

		// Without event streams it waits quietly.
		r := mcpReq("tools/call", `"name":"nap"`, "nap")
		r.Header.Set("Accept", "application/json")
		if w := do(router, r); w.h.Get("Content-Type") != "application/json" || strings.Contains(w.text(), ":\n") {
			t.Fatalf("json = %q", w.text())
		}
	})
}

func TestHTTPWriteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, router := httpServer(t, nil)
		cancelled := make(chan error, 1)
		stuck := Tool{Name: "stuck", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
			<-ctx.Done()
			cancelled <- ctx.Err()

			return nil, ctx.Err()
		}}
		if err := s.Tools(stuck); err != nil {
			t.Fatal(err)
		}

		// The heartbeat's write fails: the call is cancelled, nothing more
		// written.
		w := newSink()
		w.fail = errors.New("client stopped reading")
		router.ServeHTTP(w, mcpReq("tools/call", `"name":"stuck"`, "stuck"))
		if err := <-cancelled; !errors.Is(err, context.Canceled) {
			t.Fatalf("tool ctx = %v", err)
		}

		// A client that goes cancels its call.
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			do(router, mcpReq("tools/call", `"name":"stuck"`, "stuck").WithContext(ctx))
		}()
		synctest.Wait()
		cancel()
		<-done
		if err := <-cancelled; !errors.Is(err, context.Canceled) {
			t.Fatalf("tool ctx = %v", err)
		}
	})
}

func TestHTTPInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, router := httpServer(t, map[string]any{"MCPMaxInFlight": 1})
		release := make(chan struct{})
		hold := Tool{Name: "hold", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
			<-release

			return "held", nil
		}}
		if err := s.Tools(hold); err != nil {
			t.Fatal(err)
		}

		// One call holds the caller's one slot; the next is refused.
		first := make(chan *sink)
		go func() { first <- do(router, mcpReq("tools/call", `"name":"hold"`, "hold")) }()
		synctest.Wait()
		if w := do(router, mcpReq("tools/list", "", "")); w.code() != http.StatusTooManyRequests || !strings.Contains(w.text(), "too many requests in flight") {
			t.Fatalf("second = %d %s", w.code(), w.text())
		}

		close(release)
		if w := <-first; !strings.Contains(w.text(), "held") {
			t.Fatalf("first = %s", w.text())
		}

		// The slot is free again.
		if w := do(router, mcpReq("tools/list", "", "")); w.code() != 200 {
			t.Fatalf("after = %d", w.code())
		}
	})
}

func TestHTTPPanic(t *testing.T) {
	s, router := httpServer(t, nil)

	// A panic outside a handler is recovered in the goroutine that ran it.
	s.d = nil
	if w := do(router, mcpReq("tools/list", "", "")); w.code() != 200 || !strings.Contains(w.text(), "-32603") {
		t.Fatalf("panic = %d %s", w.code(), w.text())
	}
}

func TestHTTPCallGone(t *testing.T) {
	// A notice sent after the response ended, or once ctx is done, fails.
	c := &httpCall{started: make(chan struct{}), notes: make(chan note), over: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.send(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("send on a done ctx = %v", err)
	}

	close(c.over)
	if err := c.send(t.Context(), nil); !errors.Is(err, errGone) {
		t.Fatalf("send after the end = %v", err)
	}
}

func TestAccepts(t *testing.T) {
	h := http.Header{}
	h.Add("Accept", "application/json;q=0.9, bad/;;")
	h.Add("Accept", "text/event-stream")
	if !accepts(h, "text/event-stream") || accepts(http.Header{}, "text/event-stream") {
		t.Fatal("accepts")
	}
}

func TestTarget(t *testing.T) {
	// Each method's target is the field it acts on, for the header check,
	// spans and Served alike.
	m, _ := metaOf(jsontext.Value(`{"name":"n","uri":"app://u"}`))
	for method, want := range map[string]string{"resources/read": "app://u", "tools/call": "n", "prompts/get": "n", "completion/complete": "n", "": "n"} {
		if got := m.target(method); got != want {
			t.Errorf("target(%q) = %q, want %q", method, got, want)
		}
	}

	if m, _ := metaOf(jsontext.Value(`{"uri":"app://u"}`)); m.target("tools/list") != "app://u" || m.target("tools/call") != "" {
		t.Fatalf("uri only = %q %q", m.target("tools/list"), m.target("tools/call"))
	}
}

func TestOpenRouterOrigins(t *testing.T) {
	// Origins set on the app's router before Open are trusted; a change
	// after Open is not seen.
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, io.Discard)
	app := apptest.New(t, lg, map[string]any{"MCPRate": 0, "AppKey": config.NewSecret(crypt.NewKey())})
	app.Web.Origins(web.Origins{Trusted: []string{trustedOrigin}})
	s, err := Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	app.Web.Origins(web.Origins{Trusted: []string{"https://later.example.com"}})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = s.Handler()(w, r) })
	for origin, want := range map[string]int{trustedOrigin: http.StatusOK, "https://later.example.com": http.StatusForbidden} {
		r := mcpReq("tools/list", "", "")
		r.Header.Set("Origin", origin)
		if w := do(h, r); w.code() != want {
			t.Errorf("%s = %d, want %d", origin, w.code(), want)
		}
	}
}
