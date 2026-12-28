package mcp

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/sse"
)

// waitWatches waits until s has n open listens.
func waitWatches(s *Server, n int) {
	for {
		s.watches.mu.Lock()
		got := len(s.watches.set)
		s.watches.mu.Unlock()
		if got == n {
			return
		}

		runtime.Gosched()
	}
}

// listen opens a listen of f on s and returns the changes it passes on,
// and its end.
func listen(t *testing.T, ctx context.Context, s *Server, f Filter) (<-chan Change, <-chan error) {
	t.Helper()
	got, end := make(chan Change, 16), make(chan error, 1)
	go func() { end <- s.watch(ctx, f, func(c Change) error { got <- c; return nil }) }()

	return got, end
}

func TestChanged(t *testing.T) {
	s, _ := newServer(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	got, end := listen(t, ctx, s, Filter{Tools: true, Resources: true, URIs: []string{"app://a"}})
	waitWatches(s, 1)

	// Adding features tells the listens; prompts are not asked for.
	if err := s.Prompts(Prompt{Name: "p", Get: noMessages}); err != nil {
		t.Fatal(err)
	}

	if err := s.Tools(Func("echo", "", echo)); err != nil {
		t.Fatal(err)
	}

	if c := <-got; c != (Change{Kind: KindTool}) {
		t.Fatalf("change = %+v", c)
	}

	// Changed and Updated without a transaction go at once; a template's
	// change is the resource list's; a URI not watched is skipped.
	if err := s.Changed(t.Context(), nil, KindTemplate, KindPrompt); err != nil {
		t.Fatal(err)
	}

	if err := s.Updated(t.Context(), nil, "app://b"); err != nil {
		t.Fatal(err)
	}

	if err := s.Updated(t.Context(), (*db.Tx)(nil), "app://a"); err != nil {
		t.Fatal(err)
	}

	for _, want := range []Change{{Kind: KindResource}, {Kind: KindResource, URI: "app://a"}} {
		if c := <-got; c != want {
			t.Fatalf("change = %+v, want %+v", c, want)
		}
	}

	// In a transaction it waits for the commit.
	if err := s.Changed(t.Context(), &db.Tx{}, KindTool); err != nil {
		t.Fatal(err)
	}

	// The bad ones.
	if err := s.Changed(t.Context(), nil, Kind("x")); err == nil {
		t.Fatal("Changed of a bad kind")
	}

	if err := s.Updated(t.Context(), nil, ""); err == nil {
		t.Fatal("Updated with no URI")
	}

	// The listen ends with its ctx, having had nothing more.
	cancel()
	if err := <-end; !errors.Is(err, context.Canceled) || len(got) != 0 {
		t.Fatalf("end = %v, %d left", err, len(got))
	}
}

func TestWatchEnds(t *testing.T) {
	s, _ := newServer(t, map[string]any{"MCPBuffer": 1})

	// An emit that fails ends the listen with its error.
	boom := errors.New("write failed")
	end := make(chan error, 1)
	go func() { end <- s.watch(t.Context(), Filter{Tools: true}, func(Change) error { return boom }) }()
	waitWatches(s, 1)
	s.deliver(Change{Kind: KindTool})
	if err := <-end; !errors.Is(err, boom) {
		t.Fatalf("end = %v", err)
	}

	// A listen too far behind ends; the sender never waits.
	waitWatches(s, 0)
	release := make(chan struct{})
	taken := make(chan struct{}, 8)
	go func() {
		end <- s.watch(t.Context(), Filter{Prompts: true}, func(Change) error { taken <- struct{}{}; <-release; return nil })
	}()
	waitWatches(s, 1)
	s.deliver(Change{Kind: KindPrompt})
	<-taken
	for range 3 {
		s.deliver(Change{Kind: KindPrompt})
	}

	close(release)
	if err := <-end; !errors.Is(err, errBehind) {
		t.Fatalf("end = %v", err)
	}

	// Close ends the open listens.
	_, end2 := listen(t, t.Context(), s, Filter{})
	waitWatches(s, 1)
	s.Close()
	if err := <-end2; !errors.Is(err, errShutdown) {
		t.Fatalf("end = %v", err)
	}
}

func TestHubChanges(t *testing.T) {
	h := openHub(t)
	s, _ := newServer(t, map[string]any{"Name": "shop"}, Hub(h))
	got, _ := listen(t, t.Context(), s, Filter{Tools: true, URIs: []string{"app://a"}})
	waitWatches(s, 1)

	// Another server's, another channel's and a bad message are ignored.
	s.fromHub(sse.Message{Channel: "other", Data: `{"s":"shop","k":"tool"}`})
	s.fromHub(sse.Message{Channel: "mcp", Data: `{"s":"else","k":"tool"}`})
	s.fromHub(sse.Message{Channel: "mcp", Data: `x`})

	// A change goes through the hub and back.
	if err := s.Updated(t.Context(), nil, "app://a"); err != nil {
		t.Fatal(err)
	}

	if c := <-got; c != (Change{Kind: KindResource, URI: "app://a"}) {
		t.Fatalf("change = %+v", c)
	}

	// The hub refuses what it cannot carry.
	if err := s.Updated(t.Context(), nil, strings.Repeat("u", 70000)); err == nil {
		t.Fatal("hub took a huge change")
	}

	if err := s.Changed(t.Context(), nil, KindTool); err != nil {
		t.Fatal(err)
	}

	if c := <-got; c != (Change{Kind: KindTool}) {
		t.Fatalf("change = %+v", c)
	}

	// A server whose name the hub cannot carry cannot send one.
	long, _ := newServer(t, map[string]any{"MCPName": strings.Repeat("n", 70000)}, Hub(h))
	if err := long.Changed(t.Context(), nil, KindTool); err == nil {
		t.Fatal("hub took a huge change")
	}
}

func TestAgree(t *testing.T) {
	s, _ := newServer(t, nil)
	secret := Resource{URI: "app://secret", Read: readText("s"), Scopes: []string{"secret:read"}}
	noCan := Template{URI: "app://open/{x}", Read: logsTemplate().Read}
	scoped := logsTemplate()
	scoped.URI, scoped.Scopes = "app://scoped/{org}/{+path}", []string{"x:read"}
	if err := s.Resources(Resource{URI: "app://a", Read: readText("a")}, secret, Resource{URI: "app://hide", Read: readText("h")}); err != nil {
		t.Fatal(err)
	}

	if err := s.Templates(noCan, scoped, logsTemplate()); err != nil {
		t.Fatal(err)
	}

	s.allow = func(context.Context) (func(Feature) bool, error) {
		return func(f Feature) bool { return f.Name != "app://hide" }, nil
	}

	// The caller keeps what it may read, each once.
	ctx := as(t.Context(), "user-acme")
	asked := Filter{Tools: true, Resources: true, URIs: []string{"app://a", "app://a", "app://secret", "app://hide", "app://open/1", "app://scoped/acme/x", "app://orgs/acme/logs/x", "app://orgs/other/logs/x", "app://none"}}
	got := s.agree(ctx, asked)
	if !got.Tools || got.Prompts || !got.Resources || fmt.Sprint(got.URIs) != "[app://a app://orgs/acme/logs/x]" {
		t.Fatalf("agree = %+v", got)
	}

	// With the scope, the secret too.
	if got := s.agree(as(t.Context(), "user-acme", "secret:read"), asked); !slices.Contains(got.URIs, "app://secret") {
		t.Fatalf("agree = %+v", got)
	}

	// Two templates that fit: the first Allow passes decides alone, so the
	// second's Can never lets a URI the first refuses through, for a read
	// or a listen.
	two, _ := newServer(t, nil)
	first := logsTemplate()
	first.URI = "app://o/{org}/{x}"
	wide := Template{URI: "app://o/{+rest}", Read: first.Read, Can: func(context.Context, string, map[string]string) error { return nil }}
	if err := two.Templates(first, wide); err != nil {
		t.Fatal(err)
	}

	if got := two.agree(ctx, Filter{URIs: []string{"app://o/other/x", "app://o/acme/x"}}); fmt.Sprint(got.URIs) != "[app://o/acme/x]" {
		t.Fatalf("overlapping agree = %+v", got)
	}

	fails(t, ctx, two, "resources/read", `"uri":"app://o/other/x"`, -32602, "resource not found")

	// An Allow that fails drops every URI.
	s.allow = func(context.Context) (func(Feature) bool, error) { return nil, errors.New("down") }
	if got := s.agree(ctx, asked); got.URIs != nil || !got.Tools {
		t.Fatalf("agree = %+v", got)
	}
}
