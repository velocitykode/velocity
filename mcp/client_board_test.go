package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/problem"
)

func TestPrivateHostPort(t *testing.T) {
	// An entry without a port names the default port alone; one with a
	// port names that port alone; plain http needs an exact match.
	for _, tc := range []struct {
		hosts   []string
		raw     string
		ok, pvt bool
	}{
		{[]string{"MCP.internal"}, "https://mcp.internal/mcp", true, true},
		{[]string{"mcp.internal"}, "https://mcp.internal:8200/v1/sys", true, false},
		{[]string{"mcp.internal"}, "http://mcp.internal:6379/", false, false},
		{[]string{"mcp.internal"}, "http://mcp.internal/mcp", true, true},
		{[]string{"mcp.internal:8200"}, "http://mcp.internal:8200/mcp", true, true},
		{[]string{"mcp.internal:8200"}, "http://mcp.internal/mcp", false, false},
		{[]string{"[::1]:8080"}, "http://[::1]:8080/mcp", true, true},
	} {
		u, err := serverURL(tc.raw, tc.hosts)
		if (err == nil) != tc.ok || err == nil && private(tc.hosts, u) != tc.pvt {
			t.Errorf("%v %s = %v, private %v", tc.hosts, tc.raw, err, err == nil && private(tc.hosts, u))
		}
	}
}

func TestCallBudget(t *testing.T) {
	// Notices past twice MaxResult end the call.
	s := &scripted{}
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if discoverModern(o, yield) {
			return
		}

		for range 10 {
			if !yield(Incoming{Method: "notifications/message", Params: jsontext.Value(`"` + strings.Repeat("x", 500) + `"`)}, nil) {
				return
			}
		}

		yield(Incoming{Result: jsontext.Value(`{"content":[]}`)}, nil)
	}

	c := over(t, s, Configure(func(cfg *ClientConfig) { cfg.MaxResult = 1000 }))
	if _, err := c.Call(t.Context(), "t", nil); err == nil || !strings.Contains(err.Error(), "over 2000 bytes") {
		t.Fatalf("budget = %v", err)
	}
}

func TestStreamRequestsCounted(t *testing.T) {
	// Pings in a modern call's stream count against MaxRounds too.
	rec := &answers{}
	s := &scripted{}
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if discoverModern(o, yield) {
			return
		}

		for _, id := range []string{"p1", "p2", "p3"} {
			if !yield(Incoming{Method: "ping", Answer: rec.to(id)}, nil) {
				return
			}
		}

		yield(Incoming{Result: jsontext.Value(`{"content":[]}`)}, nil)
	}

	c := over(t, s, Configure(func(cfg *ClientConfig) { cfg.MaxRounds = 2 }))
	if _, err := c.Call(t.Context(), "t", nil); !errors.Is(err, ErrRounds) || strings.Join(rec.got, ",") != "p1:ok,p2:ok,p3:-32603" {
		t.Fatalf("pings = %v %v", err, rec.got)
	}
}

func TestRemoteErrorCleaned(t *testing.T) {
	// A server's error message is cut and Go-escaped; long or hidden data
	// is dropped, short plain data kept.
	data := jsontext.Value(`{"why":"` + strings.Repeat("d", 300) + `"}`)
	s := &scripted{}
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		switch {
		case discoverModern(o, yield):
		case o.Params.(map[string]any)["name"] == "short":
			yield(Incoming{Err: &Error{Code: -32000, Message: "no", Data: jsontext.Value(`{"a":1}`)}}, nil)
		case o.Params.(map[string]any)["name"] == "escaped":
			yield(Incoming{Err: &Error{Code: -32000, Message: "no", Data: jsontext.Value(`{"a":"x\u202e"}`)}}, nil)
		case o.Params.(map[string]any)["name"] == "broken":
			yield(Incoming{Err: &Error{Code: -32000, Message: "no", Data: jsontext.Value(`{"a":`)}}, nil)
		default:
			yield(Incoming{Err: &Error{Code: -32000, Message: "bad\u202e\n" + strings.Repeat("x", 400), Data: data}}, nil)
		}
	}

	c := over(t, s)
	_, err := c.Call(t.Context(), "t", nil)
	e, ok := errors.AsType[*Error](err)
	if !ok || !strings.HasPrefix(e.Message, `bad\u202e\n`) || len(e.Message) > 2*maxQuoted || e.Data != nil {
		t.Fatalf("error = %#v", err)
	}

	if _, err := c.Call(t.Context(), "short", nil); err == nil {
		t.Fatal("no error")
	} else if e, _ := errors.AsType[*Error](err); string(e.Data) != `{"a":1}` {
		t.Fatalf("data = %s", e.Data)
	}

	// Data that hides a character behind a JSON escape, or is not JSON, is
	// dropped.
	for _, name := range []string{"escaped", "broken"} {
		if _, err := c.Call(t.Context(), name, nil); err == nil {
			t.Fatal("no error")
		} else if e, _ := errors.AsType[*Error](err); e.Data != nil {
			t.Fatalf("%s data = %s", name, e.Data)
		}
	}

	// A listen's error is cleaned too.
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if !discoverModern(o, yield) {
			yield(Incoming{Err: &Error{Code: -32000, Message: "x\u202e"}}, nil)
		}
	}

	if _, err := listens(t.Context(), c); err == nil || !strings.Contains(err.Error(), `x\u202e`) {
		t.Fatalf("listen error = %v", err)
	}
}

func TestSessionIDChecked(t *testing.T) {
	// A session id that is not visible ASCII, or too long, is refused.
	for _, sid := range []string{"bad id", strings.Repeat("s", maxSessionID+1)} {
		s := legacyOver(func(context.Context, Outgoing, func(Incoming, error) bool) {})
		inner := s.send
		s.send = func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			if o.Method == "initialize" {
				yield(Incoming{Result: jsontext.Value(`{"protocolVersion":"2025-11-25"}`), Session: sid}, nil)

				return
			}

			inner(ctx, o, yield)
		}

		if _, err := over(t, s).Discover(t.Context()); err == nil || !strings.Contains(err.Error(), "session id") {
			t.Errorf("%q = %v", sid, err)
		}
	}

	// A version the client does not speak ends the session.
	o := newOldServer("404")
	o.version = "2024-01-01"
	if _, err := connectTo(t, o).Discover(t.Context()); !errors.Is(err, ErrVersion) || o.count("DELETE") != 1 {
		t.Fatalf("version = %v, ended %d", err, o.count("DELETE"))
	}
}

func TestRefusalHidesToken(t *testing.T) {
	// The request an HTTPError keeps carries no Authorization.
	f := &fake{serve: func(w http.ResponseWriter, _ fakeReq) { w.WriteHeader(http.StatusUnauthorized) }}
	_, err := connectTo(t, f, Token(&countingSource{allow: true})).Discover(t.Context())
	he, ok := errors.AsType[*HTTPError](err)
	if !ok || he.Response.Request == nil || he.Response.Request.Header.Get("Authorization") != "" {
		t.Fatalf("refusal = %v", err)
	}
}

func TestRedirectsRefused(t *testing.T) {
	// No redirect is followed, a call's or a listen's: the 3xx comes back
	// as a refusal, nothing reaches the target and the token goes nowhere
	// else.
	var elsewhere atomic.Int32
	redirect := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mcp" {
				http.Redirect(w, r, "/other", code)

				return
			}

			elsewhere.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
		})
	}

	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, method := range []string{"server/discover", "subscriptions/listen"} {
			tr := Handler(redirect(code)).(*httpTransport)
			tr.bind(binding{url: testURL, cfg: DefaultClientConfig()})
			var err error
			for _, e := range tr.Send(t.Context(), Outgoing{Method: method, Token: config.NewSecret("tok-0123456789abcdef0123456789abcdef")}) {
				err = e
			}

			if !isStatus(err, code) || elsewhere.Load() != 0 {
				t.Fatalf("%d %s = %v, elsewhere %d", code, method, err, elsewhere.Load())
			}
		}
	}
}

func TestStdioGroupKilled(t *testing.T) {
	// A wrapper's child ends with Close: the whole group is signalled.
	c, logs := spawn(t, "wrapper", Configure(func(cfg *ClientConfig) { cfg.Grace = 20 * time.Millisecond }))
	for _, err := range c.sh.t.Send(t.Context(), Outgoing{Method: "notifications/initialized"}) {
		if err != nil {
			t.Fatal(err)
		}
	}

	pid := 0
	for deadline := time.Now().Add(5 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, after, ok := strings.Cut(logs.String(), "child "); ok {
			pid, _ = strconv.Atoi(strings.TrimRightFunc(after[:strings.IndexAny(after, "\"\n")], func(r rune) bool { return r < '0' || r > '9' }))
		}
	}

	if pid == 0 {
		t.Fatalf("no child: %s", logs)
	}

	c.Close()
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d outlived Close", pid)
		}
	}
}

func TestLegacyStdioDeclaresNothing(t *testing.T) {
	// A legacy stdio server is never told the client answers requests.
	c, logs := spawn(t, "oldstdio", Answer(func(context.Context, Input) (Reply, error) { return Reply{}, nil }))
	if _, err := c.Tools(t.Context()); err != nil {
		t.Fatal(err)
	}

	c.Close()
	if l := logs.String(); !strings.Contains(l, "initialize") || !strings.Contains(l, "capabilities") || strings.Contains(l, "elicitation") {
		t.Fatalf("log = %s", l)
	}
}

func TestLegacyAnswerPost(t *testing.T) {
	// An answer to a server's request asks for JSON or a stream; a refusal
	// keeps a body that reads.
	var accept atomic.Value
	f := &fake{serve: func(w http.ResponseWriter, r fakeReq) {
		accept.Store(r.H.Get("Accept"))
		w.WriteHeader(http.StatusNotAcceptable)
		io.WriteString(w, "nope")
	}}
	tr := Handler(f).(*httpTransport)
	err := tr.answerer(Outgoing{legacy: "2025-11-25", Session: "s1"}, jsontext.Value(`"e1"`))(t.Context(), struct{}{}, nil)
	he, ok := errors.AsType[*HTTPError](err)
	if !ok || he.Response.StatusCode != http.StatusNotAcceptable || accept.Load() != "application/json, text/event-stream" {
		t.Fatalf("answer = %v, accept %v", err, accept.Load())
	}

	if b, _ := io.ReadAll(he.Response.Body); string(b) != "nope" {
		t.Fatalf("body = %q", b)
	}
}

func TestMarkKeywords(t *testing.T) {
	// A mark under contains, or another such keyword, is refused; one
	// inside a default is data.
	for _, k := range []string{"contains", "unevaluatedItems", "propertyNames", "unevaluatedProperties", "$dynamicRef"} {
		schema := `{"type":"object","properties":{"list":{"type":"array","` + k + `":{"type":"string","x-mcp-header":"Id"}}}}`
		if _, err := mirrorsOf(jsontext.Value(schema)); err == nil {
			t.Errorf("%s passed", k)
		}
	}

	schema := jsontext.Value(`{"type":"object","properties":{"x-mcp-header":{"type":"string"},"o":{"type":"object","default":{"x-mcp-header":1}},"n":{"type":"integer","maximum":9007199254740993,"x-mcp-header":"N","enum":[{"x-mcp-header":"v"}]}}}`)
	marks, err := mirrorsOf(schema)
	if err != nil || len(marks) != 1 || marks[0].header != "N" {
		t.Fatalf("marks = %v %v", marks, err)
	}

	got := string(stripMarks(schema))
	for _, want := range []string{`"x-mcp-header":{"type":"string"}`, `"default":{"x-mcp-header":1}`, `9007199254740993`, `[{"x-mcp-header":"v"}]`} {
		if !strings.Contains(got, want) {
			t.Errorf("strip lacks %s: %s", want, got)
		}
	}

	if strings.Contains(got, `"N"`) {
		t.Errorf("mark kept: %s", got)
	}

	// Bad JSON anywhere inside is returned as it came.
	for _, bad := range []string{`{"a":[1,}`, `[{"a":}]`, `{"properties":{"a":{"b":}}}`, `[[1,]]`} {
		if got := string(stripMarks(jsontext.Value(bad))); got != bad {
			t.Errorf("strip %s = %s", bad, got)
		}
	}
}

func TestRequestStateRaw(t *testing.T) {
	// The state goes back byte for byte.
	state := `"a\u0041\/b\u00e9<"`
	b, err := encodeOutgoing(Outgoing{Method: "tools/call", Params: map[string]any{"requestState": jsontext.Value(state), "n": jsontext.Value(`9007199254740993`)}}, jsontext.Value("1"))
	if err != nil || !strings.Contains(string(b), state) || !strings.Contains(string(b), "9007199254740993") {
		t.Fatalf("encoded = %s %v", b, err)
	}
}

// consentSecond is a source that lets the first refusal resend and asks
// for consent at the second.
type consentSecond struct{ refused atomic.Int32 }

func (s *consentSecond) Resource() string { return testURL }

func (s *consentSecond) Token(context.Context) (config.Secret, error) {
	return config.NewSecret("t"), nil
}

func (s *consentSecond) Refused(_ context.Context, _ config.Secret, resp *http.Response) error {
	if s.refused.Add(1) == 1 {
		return nil
	}

	return &oauth.ConsentNeeded{Resource: testURL, Challenge: oauth.Challenge{Error: resp.Header.Get("X-Error")}}
}

func TestSecondRefusalTold(t *testing.T) {
	// A server that always refuses: the second refusal reaches the source,
	// whose ConsentNeeded the call returns.
	status := http.StatusUnauthorized
	f := &fake{serve: func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="apps:deploy"`)
		w.Header().Set("X-Error", "insufficient_scope")
		w.WriteHeader(status)
	}}

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		status = code
		src := &consentSecond{}
		c := connectTo(t, f, Token(src))
		_, err := c.Call(t.Context(), "t", nil)
		ce, ok := errors.AsType[*oauth.ConsentNeeded](err)
		if !ok || src.refused.Load() != 2 || ce.Challenge.Error != "insufficient_scope" {
			t.Fatalf("%d = %v, refused %d", code, err, src.refused.Load())
		}

		if _, err := c.Read(t.Context(), "app://a"); !errors.As(err, &ce) {
			t.Fatalf("read %d = %v", code, err)
		}
	}

	// A source whose answer is nil both times leaves the HTTPError.
	status = http.StatusForbidden
	src := &countingSource{allow: true}
	if _, err := connectTo(t, f, Token(src)).Call(t.Context(), "t", nil); !isStatus(err, http.StatusForbidden) || src.refused.Load() != 2 {
		t.Fatalf("nil source = %v, refused %d", err, src.refused.Load())
	}
}

func TestProbeWaitersOwnCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// One probe hangs: a second caller waits no longer than its ctx,
		// and once the probe ends a third finds the era.
		release := make(chan struct{})
		s := &scripted{}
		s.send = func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			if o.Method == "server/discover" {
				<-release
				discoverModern(o, yield)

				return
			}

			yield(Incoming{Result: jsontext.Value(`{}`)}, nil)
		}

		c := over(t, s)
		done := make(chan error, 1)
		go func() {
			_, err := c.Discover(context.Background())
			done <- err
		}()

		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		start := time.Now()
		if _, err := c.Discover(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Millisecond {
			t.Fatalf("waiter = %v after %v", err, time.Since(start))
		}

		// A waiter that is let through looks again and finds the era.
		waiter := make(chan error, 1)
		go func() {
			_, err := c.isLegacy(context.Background())
			waiter <- err
		}()

		synctest.Wait()
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if err := <-waiter; err != nil || s.count("server/discover") != 1 {
			t.Fatalf("after = %v, probes %d", err, s.count("server/discover"))
		}
	})
}

// listing is a modern fake server whose lists are kept 1 minute; mismatch
// makes tools/call answer -32020 until the tools are listed again.
func listing(scope string) *fake {
	f := &fake{}
	var listed atomic.Int32
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		switch r.Method {
		case "tools/list":
			n := listed.Add(1)
			replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "t", "title": fmt.Sprint(n), "inputSchema": map[string]any{"type": "object"}}}, "ttlMs": 60000, "cacheScope": scope})
		case "subscriptions/listen":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, "data: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{}}`)
			w.(http.Flusher).Flush()
			fmt.Fprintf(w, "data: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`)
		case "tools/call":
			if listed.Load() < 2 {
				replyErr(w, http.StatusBadRequest, r.ID, -32020, "header mismatch")

				return
			}

			replyJSON(w, r.ID, map[string]any{"content": []any{}})
		}
	}

	return f
}

func TestPublicRelist(t *testing.T) {
	// With SharePublic the -32020 re-list drops the public list too.
	f := listing("public")
	c := connectTo(t, f, SharePublic())
	if _, err := c.Tools(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Call(t.Context(), "t", nil); err != nil || f.count("tools/list") != 2 {
		t.Fatalf("call = %v, listed %d", err, f.count("tools/list"))
	}
}

func TestListenDropsLists(t *testing.T) {
	// A list_changed notice drops the list at once, inside the loop, and
	// the listen's end drops the rest.
	f := listing("public")
	c := connectTo(t, f, SharePublic())
	ctx := t.Context()
	if _, err := c.Tools(ctx); err != nil {
		t.Fatal(err)
	}

	for _, err := range c.Listen(ctx, Filter{Tools: true}) {
		if err != nil {
			t.Fatal(err)
		}

		if tools, err := c.Tools(ctx); err != nil || tools[0].Title != "2" {
			t.Fatalf("in loop = %+v %v", tools, err)
		}
	}

	if tools, err := c.Tools(ctx); err != nil || tools[0].Title != "3" {
		t.Fatalf("after end = %+v %v", tools, err)
	}

	// A listen whose stream ends with nothing ends quietly.
	quiet := &scripted{}
	quiet.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) { discoverModern(o, yield) }
	if got, err := listens(ctx, over(t, quiet)); err != nil || len(got) != 0 {
		t.Fatalf("quiet = %v %v", got, err)
	}
}

func TestSharedRecheck(t *testing.T) {
	// A list kept just now is served without a fetch.
	lc := newListCache(1 << 20)
	lc.put("k", []jsontext.Value{jsontext.Value(`1`)}, time.Now().Add(time.Minute))
	items, err := lc.shared(t.Context(), "k", func(context.Context) ([]jsontext.Value, error) {
		return nil, errors.New("fetched")
	})
	if err != nil || len(items) != 1 {
		t.Fatalf("shared = %v %v", items, err)
	}

	// A list whose result is not complete is refused.
	f := pages(func(string) map[string]any {
		return map[string]any{"resultType": "input_required", "tools": []any{}, "ttlMs": 60000}
	})
	if _, err := connectTo(t, f).Tools(t.Context()); err == nil || !strings.Contains(err.Error(), "of type") {
		t.Fatalf("input_required list = %v", err)
	}

	// A wrong audience fails Connect before any client opens.
	_, _, open := clientApp(t, map[string]any{"MCPClientPrivate": []string{"127.0.0.1:8080"}})
	if _, err := open("http://127.0.0.1:8080/mcp", Token(oauth.Static("https://elsewhere.test", config.NewSecret("t")))); !errors.Is(err, oauth.ErrAudience) {
		t.Fatalf("audience = %v", err)
	}
}

func TestCallMetaAndDigest(t *testing.T) {
	// Extra _meta entries reach the server beside the client's own.
	var meta atomic.Value
	f := listing("private")
	inner := f.serve
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.Method == "tools/call" {
			meta.Store(string(r.Params["_meta"]))
		}

		inner(w, r)
	}

	c := connectTo(t, f)
	tools, err := c.Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// The tool changed on the re-list: the call is not sent again.
	_, err = c.Call(t.Context(), "t", nil, withMeta(map[string]any{"build.vel/callId": "c1"}), withDigest(tools[0].Digest()))
	if !errors.Is(err, problem.Conflict) || !strings.Contains(err.Error(), "tool changed") || f.count("tools/call") != 1 {
		t.Fatalf("changed = %v, calls %d", err, f.count("tools/call"))
	}

	if m, _ := meta.Load().(string); !strings.Contains(m, `"build.vel/callId":"c1"`) || !strings.Contains(m, "clientInfo") {
		t.Fatalf("meta = %s", m)
	}

	// The same digest sends it again.
	g := listing("private")
	c = connectTo(t, g)
	g2 := connectTo(t, g)
	tools, _ = g2.Tools(t.Context())
	g.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.Method == "tools/list" {
			replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "t", "title": "1", "inputSchema": map[string]any{"type": "object"}}}})

			return
		}

		replyJSON(w, r.ID, map[string]any{"content": []any{}})
	}

	if _, err := c.Call(t.Context(), "t", nil, withDigest(tools[0].Digest())); err != nil {
		t.Fatalf("same digest = %v", err)
	}

	// A legacy call carries the extra entries alone.
	s := legacyOver(func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		yield(Incoming{Result: jsontext.Value(`{"content":[]}`)}, nil)
	})
	if _, err := over(t, s).Call(t.Context(), "t", nil, withMeta(map[string]any{"build.vel/callId": "c2"})); err != nil || s.last().Meta["build.vel/callId"] != "c2" || len(s.last().Meta) != 1 {
		t.Fatalf("legacy = %v %v", err, s.last().Meta)
	}
}

func TestFormCleaned(t *testing.T) {
	// Titles and descriptions reach Answer without hidden characters; a
	// hidden character in a name or enum value, or enum labels, decline.
	var seen string
	answer := Answer(func(_ context.Context, in Input) (Reply, error) {
		b, _ := in.Form.MarshalJSON()
		seen = string(b)

		return Reply{Action: Decline}, nil
	})
	s := &scripted{}
	params := `{"message":"m","requestedSchema":{"type":"object","title":"T\u202e","properties":{"a":{"type":"string","title":"A\u200b","description":"D\u202e","enum":["x"]}}}}`
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		switch {
		case discoverModern(o, yield):
		case o.Params.(map[string]any)["inputResponses"] != nil:
			yield(Incoming{Result: jsontext.Value(`{"content":[]}`)}, nil)
		default:
			yield(Incoming{Result: jsontext.Value(`{"resultType":"input_required","inputRequests":{"k":{"method":"elicitation/create","params":` + params + `}}}`)}, nil)
		}
	}

	if _, err := over(t, s, answer).Call(t.Context(), "t", nil); err != nil || seen == "" || strings.ContainsAny(seen, "\u202e\u200b") || strings.Contains(seen, `\u202e`) {
		t.Fatalf("form = %s %v", seen, err)
	}

	// A schema ai cannot check is declined too.
	params = `{"message":"m","requestedSchema":{"type":"object","properties":{"a":{"type":"string","pattern":"("}}}}`
	seen = ""
	if _, err := over(t, s, answer).Call(t.Context(), "t", nil); err != nil || seen != "" {
		t.Fatalf("bad pattern = %s %v", seen, err)
	}

	for _, schema := range []string{`{"properties":{"a\u202e":{"type":"string"}}}`, `{"properties":{"a":{"enum":["x\u202e"]}}}`, `{"properties":{"a":{"enum":["\x"]}}}`, `{"properties":{"a":{"enum":["x"],"enumNames":["X"]}}}`} {
		if !badForm(jsontext.Value(schema)) {
			t.Errorf("badForm(%s) passed", schema)
		}
	}
}

func TestHTTPClientEdges(t *testing.T) {
	ctx := t.Context()

	// Leaving the loop of a stream cancels the request.
	gone := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "data: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/message","params":{}}`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	})
	tr := Handler(h).(*httpTransport)
	tr.bind(binding{url: testURL, cfg: DefaultClientConfig()})
	for range tr.Send(ctx, Outgoing{Method: "tools/call"}) {
		break
	}

	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the request was not cancelled")
	}

	// A listen event over 64 KiB ends the listen.
	big := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "data: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/message","params":{"x":"`+strings.Repeat("x", maxListenEvent)+`"}}`)
	})
	tr = Handler(big).(*httpTransport)
	tr.bind(binding{url: testURL, cfg: DefaultClientConfig()})
	var err error
	for _, e := range tr.Send(ctx, Outgoing{Method: "subscriptions/listen"}) {
		err = e
	}

	if err == nil || errors.Is(err, ErrClosed) {
		t.Fatalf("big event = %v", err)
	}

	// A URL not in MCPClientPrivate that reaches loopback or the metadata
	// address is refused by the app's guard.
	_, _, open := clientApp(t, nil)
	for _, raw := range []string{"https://localhost/mcp", "https://169.254.169.254/mcp", "https://127.0.0.1:8443/mcp"} {
		c, err := open(raw)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := c.Discover(ctx); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s = %v", raw, err)
		}

		c.Close()
	}
}

// flipSource is a token source that fails once fail is set.
type flipSource struct{ fail *atomic.Bool }

func (s flipSource) Resource() string { return testURL }

func (s flipSource) Token(context.Context) (config.Secret, error) {
	if s.fail.Load() {
		return config.Secret{}, errors.New("token store down")
	}

	return config.NewSecret("t1"), nil
}

func (s flipSource) Refused(context.Context, config.Secret, *http.Response) error { return nil }

func TestRelistTokenError(t *testing.T) {
	// A header mismatch whose token can no longer be read fails the call
	// and keeps no list under any key.
	var fail atomic.Bool
	f := listing("private")
	serve := f.serve
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.Method == "tools/call" {
			fail.Store(true)
		}

		serve(w, r)
	}

	c := connectTo(t, f, Token(flipSource{&fail}))
	if _, err := c.Call(t.Context(), "t", nil); err == nil || !strings.Contains(err.Error(), "token store down") || f.count("tools/list") != 0 {
		t.Fatalf("call = %v, listed %d", err, f.count("tools/list"))
	}

	if _, ok := c.sh.cache.get(tokenKey(config.Secret{}) + "\x00tools/list"); ok {
		t.Fatal("a list was kept under the anonymous key")
	}
}
