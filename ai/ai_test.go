package ai

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/problem"
)

// testDriver opens a fake, or fails for the URL "fail".
type testDriver struct{}

func (testDriver) Name() string { return "test" }

func (testDriver) Open(_ context.Context, _ *velocity.App, cfg Config) (Provider, error) {
	if cfg.URL == "fail" {
		return nil, errors.New("cannot reach it")
	}

	return newFake(text("from " + cfg.Model)), nil
}

func init() { Register(testDriver{}) }

// TestOpen opens a client by the app's fields and a Named one by its own.
func TestOpen(t *testing.T) {
	app := apptest.New(t, nil, map[string]any{"AIDriver": "test", "AIModel": "m", "AISearchDriver": "test", "AISearchModel": "s", "AISearchMaxSteps": 3})
	c, err := Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	if res, err := Run[string](t.Context(), c, Agent{}, User("x")); err != nil || res.Output != "from m" {
		t.Fatalf("run = %+v, %v", res, err)
	}

	s, err := Open(t.Context(), app, Named("Search"))
	if err != nil || s.cfg.Model != "s" || s.cfg.MaxSteps != 3 || s.obs.provider != "test" {
		t.Fatalf("named = %+v, %v", s, err)
	}

	// WithKey copies; Close closes the provider.
	k := c.WithKey(config.NewSecret("tenant"))
	if k.cfg.Key.Reveal() != "tenant" || c.cfg.Key.Reveal() != "" || k.p != c.p {
		t.Fatal("WithKey changed the client")
	}

	if err := c.Close(); err != nil || !c.p.(*fake).closed {
		t.Fatal("Close did not close the provider")
	}
}

// TestOpenFails checks each way Open fails, naming the app's field and key.
func TestOpenFails(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]any
		opts   []Option
		want   []string
	}{
		{"no driver", nil, nil, []string{"AIDriver"}},
		{"unknown driver", map[string]any{"AIDriver": "nope"}, nil, []string{"ai: no driver nope"}},
		{"known driver not linked", map[string]any{"AIDriver": "anthropic"}, nil, []string{"go.vel.build/velocity/ai/anthropic"}},
		{"bad settings", map[string]any{"AIDriver": "test", "AIMaxSteps": 0, "AITimeout": time.Duration(0)}, nil, []string{"AIMaxSteps", "AITimeout"}},
		{"named bad setting", map[string]any{"AISearchDriver": "test", "AISearchMaxTokens": 0}, []Option{Named("Search")}, []string{"AISearchMaxTokens"}},
		{"named no driver", nil, []Option{Named("Search")}, []string{"AISearchDriver"}},
		{"named unknown driver", map[string]any{"AISearchDriver": "nope"}, []Option{Named("Search")}, []string{"ai: no driver nope"}},
		{"driver fails", map[string]any{"AIDriver": "test", "AIURL": "fail"}, nil, []string{"ai: driver test: cannot reach it"}},
		{"field of another type", map[string]any{"AIDriver": 3}, nil, []string{"AIDriver"}},
		{"embed dims", map[string]any{"AIDriver": "test", "AIEmbedDims": -1}, nil, []string{"AIEmbedDims"}},
		{"pause ttl", map[string]any{"AIDriver": "test", "AIPauseTTL": time.Second}, nil, []string{"AIPauseTTL"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := apptest.New(t, nil, tt.fields)
			_, err := Open(t.Context(), app, tt.opts...)
			if err == nil {
				t.Fatal("Open passed")
			}

			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want %q", err, w)
				}
			}
		})
	}

	// NewClient refuses the same settings.
	app := apptest.New(t, nil, map[string]any{"AIMaxResult": 0})
	if _, err := NewClient(app, newFake()); err == nil || !strings.Contains(err.Error(), "AIMaxResult") {
		t.Fatalf("NewClient = %v", err)
	}

	app = apptest.New(t, nil, map[string]any{"AIModel": 3})
	if _, err := NewClient(app, newFake()); err == nil {
		t.Fatal("NewClient took a field of another type")
	}
}

// TestProviderError checks the error a driver makes: its text, class,
// body and what web answers for it.
func TestProviderError(t *testing.T) {
	err := aihook.ProviderError("anthropic", "overloaded", 529, time.Second, []byte("body"))
	pe, ok := errors.AsType[*ProviderError](err)
	if !ok || pe.Error() != "ai: anthropic: overloaded (529)" || string(pe.Body()) != "body" || pe.RetryAfter != time.Second || !errors.Is(err, problem.Unavailable) {
		t.Fatalf("provider error = %#v", err)
	}

	if kind, status := pe.Class(); kind != "overloaded" || status != 529 {
		t.Fatalf("class = %q %d", kind, status)
	}

	if errors.Is(aihook.ProviderError("openai", "auth", 401, 0, nil), problem.Unavailable) {
		t.Fatal("auth is not unavailable")
	}
}

// TestClean checks what a provider-made string becomes before telemetry.
func TestClean(t *testing.T) {
	if got := clean("msg_01\n\x00é" + strings.Repeat("x", 300)); len(got) != maxText || !strings.HasPrefix(got, "msg_01????x") {
		t.Fatalf("clean = %q", got)
	}

	if got := clean("claude-x"); got != "claude-x" {
		t.Fatalf("clean = %q", got)
	}
}

// TestClassOf checks the class each error shows in events and logs.
func TestClassOf(t *testing.T) {
	for err, want := range map[error]string{
		ErrSteps: "steps", ErrBudget: "budget", &OutputError{Fields: &problem.Fields{}}: "output", ErrInput: "input",
		ErrShutdown: "shutdown", context.Canceled: "canceled", errors.New("x"): "error",
	} {
		if got, _ := classOf(err); got != want {
			t.Errorf("classOf(%v) = %q, want %q", err, got, want)
		}
	}
}
