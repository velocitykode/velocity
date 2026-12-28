package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/oauth"
)

// oldServer is a 2025 server without sessions it forgot: it refuses
// server/discover as probe says, opens a session per initialize, and
// answers tools/call with a stream that asks the client things first.
type oldServer struct {
	fake
	probe    string
	version  string
	sessions sync.Map
	n        atomic.Int32
	answers  chan string
}

func newOldServer(probe string) *oldServer {
	o := &oldServer{probe: probe, version: "2025-11-25", answers: make(chan string, 8)}
	o.serve = o.handle

	return o
}

func (o *oldServer) handle(w http.ResponseWriter, r fakeReq) {
	switch r.Method {
	case "server/discover":
		switch o.probe {
		case "method":
			replyErr(w, 200, r.ID, -32601, "method not found")
		case "405":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}

		return
	case "initialize":
		if r.H.Get(headerVersion) != "2025-11-25" || string(r.Params["protocolVersion"]) != `"2025-11-25"` {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		id := fmt.Sprintf("s%d", o.n.Add(1))
		o.sessions.Store(id, true)
		w.Header().Set("Mcp-Session-Id", id)
		replyJSON(w, r.ID, map[string]any{"protocolVersion": o.version, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "old"}, "instructions": "old ways"})

		return
	case "DELETE":
		o.sessions.Delete(r.H.Get("Mcp-Session-Id"))
		w.WriteHeader(http.StatusAccepted)

		return
	}

	// Everything else needs a live session.
	if _, ok := o.sessions.Load(r.H.Get("Mcp-Session-Id")); !ok {
		w.WriteHeader(http.StatusNotFound)

		return
	}

	switch r.Method {
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "":
		// An answer to one of the server's requests.
		o.answers <- string(r.ID)
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		replyJSON(w, r.ID, map[string]any{"tools": []any{map[string]any{"name": "t", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "object", "x-mcp-header": "Bad"}}}}}, "ttlMs": 60000})
	case "tools/call":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, ev := range []string{
			`{"jsonrpc":"2.0","id":"e1","method":"elicitation/create","params":{"message":"Name?","requestedSchema":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}}}`,
			`{"jsonrpc":"2.0","id":"p1","method":"ping"}`,
			`{"jsonrpc":"2.0","id":"u1","method":"sampling/createMessage"}`,
			`{"jsonrpc":"2.0","id":"x9","result":{}}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", ev)
			w.(http.Flusher).Flush()
		}

		got := []string{<-o.answers, <-o.answers, <-o.answers}
		fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":%q}]}}`, r.ID, strings.Join(got, ",")))
	default:
		replyErr(w, 200, r.ID, -32601, "method not found")
	}
}

func TestLegacyClient(t *testing.T) {
	for _, probe := range []string{"method", "404", "405"} {
		t.Run(probe, func(t *testing.T) {
			o := newOldServer(probe)
			c := connectTo(t, o, Answer(func(context.Context, Input) (Reply, error) {
				return Reply{Action: Accept, Content: jsontext.Value(`{"name":"ann"}`)}, nil
			}))
			ctx := t.Context()

			// The probe marks the era; Discover is the session's initialize.
			info, err := c.Discover(ctx)
			if err != nil || info.Version != "2025-11-25" || info.Server.Name != "old" || info.Instructions != "old ways" || info.Caps.Tools == nil {
				t.Fatalf("discover = %+v %v", info, err)
			}

			// Lists are not kept, and marks are not read.
			for range 2 {
				if tools, err := c.Tools(ctx); err != nil || len(tools) != 1 {
					t.Fatalf("tools = %+v %v", tools, err)
				}
			}

			if o.count("tools/list") != 2 || o.count("server/discover") != 1 || o.count("initialize") != 1 {
				t.Fatalf("counts = %v", o.counts)
			}

			// The stream's requests are answered: the form, ping, and the
			// one the client does not serve.
			r, err := c.Call(ctx, "t", nil)
			if err != nil || len(r.Content) != 1 || !strings.Contains(r.Content[0].Text, `"e1"`) || !strings.Contains(r.Content[0].Text, `"u1"`) {
				t.Fatalf("call = %+v %v", r, err)
			}

			// Listen is not for a 2025 server.
			for _, err := range c.Listen(ctx, Filter{Tools: true}) {
				if !errors.Is(err, ErrLegacy) {
					t.Fatalf("listen = %v", err)
				}
			}
		})
	}
}

func TestLegacySessions(t *testing.T) {
	o := newOldServer("404")
	c := connectTo(t, o, Configure(func(cfg *ClientConfig) { cfg.MaxSessions = 1 }), Token(oauth.Static(testURL, config.NewSecret("a"))))
	ctx := t.Context()
	if _, err := c.Tools(ctx); err != nil {
		t.Fatal(err)
	}

	// Another credential has its own session; the first, pushed out, is
	// ended with a DELETE.
	b, _ := c.WithToken(oauth.Static(testURL, config.NewSecret("b")))
	if _, err := b.Tools(ctx); err != nil {
		t.Fatal(err)
	}

	if o.count("initialize") != 2 || o.count("DELETE") != 1 {
		t.Fatalf("counts = %v", o.counts)
	}

	// The server forgot b's session: it opens again, once.
	o.sessions.Delete("s2")
	if _, err := b.Tools(ctx); err != nil || o.count("initialize") != 3 {
		t.Fatalf("reopen = %v %v", err, o.counts)
	}

	// A server that agrees a version the client does not speak is refused;
	// one that refuses initialize fails the call.
	bad := newOldServer("404")
	bad.version = "1999-01-01"
	if _, err := connectTo(t, bad).Tools(ctx); !errors.Is(err, ErrVersion) {
		t.Fatalf("bad version = %v", err)
	}

	// A probe that fails as the server's fault is no era.
	if _, err := connectTo(t, newOldServer("500")).Tools(ctx); err == nil {
		t.Fatal("a 500 probe passed")
	}
}

func TestSessionsStore(t *testing.T) {
	// drop forgets only the scope's own session.
	ss := newSessions(4)
	a := &session{scope: "a", id: "1"}
	ss.add(a)
	ss.drop("a", &session{scope: "a"})
	if ss.get("a") != a {
		t.Fatal("dropped another's session")
	}

	ss.drop("a", a)
	if ss.get("a") != nil {
		t.Fatal("kept a dropped session")
	}
}
