// Package memory is the memory driver for sse. Importing this package
// registers the memory driver; Config.Driver memory selects it.
//
// It carries the events inside one process, for development and tests: a
// second process never sees them. It keeps the events of the last
// Config.Replay, up to 10,000, for the streams that reconnect.
package memory

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"go.vel.build/velocity/sse"
)

func init() { sse.Register(driver{}) }

// maxKept is the most events a store keeps for replay.
const maxKept = 2000

// driver opens a store in this process.
type driver struct{}

// Name returns memory.
func (driver) Name() string { return "memory" }

// Open returns an empty store that keeps events for cfg.Replay.
func (driver) Open(_ context.Context, cfg sse.Config) (sse.Store, error) {
	return &store{keep: cfg.Replay, wake: make(chan struct{})}, nil
}

// kept is one event the store keeps, with its number and when it came.
type kept struct {
	seq int64
	at  time.Time
	m   sse.Message
}

// store keeps the recent events in order and wakes Listen on each one.
type store struct {
	// keep is how long events stay.
	keep time.Duration
	// mu guards the rest.
	mu sync.Mutex
	// seq numbers the events; events are the ones kept, oldest first.
	seq    int64
	events []kept
	// wake is closed and replaced on each event.
	wake chan struct{}
	// started is true once Listen started; pending is the events since
	// that Listen has not read yet.
	started bool
	pending []sse.Message
}

// Publish numbers m, keeps it and wakes Listen.
func (s *store) Publish(_ context.Context, m sse.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.seq++
	m.ID = strconv.FormatInt(s.seq, 10)
	if s.started {
		s.pending = append(s.pending, m)
	}

	// Keep it, dropping what is past its time or over maxKept.
	now := time.Now()
	s.events = append(s.events, kept{seq: s.seq, at: now, m: m})
	i := 0
	for i < len(s.events) && (now.Sub(s.events[i].at) > s.keep || len(s.events)-i > maxKept) {
		i++
	}

	s.events = s.events[i:]
	close(s.wake)
	s.wake = make(chan struct{})

	return nil
}

// Listen hands fn each event published after the first Listen started,
// until ctx is done.
func (s *store) Listen(ctx context.Context, fn func(sse.Message)) error {
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()

	for {
		s.mu.Lock()
		msgs, wake := s.pending, s.wake
		s.pending = nil
		s.mu.Unlock()

		for _, m := range msgs {
			fn(m)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
}

// Since returns up to n events on channels after the one with id, or
// sse.ErrGone when it is not kept.
func (s *store) Since(_ context.Context, id string, channels []string, n int) ([]sse.Message, error) {
	seq, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return nil, sse.ErrGone
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// The event must still be kept; the events are in number order.
	i, found := slices.BinarySearchFunc(s.events, seq, func(e kept, seq int64) int { return cmp.Compare(e.seq, seq) })
	if !found {
		return nil, sse.ErrGone
	}

	// Take the ones after it on the channels.
	var msgs []sse.Message
	for _, e := range s.events[i+1:] {
		if len(msgs) == n {
			break
		}

		if slices.Contains(channels, e.m.Channel) {
			msgs = append(msgs, e.m)
		}
	}

	return msgs, nil
}

// Close does nothing.
func (*store) Close() error { return nil }
