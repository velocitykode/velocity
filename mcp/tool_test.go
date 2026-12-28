package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/ratelimit"
)

// echoIn is the input of the test tools.
type echoIn struct {
	Text string `json:"text" schema:"maxlen=20"`
}

// echoOut is the output of the echo tool.
type echoOut struct {
	Text string `json:"text"`
	Call string `json:"call"`
}

// echo returns its input and the call ID it ran with.
func echo(ctx context.Context, in echoIn) (echoOut, error) {
	c, _ := ai.CallOf(ctx)

	return echoOut{Text: in.Text, Call: c.ID}, nil
}

// readText returns a Read that answers text.
func readText(text string) func(context.Context, string) ([]Contents, error) {
	return func(_ context.Context, uri string) ([]Contents, error) { return []Contents{{Text: text}}, nil }
}

// noMessages is a prompt's Get that answers none.
func noMessages(context.Context, map[string]string) ([]ai.Message, error) { return nil, nil }

// noValues is a Complete that answers none.
func noValues(context.Context, string, string, map[string]string) ([]string, error) { return nil, nil }

// callResult is a tools/call result as the tests read it.
type callResult struct {
	Content    []Content      `json:"content"`
	Structured jsontext.Value `json:"structuredContent"`
	IsError    bool           `json:"isError"`
}

// callTool calls tool name with args and returns its result.
func callTool(t *testing.T, ctx context.Context, s *Server, name, args string) callResult {
	t.Helper()
	r := ok(t, ctx, s, "tools/call", fmt.Sprintf(`"name":%q,"arguments":%s`, name, args))
	var cr callResult
	decodeTo(t, mustJSON(t, r), &cr)

	return cr
}

// mustJSON returns r as one JSON object.
func mustJSON(t *testing.T, r map[string]jsontext.Value) jsontext.Value {
	t.Helper()
	var b strings.Builder
	b.WriteString("{")
	first := true
	for k, v := range r {
		if !first {
			b.WriteString(",")
		}

		first = false
		fmt.Fprintf(&b, "%q:%s", k, v)
	}

	return jsontext.Value(b.String() + "}")
}

// text returns the first block's text.
func (c callResult) text() string {
	if len(c.Content) == 0 {
		return ""
	}

	return c.Content[0].Text
}

func TestFunc(t *testing.T) {
	if f := Func("e", "d", echo); !f.structuredSet() {
		t.Fatal("Func of a struct Out has no Output")
	}

	if f := Func("n", "d", func(context.Context, echoIn) (int, error) { return 1, nil }); f.structuredSet() {
		t.Fatal("Func of an int Out has Output")
	}

	if f := Func("r", "d", func(context.Context, echoIn) (Result, error) { return Result{}, nil }); f.structuredSet() {
		t.Fatal("Func of a Result has Output")
	}

	if c := Link("app://a", "a"); c.Type != "resource_link" || c.URI != "app://a" {
		t.Fatalf("Link = %+v", c)
	}
}

// structuredSet reports whether t has an Output schema.
func (t Tool) structuredSet() bool { b, _ := t.Output.MarshalJSON(); return string(b) != empty() }

// empty is the zero schema's JSON.
func empty() string { b, _ := ai.Schema{}.MarshalJSON(); return string(b) }

func TestToolsRefused(t *testing.T) {
	s, _ := newServer(t, nil)
	good := Func("echo", "Echo.", echo)
	if err := s.Tools(good); err != nil {
		t.Fatal(err)
	}

	gated := Func("gated", "", echo)
	gated.Approval = ai.Always
	noRun := Func("norun", "", echo)
	noRun.Run = nil
	badIn := Func("badin", "", echo)
	badIn.Input = ai.RawSchema([]byte(`{`))
	badOut := Func("badout", "", echo)
	badOut.Output = ai.RawSchema([]byte(`{`))
	badScope := Func("badscope", "", echo)
	badScope.Scopes = []string{"a b"}
	for _, c := range []struct {
		t    Tool
		want string
	}{
		{Func("bad name", "", echo), "bad tool name"},
		{good, "added twice"},
		{noRun, "no Run"},
		{badIn, "input"},
		{badOut, "output"},
		{gated, "needs the app's database"},
		{badScope, "not a scope token"},
	} {
		if err := s.Tools(c.t); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Tools(%s) = %v, want %q", c.t.Name, err, c.want)
		}
	}

	// A database but no Live check.
	s.db = &db.DB{}
	if err := s.Tools(gated); err == nil || !strings.Contains(err.Error(), "needs a Live check") {
		t.Fatalf("Tools without Live = %v", err)
	}

	// A batch that fails adds none of it.
	if err := s.Tools(Func("one", "", echo), Func("bad name", "", echo)); err == nil || s.cat.Load().tools["one"] != nil {
		t.Fatalf("a failed batch added a tool: %v", err)
	}
}

func TestToolsList(t *testing.T) {
	s, _ := newServer(t, map[string]any{"MCPPageSize": 10})

	// Sixteen tools, one per combination of the four hints.
	var ts []Tool
	for i := range 16 {
		tl := Func(fmt.Sprintf("t%02d", i), "", echo)
		tl.ReadOnly, tl.Additive, tl.Idempotent, tl.Closed = i&1 != 0, i&2 != 0, i&4 != 0, i&8 != 0
		ts = append(ts, tl)
	}

	ts[0].Title = "First"
	if err := s.Tools(ts...); err != nil {
		t.Fatal(err)
	}

	// Two pages, in the order added, each with its hints.
	r := ok(t, t.Context(), s, "tools/list", "")
	var page struct {
		Tools []struct {
			Name        string          `json:"name"`
			Title       string          `json:"title"`
			Output      jsontext.Value  `json:"outputSchema"`
			Annotations annotationsWire `json:"annotations"`
		} `json:"tools"`
		NextCursor string `json:"nextCursor"`
		TTL        int64  `json:"ttlMs"`
		Scope      string `json:"cacheScope"`
	}
	decodeTo(t, mustJSON(t, r), &page)
	if len(page.Tools) != 10 || page.NextCursor == "" || page.TTL != 300000 || page.Scope != "public" || page.Tools[0].Title != "First" || page.Tools[0].Output == nil {
		t.Fatalf("first page = %+v", page)
	}

	all := page.Tools
	r = ok(t, t.Context(), s, "tools/list", `"cursor":"`+page.NextCursor+`"`)
	page.NextCursor, page.Tools = "", nil
	decodeTo(t, mustJSON(t, r), &page)
	if all = append(all, page.Tools...); len(all) != 16 || page.NextCursor != "" {
		t.Fatalf("second page = %+v", page)
	}

	for i, tl := range all {
		a := tl.Annotations
		want := annotationsWire{ReadOnly: i&1 != 0, Destructive: i&1 == 0 && i&2 == 0, Idempotent: i&4 != 0, OpenWorld: i&8 == 0}
		if tl.Name != fmt.Sprintf("t%02d", i) || a != want {
			t.Errorf("tool %d = %s %+v, want %+v", i, tl.Name, a, want)
		}
	}

	// Bad cursors and params.
	fails(t, t.Context(), s, "tools/list", `"cursor":"zz"`, -32602, "invalid cursor")
	fails(t, t.Context(), s, "tools/list", `"cursor":1`, -32602, "invalid params")
}

// hideTools is an Allow that hides tools named hidden, and fails for user
// "broken".
func hideTools(ctx context.Context) (func(Feature) bool, error) {
	if r, _ := RequestOf(ctx); r.Method == "" {
		return nil, errors.New("outside a request")
	}

	if u := userOf(ctx); u == "broken" {
		return nil, errors.New("allow failed")
	}

	return func(f Feature) bool {
		return !strings.HasPrefix(f.Name, "hidden") && !strings.Contains(f.Name, "hidden")
	}, nil
}

func TestToolsAllow(t *testing.T) {
	s, logs := newServer(t, nil, Allow(hideTools))
	if err := s.Tools(Func("shown", "", echo), Func("hidden", "", echo)); err != nil {
		t.Fatal(err)
	}

	// The hidden tool is not listed, the list is private, and a call to it
	// reads as unknown.
	ctx := as(t.Context(), "u1")
	r := ok(t, ctx, s, "tools/list", "")
	if !strings.Contains(string(r["tools"]), "shown") || strings.Contains(string(r["tools"]), `"hidden"`) || string(r["cacheScope"]) != `"private"` {
		t.Fatalf("list = %s %s", r["tools"], r["cacheScope"])
	}

	fails(t, ctx, s, "tools/call", `"name":"hidden"`, -32602, "unknown tool: hidden")
	fails(t, ctx, s, "tools/call", `"name":"nope\n"`, -32602, "unknown tool: nope?")
	fails(t, ctx, s, "tools/call", `"name":1`, -32602, "invalid params")

	// An Allow that fails is a logged server error.
	broken := as(t.Context(), "broken")
	fails(t, broken, s, "tools/list", "", -32603, "internal error")
	fails(t, broken, s, "tools/call", `"name":"shown"`, -32603, "internal error")
	fails(t, broken, s, "tools/call", `"name":"nope"`, -32603, "internal error")
	if !strings.Contains(logs.String(), "allow failed") {
		t.Fatalf("log = %s", logs)
	}
}

func TestToolScopes(t *testing.T) {
	s, _ := newServer(t, nil)
	tl := Func("deploy", "", echo)
	tl.Scopes = []string{"apps:read", "apps:write"}
	open := Func("open", "", echo)
	if err := s.Tools(tl, open); err != nil {
		t.Fatal(err)
	}

	// All scopes are needed; nil Scopes needs none, not even a user.
	if r := callTool(t, as(t.Context(), "u1", "apps:read", "apps:write"), s, "deploy", `{"text":"a"}`); r.IsError {
		t.Fatalf("deploy = %+v", r)
	}

	fails(t, as(t.Context(), "u1", "apps:read"), s, "tools/call", `"name":"deploy"`, -32603, "insufficient scope")
	fails(t, t.Context(), s, "tools/call", `"name":"deploy"`, -32603, "")
	if r := callTool(t, t.Context(), s, "open", `{"text":"a"}`); r.IsError {
		t.Fatalf("open = %+v", r)
	}
}

func TestToolRate(t *testing.T) {
	s, logs := newServer(t, map[string]any{"MCPRate": 1, "RateLimitDriver": "memory"})
	if err := s.Tools(Func("echo", "", echo)); err != nil {
		t.Fatal(err)
	}

	// The first call goes; the next is rate limited, the limiter's text
	// only in the log. Another caller has a bucket of its own.
	callTool(t, as(t.Context(), "u1"), s, "echo", `{}`)
	_, e := rpc(t, as(t.Context(), "u1"), s, `{}`, "tools/call", `"name":"echo"`)
	if e == nil || e.Message != "rate limited" || !strings.Contains(string(e.Data), "retryAfter") || !strings.Contains(logs.String(), "over 1 tool calls a minute") {
		t.Fatalf("second call = %v, log %s", e, logs)
	}

	callTool(t, as(t.Context(), "u2"), s, "echo", `{}`)

	// A store that fails is a server error.
	s.rate, _ = newFailingLimiter()
	fails(t, as(t.Context(), "u3"), s, "tools/call", `"name":"echo"`, -32603, "internal error")
}

func TestToolCall(t *testing.T) {
	s, logs := newServer(t, map[string]any{"MCPMaxResult": 200})
	boom := errors.New("secret detail")
	plain := func(name string, run func(ctx context.Context, call ai.ToolCall) (any, error)) Tool {
		return Tool{Name: name, Run: run}
	}

	out := Func("out", "", echo)
	img := plain("img", func(context.Context, ai.ToolCall) (any, error) {
		return Result{Content: []Content{Image("image/png", []byte{1, 2})}, Structured: map[string]int{"n": 1}}, nil
	})
	ptr := plain("ptr", func(context.Context, ai.ToolCall) (any, error) { return &Result{Content: []Content{Text("hi")}}, nil })
	nilPtr := plain("nilptr", func(context.Context, ai.ToolCall) (any, error) { return (*Result)(nil), nil })
	num := plain("num", func(context.Context, ai.ToolCall) (any, error) { return 7, nil })
	big := plain("big", func(context.Context, ai.ToolCall) (any, error) { return strings.Repeat("x", 300), nil })
	badVal := plain("badval", func(context.Context, ai.ToolCall) (any, error) { return make(chan int), nil })
	badRes := plain("badres", func(context.Context, ai.ToolCall) (any, error) { return Result{Structured: make(chan int)}, nil })
	prob := plain("prob", func(context.Context, ai.ToolCall) (any, error) {
		return nil, fmt.Errorf("wrapped: %w", problem.New(problem.NotFound, "no such app"))
	})
	other := plain("other", func(context.Context, ai.ToolCall) (any, error) { return nil, boom })
	panics := plain("panics", func(context.Context, ai.ToolCall) (any, error) { panic("boom") })
	authz := Func("authz", "", echo)
	authz.Authorize = func(context.Context, ai.ToolCall) error { return problem.New(problem.Forbidden, "not your app") }
	authzPlain := Func("authzplain", "", echo)
	authzPlain.Authorize = func(context.Context, ai.ToolCall) error { return boom }
	authzOK := Func("authzok", "", echo)
	authzOK.Authorize = func(context.Context, ai.ToolCall) error { return nil }
	approvalErr := Func("approvalerr", "", echo)
	approvalErr.Approval = func(context.Context, ai.ToolCall) (bool, error) { return false, boom }
	noApproval := Func("noapproval", "", echo)
	noApproval.Approval = func(context.Context, ai.ToolCall) (bool, error) { return false, nil }
	s.lives["apikey"] = func(context.Context, string) (bool, error) { return true, nil }
	s.db = &db.DB{}
	if err := s.Tools(out, img, ptr, nilPtr, num, big, badVal, badRes, prob, other, panics, authz, authzPlain, authzOK, approvalErr, noApproval); err != nil {
		t.Fatal(err)
	}

	s.db = nil
	ctx := as(t.Context(), "u1")
	for _, c := range []struct {
		name, args string
		isError    bool
		text       string
		structured string
	}{
		{"out", `{"text":"hi"}`, false, `"text":"hi"`, `"text":"hi"`},
		{"out", `{"text":"` + strings.Repeat("a", 30) + `"}`, true, "text", ""},
		{"out", `null`, true, "", ""},
		{"img", `{}`, false, "", `{"n":1}`},
		{"ptr", `{}`, false, "hi", ""},
		{"nilptr", `{}`, false, "", ""},
		{"num", `{}`, false, "7", ""},
		{"big", `{}`, true, "at most 200", ""},
		{"badval", `{}`, true, "tool failed", ""},
		{"badres", `{}`, true, "tool failed", ""},
		{"prob", `{}`, true, "no such app", ""},
		{"other", `{}`, true, "tool failed", ""},
		{"panics", `{}`, true, "tool failed", ""},
		{"authz", `{"text":"a"}`, true, "not your app", ""},
		{"authzplain", `{"text":"a"}`, true, "tool failed", ""},
		{"authzok", `{"text":"a"}`, false, `"text":"a"`, ""},
		{"approvalerr", `{"text":"a"}`, true, "tool failed", ""},
		{"noapproval", `{"text":"a"}`, false, `"text":"a"`, ""},
	} {
		r := callTool(t, ctx, s, c.name, c.args)
		if r.IsError != c.isError || !strings.Contains(r.text(), c.text) || !strings.Contains(string(r.Structured), c.structured) {
			t.Errorf("%s %s = %+v", c.name, c.args, r)
		}
	}

	if r := callTool(t, ctx, s, "img", `{}`); r.Content[0].Type != "image" || string(r.Content[0].Data) != "\x01\x02" {
		t.Errorf("img = %+v", r)
	}

	// No arguments at all are an empty object.
	if r := callTool(t, ctx, s, "num", `null`); !r.IsError {
		t.Errorf("num null = %+v", r)
	}

	if r := ok(t, ctx, s, "tools/call", `"name":"num"`); !strings.Contains(string(r["content"]), "7") {
		t.Errorf("num without arguments = %s", r["content"])
	}

	if !strings.Contains(logs.String(), "secret detail") {
		t.Fatalf("log = %s", logs)
	}
}

func TestCallID(t *testing.T) {
	s, _ := newServer(t, nil)
	if err := s.Tools(Func("echo", "", echo)); err != nil {
		t.Fatal(err)
	}

	id := func(user, callID, args string) string {
		var meta string
		if callID != "" {
			meta = `,"build.vel/callId":"` + callID + `"`
		}

		b := s.serveOne(as(t.Context(), user), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}`+meta+`},"name":"echo","arguments":`+args+`}}`))
		var w struct {
			Result callResult `json:"result"`
		}
		decodeTo(t, b, &w)
		cr := w.Result
		var o echoOut
		decodeTo(t, cr.Structured, &o)

		return o.Call
	}

	// The same call ID and arguments give the same ID, whatever the key
	// order or spacing; another user, call ID or argument another one.
	a := id("u1", "c1", `{"text":"x"}`)
	if len(a) != 26 || id("u1", "c1", `{ "text" : "x" }`) != a || id("u2", "c1", `{"text":"x"}`) == a || id("u1", "c2", `{"text":"x"}`) == a || id("u1", "c1", `{"text":"y"}`) == a {
		t.Fatal("call IDs do not follow the call")
	}

	// Without a call ID each try gets a fresh one.
	if b := id("u1", "", `{"text":"x"}`); b == a || b == id("u1", "", `{"text":"x"}`) || len(b) != 26 {
		t.Fatal("unkeyed calls share an ID")
	}

	// A meta that is not an object is a bad request.
	b := s.serveOne(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"build.vel/callId":1},"name":"echo"}}`))
	if !strings.Contains(string(b), "-32602") {
		t.Fatalf("bad call ID = %s", b)
	}
}

func TestGatedNoUser(t *testing.T) {
	s, _ := newServer(t, nil, Live("apikey", func(context.Context, string) (bool, error) { return true, nil }))
	s.db = &db.DB{}
	g := Func("gated", "", echo)
	g.Approval = ai.Always
	if err := s.Tools(g); err != nil {
		t.Fatal(err)
	}

	if r := callTool(t, t.Context(), s, "gated", `{"text":"a"}`); !r.IsError || !strings.Contains(r.text(), "signed-in user") {
		t.Fatalf("gated without a user = %+v", r)
	}
}

// userOf returns the user of ctx, "" for none.
func userOf(ctx context.Context) string {
	u, _ := auth.UserOf(ctx)

	return u
}

// failStore is a rate store that always fails.
type failStore struct{}

func (failStore) Take(context.Context, string, time.Time, ratelimit.Limit) (time.Duration, error) {
	return 0, errors.New("store down")
}

// newFailingLimiter returns a limiter on failStore.
func newFailingLimiter() (*ratelimit.Limiter, error) {
	return ratelimit.New(ratelimit.Config{Name: "x", Rate: 1, Per: time.Minute, Burst: 1}, failStore{})
}

func TestHashID(t *testing.T) {
	if hashID("ab", "c") == hashID("a", "bc") {
		t.Fatal("parts run together")
	}
}

func TestListScopes(t *testing.T) {
	s, _ := newServer(t, nil)
	scoped := Func("deploy", "", echo)
	scoped.Scopes = []string{"apps:write"}
	if err := s.Tools(Func("open", "", echo), scoped); err != nil {
		t.Fatal(err)
	}

	if err := s.Prompts(Prompt{Name: "p", Get: noMessages, Scopes: []string{"p:read"}}); err != nil {
		t.Fatal(err)
	}

	if err := s.Resources(Resource{URI: "app://secret", Read: readText("s"), Scopes: []string{"secret:read"}}); err != nil {
		t.Fatal(err)
	}

	// Members: Can per member, members not of the family skipped, and none
	// at all without the template's scope.
	logs := logsTemplate()
	inner := logs.List
	logs.List = func(ctx context.Context) ([]Resource, error) {
		ms, err := inner(ctx)

		return append(ms, Resource{URI: "app://orgs/other/logs/x"}, Resource{URI: "elsewhere://x"}), err
	}

	logs.Scopes = []string{"logs:read"}
	if err := s.Templates(logs); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name                         string
		ctx                          context.Context
		tools, prompts, res, members string
	}{
		{"no user", t.Context(), `"open"`, "", "", ""},
		{"no scopes", as(t.Context(), "user-acme"), `"open"`, "", "", ""},
		{"all scopes", as(t.Context(), "user-acme", "apps:write", "p:read", "secret:read", "logs:read"), `"deploy"`, `"p"`, "app://secret", "app://orgs/acme/logs/today"},
	} {
		tools := string(ok(t, c.ctx, s, "tools/list", "")["tools"])
		prompts := string(ok(t, c.ctx, s, "prompts/list", "")["prompts"])
		r := ok(t, c.ctx, s, "resources/list", "")
		res := string(r["resources"])
		tpls := ok(t, c.ctx, s, "resources/templates/list", "")
		if !strings.Contains(tools, c.tools) || c.tools == `"open"` && strings.Contains(tools, "deploy") ||
			c.prompts == "" && prompts != "[]" || !strings.Contains(prompts, c.prompts) ||
			c.res == "" && res != "[]" || !strings.Contains(res, c.res) || !strings.Contains(res, c.members) ||
			strings.Contains(res, "other") || strings.Contains(res, "elsewhere") ||
			string(r["cacheScope"]) != `"private"` || string(tpls["cacheScope"]) != `"private"` {
			t.Errorf("%s: tools %s prompts %s resources %s %s templates %s", c.name, tools, prompts, res, r["cacheScope"], tpls["resourceTemplates"])
		}
	}
}
