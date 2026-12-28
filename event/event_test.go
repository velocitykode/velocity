package event_test

import (
	"context"
	"reflect"
	"testing"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/probe"
)

// TestListeners checks the listener each constructor makes, and that a nil
// func panics.
func TestListeners(t *testing.T) {
	type thing struct{}
	b := probe.ListenerOf(event.Before(func(context.Context, thing) error { return nil }))
	a := probe.ListenerOf(event.After(func(context.Context, thing) {}))
	if b.Type != reflect.TypeFor[thing]() || !b.Before || a.Type != b.Type || a.Before {
		t.Fatalf("before %+v, after %+v", b, a)
	}

	if _, ok := b.Fn.(func(context.Context, thing) error); !ok {
		t.Fatalf("before func is %T", b.Fn)
	}

	if _, ok := a.Fn.(func(context.Context, thing)); !ok {
		t.Fatalf("after func is %T", a.Fn)
	}

	for name, f := range map[string]func(){
		"before": func() { event.Before[thing](nil) },
		"after":  func() { event.After[thing](nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s with nil did not panic", name)
				}
			}()
			f()
		}()
	}
}
