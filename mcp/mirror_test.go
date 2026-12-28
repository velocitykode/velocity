package mcp

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestMirrorsOf(t *testing.T) {
	for _, c := range []struct {
		schema string
		want   string
		err    string
	}{
		{`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"},"deep":{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"N"}}}}}`, "Region=region N=deep.n", ""},
		{``, "", ""},
		{`{"type":"object"}`, "", ""},
		{`x`, "", "not JSON"},
		{`{"x-mcp-header":"Root"}`, "", "properties alone"},
		{`{"properties":{"a":{"type":"array","items":{"type":"string","x-mcp-header":"A"}}}}`, "", "properties alone"},
		{`{"anyOf":[{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}]}`, "", "properties alone"},
		{`{"properties":{"a":{"type":"string","x-mcp-header":"Bad Name"}}}`, "", "not a header token"},
		{`{"properties":{"a":{"type":"string","x-mcp-header":7}}}`, "", "not a header token"},
		{`{"properties":{"a":{"type":"object","x-mcp-header":"A"}}}`, "", "not a string"},
		{`{"properties":{"a":{"type":"string","x-mcp-header":"A"},"b":{"type":"string","x-mcp-header":"a"}}}`, "", "used twice"},
	} {
		var schema jsontext.Value
		if c.schema != "" {
			schema = jsontext.Value(c.schema)
		}

		marks, err := mirrorsOf(schema)
		var got []string
		for _, m := range marks {
			got = append(got, m.header+"="+strings.Join(m.path, "."))
		}

		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err = %v, want %q", c.schema, err, c.err)
			}

			continue
		}

		// Map order: compare as a set.
		for _, g := range got {
			if !strings.Contains(c.want, g) {
				t.Errorf("%s: mark %s, want %s", c.schema, g, c.want)
			}
		}

		if err != nil || len(got) != len(strings.Fields(c.want)) {
			t.Errorf("%s: marks %v %v, want %s", c.schema, got, err, c.want)
		}
	}
}

func TestHeadersOf(t *testing.T) {
	marks := []mark{{"S", []string{"s"}}, {"N", []string{"n"}}, {"B", []string{"b"}}, {"Z", []string{"z"}}, {"D", []string{"d", "x"}}, {"O", []string{"o"}}}
	got := headersOf(marks, jsontext.Value(`{"s":"hi","n":1.50,"b":true,"z":null,"d":{"x":"deep"},"o":{}}`))
	if fmt.Sprint(got) != "map[B:true D:deep N:1.50 S:hi]" {
		t.Fatalf("headers = %v", got)
	}

	if headersOf(nil, jsontext.Value(`{}`)) != nil {
		t.Fatal("headers without marks")
	}

	// Header values: plain when safe, base64 otherwise.
	for v, want := range map[string]string{"us-west1": "us-west1", "Hello, 世界": "=?base64?SGVsbG8sIOS4lueVjA==?=", " padded ": "=?base64?IHBhZGRlZCA=?=", "=?base64?x?=": "=?base64?PT9iYXNlNjQ/eD89?="} {
		if got := encodeHeader(v); got != want {
			t.Errorf("encodeHeader(%q) = %q, want %q", v, got, want)
		}
	}

	// Marks leave a schema a model reads.
	if got := string(stripMarks(jsontext.Value(`{"properties":{"a":{"type":"string","x-mcp-header":"A"}},"allOf":[{"x-mcp-header":"B"}]}`))); strings.Contains(got, "x-mcp-header") {
		t.Fatalf("stripped = %s", got)
	}

	if got := string(stripMarks(jsontext.Value(`x`))); got != "x" {
		t.Fatalf("bad schema = %s", got)
	}
}

func TestMarkedCall(t *testing.T) {
	// A server whose tool marks region: a call without the header is
	// -32020; the client lists the tools again and sends it once more.
	var listed atomic.Int32
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		switch r.Method {
		case "tools/list":
			listed.Add(1)
			replyJSON(w, r.ID, map[string]any{"tools": []any{
				map[string]any{"name": "deploy", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"region": map[string]any{"type": "string", "x-mcp-header": "Region"}}}},
				map[string]any{"name": "broken", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"r": map[string]any{"type": "object", "x-mcp-header": "R"}}}},
			}})
		case "tools/call":
			if r.H.Get("Mcp-Param-Region") != "eu" || r.H.Get(headerName) != "deploy" {
				replyErr(w, http.StatusBadRequest, r.ID, -32020, "header mismatch")

				return
			}

			replyJSON(w, r.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}})
		}
	}

	_, logs, open := clientApp(t, nil)
	c, err := open(testURL, Over(Handler(f)))
	if err != nil {
		t.Fatal(err)
	}

	r, err := c.Call(t.Context(), "deploy", map[string]string{"region": "eu"})
	if err != nil || r.Content[0].Text != "ok" || listed.Load() != 1 {
		t.Fatalf("call = %+v %v, listed %d", r, err, listed.Load())
	}

	// The tool whose marks break the spec was left out and logged.
	tools, _ := c.Tools(t.Context())
	if len(tools) != 1 || !strings.Contains(logs.String(), "x-mcp-header marks break the spec") {
		t.Fatalf("tools = %+v, log %s", tools, logs)
	}

	// A mismatch that stays fails after one more try; a list that fails
	// on the way fails the call.
	if _, err := c.Call(t.Context(), "deploy", map[string]string{"region": "us"}); err == nil {
		t.Fatal("a mismatch passed")
	}

	f.serve = func(w http.ResponseWriter, r fakeReq) {
		replyErr(w, http.StatusBadRequest, r.ID, -32020, "header mismatch")
	}
	if _, err := c.Call(t.Context(), "deploy", nil); err == nil {
		t.Fatal("a failed re-list passed")
	}
}

func TestClientListen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, h := remote(t, nil)
		c := connectTo(t, h)

		// Changes come as they happen; the server's shutdown ends it.
		var got []Change
		done := make(chan error, 1)
		go func() {
			for ch, err := range c.Listen(t.Context(), Filter{Tools: true, Resources: true, URIs: []string{"app://a"}}) {
				if err != nil {
					done <- err

					return
				}

				got = append(got, ch)
			}

			done <- nil
		}()
		synctest.Wait()
		_ = s.Changed(t.Context(), nil, KindTool, KindTemplate)
		_ = s.Updated(t.Context(), nil, "app://a")
		synctest.Wait()
		s.Close()
		if err := <-done; err != nil || fmt.Sprint(got) != "[{tool } {resource } {resource app://a}]" {
			t.Fatalf("listen = %v %v", got, err)
		}

		// Leaving the loop at the first change ends it.
		srv2, h2 := remote(t, nil)
		c2 := connectTo(t, h2)
		left := make(chan Change, 1)
		go func() {
			for ch := range c2.Listen(t.Context(), Filter{Prompts: true}) {
				left <- ch

				return
			}
		}()
		synctest.Wait()
		_ = srv2.Changed(t.Context(), nil, KindPrompt)
		if ch := <-left; ch.Kind != KindPrompt {
			t.Fatalf("left at %+v", ch)
		}
	})
}

func TestClientListenErrors(t *testing.T) {
	// A server that answers a listen with an error, and one that fails.
	f := &fake{}
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		if discovered(w, r) {
			return
		}

		replyErr(w, http.StatusBadRequest, r.ID, -32602, "no listens here")
	}

	for _, err := range connectTo(t, f).Listen(t.Context(), Filter{}) {
		if err == nil || !strings.Contains(err.Error(), "no listens here") {
			t.Fatalf("listen = %v", err)
		}
	}

	bad := &fake{serve: func(w http.ResponseWriter, r fakeReq) { w.WriteHeader(http.StatusInternalServerError) }}
	for _, err := range connectTo(t, bad).Listen(t.Context(), Filter{}) {
		if err == nil {
			t.Fatal("a failed probe passed")
		}
	}

	src := &countingSource{err: fmt.Errorf("no token")}
	c := connectTo(t, f, Token(src))
	c.sh.era.Store(eraModern)
	for _, err := range c.Listen(t.Context(), Filter{}) {
		if err == nil || !strings.Contains(err.Error(), "no token") {
			t.Fatalf("token = %v", err)
		}
	}

	// A stream of notices the listen does not know, then the end.
	f.serve = func(w http.ResponseWriter, r fakeReq) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{}}`)
		fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, r.ID))
	}
	c.src = nil
	n := 0
	for range c.Listen(context.Background(), Filter{}) {
		n++
	}

	if n != 0 {
		t.Fatalf("yielded %d", n)
	}
}
