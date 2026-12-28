package websocket

import (
	"context"
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Opened is the after event of a connection that opened: it holds no
// channel names and no data.
type Opened struct{}

// Closed is the after event of a connection that closed, or one refused
// as it opened.
type Closed struct {
	// Code is the close code the server sent, 0 for none.
	Code int
	// Reason is why: client (it closed or went away), shutdown, age (it
	// reached MaxAge), expired (its credential stopped working), limit
	// (refused at MaxConns, MaxPerUser or the anonymous cap), rate
	// (over Rate), idle (it sent nothing for twice Ping), slow (it fell
	// behind by Buffer frames), write (a write failed or ran past Write),
	// protocol (it broke RFC 6455 or sent what is not an envelope; the
	// close frame says how) or panic (Receive panicked).
	Reason string
	// Duration is how long it was open; 0 for one refused.
	Duration time.Duration
	// Received and Sent count the messages it sent and was sent.
	Received, Sent int
}

// The websocket event points.
var (
	opened = probe.NewAfter[Opened](nil)
	closed = probe.NewAfter[Closed](nil)
)

// closed emits the Closed event e.
func (h *Hub) closed(ctx context.Context, e Closed) {
	if closed.On() {
		closed.Emit(ctx, e)
	}
}
