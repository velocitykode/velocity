package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// blockingSink is a sink whose writes wait while block is open.
type blockingSink struct {
	*sink
	block chan struct{}
}

func (b *blockingSink) Write(p []byte) (int, error) {
	if c := b.block; c != nil {
		<-c
	}

	return b.sink.Write(p)
}

// listenReq is a modern subscriptions/listen with filter.
func listenReq(filter string) *http.Request {
	return mcpReq("subscriptions/listen", `"notifications":`+filter, "")
}

func TestListenHTTP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, router := httpServer(t, map[string]any{"MCPMaxPerUser": 1})
		if err := s.Resources(Resource{URI: "app://a", Read: readText("a")}); err != nil {
			t.Fatal(err)
		}

		// The acknowledgement comes first, naming what the server agreed
		// to and the listen's id.
		w := newSink()
		done := make(chan struct{})
		go func() {
			defer close(done)
			router.ServeHTTP(w, listenReq(`{"toolsListChanged":true,"resourceSubscriptions":["app://a","app://none"]}`))
		}()
		synctest.Wait()
		ev := w.events(t)
		if len(ev) != 1 || ev[0] != `{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"_meta":{"io.modelcontextprotocol/subscriptionId":1},"notifications":{"toolsListChanged":true,"resourceSubscriptions":["app://a"]}}}` {
			t.Fatalf("ack = %v", ev)
		}

		// The caller's second listen is refused.
		if w := do(router, listenReq(`{}`)); w.code() != http.StatusTooManyRequests || !strings.Contains(w.text(), "too many listens") {
			t.Fatalf("second listen = %d %s", w.code(), w.text())
		}

		// Changes come tagged; what was not asked for does not.
		_ = s.Changed(t.Context(), nil, KindTool, KindPrompt)
		_ = s.Updated(t.Context(), nil, "app://a")
		synctest.Wait()
		ev = w.events(t)
		if len(ev) != 3 || ev[1] != `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"_meta":{"io.modelcontextprotocol/subscriptionId":1}}}` || ev[2] != `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"_meta":{"io.modelcontextprotocol/subscriptionId":1},"uri":"app://a"}}` {
			t.Fatalf("changes = %v", ev)
		}

		// Shutdown ends it with notifications/cancelled and no reply.
		s.Close()
		<-done
		ev = w.events(t)
		if last := ev[len(ev)-1]; last != `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"server shutting down"}}` || strings.Contains(w.text(), `"result"`) {
			t.Fatalf("end = %v", ev)
		}
	})
}

func TestListenEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, router := httpServer(t, map[string]any{"MCPBuffer": 1, "MCPListenAge": time.Hour})

		// A listen reaches its age.
		w := newSink()
		router.ServeHTTP(w, listenReq(`{"toolsListChanged":true}`))
		if ev := w.events(t); !strings.Contains(ev[len(ev)-1], `"reason":"listen reached its age limit"`) {
			t.Fatalf("age = %v", ev)
		}

		// A listen that falls Buffer notices behind ends.
		b := &blockingSink{sink: newSink()}
		done := make(chan struct{})
		go func() {
			defer close(done)
			router.ServeHTTP(b, listenReq(`{"toolsListChanged":true}`))
		}()
		synctest.Wait()
		b.block = make(chan struct{})
		for range 3 {
			s.deliver(Change{Kind: KindTool})
			synctest.Wait()
		}

		close(b.block)
		<-done
		if ev := b.events(t); !strings.Contains(ev[len(ev)-1], `"reason":"listen fell too far behind"`) {
			t.Fatalf("behind = %v", ev)
		}

		// A client that leaves ends it silently.
		ctx, cancel := context.WithCancel(t.Context())
		w = newSink()
		done = make(chan struct{})
		go func() {
			defer close(done)
			router.ServeHTTP(w, listenReq(`{}`).WithContext(ctx))
		}()
		synctest.Wait()
		cancel()
		<-done
		if len(w.events(t)) != 1 || strings.Contains(w.text(), "error") || strings.Contains(w.text(), "canceled") {
			t.Fatalf("client end = %s", w.text())
		}

		// An acknowledgement that cannot be written ends it.
		w = newSink()
		w.fail = io.ErrClosedPipe
		router.ServeHTTP(w, listenReq(`{}`))
		if w.text() != "" {
			t.Fatalf("failed ack = %s", w.text())
		}
	})
}

func TestListenRefused(t *testing.T) {
	_, router := httpServer(t, nil)
	many := `["` + strings.Repeat(`app://x","`, 256) + `app://x"]`
	for _, c := range []struct {
		name string
		r    *http.Request
		code int
		text string
	}{
		{"too many URIs", listenReq(`{"resourceSubscriptions":` + many + `}`), 400, "at most 256 URIs"},
		{"bad filter", listenReq(`1`), 400, "invalid params"},
	} {
		if w := do(router, c.r); w.code() != c.code || !strings.Contains(w.text(), c.text) {
			t.Errorf("%s = %d %s", c.name, w.code(), w.text())
		}
	}

	// A 2025 client has no listens.
	r, _ := http.NewRequest(http.MethodPost, "http://example.com/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{}}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "text/event-stream")
	r.Header.Set("Authorization", "Bearer tok-0123456789abcdef0123456789abcdef")
	r.Header.Set(headerVersion, "2025-11-25")
	if w := do(router, r); w.code() != 200 || !strings.Contains(w.text(), "-32601") {
		t.Fatalf("legacy listen = %d %s", w.code(), w.text())
	}
}

// whoami answers the user the call runs for.
var whoami = Tool{Name: "whoami", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
	u, _ := auth.UserOf(ctx)

	return "user " + u, nil
}}

// stdioLine is a modern request line of method with fields.
func stdioLine(id, method, fields string) string {
	p := "{" + modernMeta(`{}`)
	if fields != "" {
		p += "," + fields
	}

	return `{"jsonrpc":"2.0","id":` + id + `,"method":"` + method + `","params":` + p + "}}\n"
}

// runStdio serves in on s through mw and returns what it wrote.
func runStdio(t *testing.T, s *Server, in string, mw ...web.Middleware) string {
	t.Helper()
	var out lines
	if err := s.Stdio(t.Context(), strings.NewReader(in), &out, mw...); err != nil {
		t.Fatal(err)
	}

	return out.String()
}

func TestStdio(t *testing.T) {
	keyed := auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "u1"))
	s, logs := newServer(t, map[string]any{"MCPToken": config.NewSecret("tok-0123456789abcdef0123456789abcdef")})
	if err := s.Tools(whoami); err != nil {
		t.Fatal(err)
	}

	// Each message runs through the middleware with MCPToken.
	if out := runStdio(t, s, stdioLine("1", "tools/call", `"name":"whoami"`), keyed); !strings.Contains(out, "user u1") {
		t.Fatalf("with token = %s", out)
	}

	// Without the token the middleware's refusal is the reply.
	bare, _ := newServer(t, nil)
	if out := runStdio(t, bare, stdioLine("1", "tools/list", ""), keyed, auth.Required); !strings.Contains(out, `"code":-32603`) || !strings.Contains(out, "auth: no user") {
		t.Fatalf("without token = %s", out)
	}

	// A middleware that answers itself, or fails, refuses the request.
	teapot := func(web.Handler) web.Handler {
		return func(w http.ResponseWriter, _ *http.Request) error {
			w.Header().Set("X", "y")
			w.WriteHeader(http.StatusTeapot)
			_, err := w.Write([]byte("short and stout"))

			return err
		}
	}
	broken := func(web.Handler) web.Handler {
		return func(http.ResponseWriter, *http.Request) error { return io.ErrUnexpectedEOF }
	}
	forbidden := func(web.Handler) web.Handler {
		return func(http.ResponseWriter, *http.Request) error { return problem.New(problem.Forbidden, "not here") }
	}
	for _, c := range []struct {
		mw   web.Middleware
		want string
	}{
		{teapot, `"message":"I'm a teapot"`},
		{broken, `"message":"internal error"`},
		{forbidden, `"message":"not here"`},
	} {
		if out := runStdio(t, s, stdioLine("2", "tools/list", ""), c.mw); !strings.Contains(out, c.want) {
			t.Errorf("out = %s, want %s", out, c.want)
		}
	}

	if !strings.Contains(logs.String(), "unexpected EOF") {
		t.Fatalf("log = %s", logs)
	}
}

func TestStdioTrace(t *testing.T) {
	s, _ := newServer(t, nil)
	if err := s.Tools(Func("echo", "", echo)); err != nil {
		t.Fatal(err)
	}

	// The request's root is its MCP span: named, with its id and version,
	// the tool run inside it, no second MCP span.
	tr, spans := testkit.Tracer(t)
	s.src = probe.SourceOf(tr)
	runStdio(t, s, stdioLine(`"a"`, "tools/call", `"name":"echo","arguments":{"text":"x"}`)+stdioLine("2", "nope", ""))
	got := spans.Wait(t, tr)
	root := testkit.Find(t, got, "tools/call echo")
	if testkit.Attr(root, "jsonrpc.request.id").String() != "a" || testkit.Attr(root, "mcp.protocol.version").String() != Latest || testkit.Attr(root, "gen_ai.tool.name").String() != "echo" {
		t.Fatalf("root = %+v", root)
	}

	n := 0
	for _, sd := range got {
		if sd.Name == "tools/call echo" {
			n++
		}
	}

	if n != 1 {
		t.Fatalf("%d spans named tools/call echo", n)
	}

	testkit.Find(t, got, "execute_tool echo")
}

func TestStdioListen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newServer(t, nil)
		pr, pw := io.Pipe()
		var out lines
		done := make(chan error, 1)
		go func() { done <- s.Stdio(t.Context(), pr, &out) }()

		// A listen on stdio is acknowledged, then ended by shutdown with
		// notifications/cancelled and no reply.
		if _, err := io.WriteString(pw, stdioLine(`"l1"`, "subscriptions/listen", `"notifications":{"promptsListChanged":true}`)); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()
		s.Close()
		synctest.Wait()
		pw.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		got := out.list()
		if len(got) != 2 || !strings.Contains(got[0], `subscriptionId":"l1"`) || got[1] != `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"l1","reason":"server shutting down"}}` {
			t.Fatalf("stdio listen = %v", got)
		}
	})
}

func TestCommands(t *testing.T) {
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, io.Discard)
	run := func(fields map[string]any, args ...string) error {
		app := apptest.New(t, lg, fields)
		s, err := Open(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}

		app.Commands(s.Commands()...)
		old := os.Args
		defer func() { os.Args = old }()
		os.Args = append([]string{"shop"}, args...)

		return app.Run(t.Context())
	}

	quiet := map[string]any{"MCPRate": 0, "LogStack": []string{"stderr"}}

	// mcp table writes the files once.
	dir := t.TempDir()
	if err := run(quiet, "mcp", "table", "--dir", dir); err != nil {
		t.Fatal(err)
	}

	if err := run(quiet, "mcp", "table", "--dir", dir); err != nil {
		t.Fatal(err)
	}

	files, _ := filepath.Glob(filepath.Join(dir, "*_mcp_approvals_1.*.sql"))
	if len(files) != 2 {
		t.Fatalf("files = %v", files)
	}

	if err := run(quiet, "mcp", "table", "--dir", filepath.Join(dir, "none")); err == nil {
		t.Fatal("mcp table into no folder")
	}

	// mcp stdio refuses a log on stdout, the default; else it serves stdin.
	if err := run(map[string]any{"MCPRate": 0}, "mcp", "stdio"); err == nil || !strings.Contains(err.Error(), "LogStack lists stdout") {
		t.Fatalf("stdio with a stdout log = %v", err)
	}

	old := stdin
	defer func() { stdin = old }()
	stdin = bytes.NewReader([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
	if err := run(quiet, "mcp", "stdio"); err != nil {
		t.Fatal(err)
	}
}
