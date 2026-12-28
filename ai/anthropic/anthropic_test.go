package anthropic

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
	"go.vel.build/velocity/internal/aitest"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/problem"
)

// open returns a client on the anthropic driver at s, with fields added.
func open(t *testing.T, s *aitest.Server, fields map[string]any) (*velocity.App, *ai.Client) {
	t.Helper()
	all := map[string]any{"AIDriver": "anthropic", "AIKey": config.NewSecret("sk-ant-secret"), "AIModel": "claude-x", "AIURL": s.URL + "/"}
	maps.Copy(all, fields)

	app := apptest.New(t, nil, all)
	c, err := ai.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return app, c
}

// textStream is a streamed text reply, as the streaming page shows it.
const textStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-1","content":[],"usage":{"input_tokens":10,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: ping
data: {"type": "ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" there"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: something_new
data: {"type":"something_new"}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":7}}

event: message_stop
data: {"type":"message_stop"}

`

// toolStream is a streamed reply that calls a tool, its arguments in parts.
const toolStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_2","model":"claude-x-1","usage":{"input_tokens":5,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Looking."}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_01","name":"lookup","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"id\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"7}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_02","name":"lookup","input":{}}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}

`

// TestText runs a text turn: the request as sent, and the reply read.
func TestText(t *testing.T) {
	s := aitest.New(t, aitest.Stream(textStream))
	_, c := open(t, s, map[string]any{"AIMaxTokens": 100})
	res, err := ai.Run[string](t.Context(), c, ai.Agent{Instructions: "Be brief."}, ai.User("hi"))
	if err != nil {
		t.Fatal(err)
	}

	if res.Output != "Hello there" || res.Stop != ai.StopDone || res.Model != "claude-x-1" || res.Usage != (ai.Usage{Input: 15, Output: 7, CacheRead: 3, CacheWrite: 2}) {
		t.Fatalf("res = %+v", res)
	}

	r := s.Requests()[0]
	if r.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "sk-ant-secret" || r.Header.Get("Anthropic-Version") != version || r.Header.Get("Accept") != "text/event-stream" {
		t.Fatalf("request = %+v", r)
	}

	var b map[string]any
	json.Unmarshal([]byte(r.Body), &b)
	if b["model"] != "claude-x" || b["max_tokens"] != float64(100) || b["system"] != "Be brief." || b["stream"] != true || b["tools"] != nil || b["output_config"] != nil {
		t.Fatalf("body = %s", r.Body)
	}

	if !strings.Contains(r.Body, `"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]`) {
		t.Fatalf("messages = %s", r.Body)
	}
}

// LookupIn is the lookup tool's arguments.
type LookupIn struct {
	ID int `json:"id" schema:"min=1"`
}

// TestTools runs a turn that calls a tool: the call read from its parts,
// and the next request carrying the call and its result as blocks named by
// the provider's IDs.
func TestTools(t *testing.T) {
	s := aitest.New(t, aitest.Stream(toolStream), aitest.Stream(textStream))
	_, c := open(t, s, nil)
	lookup := ai.Func("lookup", "Look one up.", func(_ context.Context, in LookupIn) (int, error) {
		if in.ID == 0 {
			return 0, problem.New(problem.NotFound, "no id")
		}

		return in.ID * 2, nil
	})

	res, err := ai.Run[string](t.Context(), c, ai.Agent{Tools: []ai.Tool{lookup}}, ai.User("find 7"))
	if err != nil {
		t.Fatal(err)
	}

	if calls := res.Messages[1].Calls; len(calls) != 2 || string(calls[0].Input) != `{"id":7}` || calls[0].Wire != "toolu_01" || string(calls[1].Input) != "{}" {
		t.Fatalf("calls = %+v", res.Messages[1])
	}

	first, second := s.Requests()[0].Body, s.Requests()[1].Body
	if !strings.Contains(first, `"tools":[{"name":"lookup","description":"Look one up.","input_schema":{"type":"object"`) || !strings.Contains(first, `At least 1.`) {
		t.Fatalf("tools = %s", first)
	}

	for _, want := range []string{
		`{"role":"assistant","content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"toolu_01","name":"lookup","input":{"id":7}},{"type":"tool_use","id":"toolu_02","name":"lookup","input":{}}]}`,
		`{"type":"tool_result","tool_use_id":"toolu_01","content":"14"}`,
		`"tool_use_id":"toolu_02","content":"invalid input: id: This field is required.","is_error":true`,
	} {
		if !strings.Contains(second, want) {
			t.Fatalf("second request lacks %s:\n%s", want, second)
		}
	}
}

// Total is a typed answer.
type Total struct {
	Cents int `json:"cents"`
}

// TestTypedAndFiles checks a typed turn's output_config, files as blocks,
// a run of one role joined, a history call without a provider ID, and a
// file type Anthropic does not take.
func TestTypedAndFiles(t *testing.T) {
	typed := strings.Replace(textStream, `"text":"Hello"`, `"text":"{\"cents\":"`, 1)
	typed = strings.Replace(typed, `"text":" there"`, `"text":"5}"`, 1)
	s := aitest.New(t, aitest.Stream(typed))
	_, c := open(t, s, nil)
	history := []ai.Message{
		ai.User("earlier"),
		{Role: ai.RoleAssistant, Calls: []ai.ToolCall{{ID: "ABC", Name: "t", Input: []byte("{}")}}},
		{Role: ai.RoleTool, Results: []ai.ToolResult{{Call: "ABC", Content: "1"}}},
		ai.User("Total?", ai.File{Type: "image/png", Data: []byte("png")}, ai.File{Type: "application/pdf", Data: []byte("pdf")}),
	}

	res, err := ai.Run[Total](t.Context(), c, ai.Agent{}, history...)
	if err != nil || res.Output.Cents != 5 {
		t.Fatalf("typed = %+v, %v", res, err)
	}

	body := s.Requests()[0].Body
	for _, want := range []string{
		`"output_config":{"format":{"type":"json_schema","schema":{"type":"object"`,
		`{"type":"tool_use","id":"ABC","name":"t","input":{}}`,
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"ABC","content":"1"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"cG5n"}},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"cGRm"}},{"type":"text","text":"Total?"}]}`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %s:\n%s", want, body)
		}
	}

	if _, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x", ai.File{Type: "text/plain", Data: []byte("a")})); !errors.Is(err, errFile) {
		t.Fatalf("text file = %v", err)
	}
}

// TestFails checks each way a call fails: a refusal's kind from its body,
// an error event after a 200, a cut stream, a bad event, and a reply past
// its bound.
func TestFails(t *testing.T) {
	cut := textStream[:strings.Index(textStream, "event: message_stop")]
	cases := []struct {
		name   string
		fields map[string]any
		answer string
		status int
		body   string
		want   func(error) bool
	}{
		{"overloaded", nil, "", 529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == "overloaded" && pe.Status == 529 && errors.Is(err, problem.Unavailable)
		}},
		{"billing", nil, "", 400, `{"type":"error","error":{"type":"billing_error","message":"sk-ant-secret"}}`, func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == "credits" && !strings.Contains(string(pe.Body()), "sk-ant-secret")
		}},
		{"unknown type", nil, "", 418, `{"error":{"type":"teapot_error"}}`, func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == "invalid"
		}},
		{"not json", nil, "", 401, `nope`, func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == "auth"
		}},
		{"error event", nil, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"sk-ant-secret\"}}\n\n", 0, "", func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == "overloaded" && pe.Status == 0 && !strings.Contains(string(pe.Body()), "sk-ant-secret")
		}},
		{"unknown error event", nil, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"new_error\"}}\n\n", 0, "", func(err error) bool {
			pe, ok := errors.AsType[*ai.ProviderError](err)
			return ok && pe.Kind == "failed"
		}},
		{"cut", nil, cut, 0, "", func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) }},
		{"bad event", nil, "event: message_start\ndata: {nope\n\n", 0, "", func(err error) bool { return errors.Is(err, ai.ErrReply) }},
		{"too long", map[string]any{"AIMaxTokens": 1}, strings.Replace(textStream, "Hello", strings.Repeat("x", 40), 1), 0, "", func(err error) bool { return errors.Is(err, httpclient.ErrTooLarge) }},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			h := aitest.Stream(tt.answer)
			if tt.status != 0 {
				h = aitest.Status(tt.status, "0", tt.body)
			}

			// A 529 is sent again twice; every try gets the same answer.
			s := aitest.New(t, h, h, h)
			_, c := open(t, s, tt.fields)
			if _, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x")); !tt.want(err) {
				t.Fatalf("err = %#v", err)
			}
		})
	}
}

// TestStops maps each stop reason, and a busy client.
func TestStops(t *testing.T) {
	for reason, want := range map[string]ai.Stop{"end_turn": ai.StopDone, "stop_sequence": ai.StopDone, "max_tokens": ai.StopLength, "model_context_window_exceeded": ai.StopLength, "tool_use": ai.StopTool, "refusal": ai.StopRefused, "pause_turn": ai.StopOther} {
		if got := stopOf(reason); got != want {
			t.Errorf("stopOf(%q) = %q, want %q", reason, got, want)
		}
	}

	for typ, want := range map[string]string{"rate_limit_error": "rate_limited", "permission_error": "auth", "not_found_error": "invalid", "request_too_large": "invalid", "api_error": "failed", "timeout_error": "failed"} {
		if got := kindOf(typ, "x"); got != want {
			t.Errorf("kindOf(%q) = %q, want %q", typ, got, want)
		}
	}

	if err := refine(ai.ErrBusy); err != ai.ErrBusy {
		t.Fatalf("refine = %v", err)
	}
}

// TestOpen opens the driver on its own URL and on a private one.
func TestOpen(t *testing.T) {
	app := apptest.New(t, nil, map[string]any{"AIDriver": "anthropic", "AIModel": "m"})
	c, err := ai.Open(t.Context(), app)
	if err != nil || c.Close() != nil {
		t.Fatalf("own URL = %v", err)
	}

	app = apptest.New(t, nil, map[string]any{"AIDriver": "anthropic", "AIURL": "://"})
	if _, err := ai.Open(t.Context(), app); err == nil {
		t.Fatal("opened on a bad URL")
	}

	// A key never crosses in clear to a host that is not loopback.
	app = apptest.New(t, nil, map[string]any{"AIDriver": "anthropic", "AIURL": "http://api.example.com"})
	if _, err := ai.Open(t.Context(), app); err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Fatalf("plain http URL = %v", err)
	}
}

// TestBreak leaves a stream at its first piece of text, which stops the
// provider's reply.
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

// TestErrorBodyKeyAtCut checks that a provider error body with the key
// across the 64 KiB cut keeps no part of it: the driver reads past the cut
// before the key is removed.
func TestErrorBodyKeyAtCut(t *testing.T) {
	s := aitest.New(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(402)
		io.WriteString(w, strings.Repeat("x", 64<<10-8)+"sk-ant-secret and more")
	})

	_, c := open(t, s, nil)
	_, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x"))
	pe, ok := errors.AsType[*ai.ProviderError](err)
	if !ok || len(pe.Body()) > 64<<10 || strings.Contains(string(pe.Body()), "sk-ant-s") {
		t.Fatalf("body ends %q, want no part of the key", pe.Body()[max(0, len(pe.Body())-16):])
	}
}

// TestPartialCallFlood checks that a reply that opens more than twice
// MaxToolCalls tool calls fails with ErrReply while it streams, before the
// driver holds them all.
func TestPartialCallFlood(t *testing.T) {
	var b strings.Builder
	b.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude-x\"}}\n\n")
	for i := range 33 {
		fmt.Fprintf(&b, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t%d\",\"name\":\"t\"}}\n\n", i, i)
	}

	_, c := open(t, aitest.New(t, aitest.Stream(b.String())), nil)
	_, err := ai.Run[string](t.Context(), c, ai.Agent{}, ai.User("x"))
	if !errors.Is(err, ai.ErrReply) || !strings.Contains(err.Error(), "more than 32 tool calls") {
		t.Fatalf("Run = %v, want ErrReply naming the cap", err)
	}
}
