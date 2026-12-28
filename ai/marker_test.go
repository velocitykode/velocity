package ai

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/webtest"
)

// spans keeps the spans an app exports.
type spans struct {
	mu  sync.Mutex
	got []trace.SpanData
}

func (s *spans) Export(_ context.Context, sd []trace.SpanData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range sd {
		d.Attrs = append([]slog.Attr(nil), d.Attrs...)
		s.got = append(s.got, d)
	}

	return nil
}

// allowed are the only AI attribute keys a span may carry.
var allowed = map[string]bool{
	attrOperation: true, attrProvider: true, attrReqModel: true, attrRespModel: true, attrRespID: true, attrFinish: true,
	attrStream: true, attrFirstChunk: true, attrIn: true, attrOut: true, attrCacheRead: true, attrCacheWrite: true,
	attrAgent: true, attrTool: true, attrCallID: true, attrStep: true, attrSteps: true, attrStop: true,
}

// TestNoText runs a turn through a web handler whose prompt, instructions,
// reply, tool arguments, tool result, tool error and provider error body
// all hold a marker, and checks the marker is in no span, event or log
// line, web's own included, and that every AI key is an allowed one.
func TestNoText(t *testing.T) {
	const marker = "MARKER7731"
	// The app logs to a file, so web's own lines are there too.
	file := filepath.Join(t.TempDir(), "app.log")
	app := apptest.New(t, nil, map[string]any{"TraceSend": []string{"all"}, "TraceRate": 0, "LogStack": []string{"file"}, "LogFile": file, "LogFormat": "json"})
	f := newFake(
		calls("t", `{"q":"`+marker+`"}`),
		answer{chunks: []Chunk{{Text: marker, Model: "m-" + marker}}, err: &ProviderError{Provider: "fake", Kind: "failed", Status: 500, body: []byte(marker)}},
	)
	c, err := NewClient(app, f)
	if err != nil {
		t.Fatal(err)
	}

	r := &rig{app: app, c: c, f: f}
	exp := &spans{}
	r.app.Trace(exp)
	ch := make(chan any, 64)
	listenAll(r.app, ch)

	// The tool fails with the marker in a plain error and gets it as input.
	tl := Tool{Name: "t", Input: RawSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}}}`)), Run: func(context.Context, ToolCall) (any, error) {
		return nil, errors.New(marker)
	}}
	r.app.Web.Handle("POST /chat", func(w http.ResponseWriter, req *http.Request) error {
		_, err := Run[string](req.Context(), r.c, Agent{Name: "a", Instructions: marker, Tools: []Tool{tl}}, User(marker))

		return err
	})

	webtest.New(t, r.app.Web).PostJSON("/chat", map[string]string{}).Status(http.StatusInternalServerError)
	r.app.Close()

	// No span carries the marker; every AI key is allowed.
	exp.mu.Lock()
	defer exp.mu.Unlock()
	if len(exp.got) < 4 {
		t.Fatalf("got %d spans", len(exp.got))
	}

	for _, s := range exp.got {
		for _, a := range s.Attrs {
			if strings.Contains(a.Value.String(), marker) || strings.Contains(s.Name, marker) {
				t.Fatalf("span %s carries the marker in %s", s.Name, a.Key)
			}

			if (strings.HasPrefix(a.Key, "gen_ai.") || strings.HasPrefix(a.Key, "velocity.ai.")) && !allowed[a.Key] {
				t.Fatalf("span %s has key %s", s.Name, a.Key)
			}
		}
	}

	// Neither the events nor any log line, web's included, carries it.
	close(ch)
	for e := range ch {
		if strings.Contains(strings.ReplaceAll(fmtAny(e), " ", ""), marker) {
			t.Fatalf("event %+v carries the marker", e)
		}
	}

	b, err := os.ReadFile(file)
	if l := string(b); err != nil || strings.Contains(l, marker) || !strings.Contains(l, "ai: fake: failed (500)") || !strings.Contains(l, "ai tool failed") {
		t.Fatalf("log = %s, %v", l, err)
	}
}
