package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/web"
)

// testURL is the URL the client tests name their server by.
const testURL = "https://mcp.test/mcp"

// clientApp returns an app for clients with fields, its log, and Connect
// on it.
func clientApp(t *testing.T, fields map[string]any) (*velocity.App, *lines, func(url string, opts ...ConnectOption) (*Client, error)) {
	t.Helper()
	logs := &lines{}
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, logs)
	app := apptest.New(t, lg, fields)

	return app, logs, func(url string, opts ...ConnectOption) (*Client, error) {
		return Connect(t.Context(), app, url, opts...)
	}
}

// connectTo returns a client of h at testURL, closed at cleanup.
func connectTo(t *testing.T, h http.Handler, opts ...ConnectOption) *Client {
	t.Helper()
	_, _, open := clientApp(t, nil)
	c, err := open(testURL, append([]ConnectOption{Over(Handler(h))}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c
}

// remote returns a real server on a router at /mcp through mw, with echo,
// prog, ask, open, a resource, a template and a prompt.
func remote(t *testing.T, fields map[string]any, mw ...web.Middleware) (*Server, http.Handler) {
	t.Helper()
	s, _ := newServer(t, fields)
	if err := s.Tools(Func("echo", "Echo.", echo), progressTool, askTool, openTool); err != nil {
		t.Fatal(err)
	}

	if err := s.Resources(Resource{URI: "app://a", Name: "A", Read: readText("a")}); err != nil {
		t.Fatal(err)
	}

	if err := s.Templates(logsTemplate()); err != nil {
		t.Fatal(err)
	}

	if err := s.Prompts(review()); err != nil {
		t.Fatal(err)
	}

	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "error"}, io.Discard)
	r, _ := web.New(web.DefaultConfig(), lg)
	r.Handle("POST /mcp", s.Handler(), mw...)

	return s, r
}

func TestClientModern(t *testing.T) {
	_, h := remote(t, nil, auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "user-acme")), auth.Required)
	c := connectTo(t, h, Token(oauth.Static(testURL, config.NewSecret("tok-0123456789abcdef0123456789abcdef"))))
	ctx := t.Context()

	// Discover: the version, the server and its caps.
	info, err := c.Discover(ctx)
	if err != nil || info.Version != Latest || info.Server.Name != "mcp" || info.Caps.Tools == nil || !info.Caps.Resources.Subscribe || !info.Caps.Completions || info.Caps.Prompts == nil {
		t.Fatalf("discover = %+v %v", info, err)
	}

	// Lists.
	tools, err := c.Tools(ctx)
	if err != nil || len(tools) != 4 || tools[0].Name != "echo" || tools[0].Description != "Echo." || tools[0].Output == nil || string(tools[0].Hints["destructiveHint"]) != "true" {
		t.Fatalf("tools = %+v %v", tools, err)
	}

	if d := tools[0].Digest(); len(d) != 26 || d == tools[1].Digest() {
		t.Fatalf("digest = %s", d)
	}

	res, err := c.Resources(ctx)
	if err != nil || len(res) != 2 || res[0].URI != "app://a" || res[0].Name != "A" {
		t.Fatalf("resources = %+v %v", res, err)
	}

	tpls, err := c.Templates(ctx)
	if err != nil || len(tpls) != 1 || tpls[0].URI != "app://orgs/{org}/logs/{+path}" || tpls[0].MIME != "text/plain" {
		t.Fatalf("templates = %+v %v", tpls, err)
	}

	prompts, err := c.Prompts(ctx)
	if err != nil || len(prompts) != 1 || len(prompts[0].Args) != 2 || prompts[0].Args[0].Optional || !prompts[0].Args[1].Optional {
		t.Fatalf("prompts = %+v %v", prompts, err)
	}

	// Calls: structured content, no arguments, a tool error, arguments
	// that do not encode, and the server's own protocol error.
	r, err := c.Call(ctx, "echo", map[string]string{"text": "hi"})
	if err != nil || r.IsError || !strings.Contains(string(r.Structured), `"text":"hi"`) || r.Content[0].Type != "text" {
		t.Fatalf("call = %+v %v", r, err)
	}

	if r, err := c.Call(ctx, "echo", nil); err != nil || !r.IsError || !strings.Contains(r.Content[0].Text, "text") {
		t.Fatalf("call without args = %+v %v", r, err)
	}

	if r, err := c.Call(ctx, "echo", map[string]any{"text": strings.Repeat("x", 40)}); err != nil || !r.IsError {
		t.Fatalf("bad args = %+v %v", r, err)
	}

	if _, err := c.Call(ctx, "echo", make(chan int)); err == nil {
		t.Fatal("args that do not encode")
	}

	if _, err := c.Call(ctx, "nope", nil); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("unknown tool = %v", err)
	}

	// Read, prompt, complete.
	if cs, err := c.Read(ctx, "app://orgs/acme/logs/x"); err != nil || len(cs) != 2 || cs[0].Text != "acme:x" {
		t.Fatalf("read = %+v %v", cs, err)
	}

	if _, err := c.Read(ctx, "app://nope"); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("missing resource = %v", err)
	}

	msgs, err := c.Prompt(ctx, "review", map[string]string{"file": "a.go"})
	if err != nil || len(msgs) != 4 || msgs[0].Text != "Review a.go for " || msgs[1].Files[0].Type != "image/png" || msgs[2].Files[0].Type != "application/pdf" || msgs[3].Role != ai.RoleAssistant {
		t.Fatalf("prompt = %+v %v", msgs, err)
	}

	if _, err := c.Prompt(ctx, "review", nil); err == nil {
		t.Fatal("a prompt missing its argument")
	}

	if vs, err := c.Complete(ctx, Ref{Prompt: "review"}, "file", "a"); err != nil || len(vs) != 100 {
		t.Fatalf("complete = %d %v", len(vs), err)
	}

	if vs, err := c.Complete(ctx, Ref{Template: "app://orgs/{org}/logs/{+path}"}, "org", "a"); err != nil || len(vs) != 100 {
		t.Fatalf("complete template = %d %v", len(vs), err)
	}

	for _, ref := range []Ref{{}, {Prompt: "a", Template: "b"}} {
		if _, err := c.Complete(ctx, ref, "a", ""); err == nil {
			t.Fatalf("Complete with %+v", ref)
		}
	}

	if _, err := c.Complete(ctx, Ref{Prompt: "nope"}, "a", ""); err == nil {
		t.Fatal("Complete of an unknown prompt")
	}
}

func TestClientProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, h := remote(t, nil)
		c := connectTo(t, h)

		// Progress comes through OnProgress.
		var got []ProgressNote
		r, err := c.Call(t.Context(), "prog", nil, OnProgress(func(n ProgressNote) { got = append(got, n) }), nil)
		if err != nil || r.IsError || len(got) != 2 || got[0].Message != "half" || got[1].Message != "all" {
			t.Fatalf("progress = %+v %+v %v", got, r, err)
		}

		// The throttle drops one within 100ms, but never the final one, and
		// bad params; its text is cleaned.
		var th throttle
		n := 0
		f := func(ProgressNote) { n++ }
		th.pass(jsontext.Value(`{"progress":1,"total":3}`), f)
		th.pass(jsontext.Value(`{"progress":2,"total":3}`), f)
		th.pass(jsontext.Value(`x`), f)
		time.Sleep(progressGap)
		th.pass(jsontext.Value(`{"progress":3,"total":3,"message":"done\u202e"}`), func(p ProgressNote) {
			if p.Message != "done" {
				t.Errorf("message = %q", p.Message)
			}

			n++
		})
		if n != 2 {
			t.Fatalf("passed %d", n)
		}
	})
}

func TestClientInput(t *testing.T) {
	_, h := remote(t, nil)
	var asked []Input
	region := jsontext.Value(`{"region":"eu"}`)
	answer := func(_ context.Context, in Input) (Reply, error) {
		asked = append(asked, in)
		switch {
		case in.URL != nil:
			return Reply{Action: Accept}, nil
		case strings.Contains(in.Message, "big"):
			return Reply{Action: Accept, Content: jsontext.Value(`{"n":2,"fast":false,"rate":1}`)}, nil
		}

		return Reply{Action: Accept, Content: region}, nil
	}

	c := connectTo(t, h, Answer(answer))
	ctx := t.Context()

	// Two form rounds answer the asking tool.
	r, err := c.Call(ctx, "ask", nil)
	if err != nil || !strings.Contains(r.Content[0].Text, "eu/2/false") || len(asked) != 2 || asked[0].Server != "mcp.test" || asked[0].Form.Err() != nil {
		t.Fatalf("ask = %+v %v %+v", r, err, asked)
	}

	// A URL round.
	if r, err := c.Call(ctx, "open", nil); err != nil || !strings.Contains(r.Content[0].Text, "opened") || asked[2].URL.String() != "https://app.example.com/x" {
		t.Fatalf("open = %+v %v", r, err)
	}

	// An answer that does not fit the form is refused before it goes.
	region = jsontext.Value(`{"region":"mars"}`)
	if _, err := c.Call(ctx, "ask", nil); err == nil {
		t.Fatal("a bad answer went")
	}

	// Without Answer the client declares nothing: the server cannot ask.
	if _, err := connectTo(t, h).Call(ctx, "ask", nil); !errors.Is(err, ErrNeedsCapability) {
		t.Fatalf("without Answer = %v", err)
	}
}

// fakeReq is one request a fake server got.
type fakeReq struct {
	ID     jsontext.Value
	Method string
	Params map[string]jsontext.Value
	H      http.Header
}

// fake is a JSON-RPC server whose answers a test writes.
type fake struct {
	mu     sync.Mutex
	counts map[string]int
	serve  func(w http.ResponseWriter, r fakeReq)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var m struct {
		ID     jsontext.Value            `json:"id"`
		Method string                    `json:"method"`
		Params map[string]jsontext.Value `json:"params"`
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &m)
	if r.Method == http.MethodDelete {
		m.Method = "DELETE"
	}

	f.mu.Lock()
	if f.counts == nil {
		f.counts = map[string]int{}
	}
	f.counts[m.Method]++
	f.mu.Unlock()
	f.serve(w, fakeReq{ID: m.ID, Method: m.Method, Params: m.Params, H: r.Header})
}

// count returns how many times method came.
func (f *fake) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.counts[method]
}

// replyJSON answers id with result.
func replyJSON(w http.ResponseWriter, id jsontext.Value, result any) {
	b, _ := json.Marshal(result)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, id, b)
}

// replyErr answers id with code and status.
func replyErr(w http.ResponseWriter, status int, id jsontext.Value, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":%q}}`, id, code, msg)
}

// discovered answers server/discover as a modern server.
func discovered(w http.ResponseWriter, r fakeReq) bool {
	if r.Method != "server/discover" {
		return false
	}

	replyJSON(w, r.ID, map[string]any{"supportedVersions": []string{Latest}, "capabilities": map[string]any{"tools": map[string]any{}}, "instructions": "Be kind.\u200b", "_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]string{"name": "fake\u202e", "version": "1"}}})

	return true
}

func TestClientLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A paged, public list kept 1 minute; items that do not read are
		// left out.
		f := &fake{}
		f.serve = func(w http.ResponseWriter, r fakeReq) {
			if discovered(w, r) {
				return
			}

			if r.Params["cursor"] == nil {
				replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "a"}, map[string]any{"name": ""}, 7}, "nextCursor": "c1", "ttlMs": 60000, "cacheScope": "public"})

				return
			}

			replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "b"}}})
		}

		c := connectTo(t, f, SharePublic(), Token(oauth.Static(testURL, config.NewSecret("t1"))))
		info, _ := c.Discover(t.Context())
		if info.Instructions != "Be kind." || info.Server.Name != "fake" {
			t.Fatalf("cleaned = %+v", info)
		}

		tools, err := c.Tools(t.Context())
		if err != nil || len(tools) != 2 || tools[1].Name != "b" {
			t.Fatalf("tools = %+v %v", tools, err)
		}

		// Ten callers at once of one credential make one fetch.
		c2 := connectTo(t, f)
		before := f.count("tools/list")
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() { _, _ = c2.Tools(t.Context()) })
		}

		wg.Wait()
		if n := f.count("tools/list") - before; n != 2 {
			t.Fatalf("10 callers sent %d page requests", n)
		}

		// Another token of the client shares the public list; within the
		// minute nothing is sent; after it, the list is fetched again.
		other, err := c.WithToken(oauth.Static(testURL, config.NewSecret("t2")))
		if err != nil {
			t.Fatal(err)
		}

		before = f.count("tools/list")
		if _, err := other.Tools(t.Context()); err != nil || f.count("tools/list") != before {
			t.Fatalf("shared public list fetched again: %v", err)
		}

		time.Sleep(61 * time.Second)
		if _, err := c.Tools(t.Context()); err != nil || f.count("tools/list") != before+2 {
			t.Fatalf("stale list: %d", f.count("tools/list")-before)
		}
	})
}

func TestClientListLimits(t *testing.T) {
	// A repeating cursor, a list over MaxItems, a result that does not
	// read, and a private list not shared across tokens.
	var mode atomic.Int32
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		switch mode.Load() {
		case 0:
			replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "a"}}, "nextCursor": "same"})
		case 1:
			replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "a"}, map[string]any{"name": "b"}, map[string]any{"name": "c"}}})
		case 2:
			replyJSON(w, r.ID, 5)
		default:
			replyJSON(w, r.ID, map[string]any{"resources": []any{map[string]any{"uri": "app://x"}}, "ttlMs": 60000, "cacheScope": "private"})
		}
	}

	c := connectTo(t, f, Configure(func(cfg *ClientConfig) { cfg.MaxItems = 2 }), Token(oauth.Static(testURL, config.NewSecret("t1"))))
	if _, err := c.Tools(t.Context()); !errors.Is(err, ErrList) {
		t.Fatalf("repeated cursor = %v", err)
	}

	mode.Store(1)
	if _, err := c.Tools(t.Context()); !errors.Is(err, ErrList) {
		t.Fatalf("over MaxItems = %v", err)
	}

	mode.Store(2)
	for name, f := range map[string]func() error{
		"tools":     func() error { _, err := c.Tools(t.Context()); return err },
		"resources": func() error { _, err := c.Resources(t.Context()); return err },
		"templates": func() error { _, err := c.Templates(t.Context()); return err },
		"prompts":   func() error { _, err := c.Prompts(t.Context()); return err },
		"call":      func() error { _, err := c.Call(t.Context(), "x", nil); return err },
		"read":      func() error { _, err := c.Read(t.Context(), "x"); return err },
		"prompt":    func() error { _, err := c.Prompt(t.Context(), "x", nil); return err },
		"complete":  func() error { _, err := c.Complete(t.Context(), Ref{Prompt: "x"}, "a", ""); return err },
	} {
		if f() == nil {
			t.Errorf("%s: a result that does not read passed", name)
		}
	}

	mode.Store(3)
	if _, err := c.Resources(t.Context()); err != nil {
		t.Fatal(err)
	}

	other, _ := c.WithToken(oauth.Static(testURL, config.NewSecret("t2")))
	before := f.count("resources/list")
	if _, err := other.Resources(t.Context()); err != nil || f.count("resources/list") != before+1 {
		t.Fatal("a private list was shared")
	}

	// A list bigger than the cache is not kept; the cache evicts the
	// least recently used.
	lc := newListCache(100)
	lc.put("big", []jsontext.Value{jsontext.Value(strings.Repeat("x", 200))}, time.Now().Add(time.Hour))
	lc.put("a", []jsontext.Value{jsontext.Value(strings.Repeat("x", 60))}, time.Now().Add(time.Hour))
	lc.put("b", []jsontext.Value{jsontext.Value(strings.Repeat("x", 60))}, time.Now().Add(time.Hour))
	if _, ok := lc.get("big"); ok {
		t.Fatal("kept a list over the budget")
	}

	if _, ok := lc.get("a"); ok {
		t.Fatal("did not evict the oldest")
	}

	if _, ok := lc.get("b"); !ok {
		t.Fatal("evicted the newest")
	}

	lc.drop("b")
	if _, ok := lc.get("b"); ok || lc.size != 0 {
		t.Fatalf("drop left %d bytes", lc.size)
	}
}

func TestSharedFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lc := newListCache(1 << 20)

		// A waiter that gives up gets its own ctx's error; one that waits
		// sees a fetch that panicked as failed.
		release := make(chan struct{})
		go func() {
			defer func() { _ = recover() }()
			_, _ = lc.shared(t.Context(), "k", func(context.Context) ([]jsontext.Value, error) {
				<-release
				panic("fetch fell over")
			})
		}()
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := lc.shared(ctx, "k", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("gave up = %v", err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := lc.shared(t.Context(), "k", nil)
			done <- err
		}()
		synctest.Wait()
		close(release)
		if err := <-done; !errors.Is(err, errFetch) {
			t.Fatalf("waited = %v", err)
		}
	})
}

func TestConnect(t *testing.T) {
	_, _, open := clientApp(t, map[string]any{"MCPClientPrivate": []string{"127.0.0.1:8080"}})
	f := &fake{serve: func(http.ResponseWriter, fakeReq) {}}

	for _, c := range []struct {
		url  string
		opts []ConnectOption
		want string
	}{
		{"", nil, "no server"},
		{"http://public.example.com/mcp", nil, "must be https"},
		{"https://u@x/mcp", nil, "no user"},
		{"https://x/mcp?a=1", nil, "no user"},
		{"https://x/%zz", nil, "no user"},
		{testURL, []ConnectOption{Over(Handler(f)), Token(oauth.Static("https://other.test/mcp", config.NewSecret("t")))}, "audience"},
		{"", []ConnectOption{Over(Handler(f)), Token(oauth.Static(testURL, config.NewSecret("t")))}, "audience"},
		{testURL, []ConnectOption{Configure(func(c *ClientConfig) {
			c.MaxRounds, c.Timeout, c.MaxTTL, c.MaxCache = 0, 0, -1, -1
			c.Private = []string{"a/b"}
		})}, "MCPClientMaxRounds"},
	} {
		if _, err := open(c.url, c.opts...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Connect(%q) = %v, want %q", c.url, err, c.want)
		}
	}

	// A canonical URL, a nil option, a private host over http.
	c, err := open("HTTPS://MCP.TEST:443/mcp/", nil, Token(oauth.Static(testURL, config.NewSecret("t"))))
	if err != nil || c.sh.url != testURL {
		t.Fatalf("canonical = %v %v", c, err)
	}

	if _, err := c.WithToken(oauth.Static("https://x.test/mcp", config.NewSecret("t"))); !errors.Is(err, oauth.ErrAudience) {
		t.Fatalf("WithToken = %v", err)
	}

	if c, err := open("http://127.0.0.1:8080/mcp"); err != nil || !c.sh.local || c.Close() != nil {
		t.Fatalf("private = %v %v", c, err)
	}

	if _, err := Connect(t.Context(), nil, testURL); err == nil {
		t.Fatal("Connect with a nil app")
	}

	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})
	if _, err := Connect(t.Context(), apptest.New(t, lg, map[string]any{"MCPClientMaxRounds": "x"}), testURL); err == nil {
		t.Fatal("Connect with a bad field")
	}

	// A copy closes nothing.
	cp, _ := c.WithToken(oauth.Static(testURL, config.NewSecret("t2")))
	if err := cp.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestConnectExactURL(t *testing.T) {
	// A client over HTTP sends to the exact URL it was given, through the
	// app's client.
	app, _, open := clientApp(t, nil)
	var host, path string
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "error"}, io.Discard)
	hc, err := httpclient.NewTest(httpclient.DefaultConfig(), lg, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, path = r.Host, r.URL.Path
		replyErr(w, 200, jsontext.Value("1"), -32601, "no")
	}))
	if err != nil {
		t.Fatal(err)
	}

	app.HTTPClient = hc
	c, err := open("https://real.example.com/api/mcp")
	if err != nil {
		t.Fatal(err)
	}

	if tr := c.sh.t.(*httpTransport); tr.url != "https://real.example.com/api/mcp" || tr.memory {
		t.Fatalf("transport url = %s", tr.url)
	}

	_, _ = c.Discover(t.Context())
	if host != "real.example.com" || path != "/api/mcp" {
		t.Fatalf("sent to %s%s", host, path)
	}
}

// countingSource is an oauth.Source whose refusal may pass.
type countingSource struct {
	tokens, refused atomic.Int32
	allow           bool
	err             error
}

func (s *countingSource) Resource() string { return testURL }

func (s *countingSource) Token(context.Context) (config.Secret, error) {
	if s.err != nil {
		return config.Secret{}, s.err
	}

	return config.NewSecret(fmt.Sprintf("t%d", s.tokens.Add(1))), nil
}

func (s *countingSource) Refused(context.Context, config.Secret, *http.Response) error {
	s.refused.Add(1)
	if s.allow {
		return nil
	}

	return &oauth.ConsentNeeded{Resource: testURL}
}

func TestClientTokens(t *testing.T) {
	// The server takes only t2: the first try's 401 is told to the source,
	// which lets the client send again with a fresh token.
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.H.Get("Authorization") != "Bearer t2" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		discovered(w, r)
	}

	src := &countingSource{allow: true}
	if _, err := connectTo(t, f, Token(src)).Discover(t.Context()); err != nil || src.refused.Load() != 1 {
		t.Fatalf("resend = %v, refused %d", err, src.refused.Load())
	}

	// A source that refuses gives its *ConsentNeeded.
	if _, err := connectTo(t, f, Token(&countingSource{})).Discover(t.Context()); err == nil || !strings.Contains(err.Error(), "consent needed") {
		t.Fatalf("consent = %v", err)
	}

	// A source that fails, and no source: the 401 as an *HTTPError.
	if _, err := connectTo(t, f, Token(&countingSource{err: errors.New("no token")})).Discover(t.Context()); err == nil || !strings.Contains(err.Error(), "no token") {
		t.Fatalf("token error = %v", err)
	}

	_, err := connectTo(t, f).Discover(t.Context())
	if he, ok := errors.AsType[*HTTPError](err); !ok || he.Error() != "mcp: HTTP 401 Unauthorized" {
		t.Fatalf("no source = %v", err)
	}
}

// sentSpans runs f in a trace and returns the Client spans it left, by
// name.
func sentSpans(t *testing.T, f func(ctx context.Context)) map[string]trace.SpanData {
	t.Helper()
	tr, spans := testkit.Tracer(t)
	ctx, root := probe.Begin(t.Context(), probe.SourceOf(tr), probe.Run, "", "")
	root.Run("calls")
	f(ctx)
	root.End("", 0, 0)

	got := map[string]trace.SpanData{}
	for _, sd := range spans.Wait(t, tr) {
		if sd.Kind == trace.Client && strings.Contains(sd.Name, "/") {
			got[sd.Name] = sd
		}
	}

	return got
}

// attrsOf returns the attributes of sd as text.
func attrsOf(sd trace.SpanData) map[string]string {
	m := map[string]string{}
	for _, a := range sd.Attrs {
		m[a.Key] = a.Value.String()
	}

	return m
}

func TestClientSpans(t *testing.T) {
	// Each request sent is a Client span named by its method and target,
	// with its id and version, never its arguments or token.
	_, h := remote(t, nil, auth.Middleware(token.New(config.NewSecret("tok-secret-0123456789abcdef0123456789abcdef"), "user-acme")), auth.Required)
	c := connectTo(t, h, Token(oauth.Static(testURL, config.NewSecret("tok-secret-0123456789abcdef0123456789abcdef"))))
	got := sentSpans(t, func(ctx context.Context) {
		if _, err := c.Call(ctx, "echo", map[string]string{"text": "arg-secret"}); err != nil {
			t.Fatal(err)
		}

		if _, err := c.Read(ctx, "app://nope"); err == nil {
			t.Fatal("read of nothing passed")
		}
	})

	call, ok := got["tools/call echo"]
	a := attrsOf(call)
	if !ok || a["mcp.method.name"] != "tools/call" || a["gen_ai.tool.name"] != "echo" || a["mcp.protocol.version"] != Latest || a["jsonrpc.request.id"] == "" || call.Failed {
		t.Fatalf("call span = %+v in %v", call, got)
	}

	for _, sd := range got {
		for k, v := range attrsOf(sd) {
			if strings.Contains(v, "secret") {
				t.Errorf("%s holds %s=%s", sd.Name, k, v)
			}
		}
	}

	if read := got["resources/read app://nope"]; !read.Failed {
		t.Errorf("read span = %+v", read)
	}

	if _, ok := got["server/discover"]; !ok {
		t.Errorf("no discover span in %v", got)
	}
}

func TestStdioClientSpans(t *testing.T) {
	// A request over stdio is a span too, with the id it went with.
	c, _ := spawn(t, "server")
	got := sentSpans(t, func(ctx context.Context) {
		if _, err := c.Call(ctx, "echo", map[string]string{"text": "hi"}); err != nil {
			t.Fatal(err)
		}
	})

	if a := attrsOf(got["tools/call echo"]); a["jsonrpc.request.id"] == "" || a["gen_ai.tool.name"] != "echo" {
		t.Fatalf("stdio call span = %v in %v", a, got)
	}
}

func TestSpanTargetURI(t *testing.T) {
	// A URI target loses its userinfo, query and fragment; other targets
	// stay; a URI that does not parse is left out.
	for _, c := range []struct{ method, target, want string }{
		{"resources/read", "app://u:pw@host/a/b?token=x#frag", "app://host/a/b"},
		{"resources/read", "app://a?", "app://a"},
		{"resources/read", "urn:x:y?q=1", "urn:x:y"},
		{"resources/read", "app://a b\x7f", ""},
		{"resources/read", "", ""},
		{"tools/call", "deploy?x", "deploy?x"},
	} {
		if got := spanTarget(c.method, c.target); got != c.want {
			t.Errorf("spanTarget(%s, %q) = %q, want %q", c.method, c.target, got, c.want)
		}
	}

	// Both the client's span and the server's name the read without them.
	_, h := remote(t, nil, auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "user-acme")), auth.Required)
	c := connectTo(t, h, Token(oauth.Static(testURL, config.NewSecret("tok-0123456789abcdef0123456789abcdef"))))
	tr, spans := testkit.Tracer(t)
	ctx, root := probe.Begin(t.Context(), probe.SourceOf(tr), probe.Run, "", "")
	root.Run("calls")
	_, _ = c.Read(ctx, "app://a?token=secret#secret")
	root.End("", 0, 0)
	kinds := map[trace.Kind]bool{}
	for _, sd := range spans.Wait(t, tr) {
		if strings.Contains(sd.Name, "secret") {
			t.Errorf("span %q", sd.Name)
		}

		if sd.Name == "resources/read app://a" {
			kinds[sd.Kind] = true
		}
	}

	if !kinds[trace.Client] {
		t.Errorf("no client read span: %v", kinds)
	}
}

func TestServedSpanTargetURI(t *testing.T) {
	// A served read, over HTTP and on stdio, names its URI without its
	// query and fragment.
	const uri = "app://a?token=secret#secret"
	s, router := httpServer(t, nil)
	if err := s.Resources(Resource{URI: "app://a", Read: readText("a")}); err != nil {
		t.Fatal(err)
	}

	tr, spans := testkit.Tracer(t)
	router.Trace(tr)
	do(router, mcpReq("resources/read", `"uri":"`+uri+`"`, uri))
	got := spans.Wait(t, tr)

	tr2, spans2 := testkit.Tracer(t)
	s.src = probe.SourceOf(tr2)
	runStdio(t, s, stdioLine("1", "resources/read", `"uri":"`+uri+`"`))
	got = append(got, spans2.Wait(t, tr2)...)

	n := 0
	for _, sd := range got {
		if strings.Contains(sd.Name, "secret") {
			t.Errorf("span %q", sd.Name)
		}

		if sd.Name == "resources/read app://a" {
			n++
		}
	}

	if n != 2 {
		t.Errorf("read spans named without the query: %d of 2", n)
	}
}

func TestSpanTargetAnyURI(t *testing.T) {
	// A target taken from params.uri loses its secrets whatever the
	// method; a name stays as it is.
	for _, c := range []struct {
		method string
		m      meta
		want   string
	}{
		{"resources/subscribe", meta{uri: "app://h/x?token=s#f"}, "app://h/x"},
		{"resources/read", meta{uri: "app://u:p@h/x?q", name: "n"}, "app://h/x"},
		{"tools/call", meta{name: "deploy", uri: "app://h?s"}, "deploy"},
		{"custom/method", meta{name: "n?x", uri: "app://h?s"}, "n?x"},
		{"custom/method", meta{}, ""},
	} {
		if got := c.m.spanTarget(c.method); got != c.want {
			t.Errorf("%s %+v = %q, want %q", c.method, c.m, got, c.want)
		}
	}

	// On stdio, the root of a method no route serves is named before
	// routing, without the query.
	s, _ := newServer(t, nil)
	tr, spans := testkit.Tracer(t)
	s.src = probe.SourceOf(tr)
	runStdio(t, s, stdioLine("1", "resources/subscribe", `"uri":"app://h/x?token=SECRET"`))
	found := false
	for _, sd := range spans.Wait(t, tr) {
		if strings.Contains(sd.Name, "SECRET") {
			t.Errorf("span %q", sd.Name)
		}

		found = found || sd.Name == "resources/subscribe app://h/x"
	}

	if !found {
		t.Error("no subscribe span named by its bare URI")
	}
}
