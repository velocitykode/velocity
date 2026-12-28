// Package event lets an app act on what the framework does: a listener runs
// before an action and can stop it, or after it and watches.
//
//	app.Events(
//		event.Before(func(ctx context.Context, s db.Statement) error {
//			if s.Writes {
//				return errReadOnly
//			}
//
//			return nil
//		}),
//		event.After(func(ctx context.Context, e auth.TokenRejected) {
//			app.Log.Warn(ctx, "token rejected", "scheme", e.Scheme)
//		}),
//	)
//
// A Before listener runs on the caller's goroutine, in the order given; its
// error stops the action and comes back to the caller. An After listener
// runs on a goroutine of the app, about 20ms later, and never holds up the
// request; when its queue is full, events are dropped and counted. Work a
// listener does, such as a query, reaches no listener. A panic in a Before
// listener comes back as an error; in an After listener it is logged.
//
// The events live in the packages they come from: before events are nouns,
// such as db.Statement, after events are past tense, such as db.StatementRan. A type
// no listener waits for costs one atomic load.
package event

import (
	"context"
	"reflect"

	"go.vel.build/velocity/internal/probe"
)

// Event is one listener for one event type, made by Before or After and
// added with the app's Events method.
type Event struct {
	// l is the listener.
	l probe.Listener
}

// Before returns a listener that runs f before each action of event T, such
// as db.Statement, and stops it when f returns an error. It panics when f is nil.
func Before[T any](f func(ctx context.Context, e T) error) Event {
	if f == nil {
		panic("event: Before with a nil func")
	}

	return Event{l: probe.Listener{Type: reflect.TypeFor[T](), Before: true, Fn: f}}
}

// After returns a listener that gets each event T, such as db.StatementRan,
// after its action. It panics when f is nil.
func After[T any](f func(ctx context.Context, e T)) Event {
	if f == nil {
		panic("event: After with a nil func")
	}

	return Event{l: probe.Listener{Type: reflect.TypeFor[T](), Fn: f}}
}

// init lets package velocity read an Event's listener.
func init() {
	probe.ListenerOf = func(e any) probe.Listener { return e.(Event).l }
}
