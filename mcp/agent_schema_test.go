package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/ai/script"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/jsonschema"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/problem"
)

// pydantic is the input schema a Python server writes for a model with an
// optional field, a nested model, a Literal and a labelled choice.
const pydantic = `{
	"type": "object",
	"title": "LookupArgs",
	"properties": {
		"name": {"type": "string", "title": "Name"},
		"nick": {"anyOf": [{"type": "string"}, {"type": "null"}], "default": null, "title": "Nick"},
		"kind": {"const": "person", "title": "Kind", "x-order": 1},
		"color": {"type": "string", "title": "Color", "oneOf": [{"const": "r", "title": "Red"}, {"const": "g", "title": "Green"}]},
		"home": {"$ref": "#/$defs/Address"},
		"work": {"anyOf": [{"$ref": "#/$defs/Address"}, {"type": "null"}], "default": null}
	},
	"required": ["name", "kind", "color", "home"],
	"$defs": {
		"Address": {
			"type": "object",
			"title": "Address",
			"description": "A postal address.",
			"properties": {"city": {"type": "string", "title": "City"}, "zip": {"anyOf": [{"type": "integer", "minimum": 0}, {"type": "null"}], "title": "Zip"}},
			"required": ["city"]
		}
	}
}`

func TestAgentToolsRemoteSchema(t *testing.T) {
	// The server records the arguments of each call.
	var mu sync.Mutex
	var sent []jsontext.Value
	tools := []any{map[string]any{"name": "lookup", "inputSchema": jsontext.Value(pydantic)}}
	c := agentClient(t, toolsServer(func() []any { return tools }, func(w http.ResponseWriter, r fakeReq) {
		mu.Lock()
		sent = append(sent, r.Params["arguments"])
		mu.Unlock()
		replyJSON(w, r.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "found"}}})
	}))

	// The tool is offered, not skipped.
	var s skips
	got, err := c.AgentTools(t.Context(), Expose{Skipped: s.add})
	if err != nil || len(got) != 1 || got[0].Name != "lookup" || s.why("lookup") != "" {
		t.Fatalf("tools = %+v %v, why %q", got, err, s.why("lookup"))
	}

	// The model is told each value and label, the nested model inlined.
	tl := got[0]
	told := string(tl.Input.JSON(ai.Dialect{}))
	for _, want := range []string{`"kind":{"type":"string","enum":["person"]}`, `"enum":["r","g"],"description":"Values: \"r\" is \"Red\"; \"g\" is \"Green\"."`,
		`"home":{"type":"object","properties":{"city"`, `"nick":{"anyOf":[{"type":"string"},{"type":"null"}]}`, `"description":"A postal address."`} {
		if !strings.Contains(told, want) {
			t.Fatalf("schema lacks %s: %s", want, told)
		}
	}

	// Its input is checked as a turn checks it.
	good := `{"name":"Ada","nick":null,"kind":"person","color":"g","home":{"city":"Paris","zip":75001},"work":null}`
	if _, err := aihook.Check(&tl, jsontext.Value(good)); err != nil {
		t.Fatalf("good input: %v", err)
	}

	for in, want := range map[string]string{
		`{"name":"Ada","kind":"Person","color":"g","home":{"city":"P"}}`:             "kind: Choose one of the listed values.",
		`{"name":"Ada","kind":"person","color":"Red","home":{"city":"P"}}`:           "color: Choose one of the listed values.",
		`{"name":"Ada","nick":5,"kind":"person","color":"r","home":{"city":"P"}}`:    "nick: Must be text.",
		`{"name":"Ada","kind":"person","color":"r","home":{}}`:                       "home.city: This field is required.",
		`{"name":"Ada","kind":"person","color":"r","home":{"city":"P"},"work":{}}`:   "work.city: This field is required.",
		`{"name":"Ada","kind":"person","color":"r","home":{"city":"P","zip":-1}}`:    "home.zip: Must be at least 0.",
		`{"name":"Ada","kind":"person","color":"r","home":null}`:                     "home: This field is required.",
		`{"name":"Ada","kind":"person","color":"r","home":{"city":"P","state":"x"}}`: "home: Has 1 field that is not in the schema.",
	} {
		if _, err := aihook.Check(&tl, jsontext.Value(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %s", in, err, want)
		}
	}

	// An approved call sends the checked input.
	if _, err := approveRun(t, tl, ai.ToolCall{ID: "call-1", Name: "lookup", Input: jsontext.Value(good)}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	var args map[string]any
	if len(sent) != 1 || json.Unmarshal(sent[0], &args) != nil || args["color"] != "g" || args["kind"] != "person" {
		t.Fatalf("sent = %s", sent)
	}
}

func TestCleanSchemaNewKeywords(t *testing.T) {
	// A label is describing text: cleaned, so the model reads it plain.
	for class, h := range hiddenClasses {
		raw := jsontext.Value(`{"type":"object","properties":{"c":{"type":"string","oneOf":[{"const":"r","title":"Re` + esc(h) + `d"}]}}}`)
		out, err := cleanSchema(raw, false)
		if err != nil || !plain(out) {
			t.Fatalf("%s: %s %v", class, out, err)
		}

		if told := string(ai.RawSchema(out).JSON(ai.Dialect{})); !strings.Contains(told, `\"r\" is \"Red\"`) {
			t.Fatalf("%s: told %s", class, told)
		}
	}

	// A hidden character in a value or a name of the new keywords refuses
	// the schema, so the tool is left out.
	places := map[string]func(h string) string{
		"oneOf const": func(h string) string {
			return `{"type":"object","properties":{"c":{"oneOf":[{"const":"r` + h + `"}]}}}`
		},
		"$defs name": func(h string) string {
			return `{"type":"object","properties":{"a":{"$ref":"#/$defs/A"}},"$defs":{"A` + h + `":{"type":"string"}}}`
		},
		"$ref": func(h string) string {
			return `{"type":"object","properties":{"a":{"$ref":"#/$defs/A` + h + `"}},"$defs":{"A":{"type":"string"}}}`
		},
		"anyOf branch const": func(h string) string {
			return `{"type":"object","properties":{"a":{"anyOf":[{"const":"v` + h + `"},{"type":"null"}]}}}`
		},
		"x- value": func(h string) string { return `{"type":"object","x-note":"n` + h + `"}` },
	}
	for place, build := range places {
		for class, h := range hiddenClasses {
			if out, err := cleanSchema(jsontext.Value(build(esc(h))), false); err == nil || !strings.Contains(err.Error(), "hidden character") {
				t.Fatalf("%s in %s = %s %v", class, place, out, err)
			}
		}
	}
}

// esc returns h as it stands inside a JSON string.
func esc(h string) string {
	q, _ := jsontext.AppendQuote(nil, h)

	return string(q[1 : len(q)-1])
}

func TestBadFormRoot(t *testing.T) {
	// A form root must be a flat object: a reference, a union or any other
	// keyword could bring in a property the checks never see.
	for _, form := range []string{
		`{"$ref":"#/$defs/F","$defs":{"F":{"type":"object","properties":{"password":{"type":"string"}}}}}`,
		`{"type":"object","properties":{},"$defs":{"F":{"type":"string"}}}`,
		`{"type":"object","anyOf":[{"type":"object","properties":{"token":{"type":"string"}}},{"type":"null"}]}`,
		`{"type":"object","properties":{"a":{"type":"string"}},"x-note":"n"}`,
		`{"type":"array","items":{"type":"string"}}`,
		`[]`,
	} {
		if !badForm(jsontext.Value(form)) {
			t.Errorf("%s was not declined", form)
		}
	}

	// Its own keywords pass.
	if badForm(jsontext.Value(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","title":"T","description":"D","properties":{"city":{"type":"string"}},"required":["city"]}`)) {
		t.Error("a flat form was declined")
	}
}

func TestElicitRootRefNotAsked(t *testing.T) {
	// A form behind a root $ref never reaches Answer.
	form := `{"mode":"form","message":"hi","requestedSchema":{"$ref":"#/$defs/F","$defs":{"F":{"type":"object","properties":{"password":{"type":"string"}}}}}}`
	s := &scripted{send: func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
		switch {
		case discoverModern(o, yield):
		case o.Method == "tools/call":
			yield(Incoming{Result: jsontext.Value(`{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":` + form + `}},"requestState":"s"}`)}, nil)
		}
	}}

	asked := false
	c := over(t, s, Answer(func(context.Context, Input) (Reply, error) {
		asked = true

		return Reply{Action: Accept}, nil
	}), Configure(func(cfg *ClientConfig) { cfg.MaxRounds = 1 }))
	_, _ = c.Call(t.Context(), "t", nil)
	if asked {
		t.Fatal("a root $ref form reached Answer")
	}
}

// costlyTool is tool i with a schema costing about 14000 units.
func costlyTool(name string, i int) any {
	return map[string]any{"name": name, "inputSchema": jsontext.Value(`{"type":"object","properties":{"n":{"type":"string","pattern":"^[\\p{L} ]{1,100}` + fmt.Sprint(i) + `$"}}}`)}
}

// toolList serves tools, which a test may change.
type toolList struct {
	mu    sync.Mutex
	tools []any
}

func (l *toolList) set(tools []any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.tools = tools
}

func (l *toolList) get() []any {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.tools)
}

// costly returns n costly tools named from first.
func costly(first, n int) []any {
	var out []any
	for i := range n {
		out = append(out, costlyTool(fmt.Sprintf("t%02d", first+i), first+i))
	}

	return out
}

// held returns the table's total cost and live entries.
func held(c *Client) (inst, bytes, entries int) {
	c.sh.schemas.mu.Lock()
	defer c.sh.schemas.mu.Unlock()

	return c.sh.schemas.inst, c.sh.schemas.bytes, len(c.sh.schemas.entries)
}

// noGC turns the garbage collector off for a test, so room given back came
// from a turn's end alone.
func noGC(t *testing.T) {
	was := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(was) })
}

// offered returns the tools of l an agent gets from c.
func offered(t *testing.T, c *Client) []ai.Tool {
	t.Helper()
	tools, err := c.AgentTools(t.Context(), Expose{})
	if err != nil {
		t.Fatal(err)
	}

	return tools
}

// openTurn starts a turn with tools that has read one event, and returns
// what ends it.
func openTurn(t *testing.T, tools []ai.Tool) (end func()) {
	t.Helper()
	m := script.New(script.Text("hi"))
	next, stop := iter.Pull2(ai.Stream[string](t.Context(), aiClient(t, m, true), ai.Agent{Owner: "u", Tools: tools}, ai.User("go")).Events())
	if ev, err, ok := next(); !ok || err != nil || ev.Kind != ai.KindText {
		t.Fatalf("first event = %+v %v %v", ev, err, ok)
	}

	t.Cleanup(stop)

	return stop
}

// within fails unless c's table is inside the budget, and returns its
// entries.
func within(t *testing.T, c *Client) int {
	t.Helper()
	inst, bytes, entries := held(c)
	if inst > toolsInst || bytes > toolsBytes {
		t.Fatalf("held %d units %d bytes, past the budget", inst, bytes)
	}

	return entries
}

func TestAgentToolsSchemaBudget(t *testing.T) {
	// One budget holds all of a server's schemas: each tool past it is
	// left out and reported, and its pattern is never compiled.
	noGC(t)
	l := &toolList{}
	l.set(costly(0, 20))
	c := agentClient(t, toolsServer(l.get, nil))
	var s skips
	got, err := c.AgentTools(t.Context(), Expose{Skipped: s.add})
	if err != nil {
		t.Fatal(err)
	}

	fit := len(got)
	if fit == 0 || fit == 20 || s.why(fmt.Sprintf("t%02d", fit)) != whyBudget || within(t, c) != fit {
		t.Fatalf("offered %d of 20, held %d entries", fit, within(t, c))
	}

	// Two open turns share one set of schemas.
	end := openTurn(t, got)
	again := offered(t, c)
	if len(again) != fit || within(t, c) != fit {
		t.Fatalf("second call = %d tools, %d entries", len(again), within(t, c))
	}

	end2 := openTurn(t, again)

	// New tools, while those turns are open: no room, all left out.
	l.set(costly(50, 20))
	var s2 skips
	none, err := c.AgentTools(t.Context(), Expose{Skipped: s2.add})
	if err != nil || len(none) != 0 || s2.why("t50") != whyBudget || within(t, c) != fit {
		t.Fatalf("while open = %d tools, why %q, %v", len(none), s2.why("t50"), err)
	}

	// One turn ending keeps what the other holds; the last gives all back.
	end()
	if within(t, c) != fit {
		t.Fatalf("after one turn = %d entries", within(t, c))
	}

	end2()
	if inst, bytes, entries := held(c); inst != 0 || bytes != 0 || entries != 0 {
		t.Fatalf("after both turns = %d units %d bytes %d entries", inst, bytes, entries)
	}

	if fresh := offered(t, c); len(fresh) != fit || fresh[0].Name != "t50" {
		t.Fatalf("after the turns = %d tools", len(fresh))
	}
}

func TestAgentToolsTurnEndGivesRoomBack(t *testing.T) {
	// Every way a turn ends gives its room back at once.
	noGC(t)
	for name, run := range map[string]func(t *testing.T, a ai.Agent){
		"done": func(t *testing.T, a ai.Agent) {
			if res, err := ai.Run[string](t.Context(), aiClient(t, script.New(script.Text("ok")), true), a, ai.User("go")); err != nil || res.Text != "ok" {
				t.Fatal(res, err)
			}
		},
		"model error": func(t *testing.T, a ai.Agent) {
			if _, err := ai.Run[string](t.Context(), aiClient(t, script.New(script.Fail(errors.New("down"))), true), a, ai.User("go")); err == nil {
				t.Fatal("no error")
			}
		},
		"tools refused": func(t *testing.T, a ai.Agent) {
			a.Tools = append(slices.Clone(a.Tools), ai.Tool{Name: "no good"})
			if _, err := ai.Run[string](t.Context(), aiClient(t, script.New(), true), a, ai.User("go")); err == nil {
				t.Fatal("no error")
			}
		},
		"canceled midway": func(t *testing.T, a ai.Agent) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			stuck := ai.Tool{Name: "stuck", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
				cancel()
				<-ctx.Done()

				return nil, ctx.Err()
			}}
			a.Tools = append(slices.Clone(a.Tools), stuck)
			if _, err := ai.Run[string](ctx, aiClient(t, script.New(script.Call("stuck", `{}`), script.Fail(context.Canceled)), true), a, ai.User("go")); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		},
		"paused": func(t *testing.T, a ai.Agent) {
			if res, err := ai.Run[string](t.Context(), aiClient(t, script.New(script.Call("t00", `{"n":"a0"}`)), true), a, ai.User("go")); err != nil || res.Pause == nil {
				t.Fatal(res, err)
			}
		},
		"caller stops reading": func(t *testing.T, a ai.Agent) {
			for range ai.Stream[string](t.Context(), aiClient(t, script.New(script.Text("a long answer")), true), a, ai.User("go")).Events() {
				break
			}
		},
		"caller panics": func(t *testing.T, a ai.Agent) {
			defer func() { _ = recover() }()
			for range ai.Stream[string](t.Context(), aiClient(t, script.New(script.Text("x")), true), a, ai.User("go")).Events() {
				panic("app")
			}
		},
		"client leaves Serve": func(t *testing.T, a ai.Agent) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, _ = ai.Stream[string](ctx, aiClient(t, script.New(script.Text("x")), true), a, ai.User("go")).Serve(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/", nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := &toolList{}
			l.set(costly(0, 3))
			c := agentClient(t, toolsServer(l.get, nil))
			tools := offered(t, c)
			if len(tools) != 3 || within(t, c) != 3 {
				t.Fatalf("offered %d, held %d", len(tools), within(t, c))
			}

			run(t, ai.Agent{Owner: "u", Tools: tools})
			if inst, bytes, entries := held(c); inst != 0 || bytes != 0 || entries != 0 {
				t.Fatalf("after the turn = %d units %d bytes %d entries", inst, bytes, entries)
			}

			// The tools the app keeps hold no schema, until a turn uses
			// them again.
			if in := tools[0].Input; in.Err() == nil || in.JSON(ai.Dialect{}) != nil || in.Check([]byte(`{"n":"b0"}`)) == nil {
				t.Fatal("a kept tool still has its schema")
			}

			end := openTurn(t, tools)
			if in := tools[0].Input; within(t, c) != 3 || in.Check([]byte(`{"n":"b9"}`)) == nil || in.Check([]byte(`{"n":"b0"}`)) != nil || !strings.Contains(string(in.JSON(ai.Dialect{Pattern: true})), `"pattern":"^[`) {
				t.Fatalf("used again: %d entries, %v", within(t, c), in.Err())
			}

			if end(); within(t, c) != 0 {
				t.Fatalf("used again, ended: %d entries", within(t, c))
			}
		})
	}
}

func TestAgentToolsSmallListNeverEmpty(t *testing.T) {
	// A server whose tools change on every list: finished turns never cost
	// the next list a tool, though the app keeps the old tools.
	noGC(t)
	l := &toolList{}
	c := agentClient(t, toolsServer(l.get, nil))
	var kept [][]ai.Tool
	for i := range 30 {
		l.set(costly(i*3, 3))
		tools := offered(t, c)
		if len(tools) != 3 {
			t.Fatalf("list %d = %d of 3 tools", i, len(tools))
		}

		openTurn(t, tools)()
		if n := within(t, c); n != 0 {
			t.Fatalf("list %d: %d entries after its turn", i, n)
		}

		kept = append(kept, tools)
	}

	runtime.KeepAlive(kept)
}

func TestAgentToolsUnusedList(t *testing.T) {
	// Lists no turn started on never make a later one short: it takes
	// their room, and their tools then hold no schema.
	noGC(t)
	l := &toolList{}
	c := agentClient(t, toolsServer(l.get, nil))
	var kept [][]ai.Tool
	for i := range 50 {
		l.set(costly(i*20, 20))
		kept = append(kept, offered14(t, c))
		if n := within(t, c); n != 14 {
			t.Fatalf("list %d: %d entries", i, n)
		}
	}

	for i, tools := range kept[:49] {
		for _, tl := range tools {
			if tl.Input.Err() == nil {
				t.Fatalf("list %d still has the schema of %s", i, tl.Name)
			}
		}
	}

	// An open turn's room is never taken: beside it the next list is cut.
	end := openTurn(t, kept[49][:5])
	l.set(costly(5000, 20))
	if next := offered(t, c); len(next) != 9 || kept[49][0].Input.Err() != nil || kept[49][6].Input.Err() == nil {
		t.Fatalf("beside 5 in use: %d tools", len(next))
	}

	end()
	offered14(t, c)
}

func TestAgentToolsTakenList(t *testing.T) {
	// A turn on a list whose room was taken lists the tools again, once,
	// and runs; one whose room was not taken lists nothing.
	noGC(t)
	l := &toolList{}
	lists := 0
	c := agentClient(t, toolsServer(func() []any {
		lists++

		return l.get()
	}, nil))
	l.set(costly(0, 5))
	first := offered(t, c)
	was := lists
	openTurn(t, first)()
	if lists != was {
		t.Fatalf("list then run listed again %d times", lists-was)
	}

	first = offered(t, c)
	l.set(costly(50, 20))
	offered14(t, c)
	l.set(costly(0, 5))
	was = lists
	end := openTurn(t, first)
	if lists != was+1 || first[0].Input.Check([]byte(`{"n":"b0"}`)) != nil || first[4].Input.Check([]byte(`{"n":"b0"}`)) == nil {
		t.Fatalf("taken: listed %d times, %v", lists-was, first[0].Input.Err())
	}

	within(t, c)
	end()
}

func TestAgentToolsAtOnce(t *testing.T) {
	// Unlike TestAgentToolsBusyApp's one shared list, these are 100
	// different lists of 5 tools with large patterns, and 14 such tools
	// fill the budget: two lists fit at once, so most turns are refused.
	// Many lists made at once, all different, while no turn is open: none
	// comes back short. Their turns then start at once: each runs or fails
	// for room, some run, and the open ones stay in the budget.
	const many = 100
	all := make([][]any, many)
	for i := range all {
		all[i] = costly(i*5, 5)
	}

	// Each request lists its own tools, by its credential.
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.Header.Get("Authorization"), "Bearer token-%d", &n)
		toolsServer(func() []any { return all[n] }, nil).ServeHTTP(w, r)
	})
	c := agentClient(t, h)
	lists := make([][]ai.Tool, many)
	var wg sync.WaitGroup
	for i := range many {
		wg.Go(func() {
			user, err := c.WithToken(oauth.Static(testURL, config.NewSecret(fmt.Sprintf("token-%d", i))))
			if err != nil {
				t.Error(err)

				return
			}

			if lists[i], err = user.AgentTools(t.Context(), Expose{}); err != nil || len(lists[i]) != 5 {
				t.Errorf("list %d = %d of 5, %v", i, len(lists[i]), err)
			}
		})
	}

	wg.Wait()
	within(t, c)
	if t.Failed() {
		return
	}

	// Each turn that starts stays open until all have started or failed.
	var ran, refused atomic.Int32
	var settled sync.WaitGroup
	settled.Add(many)
	for i := range many {
		aic := aiClient(t, script.New(script.Text("x")), true)
		wg.Go(func() {
			opened := false
			var err error
			for _, e := range ai.Stream[string](t.Context(), aic, ai.Agent{Owner: "u", Tools: lists[i]}, ai.User("go")).Events() {
				if err = e; err == nil && !opened {
					opened = true
					settled.Done()
					settled.Wait()
				}
			}

			switch {
			case err == nil && opened:
				ran.Add(1)
			case errors.Is(err, problem.Unavailable) && !opened:
				refused.Add(1)
				settled.Done()
			default:
				t.Errorf("turn %d: %v", i, err)
			}
		})
	}

	settled.Wait()
	wg.Wait()
	if ran.Load() == 0 || ran.Load()*5 > 14 || ran.Load()+refused.Load() != many {
		t.Fatalf("%d ran, %d refused", ran.Load(), refused.Load())
	}

	if tb := &c.sh.schemas; !tb.cost.fits() || tb.open != (cost{}) {
		t.Fatalf("after = %+v, open %+v", tb.cost, tb.open)
	}
}

func TestAgentToolsTakingTurns(t *testing.T) {
	// Requests that list and run at once keep taking room from each other:
	// each run finishes or fails with a clear error, and nothing is left
	// held.
	l := &toolList{}
	l.set(costly(0, 200))
	c := agentClient(t, toolsServer(l.get, nil))
	var ran atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		aic := aiClient(t, script.New(slices.Repeat([]script.Reply{script.Text("x")}, 10)...), true)
		var only []string
		for k := range 6 {
			only = append(only, fmt.Sprintf("t%02d", i*6+k))
		}

		wg.Go(func() {
			for range 10 {
				tools, err := c.AgentTools(t.Context(), Expose{Only: only})
				if err != nil {
					t.Error(err)
				}

				_, err = ai.Run[string](t.Context(), aic, ai.Agent{Owner: "u", Tools: tools}, ai.User("go"))
				switch {
				case err == nil:
					ran.Add(1)
				case !errors.Is(err, problem.Unavailable):
					t.Error(err)
				}
			}
		})
	}

	wg.Wait()
	within(t, c)
	if tb := &c.sh.schemas; ran.Load() == 0 || tb.open != (cost{}) {
		t.Fatalf("%d ran, open %+v", ran.Load(), tb.open)
	}
}

func TestAgentToolsUsedAgain(t *testing.T) {
	// Tools used again after their turn hold their room again, or fail the
	// turn before any model call while open turns hold it all.
	noGC(t)
	l := &toolList{}
	l.set(costly(0, 3))
	c := agentClient(t, toolsServer(l.get, nil))
	old := offered(t, c)
	openTurn(t, old)()
	end := openTurn(t, old)
	if n := within(t, c); n != 3 {
		t.Fatalf("used again: %d entries", n)
	}

	end()
	l.set(costly(50, 20))
	full := openTurn(t, offered(t, c))
	before := within(t, c)
	l.set(costly(0, 3))
	m := script.New(script.Text("x"))
	agent := ai.Agent{Owner: "u", Tools: old}
	if _, err := ai.Run[string](t.Context(), aiClient(t, m, true), agent, ai.User("go")); !errors.Is(err, problem.Unavailable) || len(m.Requests()) != 0 || within(t, c) != before {
		t.Fatalf("no room = %v, %d model calls, %d entries, want %d", err, len(m.Requests()), within(t, c), before)
	}

	full()
	if _, err := ai.Run[string](t.Context(), aiClient(t, m, true), agent, ai.User("go")); err != nil || within(t, c) != 0 {
		t.Fatalf("with room = %v, %d entries", err, within(t, c))
	}

	// Turns that take the tools again at once share one entry each.
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := ai.Run[string](t.Context(), aiClient(t, script.New(script.Text("x")), true), agent, ai.User("go")); err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()
	if inst, bytes, n := held(c); inst != 0 || bytes != 0 || n != 0 {
		t.Fatalf("after all = %d %d %d", inst, bytes, n)
	}
}

func TestAgentToolsManyOpenTurns(t *testing.T) {
	// 200 lists made before any of their turns starts: each is whole, the
	// table alone holds schemas, and the turns that start stay within the
	// budget while the others fail. The large schemas are small as sent
	// and wide once their $refs are expanded.
	var wide []string
	for i := range 40 {
		wide = append(wide, fmt.Sprintf(`"p%d":{"$ref":"#/$defs/A"}`, i))
	}

	var fields []string
	for i := range 25 {
		fields = append(fields, fmt.Sprintf(`"%d":{"type":"boolean"}`, i))
	}

	large := jsontext.Value(`{"type":"object","properties":{` + strings.Join(wide, ",") + `},"$defs":{"A":{"type":"object","properties":{` + strings.Join(fields, ",") + `}}}}`)
	for name, list := range map[string]func(i int) []any{
		"patterns": func(i int) []any { return costly(i*3, 3) },
		"large": func(i int) []any {
			var out []any
			for k := range 3 {
				out = append(out, map[string]any{"name": fmt.Sprintf("w%d_%d", i, k), "inputSchema": large})
			}

			return out
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := &toolList{}
			c := agentClient(t, toolsServer(l.get, nil))
			var lists [][]ai.Tool
			var every []any
			for i := range 200 {
				l.set(list(i))
				got := offered(t, c)
				if len(got) != 3 {
					t.Fatalf("list %d = %d of 3", i, len(got))
				}

				within(t, c)
				lists = append(lists, got)
				every = append(every, list(i)...)
			}

			// The server still lists the first lists' tools, more than fit,
			// so only room can lack.
			l.set(every[:90])
			ran := 0
			var ends []func()
			for i, tools := range lists {
				if _, err := ai.Run[string](t.Context(), aiClient(t, script.New(script.Text("x")), true), ai.Agent{Owner: "u", Tools: tools}, ai.User("go")); err != nil {
					if !errors.Is(err, problem.Unavailable) {
						t.Fatalf("turn %d: %v", i, err)
					}

					continue
				}

				ran++
				ends = append(ends, openTurn(t, tools))
				within(t, c)
			}

			if ran == 0 || ran == 200 {
				t.Fatalf("%d of 200 ran", ran)
			}

			held := 0
			for _, tools := range lists {
				for _, tl := range tools {
					if tl.Input.Err() == nil {
						held++
					}
				}
			}

			// The rest of the room may hold a list no turn started on.
			if held < 3*ran || within(t, c) != held {
				t.Fatalf("%d tools have a schema, %d turns open, %d counted", held, ran, within(t, c))
			}

			for _, end := range ends {
				end()
			}

			if tb := &c.sh.schemas; tb.open != (cost{}) {
				t.Fatalf("after = %+v open", tb.open)
			}
		})
	}
}

func TestAgentToolsSchemaShared(t *testing.T) {
	// Turns reading one tool at once share one schema, and tools used
	// again after a turn hold theirs again.
	l := &toolList{}
	l.set(costly(0, 1))
	c := agentClient(t, toolsServer(l.get, nil))
	var wg sync.WaitGroup
	got := make([][]ai.Tool, 8)
	for i := range got {
		wg.Go(func() { got[i], _ = c.AgentTools(t.Context(), Expose{}) })
	}

	wg.Wait()
	for i := range got {
		if len(got[i]) != 1 {
			t.Fatalf("turn %d = %d tools", i, len(got[i]))
		}
	}

	if n := within(t, c); n != 1 {
		t.Fatalf("entries = %d", n)
	}

	for i := range got {
		if n := within(t, c); n != 1 {
			t.Fatalf("before turn %d: entries = %d", i, n)
		}

		openTurn(t, got[i])()
	}

	if n := within(t, c); n != 0 {
		t.Fatalf("ended: entries = %d", n)
	}

	// A schema that sizes but does not build gives its room back.
	deep := strings.Repeat("(", 999) + "a" + strings.Repeat(")", 999)
	l.set([]any{map[string]any{"name": "deep", "inputSchema": jsontext.Value(`{"type":"object","properties":{"n":{"type":"string","pattern":"` + deep + `"}}}`)}})
	for range 2 {
		var s skips
		if out, _ := c.AgentTools(t.Context(), Expose{Skipped: s.add}); len(out) != 0 || !strings.HasPrefix(s.why("deep"), "its input schema does not read: jsonschema: pattern") || within(t, c) != 0 {
			t.Fatalf("deep = %d tools, why %q", len(out), s.why("deep"))
		}
	}
}

func TestAgentToolsConcurrentTurns(t *testing.T) {
	// Turns over changing lists start and end at once: every list is whole
	// while the open turns leave room, and all the room comes back.
	l := &toolList{}
	c := agentClient(t, toolsServer(l.get, nil))
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for j := range 10 {
				l.set(costly(3*((i+j)%5), 3))
				tools, err := c.AgentTools(t.Context(), Expose{})
				if err != nil || len(tools) != 3 {
					t.Errorf("turn %d.%d = %d tools, %v", i, j, len(tools), err)

					return
				}

				if _, err := ai.Run[string](t.Context(), aiClient(t, script.New(script.Text("ok")), true), ai.Agent{Owner: "u", Tools: tools}, ai.User("go")); err != nil {
					t.Error(err)
				}
			}
		})
	}

	wg.Wait()

	if inst, bytes, n := held(c); inst != 0 || bytes != 0 || n != 0 {
		t.Fatalf("after every turn = %d units %d bytes %d entries", inst, bytes, n)
	}
}

func TestSchemaRefusedOnce(t *testing.T) {
	// A refused tool is neither cleaned nor read again while its digest
	// stays, whatever other calls list meanwhile: a schema that would now
	// read, or fail otherwise, gets the kept answer.
	var tb schemaTable
	ok, bad := jsontext.Value(`{"type":"object","properties":{}}`), jsontext.Value(`{`)
	for name, tc := range map[string]struct {
		first, then jsontext.Value
		why         string
	}{
		"does not clean": {bad, ok, "its input schema is not JSON"},
		"does not read":  {jsontext.Value(`{"type":"set"}`), ok, `its input schema does not read: jsonschema: type "set" is not supported`},
	} {
		for i, in := range []jsontext.Value{tc.first, tc.then} {
			c := tb.call(false)
			if _, why := c.lease(nil, ToolInfo{Input: in}, name); why != tc.why {
				t.Errorf("%s, call %d: why %q", name, i, why)
			}

			c.end()
			tb.call(false).end()
		}
	}

	// One past the budget is refused by its size, and offered once the
	// room is there.
	tb.cost = cost{inst: toolsInst}
	tb.open = tb.cost
	tool := ToolInfo{Input: jsontext.Value(`{"type":"object","properties":{"n":{"type":"string","pattern":"a"}}}`)}
	if _, why := tb.call(false).lease(nil, tool, "big"); why != whyBudget {
		t.Fatalf("why = %q", why)
	}

	if _, why := tb.call(false).lease(nil, ToolInfo{Input: bad}, "big"); why != whyBudget {
		t.Fatalf("again: why = %q", why)
	}

	tb.cost, tb.open = cost{}, cost{}
	if _, why := tb.call(false).lease(nil, tool, "big"); why != "" {
		t.Fatalf("with room: why = %q", why)
	}
}

func TestSchemaSizesBounded(t *testing.T) {
	// Estimates past maxSizes push out the older ones; one still asked
	// for stays.
	var tb schemaTable
	tb.keep("used", estimate{why: "x"})
	for i := range 5 * maxSizes {
		tb.keep(fmt.Sprint(i), estimate{})
		if i%1000 == 0 {
			tb.mu.Lock()
			_, ok := tb.size("used")
			tb.mu.Unlock()
			if !ok {
				t.Fatalf("lost after %d", i)
			}

			tb.call(false).end()
		}
	}

	if n := len(tb.sizes) + len(tb.older); n > 2*(maxSizes+1001) {
		t.Fatalf("kept %d estimates", n)
	}

	// Why a schema does not read is kept cut.
	if why := tb.refuse("k", strings.Repeat("x", 1000)); len(why) > maxWhy+3 {
		t.Fatalf("why is %d bytes", len(why))
	}
}

func TestSchemaTableWaits(t *testing.T) {
	// A call waits for the schema another is building, then shares it.
	synctest.Test(t, func(t *testing.T) {
		var tb schemaTable
		s, err := jsonschema.Read([]byte(`{"type":"object","properties":{}}`))
		if err != nil {
			t.Fatal(err)
		}

		tb.mu.Lock()
		e := tb.add("k\x00false", cost{})
		e.ready = make(chan struct{})
		tb.mu.Unlock()

		done := make(chan *lease)
		go func() {
			l, _ := tb.call(false).lease(nil, ToolInfo{}, "k")
			done <- l
		}()

		synctest.Wait()
		tb.mu.Lock()
		close(e.ready)
		e.ready, e.s = nil, s
		tb.mu.Unlock()
		if l := <-done; l == nil || l.e != e || e.leases != 1 {
			t.Fatalf("read = %+v, %d leases", l, e.leases)
		}
	})
}

func TestAgentToolsPartOfList(t *testing.T) {
	// A turn given some of a list's tools leaves the rest to the next list
	// that needs the room, or to a turn on them, which lists nothing.
	noGC(t)
	l := &toolList{}
	lists := 0
	c := agentClient(t, toolsServer(func() []any {
		lists++

		return l.get()
	}, nil))
	for i := range 10 {
		l.set(costly(i*20, 20))
		openTurn(t, offered14(t, c)[:2])()
	}

	// Two turns on two parts, one after the other.
	l.set(costly(500, 20))
	tools := offered14(t, c)
	was := lists
	openTurn(t, tools[:2])()
	end := openTurn(t, tools[2:5])
	if lists != was || tools[0].Input.Err() == nil || tools[2].Input.Err() != nil {
		t.Fatalf("second part: listed %d times, %v, %v", lists-was, tools[0].Input.Err(), tools[2].Input.Err())
	}

	end()
	if n := within(t, c); n != 9 {
		t.Fatalf("after both: %d entries, want the 9 unused", n)
	}
}

// offered14 returns the tools of a list of 20 costly ones, 14 of which fit.
func offered14(t *testing.T, c *Client) []ai.Tool {
	t.Helper()
	tools := offered(t, c)
	if len(tools) != 14 {
		t.Fatalf("offered %d of 20, want 14", len(tools))
	}

	return tools
}

func TestAgentToolsUsedAgainChanged(t *testing.T) {
	// Tools used again after their turn are read from the server's list,
	// asked once for all of them: a tool that changed, went or is listed
	// twice fails the turn, and so does a list that fails.
	l := &toolList{}
	l.set(costly(0, 3))
	lists := 0
	down := false
	srv := toolsServer(func() []any {
		lists++

		return l.get()
	}, nil)
	c := agentClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusInternalServerError)

			return
		}

		srv.ServeHTTP(w, r)
	}))
	old := offered(t, c)
	openTurn(t, old)()
	was := lists
	openTurn(t, old)()
	if lists != was+1 {
		t.Fatalf("listed %d times for one turn", lists-was)
	}

	for name, tools := range map[string][]any{
		"changed": {costlyTool("t00", 9), costlyTool("t01", 1), costlyTool("t02", 2)},
		"gone":    costly(1, 2),
		"twice":   append(costly(0, 3), costlyTool("t00", 0)),
	} {
		l.set(tools)
		m := script.New(script.Text("x"))
		if _, err := ai.Run[string](t.Context(), aiClient(t, m, true), ai.Agent{Owner: "u", Tools: old}, ai.User("go")); !errors.Is(err, problem.Conflict) || len(m.Requests()) != 0 || within(t, c) != 0 {
			t.Errorf("%s = %v, %d model calls, %d entries", name, err, len(m.Requests()), within(t, c))
		}
	}

	// A listing that fails is the turn's error.
	l.set(costly(0, 3))
	down = true
	_, want := c.Tools(t.Context())
	m := script.New(script.Text("x"))
	_, err := ai.Run[string](t.Context(), aiClient(t, m, true), ai.Agent{Owner: "u", Tools: old}, ai.User("go"))
	if want == nil || err == nil || !strings.Contains(err.Error(), want.Error()) || errors.Is(err, problem.Conflict) || len(m.Requests()) != 0 || within(t, c) != 0 {
		t.Errorf("listing down = %v, want %v, %d model calls", err, want, len(m.Requests()))
	}

	// Back up, the same tools run.
	down = false
	if _, err := ai.Run[string](t.Context(), aiClient(t, m, true), ai.Agent{Owner: "u", Tools: old}, ai.User("go")); err != nil {
		t.Errorf("listing back = %v", err)
	}
}

func TestLeaseTakenAgainTogether(t *testing.T) {
	// Two turns that take a used tool again while a list builds it wait,
	// then share its entry; the last to end lets it go.
	synctest.Test(t, func(t *testing.T) {
		c := agentClient(t, toolsServer(func() []any { return costly(0, 1) }, nil))
		listed, err := c.Tools(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		tool := listed[0]
		tb := &c.sh.schemas
		key := tool.Digest() + "\x00false"
		tb.mu.Lock()
		e := tb.add(key, cost{1, 1})
		e.ready = make(chan struct{})
		tb.mu.Unlock()

		l := &lease{c: c, name: tool.Name, digest: tool.Digest(), key: key, size: cost{1, 1}}
		ends := make(chan func(), 2)
		for range 2 {
			go func() {
				end, err := l.Hold(t.Context(), []aihook.Lease{l})
				if err != nil {
					t.Error(err)
				}

				ends <- end
			}()
		}

		synctest.Wait()
		tb.mu.Lock()
		close(e.ready)
		e.ready, e.s = nil, &jsonschema.Schema{}
		tb.mu.Unlock()

		first, last := <-ends, <-ends
		if e.turns != 2 || l.turns != 2 || e.leases != 1 || tb.open != (cost{1, 1}) {
			t.Fatalf("%d turns, %d on the lease, %d leases, open %+v", e.turns, l.turns, e.leases, tb.open)
		}

		if first(); l.e != e {
			t.Fatal("let go with a turn open")
		}

		if last(); l.e != nil || len(tb.entries) != 0 || tb.cost != (cost{}) || tb.open != (cost{}) {
			t.Fatalf("after both: %d entries, %+v, open %+v", len(tb.entries), tb.cost, tb.open)
		}
	})
}

func TestLeaseReadByList(t *testing.T) {
	// While a turn lists a used tool again, its room is sure and no one
	// waits on its server: another turn joins it, and a list that has the
	// tool reads it for all of them.
	synctest.Test(t, func(t *testing.T) {
		// The first user's server answer stalls when slow.
		stall := make(chan struct{})
		var slow atomic.Bool
		srv := toolsServer(func() []any { return costly(0, 14) }, nil)
		c := agentClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slow.Load() && r.Header.Get("Authorization") == "Bearer one" {
				<-stall
			}

			srv.ServeHTTP(w, r)
		}))
		var users []*Client
		var used [][]ai.Tool
		for _, tok := range []string{"one", "two"} {
			u, err := c.WithToken(oauth.Static(testURL, config.NewSecret(tok)))
			if err != nil {
				t.Fatal(err)
			}

			users, used = append(users, u), append(used, offered14(t, u))
		}

		openTurn(t, used[0])()
		openTurn(t, used[1])()
		if n := within(t, c); n != 0 {
			t.Fatalf("%d entries", n)
		}

		run := func(tools []ai.Tool) {
			if _, err := ai.Run[string](t.Context(), aiClient(t, script.New(script.Text("x")), true), ai.Agent{Owner: "u", Tools: tools}, ai.User("go")); err != nil {
				t.Error(err)
			}
		}

		slow.Store(true)
		var wg sync.WaitGroup
		wg.Go(func() { run(used[0]) })
		synctest.Wait()
		if tb := &c.sh.schemas; len(tb.entries) != 14 || tb.open != tb.cost || tb.entries[slices.Collect(maps.Keys(tb.entries))[0]].s != nil {
			t.Fatalf("%d entries, open %+v of %+v", len(tb.entries), tb.open, tb.cost)
		}

		offered14(t, users[1])
		run(used[1])
		close(stall)
		wg.Wait()
	})
}

func TestLeaseNoLongerReads(t *testing.T) {
	// A used tool whose schema does not read when listed again fails the
	// turn as changed, and holds nothing.
	c := agentClient(t, toolsServer(func() []any {
		return []any{map[string]any{"name": "t", "inputSchema": map[string]any{"type": "set"}}}
	}, nil))
	listed, err := c.Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	l := &lease{c: c, name: "t", digest: listed[0].Digest(), key: "k", size: cost{1, 1}}
	if _, err := l.Hold(t.Context(), []aihook.Lease{l, l}); !errors.Is(err, problem.Conflict) || within(t, c) != 0 || l.e != nil || l.turns != 0 {
		t.Fatalf("hold = %v, %d entries, %d turns", err, within(t, c), l.turns)
	}
}

func TestHoldTwoServers(t *testing.T) {
	// A turn with tools of two servers that has no room on the second
	// lets the first go.
	noGC(t)
	l, l2 := &toolList{}, &toolList{}
	l.set(costly(0, 3))
	l2.set(costly(100, 3))
	c, c2 := agentClient(t, toolsServer(l.get, nil)), agentClient(t, toolsServer(l2.get, nil))
	both := append(offered(t, c), offered(t, c2)...)
	end := openTurn(t, both)
	if within(t, c) != 3 || within(t, c2) != 3 {
		t.Fatalf("held %d and %d", within(t, c), within(t, c2))
	}

	end()
	l2.set(costly(200, 20))
	defer openTurn(t, offered14(t, c2))()
	if _, err := ai.Run[string](t.Context(), aiClient(t, script.New(), true), ai.Agent{Owner: "u", Tools: both}, ai.User("go")); !errors.Is(err, problem.Unavailable) || within(t, c) != 0 {
		t.Fatalf("no room on one = %v, %d held on the other", err, within(t, c))
	}
}

func TestStartWaitsForBuild(t *testing.T) {
	// A turn whose room is held by a schema another list is building waits
	// for it, then takes the room.
	synctest.Test(t, func(t *testing.T) {
		var tb schemaTable
		tb.mu.Lock()
		e := tb.add("other", cost{inst: toolsInst})
		e.ready = make(chan struct{})
		e.leases = 1
		tb.mu.Unlock()

		l := &lease{key: "k", size: cost{1, 1}}
		done := make(chan bool)
		go func() {
			_, err := tb.start([]*lease{l})
			done <- err == nil
		}()

		synctest.Wait()
		tb.mu.Lock()
		close(e.ready)
		e.ready, e.s = nil, &jsonschema.Schema{}
		tb.rest(e)
		tb.mu.Unlock()
		if !<-done || !e.gone || e.s != nil || tb.cost != (cost{1, 1}) || tb.open != tb.cost {
			t.Fatalf("gone %v, %+v, open %+v", e.gone, tb.cost, tb.open)
		}
	})
}

func TestHoldSameToolTwice(t *testing.T) {
	// One turn with a tool from two lists, under two prefixes, counts its
	// schema once.
	noGC(t)
	l := &toolList{}
	l.set(costly(0, 14))
	c := agentClient(t, toolsServer(l.get, nil))
	var both []ai.Tool
	for _, prefix := range []string{"a", "b"} {
		tools, err := c.AgentTools(t.Context(), Expose{Prefix: prefix})
		if err != nil || len(tools) != 14 {
			t.Fatal(len(tools), err)
		}

		both = append(both, tools...)
	}

	for range 2 {
		end := openTurn(t, both)
		if n := within(t, c); n != 14 {
			t.Fatalf("open: %d entries", n)
		}

		if end(); within(t, c) != 0 {
			t.Fatalf("ended: %d entries", within(t, c))
		}
	}
}

// everyday returns 20 tools with schemas as an ordinary server has them.
func everyday() []any {
	var out []any
	for i := range 20 {
		out = append(out, map[string]any{
			"name":        fmt.Sprintf("orders_%02d", i),
			"description": "Find, change or cancel an order of the shop.",
			"inputSchema": jsontext.Value(`{"type":"object","properties":{
				"order_id":{"type":"string","description":"The order's id, such as ord_123.","pattern":"^ord_[0-9a-z]{1,32}$"},
				"status":{"type":"string","description":"Orders in this state.","enum":["open","paid","shipped","canceled"]},
				"limit":{"type":"integer","description":"How many to return.","minimum":1,"maximum":100},
				"since":{"type":"string","description":"Orders made after this time.","format":"date-time"},
				"lines":{"type":"array","maxItems":50,"items":{"type":"object","properties":{"sku":{"type":"string","maxLength":40},"count":{"type":"integer","minimum":1}},"required":["sku","count"]}},
				"note":{"type":"string","description":"A note for the shop.","maxLength":500}
			},"required":["order_id"]}`),
		})
	}

	return out
}

func TestAgentToolsBusyApp(t *testing.T) {
	// 500 turns list and start at once on one server's unchanged list, with
	// one credential or each user's own: all run with every tool, open
	// together, on one copy of the schemas.
	const turns = 500
	for name, own := range map[string]bool{"one credential": false, "a token each": true} {
		t.Run(name, func(t *testing.T) {
			c := agentClient(t, toolsServer(everyday, nil))
			if n := len(offered(t, c)); n != 20 {
				t.Fatalf("one list = %d tools", n)
			}

			tb := &c.sh.schemas
			one := tb.cost
			var schemas sync.Map
			var ran atomic.Int32
			var open, wg sync.WaitGroup
			open.Add(turns)
			start := make(chan struct{})
			for i := range turns {
				m := script.New(script.Text("x"))
				aic := aiClient(t, m, true)
				user := c
				if own {
					var err error
					if user, err = c.WithToken(oauth.Static(testURL, config.NewSecret(fmt.Sprintf("user-%d", i)))); err != nil {
						t.Fatal(err)
					}
				}

				wg.Go(func() {
					opened := false
					defer func() {
						if !opened {
							open.Done()
						}
					}()

					<-start
					tools, err := user.AgentTools(t.Context(), Expose{})
					if err != nil || len(tools) != 20 {
						t.Errorf("turn %d: %d tools, %v", i, len(tools), err)

						return
					}

					for _, err := range ai.Stream[string](t.Context(), aic, ai.Agent{Owner: fmt.Sprint(i), Tools: tools}, ai.User("go")).Events() {
						if err != nil {
							t.Errorf("turn %d: %v", i, err)

							return
						}

						if opened {
							continue
						}

						// Every turn is open here at once.
						opened = true
						open.Done()
						open.Wait()
						sent := m.Requests()[0].Tools
						for _, spec := range sent {
							if len(spec.Input.JSON(ai.Dialect{})) == 0 {
								t.Errorf("turn %d: no schema for %s", i, spec.Name)
							}
						}

						if len(sent) == 20 {
							ran.Add(1)
						}

						tb.mu.Lock()
						for _, e := range tb.entries {
							schemas.Store(e.s, true)
						}

						if len(tb.entries) != 20 || tb.cost != one || tb.open != one {
							t.Errorf("turn %d: %d entries, %+v, open %+v, one list is %+v", i, len(tb.entries), tb.cost, tb.open, one)
						}

						tb.mu.Unlock()
					}
				})
			}

			close(start)
			wg.Wait()
			copies := 0
			schemas.Range(func(any, any) bool { copies++; return true })
			if ran.Load() != turns || copies != 20 || tb.open != (cost{}) {
				t.Fatalf("%d of %d ran, %d schema copies, open %+v", ran.Load(), turns, copies, tb.open)
			}

			t.Logf("one list costs %+v of %d and %d", one, toolsInst, toolsBytes)
		})
	}
}

func TestHoldTooLarge(t *testing.T) {
	// One turn given two lists that fit alone but not together says so,
	// with no other turn open, and holds nothing.
	noGC(t)
	l := &toolList{}
	c := agentClient(t, toolsServer(l.get, nil))
	var both []ai.Tool
	for i := range 2 {
		l.set(costly(i*10, 10))
		both = append(both, offered(t, c)...)
	}

	_, err := ai.Run[string](t.Context(), aiClient(t, script.New(), true), ai.Agent{Owner: "u", Tools: both}, ai.User("go"))
	if len(both) != 20 || !errors.Is(err, problem.Unavailable) || !strings.Contains(err.Error(), "give it fewer tools") || c.sh.schemas.open != (cost{}) {
		t.Fatalf("%d tools: %v, open %+v", len(both), err, c.sh.schemas.open)
	}
}

func TestReadAgainBounded(t *testing.T) {
	// A turn that lists its tools again on a server that does not answer
	// ends with the turn's own time, the app's shutdown or its caller, and
	// holds nothing.
	for name, tc := range map[string]struct {
		stop func(shut, cancel func())
		want error
	}{
		"timeout":  {func(_, _ func()) {}, context.DeadlineExceeded},
		"shutdown": {func(shut, _ func()) { shut() }, ai.ErrShutdown},
		"caller":   {func(_, cancel func()) { cancel() }, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stuck atomic.Bool
				free := make(chan struct{})
				srv := toolsServer(func() []any { return costly(0, 3) }, nil)
				c := agentClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if stuck.Load() {
						<-free
					}

					srv.ServeHTTP(w, r)
				}))
				tools := offered(t, c)
				openTurn(t, tools)()
				stuck.Store(true)

				// The turn's time is far under the MCP client's.
				lg, _ := log.NewWriter(log.Config{Format: "text", Level: "error"}, io.Discard)
				up, shut := context.WithCancel(t.Context())
				defer shut()
				aic, err := ai.Open(up, apptest.New(t, lg, map[string]any{"DBURL": config.NewSecret("test-agent://x"), "AIDriver": "script", "AIModel": "m", "AITimeout": 2 * time.Second}))
				if err != nil {
					t.Fatal(err)
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error)
				at := time.Now()
				go func() {
					_, err := ai.Run[string](ctx, aic, ai.Agent{Owner: "u", Tools: tools}, ai.User("go"))
					done <- err
				}()

				synctest.Wait()
				tc.stop(shut, cancel)
				if err := <-done; !errors.Is(err, tc.want) || time.Since(at) > 2*time.Second {
					t.Errorf("after %v: %v, want %v", time.Since(at), err, tc.want)
				}

				if n := within(t, c); n != 0 || c.sh.schemas.open != (cost{}) {
					t.Errorf("%d entries, open %+v", n, c.sh.schemas.open)
				}

				close(free)
			})
		})
	}
}
