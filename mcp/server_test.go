package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	_ "go.vel.build/velocity/ratelimit/memory"
	"go.vel.build/velocity/sse"
	_ "go.vel.build/velocity/sse/memory"
)

// newServer opens a server on an app with a key, no rate limit unless
// fields set one, and fields; it logs to the lines returned.
func newServer(t *testing.T, fields map[string]any, opts ...Option) (*Server, *lines) {
	t.Helper()
	logs := &lines{}
	lg, err := log.NewWriter(log.Config{Format: "text", Level: "debug"}, logs)
	if err != nil {
		t.Fatal(err)
	}

	all := map[string]any{"MCPRate": 0, "AppKey": config.NewSecret(crypt.NewKey())}
	maps.Copy(all, fields)

	s, err := Open(t.Context(), apptest.New(t, lg, all), opts...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { s.Close() })

	return s, logs
}

// as returns ctx serving user through an API key with scopes.
func as(ctx context.Context, user string, scopes ...string) context.Context {
	return authctx.With(ctx, user, auth.Caller{Kind: auth.KindUser, ID: user, Via: "apikey:K" + user}, scopes)
}

// rpc sends method with fields in a modern request declaring caps, and
// returns the reply's result, or its error.
func rpc(t *testing.T, ctx context.Context, s *Server, caps, method, fields string) (map[string]jsontext.Value, *Error) {
	t.Helper()
	p := "{" + modernMeta(caps)
	if fields != "" {
		p += "," + fields
	}

	b := s.serveOne(ctx, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, p+"}"))
	var w struct {
		Result map[string]jsontext.Value `json:"result"`
		Error  *Error                    `json:"error"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		t.Fatalf("reply %s: %v", b, err)
	}

	return w.Result, w.Error
}

// ok sends method with fields as rpc does and fails on an error reply.
func ok(t *testing.T, ctx context.Context, s *Server, method, fields string) map[string]jsontext.Value {
	t.Helper()
	r, e := rpc(t, ctx, s, `{}`, method, fields)
	if e != nil {
		t.Fatalf("%s %s: %v", method, fields, e)
	}

	return r
}

// fails sends method with fields and wants an error reply of code whose
// message holds text.
func fails(t *testing.T, ctx context.Context, s *Server, method, fields string, code int, text string) {
	t.Helper()
	_, e := rpc(t, ctx, s, `{}`, method, fields)
	if e == nil || e.Code != code || !strings.Contains(e.Message, text) {
		t.Fatalf("%s %s = %v, want %d %q", method, fields, e, code, text)
	}
}

// decodeTo decodes raw into v and fails the test on an error.
func decodeTo(t *testing.T, raw jsontext.Value, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

func TestOpen(t *testing.T) {
	// A nil app.
	if _, err := Open(t.Context(), nil); err == nil {
		t.Fatal("Open with a nil app")
	}

	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})

	// A field of the wrong type.
	if _, err := Open(t.Context(), apptest.New(t, lg, map[string]any{"MCPRate": "x"})); err == nil {
		t.Fatal("Open with a bad field")
	}

	// Bad settings and options, each named.
	app := apptest.New(t, lg, map[string]any{"MCPPageSize": 0, "MCPApproveURL": "ftp://x"})
	yes := func(context.Context, string) (bool, error) { return true, nil }
	_, err := Open(t.Context(), app, nil, Hub(nil), Allow(nil), Live("", nil), Live("a:b", nil), Live("k", nil), Live("k", yes), Live("k", yes))
	for _, want := range []string{"MCPPageSize", "MCPApproveURL", "MCPRate", "nil hub", "Allow with a nil", `Live scheme ""`, `Live scheme "a:b"`, "Live k with a nil", "two Live checks for k"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Open = %v, want %q", err, want)
		}
	}

	// A rate limit with the app's store.
	s, _ := newServer(t, map[string]any{"MCPRate": 60, "RateLimitDriver": "memory"})
	if s.rate == nil {
		t.Fatal("no limiter")
	}
}

func TestOpenName(t *testing.T) {
	for _, c := range []struct {
		fields map[string]any
		want   string
	}{
		{map[string]any{}, "mcp"},
		{map[string]any{"Name": "shop"}, "shop"},
		{map[string]any{"Name": "shop", "MCPName": "Shop Tools"}, "Shop Tools"},
	} {
		s, _ := newServer(t, c.fields)
		r := ok(t, t.Context(), s, "server/discover", "")
		if s.name != c.want || !strings.Contains(string(r["_meta"]), `"name":"`+c.want+`"`) {
			t.Fatalf("name = %q, meta %s, want %q", s.name, r["_meta"], c.want)
		}
	}
}

func TestCheckApproveURL(t *testing.T) {
	for _, c := range []struct {
		url  string
		good bool
	}{
		{"", true},
		{"https://app.example.com/approvals", true},
		{"http://localhost:4000/approvals", true},
		{"http://127.0.0.1/a", true},
		{"http://[::1]/a", true},
		{"http://app.example.com/a", false},
		{"/approvals", false},
		{"https://u@x/a", false},
		{"https://x/a?b=1", false},
		{"https://x/a?", false},
		{"https://x/a#b", false},
		{"https://x/%zz", false},
		{"ftp://x/a", false},
	} {
		if err := checkApproveURL(c.url); (err == nil) != c.good {
			t.Errorf("checkApproveURL(%q) = %v", c.url, err)
		}
	}
}

func TestCaps(t *testing.T) {
	s, _ := newServer(t, nil)
	r := ok(t, t.Context(), s, "server/discover", "")
	if got := string(r["capabilities"]); got != `{"tools":{"listChanged":true},"prompts":{"listChanged":true},"resources":{"listChanged":true}}` {
		t.Fatalf("caps = %s", got)
	}

	// A resource makes resources subscribable; a Complete adds completions.
	if err := s.Resources(Resource{URI: "app://a", Read: readText("a")}); err != nil {
		t.Fatal(err)
	}

	if err := s.Prompts(Prompt{Name: "p", Get: noMessages, Complete: noValues}); err != nil {
		t.Fatal(err)
	}

	r = ok(t, t.Context(), s, "server/discover", "")
	if got := string(r["capabilities"]); got != `{"tools":{"listChanged":true},"prompts":{"listChanged":true},"resources":{"subscribe":true,"listChanged":true},"completions":{}}` {
		t.Fatalf("caps = %s", got)
	}
}

func TestServeOne(t *testing.T) {
	s, _ := newServer(t, nil)
	for _, c := range []struct{ in, want string }{
		{`{"jsonrpc":"2.0","method":"notifications/x"}`, ""},
		{`{"jsonrpc":"2.0","method":"` + strings.Repeat("m", 200) + `"}`, ""},
		{`not json`, `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`},
		{`{"jsonrpc":"2.0","id":3,"method":"ping","params":{` + modernMeta(`{}`) + `}}`, `"id":3,"result":{"resultType":"complete"`},
	} {
		got := string(s.serveOne(t.Context(), []byte(c.in)))
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("serveOne(%.40s) = %s", c.in, got)
		}
	}

	// The hook reaches the same.
	if got := mcphook.Serve(t.Context(), s, []byte(`{"jsonrpc":"2.0","method":"x"}`)); got != nil {
		t.Fatalf("hook = %s", got)
	}

	// The no-op sender sends nothing and never fails.
	nopSender{}.start()
	if err := (nopSender{}).send(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestAllowOf(t *testing.T) {
	boom := errors.New("boom")
	for _, c := range []struct {
		name  string
		allow func(context.Context) (func(Feature) bool, error)
		want  bool
		err   error
	}{
		{"none", nil, true, nil},
		{"error", func(context.Context) (func(Feature) bool, error) { return nil, boom }, false, boom},
		{"nil test", func(context.Context) (func(Feature) bool, error) { return nil, nil }, false, nil},
	} {
		s := &Server{allow: c.allow}
		f, err := s.allowOf(t.Context())
		if !errors.Is(err, c.err) || err == nil && f(Feature{}) != c.want {
			t.Errorf("%s: allowOf = %v", c.name, err)
		}
	}
}

func TestClose(t *testing.T) {
	s, _ := newServer(t, nil, Hub(openHub(t)))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Twice is fine; a listen after it ends at once.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if err := s.watch(t.Context(), Filter{Tools: true}, nil); !errors.Is(err, errShutdown) {
		t.Fatalf("watch after Close = %v", err)
	}
}

// openHub opens a memory hub, closed at cleanup.
func openHub(t *testing.T) *sse.Hub {
	t.Helper()
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})
	h, err := sse.Open(t.Context(), apptest.New(t, lg, map[string]any{"SSEDriver": "memory"}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { h.Close() })

	return h
}

func TestServed(t *testing.T) {
	var got testkit.Got[Served]
	stop := testkit.Events(t, got.Listener())
	boom := errors.New("boom")
	d, _ := newTest(t, map[string]route{
		"tools/call":     {run: fixed(struct{}{})},
		"prompts/get":    {run: failing(problem.New(problem.NotFound, "no such prompt"))},
		"resources/read": {run: failing(boom)},
		"x/end":          {run: func(ctx context.Context, _ jsontext.Value) (any, error) { return nil, endRequest(ctx, "done") }},
	})
	r := &recorder{}
	for _, m := range []message{
		modernReq(t, "tools/call", `"name":"deploy\n"`),
		modernReq(t, "prompts/get", `"name":"p"`),
		modernReq(t, "resources/read", `"uri":"app://a"`),
		modernReq(t, "x/end", ""),
	} {
		d.serve(t.Context(), m, "", r)
	}

	stop()
	list := got.List()
	if len(list) != 4 || list[0].Name != "deploy?" || list[0].Error != "" || list[0].Version != Latest || list[1].Error != "not found" || list[2].Error != "internal" || list[3].Error != "" {
		t.Fatalf("served = %+v", list)
	}
}

func TestErrorClass(t *testing.T) {
	for _, c := range []struct {
		err  error
		e    *Error
		want string
	}{
		{nil, nil, ""},
		{context.Canceled, ErrInternal, "canceled"},
		{context.DeadlineExceeded, ErrInternal, "timeout"},
		{&limited{err: errors.New("x")}, ErrInternal, "too many requests"},
		{problem.New(problem.Forbidden, "no"), ErrInternal, "forbidden"},
		{ErrInvalidParams, ErrInvalidParams, "invalid"},
		{errors.New("x"), ErrInternal, "internal"},
	} {
		if got := errorClass(c.err, c.e); got != c.want {
			t.Errorf("errorClass(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
