package sse

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/ssewire"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/web"
)

// Why a stream ended, as the Closed event names it.
const (
	reasonClient   = "client"
	reasonShutdown = "shutdown"
	reasonSlow     = "slow"
	reasonLimit    = "limit"
	reasonWrite    = "write"
	reasonStore    = "store"
	reasonAge      = "age"
	reasonExpired  = "expired"
)

// The caps on one stream and one address: the channels a stream watches,
// the anonymous streams one client address opens, and the data one
// replay sends.
const (
	maxChannels    = 64
	maxAnon        = 20
	maxReplayBytes = 4 << 20
)

// maxSignedIn is the longest a signed-in stream stays open, so a sign-out
// reaches it within that time.
const maxSignedIn = 15 * time.Minute

// maxAge returns how long a stream of user stays open before the jitter:
// MaxAge, at most maxSignedIn for a signed-in user.
func maxAge(cfg Config, user string) time.Duration {
	if user != "" {
		return min(cfg.MaxAge, maxSignedIn)
	}

	return cfg.MaxAge
}

// limitWait is the retry a stream over a limit gets, plus a random part up
// to as much: long enough for streams to free up.
const limitWait = 30 * time.Second

// maxLastID is the longest Last-Event-ID the hub reads; a longer one gets a
// reset.
const maxLastID = 128

// chunk is the size past which a replay is written before it goes on, so
// a stream holds a small buffer however much it missed.
const chunk = 64 << 10

// errReset means a reconnect cannot get what it missed: it gets a reset.
var errReset = errors.New("sse: reset")

// stream is one open stream.
type stream struct {
	// ch gets its events, up to the hub's Buffer.
	ch chan Message
	// done is closed when the hub ends it, with reason why.
	done   chan struct{}
	once   sync.Once
	reason string
}

// send gives the stream m, or ends it when it is too far behind.
func (s *stream) send(m Message) {
	select {
	case s.ch <- m:
	default:
		s.end(reasonSlow)
	}
}

// end ends the stream for reason, once.
func (s *stream) end(reason string) {
	s.once.Do(func() {
		s.reason = reason
		close(s.done)
	})
}

// Stream returns the handler of an event stream. channels returns the
// request's channels, which decides what it sees: its error answers as any
// handler's does, and no channels answers 204, which tells the browser to
// stop reconnecting. A bad channel name is the app's error, a 500. Over
// MaxStreams or MaxPerUser the stream answers 200 with a long retry and
// ends, as a browser gives up on any other status. It panics when channels
// is nil.
func (h *Hub) Stream(channels func(r *http.Request) ([]string, error)) web.Handler {
	if channels == nil {
		panic("sse: Stream with a nil channels func")
	}

	return func(w http.ResponseWriter, r *http.Request) error {
		// Find the request's channels.
		chs, err := channels(r)
		if err != nil {
			return err
		}

		if len(chs) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}

		if len(chs) > maxChannels {
			return fmt.Errorf("sse: %d channels in one stream, at most %d", len(chs), maxChannels)
		}

		for _, ch := range chs {
			if err := checkChannel(ch); err != nil {
				return err
			}
		}

		chs = slices.Compact(slices.Sorted(slices.Values(chs)))

		// Start the stream; this ends the request's trace.
		hd := w.Header()
		hd.Set("Content-Type", "text/event-stream")
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		ctx := probe.Untraced(r.Context())
		out := &writer{ssewire.NewWriter(w, r, h.cfg.Write)}

		// Join the hub, or tell the browser to come back later.
		user, _ := auth.User(r)
		addr := ""
		if user == "" {
			addr = ratelimit.ClientIP(r)
		}

		s := &stream{ch: make(chan Message, h.cfg.Buffer), done: make(chan struct{})}
		if reason := h.join(s, chs, user, addr); reason != "" {
			wait := h.cfg.Retry
			if reason == reasonLimit {
				wait = limitWait
			}

			h.closed(ctx, Closed{Reason: reason})

			return out.write(retry(nil, wait))
		}

		defer h.leave(s, chs, user, addr)

		return h.run(ctx, r, out, s, chs)
	}
}

// run sends the retry, what a reconnect missed, then each event and a
// heartbeat while idle, until the client goes, the hub ends the stream, a
// write fails or it reaches its age.
func (h *Hub) run(ctx context.Context, r *http.Request, out *writer, s *stream, chs []string) error {
	start := time.Now()
	sent := 0
	end := func(reason string, err error) error {
		h.closed(ctx, Closed{Reason: reason, Duration: time.Since(start), Sent: sent})
		return err
	}

	// Send the retry and what the reconnect missed, or a reset, all within
	// one Write; a stream that ends meanwhile stops it.
	buf := retry(nil, h.cfg.Retry)
	out.Until = time.Now().Add(h.cfg.Write)
	var replayed map[string]bool
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		msgs, err := h.replay(ctx, last, chs)
		switch {
		case errors.Is(err, errReset):
			buf = encode(buf, "", Event{Name: resetName})
		case err != nil:
			return end(reasonStore, fmt.Errorf("sse: replay: %w", err))
		}

		replayed = make(map[string]bool, len(msgs))
		for _, m := range msgs {
			buf = encode(buf, m.ID, Event{Name: m.Name, Data: m.Data})
			replayed[m.ID] = true
			sent++
			if len(buf) < chunk {
				continue
			}

			select {
			case <-s.done:
				return end(s.reason, nil)
			default:
			}

			if err := out.write(buf); err != nil {
				return end(reasonWrite, err)
			}

			buf = buf[:0]
		}
	}

	if err := out.write(buf); err != nil {
		return end(reasonWrite, err)
	}

	out.Until = time.Time{}
	if opened.On() {
		opened.Emit(ctx, Opened{Channels: len(chs), Replayed: sent})
	}

	// Send each event, and a heartbeat while idle, from a small buffer of
	// its own.
	tick := time.NewTicker(h.cfg.Heartbeat)
	defer tick.Stop()
	user, _ := auth.User(r)
	old := time.NewTimer(age(maxAge(h.cfg, user)))
	defer old.Stop()

	// End the stream when its credential stops working.
	var expired <-chan time.Time
	if exp := authctx.Expiry(r.Context()); !exp.IsZero() {
		t := time.NewTimer(time.Until(exp))
		defer t.Stop()
		expired = t.C
	}
	buf = make([]byte, 0, 512)

	for {
		var b []byte
		select {
		case <-r.Context().Done():
			return end(reasonClient, nil)
		case <-s.done:
			if s.reason == reasonSlow {
				h.app.Log.Info(r.Context(), "sse: stream closed: it fell behind", "buffer", h.cfg.Buffer)
			}

			return end(s.reason, nil)
		case m := <-s.ch:
			if replayed[m.ID] {
				continue
			}

			b = encode(buf[:0], m.ID, Event{Name: m.Name, Data: m.Data})
			sent++
		case <-tick.C:
			b = ssewire.Heartbeat
		case <-old.C:
			return end(reasonAge, nil)
		case <-expired:
			return end(reasonExpired, nil)
		}

		if err := out.write(b); err != nil {
			return end(reasonWrite, err)
		}
	}
}

// replay returns what a stream on chs missed since last, or errReset when
// it cannot be sent: replay is off, last is not kept, or more than
// ReplayMax events, or more than maxReplayBytes of data, came since.
func (h *Hub) replay(ctx context.Context, last string, chs []string) ([]Message, error) {
	if h.cfg.Replay == 0 || len(last) > maxLastID {
		return nil, errReset
	}

	msgs, err := h.store.Since(ctx, last, chs, h.cfg.ReplayMax+1)
	switch {
	case errors.Is(err, ErrGone):
		return nil, errReset
	case err != nil:
		return nil, err
	case len(msgs) > h.cfg.ReplayMax:
		return nil, errReset
	}

	n := 0
	for _, m := range msgs {
		if n += len(m.Data); n > maxReplayBytes {
			return nil, errReset
		}
	}

	return msgs, nil
}

// join adds s on chs for user, "" for none, or returns why it may not
// open: the hub is draining, or a limit is reached.
func (h *Hub) join(s *stream, chs []string, user, addr string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	switch {
	case h.draining:
		return reasonShutdown
	case h.open >= h.cfg.MaxStreams, user != "" && h.users[user] >= h.cfg.MaxPerUser, user == "" && h.anon[addr] >= maxAnon:
		return reasonLimit
	}

	h.open++
	if user != "" {
		h.users[user]++
	} else {
		h.anon[addr]++
	}

	for _, ch := range chs {
		if h.channels[ch] == nil {
			h.channels[ch] = map[*stream]struct{}{}
		}

		h.channels[ch][s] = struct{}{}
	}

	return ""
}

// leave removes s, joined on chs for user.
func (h *Hub) leave(s *stream, chs []string, user, addr string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.open--
	switch {
	case user != "":
		if h.users[user]--; h.users[user] == 0 {
			delete(h.users, user)
		}
	default:
		if h.anon[addr]--; h.anon[addr] == 0 {
			delete(h.anon, addr)
		}
	}

	for _, ch := range chs {
		if delete(h.channels[ch], s); len(h.channels[ch]) == 0 {
			delete(h.channels, ch)
		}
	}
}

// writer is the stream's ssewire.Writer, its errors named for sse.
type writer struct {
	*ssewire.Writer
}

// write writes b and flushes it. A client that went away is no error.
func (o *writer) write(b []byte) error {
	if err := o.Write(b); err != nil && !o.Gone() {
		return fmt.Errorf("sse: write: %w", err)
	}

	return nil
}

// retry appends the retry field of wait plus a random part up to wait, in
// milliseconds, and the blank line that ends it.
func retry(b []byte, wait time.Duration) []byte {
	ms := wait.Milliseconds()
	ms += rand.Int64N(ms + 1)
	b = append(b, "retry: "...)
	b = strconv.AppendInt(b, ms, 10)

	return append(b, "\n\n"...)
}

// age returns d plus a random part up to a tenth of it, so streams opened
// together do not all reconnect together.
func age(d time.Duration) time.Duration {
	return d + rand.N(d/10+1)
}

// encode appends the event e with id, "" for none.
func encode(b []byte, id string, e Event) []byte {
	return ssewire.Encode(b, id, ssewire.Event{Name: e.Name, Data: e.Data})
}
