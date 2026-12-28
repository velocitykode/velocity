package sse

import (
	"context"
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Opened is the after event of a stream that started: it holds no channel
// names and no data.
type Opened struct {
	// Channels is how many channels it is on.
	Channels int
	// Replayed is how many missed events it was sent on reconnect.
	Replayed int
}

// Closed is the after event of a stream that ended, or one refused as it
// started.
type Closed struct {
	// Reason is why: client (it went away), shutdown, slow (it fell behind
	// by Buffer events), limit (refused at MaxStreams, MaxPerUser or the
	// anonymous cap), write (a write failed or ran past Write), store (the
	// replay failed), age (it reached MaxAge) or expired (its credential
	// stopped working).
	Reason string
	// Duration is how long it was open; 0 for one refused.
	Duration time.Duration
	// Sent is how many events it was sent, replayed ones included.
	Sent int
}

// Published is the after event of an event Publish sent. With the
// database driver it comes at insert, not commit; with the others once the
// event is sent. It holds no data.
type Published struct {
	// Channel and Name are the event's channel and name.
	Channel, Name string
}

// The sse event points.
var (
	opened    = probe.NewAfter[Opened](nil)
	closed    = probe.NewAfter[Closed](nil)
	published = probe.NewAfter[Published](nil)
)

// closed emits the Closed event e.
func (h *Hub) closed(ctx context.Context, e Closed) {
	if closed.On() {
		closed.Emit(ctx, e)
	}
}

// published emits the Published event of m.
func (h *Hub) published(ctx context.Context, m Message) {
	if published.On() {
		published.Emit(ctx, Published{Channel: m.Channel, Name: m.Name})
	}
}
