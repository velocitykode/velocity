package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/oauth"
)

// scripted is a transport whose answers a test writes; it keeps what it
// was sent.
type scripted struct {
	mu   sync.Mutex
	sent []Outgoing
	send func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool)
}

func (s *scripted) Send(ctx context.Context, o Outgoing) iter.Seq2[Incoming, error] {
	return func(yield func(Incoming, error) bool) {
		s.mu.Lock()
		s.sent = append(s.sent, o)
		s.mu.Unlock()

		s.send(ctx, o, yield)
	}
}

func (s *scripted) Close() error { return nil }

// count returns how many times method was sent.
func (s *scripted) count(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for _, o := range s.sent {
		if o.Method == method {
			n++
		}
	}

	return n
}

// last returns the last request sent.
func (s *scripted) last() Outgoing {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.sent[len(s.sent)-1]
}

// discoverModern answers server/discover as a modern server and reports whether
// o was it.
func discoverModern(o Outgoing, yield func(Incoming, error) bool) bool {
	if o.Method != "server/discover" {
		return false
	}

	yield(Incoming{Result: jsontext.Value(`{"supportedVersions":["` + Latest + `"]}`)}, nil)

	return true
}

// over returns a client of testURL over s.
func over(t *testing.T, s *scripted, opts ...ConnectOption) *Client {
	t.Helper()
	_, _, open := clientApp(t, nil)
	c, err := open(testURL, append([]ConnectOption{Over(s)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// refusedWith is a refusal of status as the HTTP transport gives it.
func refusedWith(status int) error {
	return &HTTPError{Response: &http.Response{StatusCode: status, Header: http.Header{}}}
}

// refused401 is a 401 as the HTTP transport gives it.
func refused401() error { return refusedWith(http.StatusUnauthorized) }

// listens drains a listen and returns its changes and its last error.
func listens(ctx context.Context, c *Client) ([]Change, error) {
	var out []Change
	var last error
	for ch, err := range c.Listen(ctx, Filter{Tools: true}) {
		if err != nil {
			last = err

			continue
		}

		out = append(out, ch)
	}

	return out, last
}

// isStatus reports whether err is an HTTPError of status.
func isStatus(err error, status int) bool {
	he, ok := errors.AsType[*HTTPError](err)

	return ok && he.Response.StatusCode == status
}

// failingSource gives after tokens, then fails.
type failingSource struct {
	after int
	n     atomic.Int32
}

func (s *failingSource) Resource() string { return testURL }

func (s *failingSource) Token(context.Context) (config.Secret, error) {
	if int(s.n.Add(1)) > s.after {
		return config.Secret{}, errors.New("no more tokens")
	}

	return config.NewSecret("t"), nil
}

func (s *failingSource) Refused(context.Context, config.Secret, *http.Response) error { return nil }

func TestClientListenRefused(t *testing.T) {
	ctx := t.Context()

	// The listen is refused for t1, then the source's fresh t2 listens.
	s := &scripted{}
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		switch {
		case discoverModern(o, yield):
		case o.Token.Reveal() == "t2":
			if yield(Incoming{Method: "notifications/tools/list_changed"}, nil) {
				yield(Incoming{Method: "notifications/cancelled"}, nil)
			}
		default:
			yield(Incoming{}, refused401())
		}
	}

	c := over(t, s, Token(oauth.Static(testURL, config.NewSecret("t0"))))
	if _, err := c.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	src := &countingSource{allow: true}
	c.src = src
	got, err := listens(ctx, c)
	if err != nil || len(got) != 1 || got[0].Kind != KindTool || src.refused.Load() != 1 {
		t.Fatalf("401 then listen = %v %v, refused %d", got, err, src.refused.Load())
	}

	// Refused twice: the second refusal goes to the source too, whose nil
	// leaves the HTTPError.
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if !discoverModern(o, yield) {
			yield(Incoming{}, refused401())
		}
	}

	src = &countingSource{allow: true}
	c.src = src
	before := s.count("subscriptions/listen")
	if _, err := listens(ctx, c); !isStatus(err, http.StatusUnauthorized) || src.refused.Load() != 2 || s.count("subscriptions/listen") != before+2 {
		t.Fatalf("401 twice = %v, refused %d", err, src.refused.Load())
	}

	// A source that refuses ends it with its error.
	c.src = &countingSource{}
	if _, err := listens(ctx, c); err == nil || !strings.Contains(err.Error(), "consent needed") {
		t.Fatalf("source refuses = %v", err)
	}

	// No source: the HTTPError, sent once.
	c.src = nil
	before = s.count("subscriptions/listen")
	if _, err := listens(ctx, c); !isStatus(err, http.StatusUnauthorized) || s.count("subscriptions/listen") != before+1 {
		t.Fatalf("no source = %v", err)
	}

	// A refusal after a notice is not sent again.
	s.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if !discoverModern(o, yield) && yield(Incoming{Method: "notifications/tools/list_changed"}, nil) {
			yield(Incoming{}, refused401())
		}
	}

	src = &countingSource{allow: true}
	c.src = src
	before = s.count("subscriptions/listen")
	if got, err := listens(ctx, c); len(got) != 1 || !isStatus(err, http.StatusUnauthorized) || src.refused.Load() != 0 || s.count("subscriptions/listen") != before+1 {
		t.Fatalf("after a notice = %v %v, refused %d", got, err, src.refused.Load())
	}

	// A token that fails at the listen ends it with that error.
	c.src = &failingSource{}
	if _, err := listens(ctx, c); err == nil || !strings.Contains(err.Error(), "no more tokens") {
		t.Fatalf("token error = %v", err)
	}
}

func TestClientTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Every request named hang blocks until its ctx ends: each kind of
		// request ends at Timeout.
		hang := ""
		s := &scripted{}
		s.send = func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			if o.Method != hang && discoverModern(o, yield) {
				return
			}

			<-ctx.Done()
			yield(Incoming{}, ctx.Err())
		}

		bounded := Configure(func(cfg *ClientConfig) { cfg.Timeout = time.Second })
		ctx := context.Background()

		// The probe.
		hang = "server/discover"
		if _, err := over(t, s, bounded).Discover(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("probe = %v", err)
		}

		// Call, Read, Prompt, Complete and a list.
		hang = ""
		c := over(t, s, bounded)
		for name, f := range map[string]func() error{
			"call":     func() error { _, err := c.Call(ctx, "t", nil); return err },
			"read":     func() error { _, err := c.Read(ctx, "app://a"); return err },
			"prompt":   func() error { _, err := c.Prompt(ctx, "p", nil); return err },
			"complete": func() error { _, err := c.Complete(ctx, Ref{Prompt: "p"}, "a", ""); return err },
			"list":     func() error { _, err := c.Tools(ctx); return err },
		} {
			start := time.Now()
			if err := f(); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
				t.Errorf("%s = %v after %v", name, err, time.Since(start))
			}
		}
	})
}

func TestLegacyInitTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A legacy server whose initialize never answers: the session
		// opens within Timeout, and its lock is forgotten.
		s := &scripted{}
		s.send = func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			if o.Method == "server/discover" {
				yield(Incoming{Err: &Error{Code: ErrNoMethod.Code, Message: "no"}}, nil)

				return
			}

			<-ctx.Done()
			yield(Incoming{}, ctx.Err())
		}

		c := over(t, s, Configure(func(cfg *ClientConfig) { cfg.Timeout = time.Second }))
		if _, err := c.Discover(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("initialize = %v", err)
		}

		if n := len(c.sh.sessions.opening); n != 0 {
			t.Fatalf("opening = %d", n)
		}
	})
}

// noteWrite is a server's input that calls begun as each write starts.
type noteWrite struct {
	io.WriteCloser
	begun func()
}

func (w noteWrite) Write(b []byte) (int, error) {
	w.begun()

	return w.WriteCloser.Write(b)
}

func TestStdioBounds(t *testing.T) {
	// A server that never reads its input: a send past the pipe's buffer
	// ends with its ctx, and a second write waits no longer than its own.
	c, _ := spawn(t, "stubborn", Configure(func(cfg *ClientConfig) { cfg.Grace = 10 * time.Millisecond }))
	p := c.sh.t.(*process)
	if err := p.start(); err != nil {
		t.Fatal(err)
	}

	// End the send once its line is being written: a line whose ctx ends
	// before that is not sent, and leaves the pipe free.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	p.in = noteWrite{WriteCloser: p.in, begun: cancel}

	var err error
	big := strings.Repeat("x", 4<<20)
	for _, e := range p.Send(ctx, Outgoing{Method: "tools/call", Params: map[string]any{"name": "echo", "arguments": map[string]string{"text": big}}}) {
		err = e
	}

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked write = %v", err)
	}

	short, scancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer scancel()

	if err := p.write(short, []byte("{}")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting write = %v", err)
	}

	// Once the server is gone a write is ErrClosed.
	c.Close()
	if err := p.write(t.Context(), []byte("{}")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after exit = %v", err)
	}

	// Send bounds every request but a listen by Timeout.
	c2, _ := spawn(t, "server", Configure(func(cfg *ClientConfig) { cfg.Timeout = 100 * time.Millisecond }))
	for _, e := range c2.sh.t.Send(context.Background(), Outgoing{Method: "tools/call", Params: map[string]any{"name": "slow"}}) {
		err = e
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow send = %v", err)
	}

	c2.Close()
}

func TestMarksBounded(t *testing.T) {
	// Tools with and without marks; the second list drops the marked one.
	var lists atomic.Int32
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		tools := []any{map[string]any{"name": "plain", "inputSchema": map[string]any{"type": "object"}}}
		if lists.Add(1) == 1 {
			tools = append(tools, map[string]any{"name": "marked", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"region": map[string]any{"type": "string", "x-mcp-header": "Region"}}}})
		}

		replyJSON(w, r.ID, map[string]any{"tools": tools})
	}

	c := connectTo(t, f)
	if _, err := c.Tools(t.Context()); err != nil {
		t.Fatal(err)
	}

	if len(c.marks.by) != 1 || c.marksOf("marked") == nil || c.marksOf("plain") != nil {
		t.Fatalf("marks = %v", c.marks.by)
	}

	// A copy keeps its own marks.
	cp, _ := c.WithToken(oauth.Static(testURL, config.NewSecret("other")))
	if cp.marksOf("marked") != nil {
		t.Fatalf("copy marks = %v", cp.marks.by)
	}

	// A list replaces the set.
	if _, err := c.Tools(t.Context()); err != nil || len(c.marks.by) != 0 {
		t.Fatalf("after re-list = %v %v", c.marks.by, err)
	}
}

func TestSessionLocksForgotten(t *testing.T) {
	// Many callers of one scope take its lock one at a time, and no lock
	// is left after.
	ss := newSessions(4)
	var wg sync.WaitGroup
	var held atomic.Int32
	for range 8 {
		wg.Go(func() {
			defer func() { _ = recover() }()

			unlock, _ := ss.lock(t.Context(), "a")
			if held.Add(1) != 1 {
				t.Error("two hold one scope's lock")
			}

			held.Add(-1)
			unlock()
		})
	}

	wg.Wait()
	if len(ss.opening) != 0 {
		t.Fatalf("opening = %d", len(ss.opening))
	}

	// A legacy client's session leaves no lock behind.
	c := connectTo(t, newOldServer("404"))
	if _, err := c.Discover(t.Context()); err != nil || len(c.sh.sessions.opening) != 0 {
		t.Fatalf("discover = %v, opening %d", err, len(c.sh.sessions.opening))
	}
}

func TestDiscoverPerCredential(t *testing.T) {
	// Each token's discover names its token.
	scope := "private"
	ttl := 60000
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		tok := strings.TrimPrefix(r.H.Get("Authorization"), "Bearer ")
		if tok == "bad" {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		replyJSON(w, r.ID, map[string]any{"supportedVersions": []string{Latest}, "ttlMs": ttl, "cacheScope": scope, "_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]string{"name": "for " + tok}}})
	}

	ctx := t.Context()
	a := connectTo(t, f, Token(oauth.Static(testURL, config.NewSecret("a"))))
	b, _ := a.WithToken(oauth.Static(testURL, config.NewSecret("b")))
	if si, err := a.Discover(ctx); err != nil || si.Server.Name != "for a" {
		t.Fatalf("a = %+v %v", si, err)
	}

	if si, err := b.Discover(ctx); err != nil || si.Server.Name != "for b" {
		t.Fatalf("b = %+v %v", si, err)
	}

	// Both are kept: no more requests.
	sent := f.count("server/discover")
	for _, c := range []*Client{a, b} {
		if _, err := c.Discover(ctx); err != nil || f.count("server/discover") != sent {
			t.Fatalf("cached = %v, sent %d", err, f.count("server/discover"))
		}
	}

	// A public answer is shared across tokens only with SharePublic.
	scope = "public"
	pa := connectTo(t, f, Token(oauth.Static(testURL, config.NewSecret("a"))), SharePublic())
	if _, err := pa.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	pb, _ := pa.WithToken(oauth.Static(testURL, config.NewSecret("b")))
	if si, err := pb.Discover(ctx); err != nil || si.Server.Name != "for a" {
		t.Fatalf("public = %+v %v", si, err)
	}

	// Without a ttl every Discover asks; a failure is the error.
	ttl = 0
	n := connectTo(t, f, Token(oauth.Static(testURL, config.NewSecret("a"))))
	_, _ = n.Discover(ctx)
	sent = f.count("server/discover")
	if _, err := n.Discover(ctx); err != nil || f.count("server/discover") != sent+1 {
		t.Fatalf("uncached = %v", err)
	}

	bad, _ := n.WithToken(oauth.Static(testURL, config.NewSecret("bad")))
	if _, err := bad.Discover(ctx); !isStatus(err, http.StatusInternalServerError) {
		t.Fatalf("bad = %v", err)
	}

	// A token that fails before the cache is read is the error.
	nt := connectTo(t, f, Token(oauth.Static(testURL, config.NewSecret("a"))))
	_, _ = nt.Discover(ctx)
	nt.src = &failingSource{}
	if _, err := nt.Discover(ctx); err == nil || !strings.Contains(err.Error(), "no more tokens") {
		t.Fatalf("token = %v", err)
	}
}

// pages serves a list as page says for each cursor.
func pages(page func(cursor string) map[string]any) *fake {
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		var cursor string
		_ = jsonUnquote(r.Params["cursor"], &cursor)
		replyJSON(w, r.ID, page(cursor))
	}

	return f
}

func TestListBounds(t *testing.T) {
	ctx := t.Context()

	// Bytes of items across pages past MaxResult.
	item := map[string]any{"name": strings.Repeat("n", 1000)}
	heavy := pages(func(cursor string) map[string]any {
		return map[string]any{"tools": []any{item}, "nextCursor": cursor + "c"}
	})
	if _, err := connectTo(t, heavy, Configure(func(cfg *ClientConfig) { cfg.MaxResult = 4096 })).Tools(ctx); !errors.Is(err, ErrList) || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("bytes = %v", err)
	}

	// Empty pages past MaxItems+1.
	empty := pages(func(cursor string) map[string]any {
		return map[string]any{"tools": []any{}, "nextCursor": cursor + "c"}
	})
	if _, err := connectTo(t, empty, Configure(func(cfg *ClientConfig) { cfg.MaxItems = 3 })).Tools(ctx); !errors.Is(err, ErrList) || !strings.Contains(err.Error(), "over 4 pages") || empty.count("tools/list") != 4 {
		t.Fatalf("pages = %v, sent %d", err, empty.count("tools/list"))
	}

	// A cursor over 1 KiB.
	long := pages(func(string) map[string]any {
		return map[string]any{"tools": []any{}, "nextCursor": strings.Repeat("c", maxCursor+1)}
	})
	if _, err := connectTo(t, long).Tools(ctx); !errors.Is(err, ErrList) || !strings.Contains(err.Error(), "cursor over") {
		t.Fatalf("cursor = %v", err)
	}
}

// legacyOver is a scripted legacy server whose other requests go as call
// says.
func legacyOver(call func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool)) *scripted {
	s := &scripted{}
	s.send = func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
		switch o.Method {
		case "server/discover":
			yield(Incoming{Err: &Error{Code: ErrNoMethod.Code, Message: "no"}}, nil)
		case "initialize":
			yield(Incoming{Result: jsontext.Value(`{"protocolVersion":"2025-11-25"}`), Session: "s1"}, nil)
		case "notifications/initialized":
		default:
			call(ctx, o, yield)
		}
	}

	return s
}

// answers records the answers a client posts to a server's requests.
type answers struct {
	mu  sync.Mutex
	got []string
}

// to returns the Answer of request id.
func (a *answers) to(id string) func(context.Context, any, *Error) error {
	return func(_ context.Context, _ any, err *Error) error {
		a.mu.Lock()
		defer a.mu.Unlock()

		if err != nil {
			a.got = append(a.got, fmt.Sprintf("%s:%d", id, err.Code))
		} else {
			a.got = append(a.got, id+":ok")
		}

		return nil
	}
}

// form is an elicitation request's params with one plain field.
const form = `{"message":"m","requestedSchema":{"type":"object","properties":{"a":{"type":"string"}}}}`

func TestElicitationsCounted(t *testing.T) {
	ctx := t.Context()
	var asked atomic.Int32
	answer := Answer(func(context.Context, Input) (Reply, error) {
		asked.Add(1)

		return Reply{Action: Accept, Content: jsontext.Value(`{"a":"x"}`)}, nil
	})
	two := Configure(func(cfg *ClientConfig) { cfg.MaxRounds = 2 })

	// A legacy call's stream asks three times: the third is past MaxRounds.
	rec := &answers{}
	s := legacyOver(func(_ context.Context, _ Outgoing, yield func(Incoming, error) bool) {
		for _, id := range []string{"e1", "e2", "e3"} {
			if !yield(Incoming{Method: "elicitation/create", Params: jsontext.Value(form), Answer: rec.to(id)}, nil) {
				return
			}
		}

		yield(Incoming{Result: jsontext.Value(`{"content":[]}`)}, nil)
	})
	if _, err := over(t, s, answer, two).Call(ctx, "t", nil); !errors.Is(err, ErrRounds) || strings.Join(rec.got, ",") != "e1:ok,e2:ok,e3:-32603" || asked.Load() != 2 {
		t.Fatalf("stream = %v, answers %v, asked %d", err, rec.got, asked.Load())
	}

	// Stream requests and rounds count together.
	asked.Store(0)
	rec = &answers{}
	s = legacyOver(func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if !yield(Incoming{Method: "elicitation/create", Params: jsontext.Value(form), Answer: rec.to("e1")}, nil) {
			return
		}

		yield(Incoming{Result: jsontext.Value(`{"resultType":"input_required","inputRequests":{"x":{"method":"elicitation/create","params":` + form + `},"y":{"method":"elicitation/create","params":` + form + `}}}`)}, nil)
	})
	if _, err := over(t, s, answer, two).Call(ctx, "t", nil); !errors.Is(err, ErrRounds) || asked.Load() != 2 {
		t.Fatalf("mixed = %v, asked %d", err, asked.Load())
	}

	// A modern call's stream request is not answered: -32601.
	asked.Store(0)
	rec = &answers{}
	m := &scripted{}
	m.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if !discoverModern(o, yield) && yield(Incoming{Method: "elicitation/create", Params: jsontext.Value(form), Answer: rec.to("e1")}, nil) {
			yield(Incoming{Result: jsontext.Value(`{"content":[]}`)}, nil)
		}
	}

	if _, err := over(t, m, answer).Call(ctx, "t", nil); err != nil || strings.Join(rec.got, ",") != "e1:-32601" || asked.Load() != 0 {
		t.Fatalf("modern stream = %v, answers %v, asked %d", err, rec.got, asked.Load())
	}

	// A round of more than 8 requests.
	reqs := make([]string, 9)
	for i := range reqs {
		reqs[i] = fmt.Sprintf(`"k%d":{"method":"elicitation/create","params":%s}`, i, form)
	}

	m.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		if !discoverModern(o, yield) {
			yield(Incoming{Result: jsontext.Value(`{"resultType":"input_required","inputRequests":{` + strings.Join(reqs, ",") + `}}`)}, nil)
		}
	}

	if _, err := over(t, m, answer).Call(ctx, "t", nil); !errors.Is(err, ErrRounds) || !strings.Contains(err.Error(), "over 8") || asked.Load() != 0 {
		t.Fatalf("wide round = %v, asked %d", err, asked.Load())
	}
}

func TestBadForm(t *testing.T) {
	for _, tc := range []struct {
		schema string
		bad    bool
	}{
		{`{"type":"object","properties":{"name":{"type":"string","title":"Name","description":"Your full name.","minLength":1}}}`, false},
		{`{"type":"object","properties":{"n":{"type":"integer","minimum":1},"ok":{"type":"boolean","default":true},"x":{"type":"number"}}}`, false},
		{`{"type":"object","properties":{"color":{"enum":["red",1,true,false]}}}`, false},
		{`{"type":"object","properties":{}}`, false},
		{``, true},
		{`5`, true},
		{`{"properties":5}`, true},
		{`{"properties":{"a":5}}`, true},
		{`{"properties":{"a":{"type":"object","properties":{}}}}`, true},
		{`{"properties":{"a":{"type":"array","items":{"type":"string"}}}}`, true},
		{`{"properties":{"a":{"type":["string","null"]}}}`, true},
		{`{"properties":{"a":{"title":"no type"}}}`, true},
		{`{"properties":{"a":{"enum":[{"x":1}]}}}`, true},
		{`{"properties":{"a":{"type":"string","oneOf":[]}}}`, true},
		{`{"properties":{"a":{"type":"string","$ref":"#/x"}}}`, true},
		{`{"properties":{"API_Key":{"type":"string"}}}`, true},
		{`{"properties":{"a":{"type":"string","title":"Pass-Word"}}}`, true},
		{`{"properties":{"a":{"type":"string","description":"Your s.e.c.r.e.t phrase"}}}`, true},
		{`{"properties":{"a":{"type":"string","description":"One-time code (OTP)"}}}`, true},
	} {
		if got := badForm(jsontext.Value(tc.schema)); got != tc.bad {
			t.Errorf("badForm(%s) = %v", tc.schema, got)
		}
	}

	// A form whose description names a credential is declined before
	// Answer runs.
	asked := false
	m := &scripted{}
	m.send = func(_ context.Context, o Outgoing, yield func(Incoming, error) bool) {
		switch {
		case discoverModern(o, yield):
		case o.Params.(map[string]any)["inputResponses"] != nil:
			yield(Incoming{Result: jsontext.Value(`{"content":[{"type":"text","text":"done"}]}`)}, nil)
		default:
			yield(Incoming{Result: jsontext.Value(`{"resultType":"input_required","inputRequests":{"k":{"method":"elicitation/create","params":{"message":"m","requestedSchema":{"type":"object","properties":{"a":{"type":"string","description":"Your bank PIN"}}}}}}}`)}, nil)
		}
	}

	c := over(t, m, Answer(func(context.Context, Input) (Reply, error) { asked = true; return Reply{Action: Accept}, nil }))
	if r, err := c.Call(t.Context(), "t", nil); err != nil || r.Content[0].Text != "done" || asked {
		t.Fatalf("declined = %+v %v, asked %v", r, err, asked)
	}

	if got := fmt.Sprint(m.last().Params.(map[string]any)["inputResponses"]); !strings.Contains(got, "decline") {
		t.Fatalf("answer = %s", got)
	}
}
