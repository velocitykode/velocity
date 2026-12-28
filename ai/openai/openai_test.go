package openai

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/aitest"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/problem"
)

// open returns a client on the openai driver at s, with fields added.
func open(t *testing.T, s *aitest.Server, fields map[string]any) (*velocity.App, *ai.Client) {
	t.Helper()
	all := map[string]any{"AIDriver": "openai", "AIKey": config.NewSecret("sk-secret"), "AIModel": "gpt-x", "AIURL": s.URL + "/v1/"}
	maps.Copy(all, fields)

	app := apptest.New(t, nil, all)
	c, err := ai.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return app, c
}

// textStream is a streamed text reply with its usage chunk.
const textStream = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-x-1","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-x-1","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-x-1","choices":[{"index":0,"delta":{"content":" there"},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-x-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-x-1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":7,"total_tokens":17,"prompt_tokens_details":{"cached_tokens":4}}}

data: [DONE]

`

// toolStream is a reply of two calls, their arguments in parts.
const toolStream = `data: {"id":"chatcmpl-2","model":"gpt-x-1","choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":""}}]}}]}

data: {"id":"chatcmpl-2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"id\":"}}]}}]}

data: {"id":"chatcmpl-2","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"lookup","arguments":""}}]}}]}

data: {"id":"chatcmpl-2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"7}"}}]}}]}

data: {"id":"chatcmpl-2","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

func TestText(t *testing.T) {
	s := aitest.New(t, aitest.Stream(textStream))
	_, c := open(t, s, map[string]any{"AIMaxTokens": 100})
	res, err := ai.Run[string](t.Context(), c, ai.Agent{Instructions: "Be brief."}, ai.User("hi"))
	if err != nil {
		t.Fatal(err)
	}

	if res.Output != "Hello there" || res.Stop != ai.StopDone || res.Model != "gpt-x-1" || res.Usage != (ai.Usage{Input: 10, Output: 7, CacheRead: 4}) {
		t.Fatalf("res = %+v", res)
	}

	r := s.Requests()[0]
	if r.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-secret" {
		t.Fatalf("request = %+v", r)
	}

	var b map[string]any
	json.Unmarshal([]byte(r.Body), &b)
	if b["model"] != "gpt-x" || b["max_completion_tokens"] != float64(100) || b["stream"] != true || b["response_format"] != nil || b["tools"] != nil ||
		!strings.Contains(r.Body, `"stream_options":{"include_usage":true}`) ||
		!strings.Contains(r.Body, `"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}]`) {
		t.Fatalf("body = %s", r.Body)
	}
}

// LookupIn is the lookup tool's arguments.
type LookupIn struct {
	ID int `json:"id"`
}

func TestTools(t *testing.T) {
	s := aitest.New(t, aitest.Stream(toolStream), aitest.Stream(textStream))
	_, c := open(t, s, nil)
	lookup := ai.Func("lookup", "Look one up.", func(_ context.Context, in LookupIn) (int, error) { return in.ID * 2, nil })
	res, err := ai.Run[string](t.Context(), c, ai.Agent{Tools: []ai.Tool{lookup}}, ai.User("find 7"))
	if err != nil {
		t.Fatal(err)
	}

	if calls := res.Messages[1].Calls; len(calls) != 2 || string(calls[0].Input) != `{"id":7}` || calls[0].Wire != "call_a" || calls[1].Wire != "call_b" || string(calls[1].Input) != "{}" {
		t.Fatalf("calls = %+v", calls)
	}

	first, second := s.Requests()[0].Body, s.Requests()[1].Body
	if !strings.Contains(first, `"tools":[{"type":"function","function":{"name":"lookup","description":"Look one up.","parameters":{"type":"object"`) {
		t.Fatalf("tools = %s", first)
	}

	for _, want := range []string{
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{\"id\":7}"}},{"id":"call_b","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`,
		`{"role":"tool","content":"14","tool_call_id":"call_a"}`,
		`{"role":"tool","content":"invalid input: id: This field is required.","tool_call_id":"call_b"}`,
	} {
		if !strings.Contains(second, want) {
			t.Fatalf("second lacks %s:\n%s", want, second)
		}
	}
}

// Total is a typed answer.
type Total struct {
	Cents int `json:"cents"`
}

func TestTypedAndFiles(t *testing.T) {
	typed := strings.Replace(textStream, `"content":"Hello"`, `"content":"{\"cents\":"`, 1)
	typed = strings.Replace(typed, `"content":" there"`, `"content":"5}"`, 1)
	s := aitest.New(t, aitest.Stream(typed))
	_, c := open(t, s, nil)
	history := []ai.Message{
		{Role: ai.RoleAssistant, Text: "Earlier.", Calls: []ai.ToolCall{{ID: "ABC", Name: "t", Input: []byte("{}")}}},
		{Role: ai.RoleTool, Results: []ai.ToolResult{{Call: "ABC", Content: "1"}}},
		ai.User("Total?", ai.File{Type: "image/png", Data: []byte("png")}, ai.File{Type: "application/pdf", Data: []byte("pdf")}),
	}

	res, err := ai.Run[Total](t.Context(), c, ai.Agent{}, history...)
	if err != nil || res.Output.Cents != 5 {
		t.Fatalf("typed = %+v, %v", res, err)
	}

	body := s.Requests()[0].Body
	for _, want := range []string{
		`"response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object"`,
		`"strict":true`,
		`{"role":"assistant","content":"Earlier.","tool_calls":[{"id":"ABC"`,
		`{"role":"tool","content":"1","tool_call_id":"ABC"}`,
		`{"role":"user","content":[{"type":"text","text":"Total?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,cG5n"}},{"type":"file","file":{"filename":"file2.pdf","file_data":"data:application/pdf;base64,cGRm"}}]}`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %s:\n%s", want, body)
		}
	}

	for _, typ := range []string{"text/plain", "image/png;base64,AAAA", "image/", "image/p ng", "application/pdf\r\n"} {
		if _, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x", ai.File{Type: typ, Data: []byte("a")})); !errors.Is(err, errFile) {
			t.Fatalf("file type %q = %v", typ, err)
		}
	}
}

func TestFails(t *testing.T) {
	cut := textStream[:strings.Index(textStream, "data: [DONE]")]
	long := strings.Replace(textStream, "Hello", strings.Repeat("x", 40), 1)
	longArgs := strings.Replace(toolStream, `{\"id\":`, strings.Repeat("x", 40), 1)
	isKind := func(kind string, status int) func(error) bool {
		return func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == kind && pe.Status == status && !strings.Contains(err.Error(), "sk-secret")
		}
	}

	cases := []struct {
		name   string
		fields map[string]any
		answer string
		status int
		body   string
		want   func(error) bool
	}{
		{"overloaded", nil, "", 503, `{"error":{"type":"service_unavailable_error","code":"server_is_overloaded"}}`, isKind("overloaded", 503)},
		{"quota", nil, "", 429, `{"error":{"message":"sk-secret","type":"insufficient_quota","code":"insufficient_quota"}}`, isKind("credits", 429)},
		{"spend", nil, "", 429, `{"error":{"code":"project_spend_limit_exceeded"}}`, isKind("credits", 429)},
		{"slow down", nil, "", 429, `{"error":{"type":"rate_limit_error","code":"slow_down"}}`, isKind("rate_limited", 429)},
		{"auth", nil, "", 401, `{"error":{"type":"invalid_request_error","code":null}}`, isKind("auth", 401)},
		{"not json", nil, "", 400, `nope`, isKind("invalid", 400)},
		{"error chunk", nil, "data: {\"error\":{\"message\":\"sk-secret\",\"type\":\"server_error\",\"code\":null}}\n\n", 0, "", func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == "failed" && pe.Status == 0 && !strings.Contains(string(pe.Body()), "sk-secret")
		}},
		{"cut", nil, cut, 0, "", func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) }},
		{"bad chunk", nil, "data: {nope\n\n", 0, "", func(err error) bool { return errors.Is(err, ai.ErrReply) }},
		{"long text", map[string]any{"AIMaxTokens": 1}, long, 0, "", func(err error) bool { return errors.Is(err, httpclient.ErrTooLarge) }},
		{"long arguments", map[string]any{"AIMaxTokens": 1}, longArgs, 0, "", func(err error) bool { return errors.Is(err, httpclient.ErrTooLarge) }},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			h := aitest.Stream(tt.answer)
			if tt.status != 0 {
				h = aitest.Status(tt.status, "0", tt.body)
			}

			s := aitest.New(t, h, h, h)
			_, c := open(t, s, tt.fields)
			if _, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x")); !tt.want(err) {
				t.Fatalf("err = %#v", err)
			}
		})
	}

	if !errors.Is(isProblem(), problem.Unavailable) {
		t.Fatal("overloaded is not unavailable")
	}
}

// isProblem returns an overloaded refusal, refined.
func isProblem() error {
	return refine(aihook.ProviderError("openai", "failed", 503, 0, []byte(`{"error":{"code":"server_is_overloaded"}}`)))
}

func TestMaps(t *testing.T) {
	for reason, want := range map[string]ai.Stop{"stop": ai.StopDone, "length": ai.StopLength, "tool_calls": ai.StopTool, "function_call": ai.StopTool, "content_filter": ai.StopRefused, "": ai.StopOther} {
		if got := stopOf(reason); got != want {
			t.Errorf("stopOf(%q) = %q", reason, got)
		}
	}

	if err := refine(ai.ErrBusy); err != ai.ErrBusy {
		t.Fatalf("refine = %v", err)
	}

	// Progress counts text, calls, finish reasons, usage and the end.
	for data, want := range map[string]bool{
		`{"choices":[{"delta":{}}]}`: false, `{"choices":[{"delta":{"content":"a"}}]}`: true, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`: true,
		`{"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`: true, `{"choices":[],"usage":{}}`: true, "[DONE]": true, "{bad": true,
	} {
		if got := progress(httpclient.Event{Data: data}); got != want {
			t.Errorf("progress(%s) = %v", data, got)
		}
	}
}

// TestBreak leaves a stream at its first text.
func TestBreak(t *testing.T) {
	s := aitest.New(t, aitest.Stream(textStream))
	_, c := open(t, s, nil)
	st := ai.Stream[string](t.Context(), c, ai.Agent{}, ai.User("x"))
	for e := range st.Events() {
		if e.Kind == ai.KindText {
			break
		}
	}

	if _, err := st.Result(); !errors.Is(err, context.Canceled) {
		t.Fatalf("after break = %v", err)
	}
}

func TestOpen(t *testing.T) {
	app := apptest.New(t, nil, map[string]any{"AIDriver": "openai", "AIModel": "m"})
	c, err := ai.Open(t.Context(), app)
	if err != nil || c.Close() != nil {
		t.Fatalf("own URL = %v", err)
	}

	app = apptest.New(t, nil, map[string]any{"AIDriver": "openai", "AIURL": "://"})
	if _, err := ai.Open(t.Context(), app); err == nil {
		t.Fatal("opened on a bad URL")
	}

	// A key never crosses in clear to a host that is not loopback.
	app = apptest.New(t, nil, map[string]any{"AIDriver": "openai", "AIURL": "http://api.example.com"})
	if _, err := ai.Open(t.Context(), app); err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Fatalf("plain http URL = %v", err)
	}
}

// TestEmbed sends an embeddings request and puts each vector at its
// input's place, whatever order they come in.
func TestEmbed(t *testing.T) {
	s := aitest.New(t,
		aitest.JSON(`{"object":"list","data":[{"object":"embedding","embedding":[0,1],"index":1},{"object":"embedding","embedding":[1,0],"index":0}],"model":"m","usage":{"prompt_tokens":4,"total_tokens":4}}`),
		aitest.JSON(`{"data":[{"embedding":[1,0],"index":5}]}`),
		aitest.Status(401, "", `{"error":{"code":"insufficient_quota"}}`),
	)
	_, c := open(t, s, map[string]any{"AIEmbedModel": "text-embedding-3-small", "AIEmbedDims": 2})
	res, err := c.Embed(t.Context(), ai.Query, "first", "second")
	if err != nil || res.Vectors[0][0] != 1 || res.Vectors[1][1] != 1 || res.Usage.Input != 4 {
		t.Fatalf("embed = %+v, %v", res, err)
	}

	r := s.Requests()[0]
	if r.Path != "/v1/embeddings" || r.Body != `{"model":"text-embedding-3-small","input":["first","second"],"dimensions":2,"encoding_format":"float"}` {
		t.Fatalf("request = %+v", r)
	}

	// An index past the inputs, and a refusal, fail.
	if _, err := c.Embed(t.Context(), ai.Query, "x"); !errors.Is(err, ai.ErrEmbed) {
		t.Fatalf("bad index = %v", err)
	}

	if _, err := c.Embed(t.Context(), ai.Query, "x"); err == nil || !strings.Contains(err.Error(), "credits") {
		t.Fatalf("refused = %v", err)
	}
}

// TestErrorBodyKeyAtCut checks that a provider error body with the key
// across the 64 KiB cut keeps no part of it: the driver reads past the cut
// before the key is removed.
func TestErrorBodyKeyAtCut(t *testing.T) {
	s := aitest.New(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(402)
		io.WriteString(w, strings.Repeat("x", 64<<10-8)+"sk-secret and more")
	})

	_, c := open(t, s, nil)
	_, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x"))
	pe, ok := errors.AsType[*ai.ProviderError](err)
	if !ok || len(pe.Body()) > 64<<10 || strings.Contains(string(pe.Body()), "sk-secre") {
		t.Fatalf("body ends %q, want no part of the key", pe.Body()[max(0, len(pe.Body())-16):])
	}
}

// TestPartialCallFlood checks that a reply that opens more than twice
// MaxToolCalls tool calls fails with ErrReply while it streams, before the
// driver holds them all.
func TestPartialCallFlood(t *testing.T) {
	var b strings.Builder
	for i := range 33 {
		fmt.Fprintf(&b, "data: {\"id\":\"c\",\"model\":\"gpt-x\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":%d,\"id\":\"t%d\",\"function\":{\"name\":\"t\",\"arguments\":\"\"}}]}}]}\n\n", i, i)
	}

	// No [DONE]: the driver must refuse before the end of the reply.
	_, c := open(t, aitest.New(t, aitest.Stream(b.String())), nil)
	_, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x"))
	if !errors.Is(err, ai.ErrReply) || !strings.Contains(err.Error(), "more than 32 tool calls") {
		t.Fatalf("Run = %v, want ErrReply naming the cap", err)
	}
}
