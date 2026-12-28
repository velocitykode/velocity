package velocity

import (
	"context"
	"time"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/probe"
)

// Events adds listeners for what the framework does, such as
// event.Before(guard) for db.Query or event.After(audit) for
// auth.TokenRejected. Close removes them, after running the After listeners
// still waiting, within 5s. It panics on a type that is no event, or a
// Before listener for an after event and the other way round.
func (a *App) Events(evs ...event.Event) {
	// Read each listener.
	ls := make([]probe.Listener, len(evs))
	for i, e := range evs {
		ls[i] = probe.ListenerOf(e)
	}

	// Add them, writing their warnings and errors to the app's log.
	ctx := context.Background()
	warn := func(msg string, args ...any) { a.Log.Warn(ctx, msg, args...) }
	fail := func(msg string, args ...any) { a.Log.Error(ctx, msg, args...) }
	bus, err := probe.Attach(ls, warn, fail)
	if err != nil {
		panic("velocity: " + err.Error())
	}

	a.OnClose(func() error {
		bus.Close()
		return nil
	})
}

// CommandStarted is the after event of a command starting.
type CommandStarted struct {
	// Name is the command, such as db migrate.
	Name string
}

// CommandFinished is the after event of a command ending.
type CommandFinished struct {
	// Name is the command, such as db migrate.
	Name string
	// Duration is how long it ran.
	Duration time.Duration
	// Error is how it failed: error, timeout or canceled; "" when it did
	// not.
	Error string
}

// The command event points.
var (
	commandStarted  = probe.NewAfter[CommandStarted](nil)
	commandFinished = probe.NewAfter[CommandFinished](nil)
)
