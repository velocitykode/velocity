package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/oauth"
)

// asking is a modern fake server whose tools/call asks what each tool's
// name says, every round, and otherwise answers with the inputResponses
// it got.
func asking() *fake {
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		var name string
		_ = jsonUnquote(r.Params["name"], &name)
		ask := func(req string) {
			replyJSON(w, r.ID, map[string]any{"resultType": "input_required", "requestState": "s1", "inputRequests": map[string]any{"k": jsontext.Value(req)}})
		}

		if r.Params["inputResponses"] != nil && name != "forever" {
			replyJSON(w, r.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": string(r.Params["inputResponses"]) + string(r.Params["requestState"])}}})

			return
		}

		switch name {
		case "weird":
			replyJSON(w, r.ID, map[string]any{"resultType": "maybe"})
		case "forever":
			ask(`{"method":"elicitation/create","params":{"mode":"form","message":"again","requestedSchema":{"type":"object","properties":{}}}}`)
		case "sampling":
			ask(`{"method":"sampling/createMessage","params":{}}`)
		case "badparams":
			ask(`{"method":"elicitation/create","params":5}`)
		case "password":
			ask(`{"method":"elicitation/create","params":{"message":"Your API_key?","requestedSchema":{"type":"object","properties":{"Api-Key":{"type":"string"}}}}}`)
		case "badschema":
			ask(`{"method":"elicitation/create","params":{"message":"m","requestedSchema":{"type":"object","properties":{"a":{"$ref":"#/x"}}}}}`)
		case "httpurl":
			ask(`{"method":"elicitation/create","params":{"mode":"url","message":"m","url":"http://127.0.0.1/x"}}`)
		case "userurl":
			ask(`{"method":"elicitation/create","params":{"mode":"url","message":"m","url":"https://u@x/y"}}`)
		case "mode":
			ask(`{"method":"elicitation/create","params":{"mode":"telepathy","message":"m"}}`)
		default:
			ask(`{"method":"elicitation/create","params":{"message":"` + name + `","requestedSchema":{"type":"object","properties":{"a":{"type":"string"}}}}}`)
		}
	}

	return f
}

// jsonUnquote reads a JSON string.
func jsonUnquote(v jsontext.Value, s *string) error {
	if len(v) < 2 {
		return errors.New("short")
	}

	*s = strings.Trim(string(v), `"`)

	return nil
}

func TestClientRounds(t *testing.T) {
	f := asking()
	answer := func(_ context.Context, in Input) (Reply, error) {
		switch in.Message {
		case "fail":
			return Reply{}, errors.New("person gone")
		case "decline":
			return Reply{Action: Decline}, nil
		case "odd":
			return Reply{Action: "shrug"}, nil
		case "empty", "again":
			return Reply{Action: Accept}, nil
		}

		return Reply{Action: Accept, Content: jsontext.Value(`{"a":"x"}`)}, nil
	}

	c := connectTo(t, f, Answer(answer), Configure(func(cfg *ClientConfig) { cfg.MaxRounds = 2 }))
	ctx := t.Context()
	for _, tc := range []struct {
		tool string
		text string
		err  error
		msg  string
	}{
		{"ok", `"action":"accept","content":{"a":"x"}`, nil, ""},
		{"ok", `"s1"`, nil, ""},
		{"decline", `"action":"decline"`, nil, ""},
		{"empty", `"action":"accept","content":{}`, nil, ""},
		{"password", `"action":"decline"`, nil, ""},
		{"badschema", `"action":"decline"`, nil, ""},
		{"httpurl", `"action":"decline"`, nil, ""},
		{"userurl", `"action":"decline"`, nil, ""},
		{"weird", "", nil, "of type"},
		{"forever", "", ErrRounds, ""},
		{"sampling", "", ErrInput, ""},
		{"mode", "", ErrInput, ""},
		{"badparams", "", nil, "does not read"},
		{"fail", "", nil, "person gone"},
		{"odd", "", nil, "action"},
	} {
		r, err := c.Call(ctx, tc.tool, nil)
		switch {
		case tc.err != nil || tc.msg != "":
			if err == nil || tc.err != nil && !errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("%s: err = %v", tc.tool, err)
			}
		case err != nil || !strings.Contains(r.Content[0].Text, tc.text):
			t.Errorf("%s = %+v %v, want %s", tc.tool, r, err, tc.text)
		}
	}

	// Without Answer no input is given.
	if _, err := connectTo(t, f).Call(ctx, "ok", nil); !errors.Is(err, ErrInput) {
		t.Fatalf("without Answer = %v", err)
	}

	// A local server's http loopback URL may be shown.
	local := connectTo(t, f, Answer(answer))
	local.sh.local = true
	if r, err := local.Call(ctx, "httpurl", nil); err != nil || !strings.Contains(r.Content[0].Text, `"accept"`) {
		t.Fatalf("local url = %+v %v", r, err)
	}
}

// shaped is a modern fake server whose every result is result.
func shaped(result string) *fake {
	return &fake{serve: func(w http.ResponseWriter, r fakeReq) {
		if !discovered(w, r) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, r.ID, result)
		}
	}}
}

func TestClientShapes(t *testing.T) {
	ctx := t.Context()

	// Results of the right type with members that do not read.
	bad := connectTo(t, shaped(`{"content":5,"contents":5,"messages":5}`))
	if _, err := bad.Call(ctx, "x", nil); err == nil {
		t.Fatal("call")
	}

	if _, err := bad.Read(ctx, "x"); err == nil {
		t.Fatal("read")
	}

	if _, err := bad.Prompt(ctx, "x", nil); err == nil {
		t.Fatal("prompt")
	}

	// A prompt's messages: a tool role, a link and a text resource.
	msgs, err := connectTo(t, shaped(`{"messages":[{"role":"tool","content":{"type":"text","text":"x"}},{"role":"user","content":{"type":"resource_link","uri":"a"}},{"role":"user","content":{"type":"resource","resource":{"uri":"a","text":"t\u200b"}}},{"role":"assistant","content":{"type":"audio","mimeType":"audio/wav","data":"AQ=="}}]}`)).Prompt(ctx, "x", nil)
	if err != nil || len(msgs) != 2 || msgs[0].Text != "t" || msgs[1].Files[0].Type != "audio/wav" {
		t.Fatalf("prompt = %+v %v", msgs, err)
	}

	// A probe that fails fails every request.
	down := connectTo(t, &fake{serve: func(w http.ResponseWriter, r fakeReq) { w.WriteHeader(http.StatusInternalServerError) }})
	if _, err := down.Complete(ctx, Ref{Prompt: "x"}, "a", ""); err == nil {
		t.Fatal("complete on a failed probe")
	}

	if _, err := down.Discover(ctx); err == nil {
		t.Fatal("discover on a failed probe")
	}

	// A kept list is the credential's own; a token that fails fails a
	// list after the probe.
	src := &fixedSource{}
	c := connectTo(t, shaped(`{"tools":[],"ttlMs":60000}`), Token(src))
	if _, err := c.Tools(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Tools(ctx); err != nil {
		t.Fatal("a kept list")
	}

	src.err = errors.New("no token")
	if _, err := c.Tools(ctx); err == nil {
		t.Fatal("a list without a token")
	}
}

func TestHTTPTransportEdges(t *testing.T) {
	ctx := t.Context()

	// A stream: events too big, a stream too big, one that is not JSON,
	// one that ends before the response.
	for name, body := range map[string]string{
		"big event":  "data: " + strings.Repeat("x", 300) + "\n\n",
		"big stream": strings.Repeat("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/x\",\"params\":{\"p\":\""+strings.Repeat("y", 150)+"\"}}\n\n", 3),
		"not json":   "data: nope\n\n",
		"cut short":  "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/x\"}\n\n",
	} {
		f := &fake{serve: func(w http.ResponseWriter, r fakeReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, body)
		}}
		tr := Handler(f).(*httpTransport)
		tr.cfg.MaxResult = 256
		var got error
		for _, err := range tr.Send(ctx, Outgoing{Method: "tools/list"}) {
			got = err
		}

		if got == nil {
			t.Errorf("%s passed", name)
		}
	}

	// A reply over MaxResult as JSON.
	f := &fake{serve: func(w http.ResponseWriter, r fakeReq) {
		replyJSON(w, r.ID, map[string]string{"x": strings.Repeat("z", 400)})
	}}
	tr := Handler(f).(*httpTransport)
	tr.cfg.MaxResult = 256
	for _, err := range tr.Send(ctx, Outgoing{Method: "tools/list"}) {
		if err == nil || !strings.Contains(err.Error(), "over 256") {
			t.Fatalf("big json = %v", err)
		}
	}

	// Params and meta that do not encode, a URL that does not parse, and a
	// request whose ctx is done.
	for _, o := range []Outgoing{{Method: "x", Params: make(chan int)}, {Method: "x", Params: 5}, {Method: "x", Meta: map[string]any{"m": make(chan int)}}} {
		for _, err := range tr.Send(ctx, o) {
			if err == nil {
				t.Errorf("%+v went", o)
			}
		}
	}

	broken := &httpTransport{client: tr.client, url: "://bad", cfg: DefaultClientConfig()}
	for _, err := range broken.Send(ctx, Outgoing{Method: "x"}) {
		if err == nil {
			t.Fatal("bad URL")
		}
	}

	done, cancel := context.WithCancel(ctx)
	cancel()
	for _, err := range tr.Send(done, Outgoing{Method: "x"}) {
		if err == nil {
			t.Fatal("done ctx")
		}
	}

	// An answer and a session's end that cannot be sent.
	if err := tr.answerer(Outgoing{legacy: "2025-11-25", Token: config.NewSecret("t"), Session: "s"}, jsontext.Value("1"))(done, struct{}{}, nil); err == nil {
		t.Fatal("answer on a done ctx")
	}

	tr.endSession(done, "s")

	// Handler of nothing panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("Handler(nil) did not panic")
			}
		}()
		Handler(nil)
	}()
}

func TestLegacyEdges(t *testing.T) {
	ctx := t.Context()

	// Without Answer, the stream's elicitation gets an error answer; an
	// answer the server refuses is logged.
	o := newOldServer("404")
	_, logs, open := clientApp(t, nil)
	c, err := open(testURL, Over(Handler(o)), Token(oauth.Static(testURL, config.NewSecret("tok-0123456789abcdef0123456789abcdef"))))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Call(ctx, "t", nil); err != nil {
		t.Fatal(err)
	}

	refusing := newOldServer("404")
	inner := refusing.serve
	refusing.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.Method == "" {
			refusing.answers <- string(r.ID)
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		inner(w, r)
	}

	c2, _ := open(testURL, Over(Handler(refusing)))
	if _, err := c2.Call(ctx, "t", nil); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(logs.String(), "answer to a server's request failed") {
		t.Fatalf("log = %s", logs)
	}

	// A server that refuses notifications/initialized fails the session,
	// which is ended.
	noinit := newOldServer("404")
	prev := noinit.serve
	noinit.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		prev(w, r)
	}

	if _, err := connectTo(t, noinit).Tools(ctx); err == nil || noinit.count("DELETE") != 1 {
		t.Fatalf("a refused initialized = %v, ended %d", err, noinit.count("DELETE"))
	}
}

func TestConnectPrivateLookup(t *testing.T) {
	// A private host whose name does not resolve fails Connect, with no
	// query sent: the name is not a domain name.
	_, _, open := clientApp(t, map[string]any{"MCPClientPrivate": []string{"a..b"}})
	if _, err := open("http://a..b/mcp"); err == nil {
		t.Fatal("an unresolvable private host passed")
	}

	// The app's own client is released by Close, which does nothing.
	_, _, open = clientApp(t, nil)
	c, err := open(testURL)
	if err != nil || c.Close() != nil {
		t.Fatalf("close = %v", err)
	}
}

func TestProcessEdges(t *testing.T) {
	ctx := t.Context()

	// A process closed before it started sends nothing.
	p := Stdio(os.Args[0], nil).(*process)
	p.Close()
	for _, err := range p.Send(ctx, Outgoing{Method: "x"}) {
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("closed = %v", err)
		}
	}

	// Writes to a pipe closed under it fail.
	live := Stdio(os.Args[0], []string{"-test.run=^$"}, helperEnv+"=server").(*process)
	defer live.Close()
	if err := live.start(); err != nil {
		t.Fatal(err)
	}

	live.in.Close()
	for _, m := range []string{"notifications/x", "tools/list"} {
		for _, err := range live.Send(ctx, Outgoing{Method: m}) {
			if err == nil {
				t.Errorf("%s went on a closed pipe", m)
			}
		}
	}

	// Leaving a call at its first notice cancels it.
	server := Stdio(os.Args[0], []string{"-test.run=^$"}, helperEnv+"=server")
	defer server.Close()
	for in, err := range server.Send(ctx, Outgoing{Method: "tools/call", Params: map[string]any{"name": "prog"}}) {
		if err != nil || in.Method == "" {
			t.Fatalf("first message = %+v %v", in, err)
		}

		break
	}

	// A goroutine's panic is logged.
	logs := &lines{}
	lg, _ := newLog(logs)
	q := &process{log: lg}
	func() {
		defer q.recover("test")
		panic("boom")
	}()

	if !strings.Contains(logs.String(), "panicked") {
		t.Fatalf("log = %s", logs)
	}

	if clean("a\nb\tc\x00", 10) != "a\nb\tc" {
		t.Fatal("clean")
	}
}

// newLog returns a logger to w.
func newLog(w io.Writer) (*log.Logger, error) {
	return log.NewWriter(log.Config{Format: "text", Level: "debug"}, w)
}

// fixedSource gives token t, or err once set.
type fixedSource struct{ err error }

func (s *fixedSource) Resource() string { return testURL }

func (s *fixedSource) Token(context.Context) (config.Secret, error) {
	return config.NewSecret("t"), s.err
}

func (s *fixedSource) Refused(context.Context, config.Secret, *http.Response) error { return nil }
