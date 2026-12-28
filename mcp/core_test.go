package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	_ "go.vel.build/velocity/ai" // sets aihook.Text, as the server's import of ai does
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
)

// lines is a writer many goroutines may share; it keeps what was written.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

// String returns what was written.
func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

// list returns the lines written.
func (l *lines) list() []string {
	s := strings.TrimSuffix(l.String(), "\n")
	if s == "" {
		return nil
	}

	return strings.Split(s, "\n")
}

// recorder is a sender that records the order of what happens.
type recorder struct {
	mu     sync.Mutex
	events []string
	notes  []string
	err    error
}

func (r *recorder) start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "start")
}

func (r *recorder) send(_ context.Context, b []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes = append(r.notes, string(b))

	return r.err
}

func (r *recorder) add(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

// testKeys returns a keyring with a new key.
func testKeys(t *testing.T) *crypt.Keyring {
	t.Helper()
	k, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		t.Fatal(err)
	}

	return k
}

// newTest returns a dispatcher of routes with the default settings, a key
// and a log the test reads.
func newTest(t *testing.T, routes map[string]route) (*dispatcher, *lines) {
	t.Helper()
	logs := &lines{}
	lg, err := log.NewWriter(log.Config{Format: "text", Level: "debug"}, logs)
	if err != nil {
		t.Fatal(err)
	}

	caps := func() ServerCaps {
		return ServerCaps{Tools: &ListCaps{ListChanged: true}, Resources: &ResourceCaps{Subscribe: true, ListChanged: true}, Completions: true}
	}

	return newDispatcher(DefaultConfig(), Info{Name: "srv", Version: "1.0"}, caps, routes, testKeys(t), lg), logs
}

// modernMeta is a modern _meta declaring caps.
func modernMeta(caps string) string {
	return `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":` + caps + `}`
}

// req returns the request with id, method and params, which decode must
// accept.
func req(t *testing.T, id, method, params string) message {
	t.Helper()
	m, bad := decode(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"method":%q,"params":%s}`, id, method, params))
	if bad != nil {
		t.Fatalf("decode: %v", bad)
	}

	return m
}

// modernReq returns a modern request with fields in its params.
func modernReq(t *testing.T, method, fields string) message {
	t.Helper()
	p := "{" + modernMeta(`{}`)
	if fields != "" {
		p += "," + fields
	}

	return req(t, "1", method, p+"}")
}

// result decodes a reply's result.
func result(t *testing.T, m message) map[string]jsontext.Value {
	t.Helper()
	if m.Err != nil {
		t.Fatalf("reply is an error: %v", m.Err)
	}

	var r map[string]jsontext.Value
	if err := json.Unmarshal(m.Result, &r); err != nil {
		t.Fatalf("result %s: %v", m.Result, err)
	}

	return r
}

func TestError(t *testing.T) {
	e := &Error{Code: -32602, Message: "bad"}
	if got := e.Error(); got != "mcp: -32602 bad" {
		t.Fatalf("Error = %q", got)
	}

	if !errors.Is(fmt.Errorf("x: %w", e), ErrInvalidParams) || errors.Is(e, ErrInternal) || e.Is(errors.New("x")) {
		t.Fatal("Is matched wrongly")
	}
}

func TestDecode(t *testing.T) {
	for _, c := range []struct {
		name, in string
		code     int
		id       string
		method   string
	}{
		{"request", `{"jsonrpc":"2.0","id":7,"method":"ping","params":{}}`, 0, "7", "ping"},
		{"string id kept as written", `{"jsonrpc":"2.0","id":"\u0061","method":"ping"}`, 0, `"\u0061"`, "ping"},
		{"notification", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 0, "", "notifications/initialized"},
		{"batch", ` [{"jsonrpc":"2.0","id":1,"method":"ping"}]`, -32600, "", ""},
		{"not JSON", `{"jsonrpc":`, -32700, "", ""},
		{"duplicate name", `{"jsonrpc":"2.0","id":1,"id":2,"method":"ping"}`, -32700, "", ""},
		{"bad UTF-8", "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"p\xffg\"}", -32700, "", ""},
		{"not an object", `"x"`, -32600, "", ""},
		{"no jsonrpc", `{"id":1,"method":"ping"}`, -32600, "1", "ping"},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, -32600, "", ""},
		{"fractional id", `{"jsonrpc":"2.0","id":1.5,"method":"ping"}`, -32600, "", ""},
		{"exponent id", `{"jsonrpc":"2.0","id":1e3,"method":"ping"}`, -32600, "", ""},
		{"bool id", `{"jsonrpc":"2.0","id":true,"method":"ping"}`, -32600, "", ""},
		{"long id", `{"jsonrpc":"2.0","id":"` + strings.Repeat("a", 128) + `","method":"ping"}`, -32600, "", ""},
		{"long method", `{"jsonrpc":"2.0","id":1,"method":"` + strings.Repeat("a", 129) + `"}`, -32600, "1", strings.Repeat("a", 129)},
		{"no method", `{"jsonrpc":"2.0","id":1}`, -32600, "1", ""},
		{"response", `{"jsonrpc":"2.0","id":1,"method":"x","result":{}}`, -32600, "1", "x"},
		{"error response", `{"jsonrpc":"2.0","id":1,"method":"x","error":{"code":1,"message":"m"}}`, -32600, "1", "x"},
		{"array params", `{"jsonrpc":"2.0","id":1,"method":"x","params":[]}`, -32602, "1", "x"},
		{"null params", `{"jsonrpc":"2.0","method":"x","params":null}`, -32602, "", "x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, bad := decode([]byte(c.in))
			code := 0
			if bad != nil {
				code = bad.Code
			}

			if code != c.code || string(m.ID) != c.id || m.Method != c.method {
				t.Fatalf("decode = %+v %v, want code %d id %q method %q", m, bad, c.code, c.id, c.method)
			}
		})
	}
}

func TestEncode(t *testing.T) {
	got := string(encode(errReply(jsontext.Value(`"a"`), ErrNoMethod)))
	if got != `{"jsonrpc":"2.0","id":"a","error":{"code":-32601,"message":"method not found"}}` {
		t.Fatalf("encode = %s", got)
	}

	// An id that could not be read is null.
	if got := string(encode(errReply(nil, ErrParse))); got != `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}` {
		t.Fatalf("encode without id = %s", got)
	}

	// The id goes back byte for byte.
	if got := string(encode(message{ID: jsontext.Value(`"\u0061"`), Result: jsontext.Value(`{}`)})); got != `{"jsonrpc":"2.0","id":"\u0061","result":{}}` {
		t.Fatalf("encode = %s", got)
	}

	// A notification has no id.
	if got := string(encode(message{Method: "notifications/progress", Params: jsontext.Value(`{}`)})); got != `{"jsonrpc":"2.0","method":"notifications/progress","params":{}}` {
		t.Fatalf("encode notification = %s", got)
	}
}

func TestIDKey(t *testing.T) {
	if idKey(jsontext.Value(`"\u0061"`)) != idKey(jsontext.Value(`"a"`)) || idKey(jsontext.Value(`1`)) == idKey(jsontext.Value(`"1"`)) {
		t.Fatal("idKey does not match ids by value")
	}

	// Integers past 2^53 stay apart.
	if idKey(jsontext.Value(`9007199254740993`)) == idKey(jsontext.Value(`9007199254740992`)) {
		t.Fatal("idKey rounds large integers")
	}
}

func TestMetaOf(t *testing.T) {
	// Nil params and params without _meta.
	if m, bad := metaOf(nil); bad != nil || m.modern {
		t.Fatalf("metaOf(nil) = %+v, %v", m, bad)
	}

	m, bad := metaOf(jsontext.Value(`{"name":"deploy","requestState":"s","inputResponses":{"a":{}}}`))
	if bad != nil || m.name != "deploy" || m.target("tools/call") != "deploy" || m.state != "s" || string(m.answers) != `{"a":{}}` {
		t.Fatalf("metaOf = %+v, %v", m, bad)
	}

	if m, _ := metaOf(jsontext.Value(`{"uri":"a://b"}`)); m.target("") != "a://b" {
		t.Fatalf("target = %q", m.target(""))
	}

	// Bad parts.
	for _, p := range []string{`{"name":5}`, `{"_meta":{"progressToken":true}}`, `{"_meta":{"progressToken":1.5}}`, `{"_meta":{"io.modelcontextprotocol/protocolVersion":5}}`} {
		if _, bad := metaOf(jsontext.Value(p)); bad == nil || bad.Code != -32602 {
			t.Fatalf("metaOf(%s) = %v, want -32602", p, bad)
		}
	}

	// A full _meta.
	m, bad = metaOf(jsontext.Value(`{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"c","title":"C","version":"2","description":"d","websiteUrl":"https://c"},"io.modelcontextprotocol/clientCapabilities":{"elicitation":{}},"progressToken":"p","traceparent":"tp","tracestate":"ts"}}`))
	want := Info{Name: "c", Title: "C", Version: "2", Description: "d", Website: "https://c"}
	if bad != nil || !m.modern || m.version != Latest || m.client != want || !m.hasCaps || m.caps != (ClientCaps{Form: true}) || string(m.progress) != `"p"` || m.traceparent != "tp" || m.tracestate != "ts" {
		t.Fatalf("metaOf = %+v, %v", m, bad)
	}

	// Elicitation modes.
	for caps, want := range map[string]ClientCaps{`{}`: {}, `{"elicitation":{"url":{}}}`: {URL: true}, `{"elicitation":{"form":{},"url":{}}}`: {Form: true, URL: true}} {
		m, _ := metaOf(jsontext.Value(`{"_meta":{"io.modelcontextprotocol/clientCapabilities":` + caps + `}}`))
		if m.caps != want || !m.hasCaps || m.modern {
			t.Fatalf("caps %s = %+v", caps, m)
		}
	}
}

func TestVersionOf(t *testing.T) {
	type out struct {
		version string
		legacy  bool
		code    int
	}

	modernOK := meta{modern: true, version: Latest, hasCaps: true}
	for _, c := range []struct {
		name     string
		m        meta
		method   string
		hint     era
		legacyOn bool
		want     out
	}{
		{"modern", modernOK, "tools/list", "", true, out{Latest, false, 0}},
		{"modern ignores the hint", modernOK, "tools/list", "2025-11-25", true, out{Latest, false, 0}},
		{"unknown version", meta{modern: true, version: "1900-01-01", hasCaps: true}, "x", "", true, out{"", false, -32022}},
		{"legacy version in _meta", meta{modern: true, version: "2025-11-25", hasCaps: true}, "x", "", true, out{"", false, -32022}},
		{"no capabilities", meta{modern: true, version: Latest}, "x", "", true, out{"", false, -32602}},
		{"initialize without version", meta{}, "initialize", "", true, out{"", false, -32602}},
		{"initialize while legacy is off", meta{initVersion: "2025-06-18"}, "initialize", "", false, out{"", false, -32022}},
		{"initialize known", meta{initVersion: "2025-06-18"}, "initialize", "", true, out{"2025-06-18", true, 0}},
		{"initialize newer", meta{initVersion: Latest}, "initialize", "", true, out{"2025-11-25", true, 0}},
		{"legacy hint", meta{}, "tools/list", "2025-06-18", true, out{"2025-06-18", true, 0}},
		{"legacy hint while off", meta{}, "tools/list", "2025-06-18", false, out{"", false, -32022}},
		{"unknown hint", meta{}, "tools/list", "1900-01-01", true, out{"", false, -32022}},
		{"modern hint without _meta", meta{}, "tools/list", Latest, true, out{"", false, -32602}},
		{"nothing", meta{}, "tools/list", "", true, out{"", false, -32602}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, l, bad := versionOf(c.m, c.method, c.hint, c.legacyOn)
			got := out{v, l, 0}
			if bad != nil {
				got.code = bad.Code
			}

			if got != c.want {
				t.Fatalf("versionOf = %+v, want %+v", got, c.want)
			}
		})
	}

	// The version error names what is supported and what was asked.
	if got := string(versionError("x").Data); got != `{"supported":["2026-07-28"],"requested":"x"}` {
		t.Fatalf("data = %s", got)
	}
}

func TestCapsOf(t *testing.T) {
	c := ServerCaps{Tools: &ListCaps{ListChanged: true}, Prompts: &ListCaps{ListChanged: true}, Resources: &ResourceCaps{Subscribe: true, ListChanged: true}, Completions: true}
	for _, l := range []struct {
		legacy bool
		want   string
	}{
		{false, `{"tools":{"listChanged":true},"prompts":{"listChanged":true},"resources":{"subscribe":true,"listChanged":true},"completions":{}}`},
		{true, `{"tools":{},"prompts":{},"resources":{},"completions":{}}`},
	} {
		if b, _ := json.Marshal(capsOf(c, l.legacy)); string(b) != l.want {
			t.Fatalf("capsOf legacy %v = %s", l.legacy, b)
		}
	}

	if b, _ := json.Marshal(capsOf(ServerCaps{}, false)); string(b) != `{}` {
		t.Fatalf("no caps = %s", b)
	}
}

func TestToWire(t *testing.T) {
	fields := &problem.Fields{List: []problem.Field{{Path: []string{"name"}, Detail: "is required"}}}
	for _, c := range []struct {
		name   string
		err    error
		legacy bool
		code   int
		text   string
		status int
		log    bool
	}{
		{"invalid params", invalid("unknown tool: x"), false, -32602, "unknown tool: x", 400, false},
		{"wrapped", fmt.Errorf("w: %w", ErrNoMethod), false, -32601, "method not found", 404, false},
		{"no method, legacy", ErrNoMethod, true, -32601, "method not found", 200, false},
		{"capability passes", ErrNeedsCapability, false, -32021, "missing required client capability", 400, false},
		{"header mismatch is the framework's", ErrHeaderMismatch, false, -32603, "internal error", 200, true},
		{"version is the framework's", ErrVersion, false, -32603, "internal error", 200, true},
		{"reserved", &Error{Code: -32050, Message: "x"}, false, -32603, "internal error", 200, true},
		{"reserved low end", &Error{Code: -32099, Message: "x"}, false, -32603, "internal error", 200, true},
		{"below reserved", &Error{Code: -32100, Message: "x"}, false, -32100, "x", 200, false},
		{"app code", &Error{Code: 7, Message: "x"}, false, 7, "x", 200, false},
		{"timeout", fmt.Errorf("w: %w", context.DeadlineExceeded), false, -32603, "request timed out", 200, false},
		{"canceled", context.Canceled, false, -32603, "request canceled", 200, false},
		{"invalid", fmt.Errorf("w: %w", problem.New(problem.Invalid, "bad region")), false, -32602, "bad region", 400, false},
		{"fields", fields, false, -32602, fields.Error(), 400, false},
		{"not found", problem.New(problem.NotFound, "no app"), false, -32602, "no app", 400, false},
		{"unauthenticated", problem.New(problem.Unauthenticated, "who"), false, -32603, "who", 401, false},
		{"forbidden", &auth.ScopeError{Missing: []string{"a"}, Need: []string{"a"}}, false, -32603, "auth: insufficient scope", 403, false},
		{"rate limited", problem.New(problem.TooManyRequests, "web: over the rate limit"), false, -32603, "rate limited", 429, true},
		{"limited", &limited{wait: 1500 * time.Millisecond, err: errors.New("limiter text")}, false, -32603, "rate limited", 429, true},
		{"long text", problem.New(problem.Invalid, strings.Repeat("é", 200)), false, -32602, strings.Repeat("é", 128) + "...", 400, false},
		{"other class", problem.New(problem.Conflict, "secret"), false, -32603, "internal error", 200, true},
		{"plain", errors.New("secret"), false, -32603, "internal error", 200, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, status, logIt := toWire(c.err, c.legacy)
			if e.Code != c.code || e.Message != c.text || status != c.status || logIt != c.log {
				t.Fatalf("toWire = %v %d %v, want %d %q %d %v", e, status, logIt, c.code, c.text, c.status, c.log)
			}
		})
	}
}

func TestLimited(t *testing.T) {
	l := &limited{wait: 1500 * time.Millisecond, err: errors.New("limiter text")}
	e, _, _ := toWire(fmt.Errorf("gate: %w", l), false)
	if string(e.Data) != `{"retryAfter":2}` || strings.Contains(e.Message, "limiter") {
		t.Fatalf("toWire = %+v", e)
	}

	if !strings.Contains(l.Error(), "limiter text") || !errors.Is(l, l.err) {
		t.Fatalf("Error = %q", l.Error())
	}

	if retryAfter(-time.Second) != 0 || retryAfter(time.Second) != 1 {
		t.Fatal("retryAfter rounds wrongly")
	}
}

func TestSpanText(t *testing.T) {
	if got := spanText("dep\nloy\x00"); got != "dep?loy?" {
		t.Fatalf("spanText = %q", got)
	}

	long := spanText(strings.Repeat("a", 255) + "é" + strings.Repeat("b", 1<<20))
	if long != strings.Repeat("a", 255)+"..." {
		t.Fatalf("spanText of a long name = %d bytes", len(long))
	}
}

func TestHasEnvelope(t *testing.T) {
	if hasEnvelope([]byte(`{"x":{"_meta":1,"resultType":"y"},"z":[1]}`)) || !hasEnvelope([]byte(`{"x":[{}],"_meta":{}}`)) {
		t.Fatal("hasEnvelope looks past the top level, or misses a member")
	}
}

func TestConfig(t *testing.T) {
	// The defaults pass.
	cfg := DefaultConfig()
	if err := check(cfg); err != nil {
		t.Fatal(err)
	}

	if !cfg.Legacy || cfg.MaxMessage != 1<<20 || cfg.PageSize != 100 || cfg.StateTTL != 10*time.Minute || cfg.Grace != 5*time.Second {
		t.Fatalf("DefaultConfig = %+v", cfg)
	}

	// Each bad value is named.
	bad := Config{Rate: -1, PageSize: 1001, StateTTL: time.Second, ApproveTTL: 721 * time.Hour, ListTTL: -1, Grace: -1}
	err := check(bad)
	for _, f := range []string{"MaxMessage", "MaxInFlight", "MaxListens", "MaxResult", "MaxStreams", "MaxPerUser", "Buffer", "Rate", "PageSize", "MaxWaiting", "StateTTL", "ApproveTTL", "Timeout", "Heartbeat", "Write", "ListenAge", "ListTTL", "Grace"} {
		if err == nil || !strings.Contains(err.Error(), f) {
			t.Fatalf("check does not name %s: %v", f, err)
		}
	}

	// The client defaults.
	cc := DefaultClientConfig()
	if cc.MaxResult != MaxReply || cc.MaxRounds != 8 || cc.MaxCache != 32<<20 || cc.Private != nil {
		t.Fatalf("DefaultClientConfig = %+v", cc)
	}
}

func TestCallerOf(t *testing.T) {
	if got := callerOf(t.Context()); got != "\x00\x00\x00\x00" {
		t.Fatalf("callerOf with no one = %q", got)
	}

	ctx := authctx.With(t.Context(), "u1", auth.Caller{Kind: auth.KindAgent, ID: "a", For: "u1", Via: "apikey:K"}, nil)
	if got := callerOf(ctx); got != "u1\x00agent\x00a\x00u1\x00apikey:K" {
		t.Fatalf("callerOf = %q", got)
	}
}

func TestPage(t *testing.T) {
	type item struct {
		n   string
		pos uint64
	}

	posOf := func(i item) uint64 { return i.pos }
	names := func(is []item) string {
		var s []string
		for _, i := range is {
			s = append(s, i.n)
		}

		return strings.Join(s, ",")
	}

	items := []item{{"a", 1}, {"b", 2}, {"c", 3}, {"d", 4}, {"e", 5}}

	// Empty, whole and paged lists.
	if got, next, err := page([]item(nil), posOf, "", 2); len(got) != 0 || next != "" || err != nil {
		t.Fatalf("empty = %v %q %v", got, next, err)
	}

	if got, next, _ := page(items, posOf, "", 10); names(got) != "a,b,c,d,e" || next != "" {
		t.Fatalf("whole = %v %q", got, next)
	}

	got, next, _ := page(items, posOf, "", 2)
	if names(got) != "a,b" || next == "" {
		t.Fatalf("first = %v %q", got, next)
	}

	// b is removed and f added: the next page starts after b's position.
	later := []item{{"a", 1}, {"c", 3}, {"d", 4}, {"e", 5}, {"f", 6}}
	got, next, _ = page(later, posOf, next, 2)
	if names(got) != "c,d" || next == "" {
		t.Fatalf("second = %v %q", got, next)
	}

	got, next, _ = page(later, posOf, next, 2)
	if names(got) != "e,f" || next != "" {
		t.Fatalf("last = %v %q", got, next)
	}

	// The page appends to no caller's slice.
	got, _, _ = page(items, posOf, "", 2)
	_ = append(got, item{"x", 9})
	if items[2].n != "c" {
		t.Fatal("page result shares capacity with items")
	}

	// A cursor past every item gives an empty last page.
	_, past, _ := page(items, posOf, "", 4)
	got, next, _ = page(items[:4], posOf, past, 2)
	if len(got) != 0 || next != "" {
		t.Fatalf("past = %v %q", got, next)
	}

	// Bad cursors.
	for _, c := range []string{"!!", "AAAA"} {
		if _, _, err := page(items, posOf, c, 2); !errors.Is(err, ErrInvalidParams) {
			t.Fatalf("cursor %q = %v", c, err)
		}
	}
}

func TestProgress(t *testing.T) {
	// Outside a request, and without a token, nothing is sent.
	if err := Progress(t.Context(), 1, 2, ""); err != nil {
		t.Fatal(err)
	}

	r := &recorder{}
	x := &exchange{out: r}
	ctx := context.WithValue(t.Context(), exchangeKey{}, x)
	if err := Progress(ctx, 1, 2, ""); err != nil || len(r.notes) != 0 {
		t.Fatalf("no token: %v %v", err, r.notes)
	}

	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		x := &exchange{out: r, token: jsontext.Value(`"p"`)}
		ctx := context.WithValue(t.Context(), exchangeKey{}, x)

		// The first notice goes; one that does not grow, or comes too soon,
		// does not, unless it reaches the total.
		steps := []struct {
			wait        time.Duration
			done, total float64
			sent        bool
		}{
			{0, 1, 10, true},
			{50 * time.Millisecond, 1, 10, false},
			{0, 2, 10, false},
			{20 * time.Millisecond, 10, 10, true},
			{200 * time.Millisecond, 11, 0, true},
			{50 * time.Millisecond, 12, 0, false},
		}
		for i, s := range steps {
			time.Sleep(s.wait)
			before := len(r.notes)
			if err := Progress(ctx, s.done, s.total, "step"); err != nil {
				t.Fatal(err)
			}

			if (len(r.notes) > before) != s.sent {
				t.Fatalf("step %d: sent %v, want %v", i, len(r.notes) > before, s.sent)
			}
		}

		if r.notes[0] != `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"p","progress":1,"total":10,"message":"step"}}` {
			t.Fatalf("notice = %s", r.notes[0])
		}

		if r.notes[2] != `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"p","progress":11,"message":"step"}}` {
			t.Fatalf("notice without total = %s", r.notes[2])
		}

		// A long text is cut.
		time.Sleep(time.Second)
		_ = Progress(ctx, 50, 0, strings.Repeat("x", 1000))
		if n := r.notes[len(r.notes)-1]; !strings.Contains(n, `"message":"`+strings.Repeat("x", 256)+`..."`) {
			t.Fatalf("long notice = %d bytes", len(n))
		}

		// A number JSON cannot hold, and a failed send, are errors.
		time.Sleep(time.Second)
		if err := Progress(ctx, math.Inf(1), 0, ""); err == nil {
			t.Fatal("Progress(Inf) did not fail")
		}

		r.err = errors.New("gone")
		if err := Progress(ctx, 100, 0, ""); !errors.Is(err, r.err) {
			t.Fatalf("Progress = %v", err)
		}

		// After the reply, nothing.
		x.decide()
		time.Sleep(time.Second)
		n := len(r.notes)
		if err := Progress(ctx, 200, 0, ""); err != nil || len(r.notes) != n {
			t.Fatal("Progress sent after the reply")
		}
	})
}

func TestRequestOf(t *testing.T) {
	if _, ok := RequestOf(t.Context()); ok {
		t.Fatal("RequestOf outside a handler")
	}

	if a, d := roundOf(t.Context()); a != nil || d != nil {
		t.Fatal("roundOf outside a handler")
	}
}

// TestDigestNumbers checks integers that differ past float64 precision
// never share a digest, while 1.0 and 1, member order and the round's own
// members do not count.
func TestDigestNumbers(t *testing.T) {
	big := digestOf(jsontext.Value(`{"n":9007199254740992}`))
	if bytes.Equal(big, digestOf(jsontext.Value(`{"n":9007199254740993}`))) {
		t.Error("2^53 and 2^53+1 share a digest")
	}

	if !bytes.Equal(digestOf(jsontext.Value(`{"n":1.0}`)), digestOf(jsontext.Value(`{"n":1}`))) {
		t.Error("1.0 and 1 differ")
	}

	if !bytes.Equal(digestOf(jsontext.Value(`{"a":1,"b":2}`)), digestOf(jsontext.Value(`{"b":2,"requestState":"x","a":1}`))) {
		t.Error("order or requestState changed the digest")
	}
}
