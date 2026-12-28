package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/problem"
)

// ctxKey is a test context key.
type ctxKey struct{}

// fixed returns a handler that answers v.
func fixed(v any) handler {
	return func(context.Context, jsontext.Value) (any, error) { return v, nil }
}

// failing returns a handler that fails with err.
func failing(err error) handler {
	return func(context.Context, jsontext.Value) (any, error) { return nil, err }
}

func TestServeRefusals(t *testing.T) {
	d, _ := newTest(t, map[string]route{"tools/list": {run: fixed(struct{}{})}})
	r := &recorder{}

	// A notification gets no reply.
	n, _ := decode([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if _, status, ok := d.serve(t.Context(), n, "", r); ok || status != 202 {
		t.Fatalf("notification = %d %v", status, ok)
	}

	for _, c := range []struct {
		name   string
		m      message
		hint   era
		code   int
		status int
	}{
		{"bad params", req(t, "1", "tools/list", `{"name":1}`), "", -32602, 400},
		{"no _meta", req(t, "1", "tools/list", `{}`), "", -32602, 400},
		{"bad version", req(t, "1", "tools/list", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"1"}}`), "", -32022, 400},
		{"unknown method", modernReq(t, "nope", ""), "", -32601, 404},
		{"unknown method, legacy", req(t, "1", "nope", `{}`), "2025-11-25", -32601, 200},
		{"discover on legacy", req(t, "1", "server/discover", `{}`), "2025-11-25", -32601, 200},
		{"initialize on modern", modernReq(t, "initialize", ""), "", -32601, 404},
	} {
		t.Run(c.name, func(t *testing.T) {
			reply, status, ok := d.serve(t.Context(), c.m, c.hint, r)
			if !ok || reply.Err == nil || reply.Err.Code != c.code || status != c.status || string(reply.ID) != "1" {
				t.Fatalf("serve = %+v %d %v", reply, status, ok)
			}
		})
	}

	if len(r.events) != 0 {
		t.Fatalf("a refused request started: %v", r.events)
	}
}

func TestServeBuiltins(t *testing.T) {
	d, _ := newTest(t, nil)
	d.cfg.Instructions = "use it"

	// server/discover.
	reply, status, _ := d.serve(t.Context(), modernReq(t, "server/discover", ""), "", &recorder{})
	want := `{"resultType":"complete","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"srv","version":"1.0"}},"supportedVersions":["2026-07-28"],"capabilities":{"tools":{"listChanged":true},"resources":{"subscribe":true,"listChanged":true},"completions":{}},"instructions":"use it","ttlMs":3600000,"cacheScope":"public"}`
	if string(reply.Result) != want || status != 200 {
		t.Fatalf("discover = %d %s", status, reply.Result)
	}

	// A legacy initialize, without a session.
	reply, _, _ = d.serve(t.Context(), req(t, `"i"`, "initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"old","version":"1"}}`), "", &recorder{})
	want = `{"resultType":"complete","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"srv","version":"1.0"}},"protocolVersion":"2025-06-18","capabilities":{"tools":{},"resources":{},"completions":{}},"serverInfo":{"name":"srv","version":"1.0"},"instructions":"use it"}`
	if string(reply.Result) != want || string(reply.ID) != `"i"` {
		t.Fatalf("initialize = %s", reply.Result)
	}

	// ping, in both eras, answers an empty result.
	for _, m := range []message{modernReq(t, "ping", ""), req(t, "1", "ping", `{}`)} {
		reply, _, _ = d.serve(t.Context(), m, "2025-11-25", &recorder{})
		if string(reply.Result) != `{"resultType":"complete","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"srv","version":"1.0"}}}` {
			t.Fatalf("ping = %s", reply.Result)
		}
	}

	// With no capabilities declared.
	d = newDispatcher(DefaultConfig(), Info{Name: "s"}, nil, nil, nil, d.log)
	reply, _, _ = d.serve(t.Context(), modernReq(t, "server/discover", ""), "", &recorder{})
	if r := result(t, reply); string(r["capabilities"]) != `{}` {
		t.Fatalf("capabilities = %s", r["capabilities"])
	}
}

func TestServeGate(t *testing.T) {
	r := &recorder{}
	var got Request
	d, _ := newTest(t, map[string]route{
		"tools/call": {
			gate: func(ctx context.Context, params jsontext.Value) (context.Context, error) {
				r.add("gate")

				return context.WithValue(ctx, ctxKey{}, "gated"), nil
			},
			run: func(ctx context.Context, params jsontext.Value) (any, error) {
				r.add("run " + ctx.Value(ctxKey{}).(string))
				got, _ = RequestOf(ctx)

				return map[string]string{"b": "2", "a": "1"}, nil
			},
		},
		"refused": {
			gate: func(context.Context, jsontext.Value) (context.Context, error) {
				return nil, &auth.ScopeError{Missing: []string{"deploy"}, Need: []string{"deploy"}}
			},
			run: fixed(struct{}{}),
		},
	})

	// The gate runs, then start, then the handler.
	m := req(t, `"x"`, "tools/call", `{`+modernMeta(`{"elicitation":{}}`)+`,"name":"deploy"}`)
	reply, status, _ := d.serve(t.Context(), m, "", r)
	if strings.Join(r.events, ",") != "gate,start,run gated" || status != 200 {
		t.Fatalf("order = %v, status %d", r.events, status)
	}

	if !strings.HasSuffix(string(reply.Result), `,"a":"1","b":"2"}`) {
		t.Fatalf("result = %s", reply.Result)
	}

	want := Request{ID: `"x"`, Method: "tools/call", Version: Latest, Caps: ClientCaps{Form: true}}
	if got != want {
		t.Fatalf("RequestOf = %+v", got)
	}

	// A refusing gate answers before anything starts.
	r = &recorder{}
	reply, status, _ = d.serve(t.Context(), modernReq(t, "refused", ""), "", r)
	if status != 403 || reply.Err.Code != -32603 || len(r.events) != 0 {
		t.Fatalf("refused = %d %v %v", status, reply.Err, r.events)
	}
}

func TestServeFailures(t *testing.T) {
	big := strings.Repeat("a", MaxReply)
	d, logs := newTest(t, map[string]route{
		"panic":     {run: func(context.Context, jsontext.Value) (any, error) { panic("boom") }},
		"bad data":  {run: failing(&Error{Code: 1, Message: "m", Data: jsontext.Value(`{`)})},
		"data":      {run: failing(&Error{Code: 1, Message: "m", Data: jsontext.Value(`{"k":1}`)})},
		"secret":    {run: failing(errors.New("db password wrong"))},
		"string":    {run: fixed("text")},
		"chan":      {run: fixed(make(chan int))},
		"big":       {run: fixed(map[string]string{"t": big})},
		"not found": {run: failing(problem.New(problem.NotFound, "no app x"))},
		"encode":    {run: fixed(panicky{})},
		"huge data": {run: failing(&Error{Code: 1, Message: "m", Data: jsontext.Value(`"` + big + `"`)})},
		"meta":      {run: fixed(map[string]int{"a": 1, "_meta": 2})},
		"type":      {run: fixed(map[string]string{"resultType": "bogus"})},
	})

	for _, c := range []struct {
		method, msg string
		code        int
		data        string
		logged      string
	}{
		{"panic", "internal error", -32603, "", "panicked: boom"},
		{"bad data", "internal error", -32603, "", "error=\"mcp: 1 m\""},
		{"data", "m", 1, `{"k":1}`, ""},
		{"secret", "internal error", -32603, "", "db password wrong"},
		{"string", "internal error", -32603, "", "not an object"},
		{"chan", "internal error", -32603, "", "chan"},
		{"big", "internal error", -32603, "", "over MaxReply"},
		{"not found", "no app x", -32602, "", ""},
		{"encode", "internal error", -32603, "", "encoding panicked: boom"},
		{"huge data", "internal error", -32603, "", "error=\"mcp: 1 m\""},
		{"meta", "internal error", -32603, "", "holds resultType or _meta"},
		{"type", "internal error", -32603, "", "holds resultType or _meta"},
	} {
		t.Run(c.method, func(t *testing.T) {
			before := logs.String()
			reply, _, _ := d.serve(t.Context(), modernReq(t, c.method, ""), "", &recorder{})
			if reply.Err == nil || reply.Err.Code != c.code || reply.Err.Message != c.msg || string(reply.Err.Data) != c.data {
				t.Fatalf("reply = %+v", reply.Err)
			}

			added := strings.TrimPrefix(logs.String(), before)
			if c.logged == "" && added != "" || !strings.Contains(added, c.logged) {
				t.Fatalf("log = %q, want %q", added, c.logged)
			}
		})
	}

	// The secret never reaches the client.
	reply, _, _ := d.serve(t.Context(), modernReq(t, "secret", ""), "", &recorder{})
	if strings.Contains(string(encode(reply)), "password") {
		t.Fatal("an error's text reached the client")
	}
}

func TestServeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wait := func(ctx context.Context, _ jsontext.Value) (any, error) {
			if _, ok := ctx.Deadline(); !ok {
				return map[string]bool{"unbounded": true}, nil
			}

			<-ctx.Done()

			return nil, ctx.Err()
		}

		d, _ := newTest(t, map[string]route{"slow": {run: wait}, "subscriptions/listen": {run: wait, listen: true}})
		d.cfg.Timeout = time.Second

		// A request is bounded by Timeout.
		start := time.Now()
		reply, _, _ := d.serve(t.Context(), modernReq(t, "slow", ""), "", &recorder{})
		if reply.Err == nil || reply.Err.Message != "request timed out" || time.Since(start) != time.Second {
			t.Fatalf("slow = %+v after %v", reply.Err, time.Since(start))
		}

		// A listen is not.
		reply, _, _ = d.serve(t.Context(), modernReq(t, "subscriptions/listen", ""), "", &recorder{})
		if r := result(t, reply); string(r["unbounded"]) != "true" {
			t.Fatalf("listen = %s", reply.Result)
		}
	})
}

func TestServeProgress(t *testing.T) {
	var after context.Context
	d, _ := newTest(t, map[string]route{"tools/call": {run: func(ctx context.Context, _ jsontext.Value) (any, error) {
		after = ctx

		return struct{}{}, Progress(ctx, 1, 2, "half")
	}}})

	r := &recorder{}
	m := req(t, "1", "tools/call", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"progressToken":7},"name":"t"}`)
	if reply, _, _ := d.serve(t.Context(), m, "", r); reply.Err != nil {
		t.Fatal(reply.Err)
	}

	if len(r.notes) != 1 || !strings.Contains(r.notes[0], `"progressToken":7,"progress":1,"total":2,"message":"half"`) {
		t.Fatalf("notes = %v", r.notes)
	}

	// Nothing goes once the reply is decided.
	if err := Progress(after, 2, 2, ""); err != nil || len(r.notes) != 1 {
		t.Fatalf("progress after the reply: %v %v", err, r.notes)
	}
}

// inputRoutes returns routes whose handlers ask once, then answer with
// the round they got.
func inputRoutes(requests map[string]inputRequest, data []byte) map[string]route {
	ask := func(ctx context.Context, _ jsontext.Value) (any, error) {
		answers, got := roundOf(ctx)
		if answers == nil && got == nil {
			return nil, askInput(requests, data)
		}

		return map[string]any{"answers": answers, "data": string(got)}, nil
	}

	return map[string]route{
		"tools/call":  {run: ask, input: true},
		"prompts/get": {run: ask, input: true},
		"tools/list":  {run: ask},
	}
}

// formAsk is one form question.
var formAsk = map[string]inputRequest{"region": {Method: "elicitation/create", Params: jsontext.Value(`{"mode":"form","message":"Which region?","requestedSchema":{"type":"object"}}`)}}

func TestInputRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := newTest(t, inputRoutes(formAsk, []byte("round 1")))
		ctx := authctx.With(t.Context(), "u1", auth.Caller{Kind: auth.KindUser, ID: "u1"}, nil)
		formCaps := `{"elicitation":{"form":{}}}`

		// The first try asks.
		first := req(t, "1", "tools/call", `{`+modernMeta(formCaps)+`,"name":"deploy","arguments":{"app":"a","n":1.0}}`)
		reply, status, _ := d.serve(ctx, first, "", &recorder{})
		r := result(t, reply)
		if status != 200 || string(r["resultType"]) != `"input_required"` || string(r["inputRequests"]) != `{"region":{"method":"elicitation/create","params":{"mode":"form","message":"Which region?","requestedSchema":{"type":"object"}}}}` {
			t.Fatalf("first = %d %s", status, reply.Result)
		}

		if _, ok := r["_meta"]; !ok {
			t.Fatal("input_required result lacks _meta")
		}

		var state string
		_ = json.Unmarshal(r["requestState"], &state)

		// retry sends params with the state and the answers.
		retry := func(ctx context.Context, method, args, st, answers string) message {
			p := `{` + modernMeta(formCaps) + `,"name":"deploy","arguments":` + args + `,"requestState":` + st
			if answers != "" {
				p += `,"inputResponses":` + answers
			}

			reply, _, _ := d.serve(ctx, req(t, "2", method, p+"}"), "", &recorder{})

			return reply
		}

		quoted := func(s string) string { b, _ := json.Marshal(s); return string(b) }

		// The retry gets the answers and the data, with the arguments
		// written another way and a new _meta.
		reply = retry(ctx, "tools/call", `{"n":1,"app":"a"}`, quoted(state), `{"region":{"action":"accept","content":{"r":"eu"}}}`)
		r = result(t, reply)
		if string(r["answers"]) != `{"region":{"action":"accept","content":{"r":"eu"}}}` || string(r["data"]) != `"round 1"` {
			t.Fatalf("retry = %s", reply.Result)
		}

		// Without answers the round still opens.
		if r := result(t, retry(ctx, "tools/call", `{"app":"a","n":1}`, quoted(state), "")); string(r["data"]) != `"round 1"` || string(r["answers"]) != "{}" {
			t.Fatalf("retry without answers = %v", r)
		}

		// A state on a route that cannot ask is ignored.
		if reply := retry(ctx, "tools/list", `{}`, quoted(state), ""); reply.Err == nil || reply.Err.Code != -32603 {
			t.Fatalf("tools/list = %+v", reply)
		}

		// Every broken binding is refused the same way.
		other := authctx.With(t.Context(), "u2", auth.Caller{Kind: auth.KindUser, ID: "u2"}, nil)
		tampered := []byte(state)
		tampered[len(tampered)/2] ^= 1
		for name, got := range map[string]message{
			"other caller":   retry(other, "tools/call", `{"app":"a","n":1}`, quoted(state), ""),
			"other method":   retry(ctx, "prompts/get", `{"app":"a","n":1}`, quoted(state), ""),
			"other params":   retry(ctx, "tools/call", `{"app":"b","n":1}`, quoted(state), ""),
			"tampered":       retry(ctx, "tools/call", `{"app":"a","n":1}`, quoted(string(tampered)), ""),
			"over 16 KiB":    retry(ctx, "tools/call", `{"app":"a","n":1}`, quoted(strings.Repeat("a", maxState+1)), ""),
			"answers broken": retry(ctx, "tools/call", `{"app":"a","n":1}`, quoted(state), `[]`),
		} {
			want := "invalid request state"
			if name == "answers broken" {
				want = "inputResponses must be an object"
			}

			if got.Err == nil || got.Err.Code != -32602 || got.Err.Message != want {
				t.Fatalf("%s = %+v", name, got)
			}
		}

		// A state sealed with the key that holds no JSON is refused.
		junk, _ := d.keys.Encrypt(purposeState, []byte("junk"))
		if got := retry(ctx, "tools/call", `{"app":"a","n":1}`, quoted(junk), ""); got.Err == nil || got.Err.Message != "invalid request state" {
			t.Fatalf("junk = %+v", got)
		}

		// An expired state is refused.
		time.Sleep(d.cfg.StateTTL)
		if got := retry(ctx, "tools/call", `{"app":"a","n":1}`, quoted(state), ""); got.Err == nil || got.Err.Message != "invalid request state" {
			t.Fatalf("expired = %+v", got)
		}

		// A server without the key cannot open one.
		d.keys = nil
		if got := retry(ctx, "tools/call", `{"app":"a","n":1}`, quoted(state), ""); got.Err == nil || got.Err.Message != "invalid request state" {
			t.Fatalf("no key = %+v", got)
		}
	})
}

func TestInputRefusals(t *testing.T) {
	urlAsk := map[string]inputRequest{"approve": {Method: "elicitation/create", Params: jsontext.Value(`{"mode":"url","url":"https://a","message":"m","elicitationId":"e"}`)}}
	plainAsk := map[string]inputRequest{"q": {Method: "elicitation/create", Params: jsontext.Value(`{"message":"m"}`)}}
	both := map[string]inputRequest{"a": formAsk["region"], "b": urlAsk["approve"]}

	for _, c := range []struct {
		name     string
		requests map[string]inputRequest
		data     []byte
		caps     string
		legacy   bool
		code     int
		status   int
		need     string
		logged   string
	}{
		{"form missing", formAsk, nil, `{}`, false, -32021, 400, `{"requiredCapabilities":{"elicitation":{"form":{}}}}`, ""},
		{"no mode is form", plainAsk, nil, `{"elicitation":{"url":{}}}`, false, -32021, 400, `{"requiredCapabilities":{"elicitation":{"form":{}}}}`, ""},
		{"url missing", urlAsk, nil, `{"elicitation":{}}`, false, -32021, 400, `{"requiredCapabilities":{"elicitation":{"url":{}}}}`, ""},
		{"both missing", both, nil, `{}`, false, -32021, 400, `{"requiredCapabilities":{"elicitation":{"form":{},"url":{}}}}`, ""},
		{"legacy declares nothing", formAsk, nil, "", true, -32021, 400, `{"requiredCapabilities":{"elicitation":{"form":{}}}}`, ""},
		{"other method", map[string]inputRequest{"s": {Method: "sampling/createMessage", Params: jsontext.Value(`{}`)}}, nil, `{}`, false, -32603, 200, "", "cannot check"},
		{"params not an object", map[string]inputRequest{"s": {Method: "elicitation/create", Params: jsontext.Value(`[]`)}}, nil, `{}`, false, -32603, 200, "", "cannot check"},
		{"unknown mode", map[string]inputRequest{"s": {Method: "elicitation/create", Params: jsontext.Value(`{"mode":"x"}`)}}, nil, `{}`, false, -32603, 200, "", "cannot check"},
		{"state too large", formAsk, make([]byte, 20<<10), `{"elicitation":{}}`, false, -32603, 200, "", "over 16 KiB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, logs := newTest(t, inputRoutes(c.requests, c.data))
			m := req(t, "1", "tools/call", `{}`)
			hint := era("2025-11-25")
			if !c.legacy {
				m = req(t, "1", "tools/call", `{`+modernMeta(c.caps)+`}`)
				hint = ""
			}

			reply, status, _ := d.serve(t.Context(), m, hint, &recorder{})
			if reply.Err == nil || reply.Err.Code != c.code || status != c.status || string(reply.Err.Data) != c.need || !strings.Contains(logs.String(), c.logged) {
				t.Fatalf("reply = %d %+v, log %q", status, reply.Err, logs.String())
			}
		})
	}

	// A route that cannot ask, no key, and a keyring New did not make, are
	// server errors.
	for name, set := range map[string]func(d *dispatcher){
		"route cannot ask": func(d *dispatcher) {},
		"no key":           func(d *dispatcher) { d.keys = nil },
		"bad keyring":      func(d *dispatcher) { d.keys = &crypt.Keyring{} },
	} {
		t.Run(name, func(t *testing.T) {
			d, logs := newTest(t, inputRoutes(formAsk, nil))
			set(d)
			method := "tools/call"
			if name == "route cannot ask" {
				method = "tools/list"
			}

			reply, _, _ := d.serve(t.Context(), req(t, "1", method, `{`+modernMeta(`{"elicitation":{}}`)+`}`), "", &recorder{})
			if reply.Err == nil || reply.Err.Code != -32603 || logs.String() == "" {
				t.Fatalf("reply = %+v", reply.Err)
			}
		})
	}
}

func TestTrace(t *testing.T) {
	d, _ := newTest(t, nil)
	x := &exchange{req: Request{Method: "tools/call", ID: "1", Version: Latest}}
	if op := d.trace(t.Context(), x, meta{name: "deploy"}); op.Valid() {
		t.Fatal("traced with no reader")
	}
}

// panicky panics while it encodes.
type panicky struct{}

func (panicky) MarshalJSON() ([]byte, error) { panic("boom") }

func TestEndRequest(t *testing.T) {
	// Outside a request nothing is sent.
	if err := endRequest(t.Context(), "x"); !errors.Is(err, errNoReply) {
		t.Fatalf("endRequest = %v", err)
	}

	d, _ := newTest(t, map[string]route{"subscriptions/listen": {listen: true, run: func(ctx context.Context, _ jsontext.Value) (any, error) {
		return nil, endRequest(ctx, "server shutting down")
	}}})

	// The handler's notice goes, and no reply.
	r := &recorder{}
	m := req(t, `"\u0061"`, "subscriptions/listen", `{`+modernMeta(`{}`)+`}`)
	reply, status, ok := d.serve(t.Context(), m, "", r)
	if ok || status != 200 || reply.ID != nil {
		t.Fatalf("serve = %+v %d %v", reply, status, ok)
	}

	if len(r.notes) != 1 || r.notes[0] != `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"\u0061","reason":"server shutting down"}}` {
		t.Fatalf("notes = %v", r.notes)
	}

	// A failed send still ends the request without a reply.
	r = &recorder{err: errors.New("gone")}
	if _, _, ok := d.serve(t.Context(), m, "", r); ok {
		t.Fatal("replied after a failed notice")
	}
}

func TestServeRateLimited(t *testing.T) {
	d, logs := newTest(t, map[string]route{"tools/call": {
		gate: func(context.Context, jsontext.Value) (context.Context, error) {
			return nil, &limited{wait: time.Second, err: errors.New("limiter says no")}
		},
		run: fixed(struct{}{}),
	}})

	// The client reads the fixed text; the limiter's text is an INFO line.
	reply, status, _ := d.serve(t.Context(), modernReq(t, "tools/call", ""), "", &recorder{})
	if status != 429 || reply.Err.Message != "rate limited" || string(reply.Err.Data) != `{"retryAfter":1}` {
		t.Fatalf("serve = %d %+v", status, reply.Err)
	}

	if l := logs.String(); !strings.Contains(l, "level=INFO") || !strings.Contains(l, "limiter says no") || strings.Contains(l, "level=ERROR") {
		t.Fatalf("log = %q", l)
	}
}
