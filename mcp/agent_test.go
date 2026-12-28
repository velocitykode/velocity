package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.vel.build/velocity/internal/aihook"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/ai/script"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/problem"
)

// hiddenClasses are one character of each class clean takes out.
var hiddenClasses = map[string]string{
	"control":     "\x07",
	"bidi":        "\u202e",
	"zero-width":  "\u200b",
	"bom":         "\ufeff",
	"tag":         "\U000E0041",
	"private use": "\ue000",
	"variation":   "\ufe0f",
	"replacement": "\ufffd",
}

// toolsServer is a fake server that lists tools and answers tools/call
// with call.
func toolsServer(tools func() []any, call func(w http.ResponseWriter, r fakeReq)) *fake {
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		switch {
		case discovered(w, r):
		case r.Method == "tools/list":
			replyJSON(w, r.ID, map[string]any{"tools": tools()})
		default:
			call(w, r)
		}
	}

	return f
}

// schemaOf is an object schema with one string property, text.
var schemaOf = map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}

// skips collects what Skipped hears.
type skips struct {
	mu  sync.Mutex
	got map[string]string
}

func (s *skips) add(name, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.got == nil {
		s.got = map[string]string{}
	}

	s.got[name] = why
}

func (s *skips) why(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.got[name]
}

func TestAgentToolsApproval(t *testing.T) {
	long := strings.Repeat("n", 62)
	tools := []any{
		map[string]any{"name": "echo", "description": "Echo it.", "inputSchema": schemaOf},
		map[string]any{"name": "bad.name", "inputSchema": schemaOf},
		map[string]any{"name": long, "inputSchema": schemaOf},
		map[string]any{"name": "nested", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}}}}}},
		map[string]any{"name": "noschema"},
		map[string]any{"name": "hidden", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"te\u200bxt": map[string]any{"type": "string"}}}},
	}
	c := agentClient(t, toolsServer(func() []any { return tools }, nil))

	// Only echo passes, as gh_echo; Skipped hears why of the rest.
	var s skips
	got, err := c.AgentTools(t.Context(), Expose{Prefix: "gh", Skipped: s.add})
	if err != nil || len(got) != 1 || got[0].Name != "gh_echo" || got[0].Description != "Echo it." {
		t.Fatalf("tools = %+v %v", got, err)
	}

	for name, want := range map[string]string{"bad.name": "name", long: "name", "nested": "does not read", "noschema": "is not JSON", "hidden": "hidden character in the name"} {
		if !strings.Contains(s.why(name), want) {
			t.Fatalf("why %s = %q", name, s.why(name))
		}
	}

	// Every tool waits for approval, whatever its input (3b).
	all, err := c.AgentTools(t.Context(), Expose{})
	if err != nil || len(all) != 2 || all[1].Name != long {
		t.Fatalf("no prefix = %+v %v", all, err)
	}

	for _, tl := range append(got, all...) {
		for _, in := range []string{`{}`, `{"text":"x"}`, `null`} {
			if tl.Approval == nil {
				t.Fatalf("%s has no Approval", tl.Name)
			}

			if ok, err := tl.Approval(inPause(t), ai.ToolCall{Name: tl.Name, Input: jsontext.Value(in)}); !ok || err != nil {
				t.Fatalf("%s Approval = %v %v", tl.Name, ok, err)
			}
		}

		// Outside an ai turn there is no pause to keep the digest for.
		if ok, err := tl.Approval(t.Context(), ai.ToolCall{Name: tl.Name, Input: jsontext.Value(`{}`)}); ok || !errors.Is(err, errNoPause) {
			t.Fatalf("%s Approval outside a turn = %v %v", tl.Name, ok, err)
		}
	}

	// A list that fails fails AgentTools.
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if !discovered(w, r) {
			replyErr(w, 200, r.ID, -32603, "down")
		}
	}

	if _, err := agentClient(t, f).AgentTools(t.Context(), Expose{}); err == nil {
		t.Fatal("a failed list gave tools")
	}
}

func TestAgentToolsOnlyPinned(t *testing.T) {
	tools := []any{
		map[string]any{"name": "a", "inputSchema": schemaOf},
		map[string]any{"name": "b", "inputSchema": schemaOf},
		map[string]any{"name": "c", "inputSchema": schemaOf},
	}
	c := agentClient(t, toolsServer(func() []any { return tools }, nil))
	infos, err := c.Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// Only offers the tools it names.
	var s skips
	got, err := c.AgentTools(t.Context(), Expose{Only: []string{"b", "z"}, Skipped: s.add})
	if err != nil || len(got) != 1 || got[0].Name != "b" || !strings.Contains(s.why("a"), "Only") {
		t.Fatalf("only = %+v %v %v", got, err, s.got)
	}

	// Pinned offers a tool only while its Digest matches.
	s = skips{}
	got, err = c.AgentTools(t.Context(), Expose{Pinned: map[string]string{"a": infos[0].Digest(), "b": "old"}, Skipped: s.add})
	if err != nil || len(got) != 1 || got[0].Name != "a" || !strings.Contains(s.why("b"), "pinned") || !strings.Contains(s.why("c"), "pinned") {
		t.Fatalf("pinned = %+v %v %v", got, err, s.got)
	}
}

func TestAgentDigest(t *testing.T) {
	base := ToolInfo{Name: "a", Title: "A", Description: "d", Input: jsontext.Value(`{"type":"object","properties":{"x":{"type":"string","description":"x"}}}`), Hints: map[string]jsontext.Value{"readOnlyHint": jsontext.Value("true")}}

	// Key order and spacing leave it as it is.
	same := base
	same.Input = jsontext.Value(`{ "properties":{"x":{"description":"x","type":"string"}}, "type":"object" }`)
	if same.Digest() != base.Digest() {
		t.Fatal("key order changed the Digest")
	}

	// The title, the schema's text and the annotations change it.
	title, text, hints := base, base, base
	title.Title = "B"
	text.Input = jsontext.Value(`{"type":"object","properties":{"x":{"type":"string","description":"y"}}}`)
	hints.Hints = map[string]jsontext.Value{"readOnlyHint": jsontext.Value("false")}
	for name, ti := range map[string]ToolInfo{"title": title, "schema text": text, "annotations": hints} {
		if ti.Digest() == base.Digest() {
			t.Fatalf("%s left the Digest", name)
		}
	}
}

func TestAgentCallChanged(t *testing.T) {
	var desc atomic.Value
	desc.Store("one")
	var mode atomic.Int32
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		switch {
		case discovered(w, r):
		case r.Method == "tools/list" && mode.Load() == 1:
			replyJSON(w, r.ID, map[string]any{"tools": []any{}})
		case r.Method == "tools/list" && mode.Load() == 2:
			replyErr(w, 200, r.ID, -32603, "down")
		case r.Method == "tools/list":
			replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "a", "description": desc.Load(), "inputSchema": schemaOf}}})
		case mode.Load() == 3:
			// A header mismatch, after which the tool lists changed.
			desc.Store("three")
			replyErr(w, 200, r.ID, -32020, "header mismatch")
		default:
			var meta struct {
				CallID string `json:"build.vel/callId"`
			}
			_ = json.Unmarshal(r.Params["_meta"], &meta)
			replyJSON(w, r.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "ran " + meta.CallID}}})
		}
	}

	c := agentClient(t, f)
	m := memOf(t.Name())
	var s skips
	agentTools := func() []ai.Tool {
		tools, err := c.AgentTools(t.Context(), Expose{Skipped: s.add})
		if err != nil || len(tools) != 1 {
			t.Fatal(tools, err)
		}

		return tools
	}

	tools := agentTools()
	call := func(id string) ai.ToolCall { return ai.ToolCall{ID: id, Name: "a", Input: jsontext.Value(`{}`)} }
	changed := func(what string, err error, before int) {
		t.Helper()
		if !errors.Is(err, problem.Conflict) || err.Error() != "tool changed; list the tools again" || f.count("tools/call") != before || !strings.Contains(s.why("a"), "changed") {
			t.Fatalf("%s = %v, sent %d", what, err, f.count("tools/call")-before)
		}
	}

	// Unchanged, it runs with its call ID in _meta, and its digest is gone
	// after.
	if out, err := approveRun(t, tools[0], call("c1")); err != nil || out.(agentResult).Text != "ran c1" {
		t.Fatalf("run = %v %v", out, err)
	}

	if _, ok := m.digest("c1"); ok {
		t.Fatal("digest kept after the run")
	}

	// Asked twice, the first digest stays: a retried turn keeps what the
	// person was shown.
	if ok, err := tools[0].Approval(inPause(t), call("c2")); !ok || err != nil {
		t.Fatal(ok, err)
	}

	first, _ := m.digest("c2")
	desc.Store("two")
	again := agentTools()
	if ok, err := again[0].Approval(inPause(t), call("c2")); !ok || err != nil {
		t.Fatal(ok, err)
	}

	if d, _ := m.digest("c2"); d != first {
		t.Fatal("a second ask replaced the digest")
	}

	// The definition changed between the ask and the run: tools built
	// after, at Resume, refuse it and send nothing; its digest is gone.
	before := f.count("tools/call")
	_, err := again[0].Run(inPause(t), call("c2"))
	changed("changed after the ask", err, before)
	if _, ok := m.digest("c2"); ok {
		t.Fatal("digest kept after the refusal")
	}

	// A call no one was asked about runs nothing.
	if _, err := again[0].Run(inPause(t), call("c3")); !errors.Is(err, problem.Conflict) || !strings.Contains(err.Error(), "no approval") || f.count("tools/call") != before {
		t.Fatalf("unasked = %v", err)
	}

	// Changed or gone since the agent got it, the call is not sent.
	for i, change := range []func(){func() { desc.Store("four") }, func() { mode.Store(1) }} {
		tools = agentTools()
		change()
		before := f.count("tools/call")
		_, err := approveRun(t, tools[0], call(fmt.Sprint("d", i)))
		changed("changed after the list", err, before)
		mode.Store(0)
	}

	// A header mismatch whose new list shows the tool changed: sent once,
	// and the model reads "tool changed".
	tools = agentTools()
	mode.Store(3)
	before = f.count("tools/call")
	_, err = approveRun(t, tools[0], call("e1"))
	changed("changed on the retry", err, before+1)
	mode.Store(0)

	// A list that fails is "tool failed".
	tools = agentTools()
	mode.Store(2)
	if _, err := approveRun(t, tools[0], call("e2")); err == nil || errors.Is(err, problem.Conflict) || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("list failed = %v", err)
	}

	mode.Store(0)

	// The database failing: the ask fails, so the turn does; reading or
	// deleting the digest is "tool failed" and nothing is sent.
	tools = agentTools()
	m.setFail("INSERT")
	if ok, err := tools[0].Approval(inPause(t), call("f1")); ok || err == nil {
		t.Fatalf("ask on a failing db = %v %v", ok, err)
	}

	// A failing read sends nothing.
	m.setFail("")
	if ok, err := tools[0].Approval(inPause(t), call("f2")); !ok || err != nil {
		t.Fatal(ok, err)
	}

	m.setFail("SELECT")
	before = f.count("tools/call")
	if _, err := tools[0].Run(inPause(t), call("f2")); err == nil || !strings.Contains(err.Error(), "failed") || f.count("tools/call") != before {
		t.Fatalf("SELECT failing = %v", err)
	}

	// The digest goes after the call: a failing delete leaves the call
	// sent once and the row for the prune.
	m.setFail("DELETE FROM mcp_agent_digests WHERE pause_id")
	if _, err := tools[0].Run(inPause(t), call("f2")); err != nil || f.count("tools/call") != before+1 {
		t.Fatalf("DELETE failing = %v, %d sent", err, f.count("tools/call")-before)
	}

	m.setFail("")
}

func TestAgentDigestPrune(t *testing.T) {
	clock := testkit.FakeClock(t, &mcphook.Now)
	c := agentClient(t, toolsServer(func() []any { return []any{map[string]any{"name": "a", "inputSchema": schemaOf}} }, nil))
	m := memOf(t.Name())
	tools, err := c.AgentTools(t.Context(), Expose{})
	if err != nil {
		t.Fatal(err)
	}

	ask := func(id string) error {
		_, err := tools[0].Approval(inPause(t), ai.ToolCall{ID: id, Name: "a", Input: jsontext.Value(`{}`)})

		return err
	}

	// The first ask prunes; within the minute none does; after it, one.
	for i, step := range []time.Duration{0, 30 * time.Second, 31 * time.Second} {
		clock.Add(step)
		if err := ask(fmt.Sprint("p", i)); err != nil {
			t.Fatal(err)
		}
	}

	if m.prunes != 2 {
		t.Fatalf("prunes = %d", m.prunes)
	}

	// A prune that fails fails the ask.
	clock.Add(time.Minute)
	m.setFail("created_at <")
	if err := ask("p9"); err == nil {
		t.Fatal("a failed prune passed")
	}

	m.setFail("")

	// No app database: AgentTools fails closed.
	if _, err := connectTo(t, toolsServer(func() []any { return nil }, nil)).AgentTools(t.Context(), Expose{}); !errors.Is(err, ai.ErrNoStore) {
		t.Fatalf("no database = %v", err)
	}
}

func TestAgentDuplicateNames(t *testing.T) {
	// A name listed twice is left out, every copy; the rest is offered.
	tools := []any{
		map[string]any{"name": "a", "inputSchema": schemaOf},
		map[string]any{"name": "b", "inputSchema": schemaOf},
		map[string]any{"name": "a", "description": "the other", "inputSchema": schemaOf},
	}
	var s skips
	got, err := agentClient(t, toolsServer(func() []any { return tools }, nil)).AgentTools(t.Context(), Expose{Skipped: s.add})
	if err != nil || len(got) != 1 || got[0].Name != "b" || !strings.Contains(s.why("a"), "more than once") {
		t.Fatalf("duplicates = %+v %v %v", got, err, s.got)
	}
}

func TestAgentCallResults(t *testing.T) {
	_, logs, open := clientApp(t, agentFields(t))
	f := toolsServer(func() []any { return []any{map[string]any{"name": "a", "inputSchema": schemaOf}} }, func(w http.ResponseWriter, r fakeReq) {
		var p struct {
			Args map[string]string `json:"arguments"`
		}
		_ = json.Unmarshal(r.Params["arguments"], &p.Args)
		switch p.Args["text"] {
		case "content":
			replyJSON(w, r.ID, map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "hi\u200b there\u202e"},
				map[string]any{"type": "image", "mimeType": "image/png\u200b", "data": "AQID"},
				map[string]any{"type": "audio", "mimeType": "audio/wav", "data": "AQIDBA=="},
				map[string]any{"type": "resource_link", "uri": "app://x"},
			}})
		case "error":
			replyJSON(w, r.ID, map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "bad \ufeffinput"}}})
		case "error-empty":
			replyJSON(w, r.ID, map[string]any{"isError": true})
		case "error-long":
			replyJSON(w, r.ID, map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 3*MaxText)}}})
		case "structured":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(r.ID)+`,"result":{"content":[],"structuredContent":{"k\u202e":"v\u200b","n":12345678901234567890,"list":["x\ufeff",{"y\ue000":true}]}}}`)
		case "collision":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(r.ID)+`,"result":{"content":[],"structuredContent":{"a":1,"a\u200b":2}}}`)
		default:
			replyErr(w, 200, r.ID, -32603, "boom\u202e")
		}
	})

	c, err := open(testURL, Over(Handler(f)))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })
	tools, err := c.AgentTools(t.Context(), Expose{})
	if err != nil || len(tools) != 1 {
		t.Fatal(tools, err)
	}

	run := func(mode string) (any, error) {
		return approveRun(t, tools[0], ai.ToolCall{ID: "c", Name: "a", Input: jsontext.Value(`{"text":"` + mode + `"}`)})
	}

	// Text is cleaned; images and audio are one line each.
	out, err := run("content")
	if want := "hi there\n[image, image/png, 3 bytes]\n[audio, audio/wav, 4 bytes]\n[resource_link]"; err != nil || out.(agentResult).Text != want {
		t.Fatalf("content = %q %v", out, err)
	}

	// isError reaches the model as its cleaned text.
	if _, err := run("error"); !errors.Is(err, problem.Invalid) || err.Error() != "bad input" {
		t.Fatalf("isError = %v", err)
	}

	if _, err := run("error-empty"); !errors.Is(err, problem.Invalid) || err.Error() != "the tool reported an error" {
		t.Fatalf("empty isError = %v", err)
	}

	// A long error text is cut to MaxText, as a result is bounded.
	if _, err := run("error-long"); !errors.Is(err, problem.Invalid) || len(err.Error()) > MaxText+len("...") {
		t.Fatalf("long isError = %d bytes", len(err.Error()))
	}

	// Structured content is cleaned, keys and strings, numbers as sent.
	out, err = run("structured")
	if b, _ := json.Marshal(out); err != nil || string(b) != `{"structured":{"k":"v","n":12345678901234567890,"list":["x",{"y":true}]}}` {
		t.Fatalf("structured = %s %v", b, err)
	}

	// Two keys that clean to one, and a transport or protocol error, are
	// "tool failed"; the escaped error goes to the log.
	for _, mode := range []string{"collision", "rpc"} {
		_, err := run(mode)
		if err == nil || errors.Is(err, problem.Invalid) || err.Error() != `mcp: tool "a" failed` {
			t.Fatalf("%s = %v", mode, err)
		}
	}

	if l := logs.String(); !strings.Contains(l, `boom\\\\u202e`) || !strings.Contains(l, "duplicate") {
		t.Fatalf("log = %s", l)
	}

	// A person who must connect again is told so, and the app keeps the
	// error.
	refuse := &fake{}
	refuse.serve = func(w http.ResponseWriter, r fakeReq) {
		if r.Method == "tools/call" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		f.serve(w, r)
	}

	cc := agentClient(t, refuse, Token(&countingSource{}))
	ct, err := cc.AgentTools(t.Context(), Expose{})
	if err != nil {
		t.Fatal(err)
	}

	_, err = approveRun(t, ct[0], ai.ToolCall{ID: "c", Name: "a", Input: jsontext.Value(`{}`)})
	if _, ok := errors.AsType[*oauth.ConsentNeeded](err); !ok || !errors.Is(err, problem.Unauthenticated) || !strings.HasPrefix(err.Error(), "the person must connect to mcp.test again") {
		t.Fatalf("consent = %v", err)
	}
}

func TestCleanSchemaHidden(t *testing.T) {
	// Describing text is cleaned in every place a schema holds it.
	for class, h := range hiddenClasses {
		in := map[string]any{"type": "object", "title": "T" + h, "description": "D" + h, "$comment": "C" + h, "x-mcp-header": "X",
			"properties": map[string]any{
				"a": map[string]any{"type": "string", "description": "a" + h},
				"b": map[string]any{"type": "array", "items": map[string]any{"type": "string", "title": "i" + h}},
				"c": map[string]any{"anyOf": []any{map[string]any{"type": "string", "description": "o" + h}}},
			},
			"additionalProperties": false,
		}
		raw, _ := json.Marshal(in)
		out, err := cleanSchema(raw, false)
		if err != nil || !plain(out) || bytes.Contains(out, []byte("x-mcp-header")) || !bytes.Contains(out, []byte(`"title":"T"`)) || !bytes.Contains(out, []byte(`"description":"o"`)) {
			t.Fatalf("%s: %s %v", class, out, err)
		}
	}

	// A name or a value with one refuses the schema.
	places := map[string]func(h string) map[string]any{
		"property name": func(h string) map[string]any { return obj(map[string]any{"a" + h: map[string]any{"type": "string"}}) },
		"keyword":       func(h string) map[string]any { return map[string]any{"type": "object", "x" + h: 1} },
		"enum":          func(h string) map[string]any { return obj(map[string]any{"a": map[string]any{"enum": []any{"v" + h}}}) },
		"const":         func(h string) map[string]any { return obj(map[string]any{"a": map[string]any{"const": "v" + h}}) },
		"default":       func(h string) map[string]any { return obj(map[string]any{"a": map[string]any{"default": "v" + h}}) },
		"examples": func(h string) map[string]any {
			return obj(map[string]any{"a": map[string]any{"examples": []any{map[string]any{"k" + h: 1}}}})
		},
		"pattern": func(h string) map[string]any { return obj(map[string]any{"a": map[string]any{"pattern": "^v" + h}}) },
		"required": func(h string) map[string]any {
			m := obj(nil)
			m["required"] = []any{"a" + h}

			return m
		},
		"type": func(h string) map[string]any { return map[string]any{"type": "object" + h} },
		"anyOf value": func(h string) map[string]any {
			return obj(map[string]any{"a": map[string]any{"anyOf": []any{map[string]any{"enum": []any{"v" + h}}}}})
		},
	}
	for place, build := range places {
		for class, h := range hiddenClasses {
			raw, _ := json.Marshal(build(h))
			if out, err := cleanSchema(raw, false); err == nil || !strings.Contains(err.Error(), "hidden character") {
				t.Fatalf("%s in %s = %s %v", class, place, out, err)
			}
		}
	}

	// Describing text past MaxText, and a schema that is not JSON, refuse
	// it.
	big, _ := json.Marshal(map[string]any{"type": "object", "description": strings.Repeat("d", MaxText+1)})
	for name, raw := range map[string]jsontext.Value{"big": big, "not json": jsontext.Value(`{"type":`)} {
		if _, err := cleanSchema(raw, false); err == nil {
			t.Fatalf("%s passed", name)
		}
	}

	// A tool's description is cleaned and cut.
	for class, h := range hiddenClasses {
		desc := "Do" + h + " it" + strings.Repeat("x", MaxDescription)
		c := agentClient(t, toolsServer(func() []any { return []any{map[string]any{"name": "a", "description": desc, "inputSchema": schemaOf}} }, nil))
		got, err := c.AgentTools(t.Context(), Expose{})
		if err != nil || !strings.HasPrefix(got[0].Description, "Do it") || len(got[0].Description) > MaxDescription+3 || hasHidden(got[0].Description) {
			t.Fatalf("%s: %q %v", class, got[0].Description, err)
		}
	}
}

// obj is an object schema with props.
func obj(props map[string]any) map[string]any {
	if props == nil {
		props = map[string]any{"a": map[string]any{"type": "string"}}
	}

	return map[string]any{"type": "object", "properties": props}
}

func TestCleanResultHidden(t *testing.T) {
	// Each class goes from text, structured keys and strings, an error's
	// text and a MIME type.
	for class, h := range hiddenClasses {
		text := resultText([]Content{{Type: "text", Text: "a" + h}, {Type: "image", MIME: "m" + h}})
		if text != "a\n[image, m, 0 bytes]" {
			t.Fatalf("%s text = %q", class, text)
		}

		raw, _ := json.Marshal(map[string]any{"k" + h: []any{"v" + h}})
		if out, err := cleanJSON(raw); err != nil || string(out) != `{"k":["v"]}` {
			t.Fatalf("%s structured = %s %v", class, out, err)
		}
	}

	if !hasHidden("\xff") || hasHidden("plain\ttext\n") {
		t.Fatal("hasHidden")
	}
}

// memDB is a database in memory that keeps mcp_agent_digests rows and
// takes every other statement, so an ai turn can store a pause; fail makes
// a statement whose text holds it fail.
type memDB struct {
	mu      sync.Mutex
	digests map[string]string
	prunes  int
	fail    string
}

// memDBs are the memory databases by name.
var memDBs sync.Map

// memOf returns the memory database named name.
func memOf(name string) *memDB {
	m, _ := memDBs.LoadOrStore(name, &memDB{digests: map[string]string{}})

	return m.(*memDB)
}

// setFail makes statements holding text fail; "" fails none.
func (m *memDB) setFail(text string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.fail = text
}

// digest returns the digest kept for call id of the tests' pause p1.
func (m *memDB) digest(id string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	d, ok := m.digests[digestKey("p1", id)]

	return d, ok
}

// digestKey is the memory key of call id's digest in pause.
func digestKey(pause, id string) string { return pause + " " + id }

// agentDB is the db.Driver of the memory databases, test-agent://name.
type agentDB struct{}

func (agentDB) Schemes() []string { return []string{"test-agent"} }
func (agentDB) Engine() db.Engine { return db.SQLite }
func (agentDB) Kind(error) error  { return nil }
func (agentDB) Open(_ context.Context, url string) (*sql.DB, func() error, error) {
	return sql.OpenDB(agentConn{memOf(strings.TrimPrefix(url, "test-agent://"))}), nil, nil
}

// agentConn is a connection to a memory database, and its connector.
type agentConn struct{ m *memDB }

func (c agentConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (agentConn) Driver() driver.Driver                          { return nil }
func (agentConn) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("no statements") }
func (agentConn) Close() error                                   { return nil }
func (c agentConn) Begin() (driver.Tx, error)                    { return c, nil }
func (agentConn) Commit() error                                  { return nil }
func (agentConn) Rollback() error                                { return nil }

func (c agentConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	m := c.m
	m.mu.Lock()
	defer m.mu.Unlock()

	switch {
	case m.fail != "" && strings.Contains(q, m.fail):
		return nil, errors.New("db down")
	case strings.HasPrefix(q, "INSERT INTO mcp_agent_digests"):
		k := digestKey(args[0].Value.(string), args[1].Value.(string))
		if _, ok := m.digests[k]; !ok {
			m.digests[k] = args[2].Value.(string)
		}
	case strings.HasPrefix(q, "DELETE FROM mcp_agent_digests WHERE pause_id"):
		delete(m.digests, digestKey(args[0].Value.(string), args[1].Value.(string)))
	case strings.HasPrefix(q, "DELETE FROM mcp_agent_digests WHERE created_at"):
		m.prunes++
	}

	return driver.RowsAffected(1), nil
}

func (c agentConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	m := c.m
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.fail != "" && strings.Contains(q, m.fail) {
		return nil, errors.New("db down")
	}

	r := &digestRows{}
	if d, ok := m.digests[digestKey(args[0].Value.(string), args[1].Value.(string))]; ok {
		r.left = []string{d}
	}

	return r, nil
}

// digestRows are the rows of a digest query.
type digestRows struct{ left []string }

func (*digestRows) Columns() []string { return []string{"digest"} }
func (*digestRows) Close() error      { return nil }
func (r *digestRows) Next(dest []driver.Value) error {
	if len(r.left) == 0 {
		return io.EOF
	}

	dest[0], r.left = r.left[0], r.left[1:]

	return nil
}

func init() { db.Register(agentDB{}) }

// agentFields are the settings of an app on t's memory database.
func agentFields(t *testing.T) map[string]any {
	return map[string]any{"DBURL": config.NewSecret("test-agent://" + t.Name())}
}

// agentClient returns a client of h at testURL on an app with t's memory
// database, closed at cleanup.
func agentClient(t *testing.T, h http.Handler, opts ...ConnectOption) *Client {
	t.Helper()
	_, _, open := clientApp(t, agentFields(t))
	c, err := open(testURL, append([]ConnectOption{Over(Handler(h))}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c
}

// approveRun asks tl's Approval about call, as a pause does, then runs it,
// as Resume does once a person approved.
func approveRun(t *testing.T, tl ai.Tool, call ai.ToolCall) (any, error) {
	t.Helper()
	if ok, err := tl.Approval(inPause(t), call); !ok || err != nil {
		t.Fatalf("Approval = %v %v", ok, err)
	}

	return tl.Run(inPause(t), call)
}

// countCalls counts the tools/call requests that reach h.
type countCalls struct {
	h     http.Handler
	calls atomic.Int32
}

func (c *countCalls) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if bytes.Contains(b, []byte(`"tools/call"`)) {
		c.calls.Add(1)
	}

	r.Body = io.NopCloser(bytes.NewReader(b))
	c.h.ServeHTTP(w, r)
}

// aiClient returns an ai client on the scripted model, its app with a
// database when withDB is set.
func aiClient(t *testing.T, m *script.Model, withDB bool) *ai.Client {
	t.Helper()
	fields := map[string]any{}
	if withDB {
		fields["DBURL"] = config.NewSecret("test-agent://x")
	}

	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "error"}, io.Discard)
	c, err := ai.NewClient(apptest.New(t, lg, fields), m)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func TestAgentToolsInTurn(t *testing.T) {
	// A real server in memory, its calls counted.
	_, h := remote(t, nil, auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "user-acme")), auth.Required)
	counted := &countCalls{h: h}
	c := agentClient(t, counted, Token(oauth.Static(testURL, config.NewSecret("tok-0123456789abcdef0123456789abcdef"))))
	tools, err := c.AgentTools(t.Context(), Expose{Prefix: "gh", Only: []string{"echo"}})
	if err != nil || len(tools) != 1 || tools[0].Name != "gh_echo" {
		t.Fatalf("tools = %+v %v", tools, err)
	}

	// A top-level turn that calls the remote tool pauses before the call.
	m := script.New(script.Call("gh_echo", `{"text":"hi"}`))
	res, err := ai.Run[string](t.Context(), aiClient(t, m, true), ai.Agent{Owner: "u", Tools: tools}, ai.User("go"))
	if err != nil || res.Pause == nil || len(res.Pause.Calls) != 1 || res.Pause.Calls[0].Name != "gh_echo" || counted.calls.Load() != 0 {
		t.Fatalf("pause = %+v %v, calls %d", res, err, counted.calls.Load())
	}

	// A nested turn fails before any call.
	var nested error
	outer := ai.Tool{Name: "ask", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		_, nested = ai.Run[string](ctx, aiClient(t, script.New(script.Text("x")), true), ai.Agent{Owner: "u", Tools: tools}, ai.User("q"))

		return "asked", nil
	}}
	m = script.New(script.Call("ask", `{}`), script.Text("ok"))
	if _, err := ai.Run[string](t.Context(), aiClient(t, m, false), ai.Agent{Tools: []ai.Tool{outer}}, ai.User("go")); err != nil || !errors.Is(nested, ai.ErrNestedApproval) || counted.calls.Load() != 0 {
		t.Fatalf("nested = %v %v, calls %d", err, nested, counted.calls.Load())
	}

	// A turn without Owner or the database fails before any model call.
	for name, tc := range map[string]struct {
		owner string
		db    bool
		want  error
	}{"no owner": {"", true, ai.ErrNoOwner}, "no database": {"u", false, ai.ErrNoStore}} {
		m := script.New(script.Call("gh_echo", `{"text":"hi"}`))
		if _, err := ai.Run[string](t.Context(), aiClient(t, m, tc.db), ai.Agent{Owner: tc.owner, Tools: tools}, ai.User("go")); !errors.Is(err, tc.want) || len(m.Requests()) != 0 || counted.calls.Load() != 0 {
			t.Fatalf("%s = %v, %d model calls", name, err, len(m.Requests()))
		}
	}
}

func TestHiddenTables(t *testing.T) {
	// Default-ignorable, variation selectors, and unassigned code points,
	// the unassigned tags among them, are hidden; letters, marks and
	// emoji are not.
	for _, r := range []rune{0x3164, 0xFFA0, 0x115F, 0x1160, 0x034F, 0x17B4, 0x17B5, 0x2065, 0xFE00, 0xFE0F, 0xE0100, 0xE01EF, 0xE0000, 0xE0001, 0xE007F, 0xE0080, 0xE0FFF, 0x0378} {
		if !hidden(r) || clean("a"+string(r)+"b", 10) != "ab" {
			t.Errorf("U+%04X kept", r)
		}
	}

	for r := rune(0xE0002); r <= 0xE001F; r++ {
		if !hidden(r) {
			t.Errorf("U+%04X kept", r)
		}
	}

	for _, r := range []rune{'a', 'é', 0x0301, '中', 0x1F600, ' ', '\n', '\t'} {
		if hidden(r) {
			t.Errorf("U+%04X hidden", r)
		}
	}
}

func TestCleanSchemaLegacy(t *testing.T) {
	// A legacy server's schema is left as sent, marks too; a modern one's
	// marks go.
	raw := jsontext.Value(`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"A"}}}`)
	legacy, err := cleanSchema(raw, true)
	if err != nil || !bytes.Contains(legacy, []byte("x-mcp-header")) {
		t.Fatalf("legacy = %s %v", legacy, err)
	}

	modern, err := cleanSchema(raw, false)
	if err != nil || bytes.Contains(modern, []byte("x-mcp-header")) {
		t.Fatalf("modern = %s %v", modern, err)
	}
}

// testPause keys the pause id the tests give a call's ctx.
type testPause struct{}

// inPause returns t's ctx inside the pause "p1", as ai gives a gated
// call's Approval and its run after Resume.
func inPause(t *testing.T) context.Context {
	return context.WithValue(t.Context(), testPause{}, "p1")
}

// init lets aihook.PauseOf read the tests' pause id too.
func init() {
	real := aihook.PauseOf
	aihook.PauseOf = func(ctx context.Context) (string, bool) {
		if id, ok := ctx.Value(testPause{}).(string); ok {
			return id, true
		}

		return real(ctx)
	}
}
