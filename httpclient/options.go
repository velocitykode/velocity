package httpclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"time"
)

var (
	// ErrRetryOn means a RetryOn option Do cannot keep: no status, a status
	// outside 400-599, or a body without GetBody.
	ErrRetryOn = errors.New("httpclient: bad RetryOn")
	// ErrStream means a Stream option has an idle or total not above zero.
	ErrStream = errors.New("httpclient: bad Stream")
	// ErrMaxBody means a MaxBody option has a cap not above zero, or over
	// 256 MiB on a call that is not a Stream.
	ErrMaxBody = errors.New("httpclient: bad MaxBody")
	// ErrIdle is the error for a Stream call that waited longer than idle
	// for response headers or the next body bytes.
	ErrIdle = errors.New("httpclient: stream idle too long")
)

// Option changes one call to Do, and no other.
type Option func(*options)

// options holds what the options give one call; each set flag says its
// option was given.
type options struct {
	statuses    []int
	retryOn     bool
	idle, total time.Duration
	stream      bool
	maxBody     int64
	capped      bool
}

// RetryOn returns an option that retries the call, any method included, on
// exactly statuses in place of 429, 502, 503 and 504, up to Config.Retries
// more attempts; the caller vouches the server did no work when it answers
// one. An idempotent method is still retried on a connection error, any
// other method is not.
func RetryOn(statuses ...int) Option {
	statuses = slices.Clone(statuses)

	return func(o *options) { o.statuses, o.retryOn = statuses, true }
}

// Stream returns an option for a reply that keeps coming: the call gets
// total in place of Timeout, and fails with ErrIdle when it waits longer than
// idle for response headers or the next body bytes.
func Stream(idle, total time.Duration) Option {
	return func(o *options) { o.idle, o.total, o.stream = idle, total, true }
}

// MaxBody returns an option that caps the call's body at n bytes, at most
// 256 MiB unless the call is a Stream, whose time bounds it, in place of
// Config.MaxBody.
func MaxBody(n int64) Option {
	return func(o *options) { o.maxBody, o.capped = n, true }
}

// collect applies opts, the last of each kind winning, and returns the error
// for the first one Do cannot keep for req: RetryOn, then Stream, then
// MaxBody.
func collect(req *http.Request, opts []Option) (options, error) {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	switch {
	case o.retryOn && len(o.statuses) == 0:
		return o, fmt.Errorf("%w: no status", ErrRetryOn)
	case o.retryOn && slices.ContainsFunc(o.statuses, func(s int) bool { return s < 400 || s > 599 }):
		return o, fmt.Errorf("%w: statuses %v, want 400-599", ErrRetryOn, o.statuses)
	case o.retryOn && req.Body != nil && req.Body != http.NoBody && req.GetBody == nil:
		return o, fmt.Errorf("%w: the body has no GetBody, so a retry could not send it again", ErrRetryOn)
	case o.stream && o.idle <= 0:
		return o, fmt.Errorf("%w: idle %v, want above zero", ErrStream, o.idle)
	case o.stream && o.total <= 0:
		return o, fmt.Errorf("%w: total %v, want above zero", ErrStream, o.total)
	case o.capped && (o.maxBody <= 0 || o.maxBody > maxMaxBody && !o.stream):
		return o, fmt.Errorf("%w: %d bytes, want above zero and at most %d", ErrMaxBody, o.maxBody, maxMaxBody)
	}

	return o, nil
}

// headerClock ends a Stream attempt whose wait for response headers runs
// past idle. It runs from each request written until the transport returns.
type headerClock struct {
	mu   sync.Mutex
	t    *time.Timer
	idle time.Duration
	// waiting says the clock runs, fired that it ran out, done that the
	// attempt is over.
	waiting, fired, done bool
}

// clockKey is the context key of a Stream attempt's header clock.
type clockKey struct{}

// withClock returns ctx for one Stream attempt, which the clock cancels when
// it runs out, and the clock.
func withClock(ctx context.Context, idle time.Duration) (context.Context, *headerClock) {
	ctx, cancel := context.WithCancel(ctx)
	h := &headerClock{idle: idle}
	h.t = time.AfterFunc(idle, func() {
		h.mu.Lock()
		defer h.mu.Unlock()

		if h.waiting {
			h.waiting, h.fired = false, true
			cancel()
		}
	})
	h.t.Stop()

	// Each request written starts the clock. No 1xx hook: one lifts Go's cap
	// on header bytes at every 1xx.
	ctx = context.WithValue(ctx, clockKey{}, h)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { h.run(true) },
	})

	return ctx, h
}

// run starts the clock from now, or stops it, unless the attempt is over.
func (h *headerClock) run(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.done {
		return
	}

	h.waiting = on
	if on {
		h.t.Reset(h.idle)
	} else {
		h.t.Stop()
	}
}

// end stops the clock for good and reports whether it ran out.
func (h *headerClock) end() bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.done, h.waiting = true, false
	h.t.Stop()

	return h.fired
}
