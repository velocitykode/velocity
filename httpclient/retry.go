package httpclient

import (
	"context"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The backoff before attempt n+1 is a random wait from 0 up to
// firstWait*2^(n-1), at most maxWait: full jitter.
const (
	// firstWait bounds the wait before the second attempt.
	firstWait = 200 * time.Millisecond
	// maxWait bounds any one wait, a Retry-After included.
	maxWait = 20 * time.Second
)

// idempotent are the methods Do retries (RFC 9110, section 9.2.2).
var idempotent = []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete}

// retryStatus are the statuses Do retries.
var retryStatus = []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}

// drainBytes is the most of a retried response's body read so its connection
// can be used again.
const drainBytes = 64 << 10

// drainWait is the most time spent draining it.
const drainWait = time.Second

// retry returns the wait before another attempt of req after attempt n, and
// whether one is due and fits before the deadline with another attempt as
// long as took.
func (c *Client) retry(ctx context.Context, req *http.Request, o options, n int, took time.Duration, resp *http.Response, err error) (time.Duration, bool) {
	// RetryOn's statuses take the place of the defaults; a method that is
	// not idempotent is retried on them alone.
	statuses := retryStatus
	if o.retryOn {
		statuses = o.statuses
	}

	if n > c.cfg.Retries || !resendable(req, o.retryOn) || ctx.Err() != nil {
		return 0, false
	}

	// Pick the wait: Retry-After if the status has one, else backoff. A
	// dropped connection may have reached the server, so only an
	// idempotent method is sent again.
	wait := backoff(n)
	switch {
	case err != nil:
		if !dropped(err) || !idempotentMethod(req) {
			return 0, false
		}
	case !idempotentMethod(req) && resp.Request != nil && resp.Request.Response != nil:
		// The status answers a redirect's request, not the one RetryOn
		// vouched for, which the server has already run.
		return 0, false
	case slices.Contains(statuses, resp.StatusCode):
		// A server that asks for more than maxWait gets its answer back
		// rather than a goroutine held for it.
		if d, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
			if d > maxWait {
				return 0, false
			}

			wait = d
		}
	default:
		return 0, false
	}

	// Give up unless the wait and another attempt as long as this one fit in
	// the time left, so a response is not traded for a deadline error.
	if !fits(ctx, wait, took) {
		return 0, false
	}

	return wait, true
}

// fits reports whether wait and another attempt as long as took end before
// ctx's deadline.
func fits(ctx context.Context, wait, took time.Duration) bool {
	deadline, _ := ctx.Deadline()

	return wait < time.Until(deadline)-took
}

// resendable reports whether req is idempotent, or given RetryOn, and
// its body can be sent again.
func resendable(req *http.Request, marked bool) bool {
	if !idempotentMethod(req) && !marked {
		return false
	}

	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

// idempotentMethod reports whether req's method is idempotent; "" is GET.
func idempotentMethod(req *http.Request) bool {
	return slices.Contains(idempotent, req.Method) || req.Method == ""
}

// dropped reports whether err is a connection that failed before any
// response: refused, reset, closed early, or timed out connecting, in the
// TLS handshake or waiting for headers, a Stream's idle included.
func dropped(err error) bool {
	if errors.Is(err, ErrBlocked) || errors.Is(err, ErrRedirects) || errors.Is(err, errGetBody) {
		return false
	}

	conn := []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE, ErrIdle}
	if slices.ContainsFunc(conn, func(e error) bool { return errors.Is(err, e) }) {
		return true
	}

	ne, ok := errors.AsType[net.Error](err)

	return ok && ne.Timeout()
}

// backoff returns a random wait before attempt n+1.
func backoff(n int) time.Duration {
	limit := firstWait
	for i := 1; i < n && limit < maxWait; i++ {
		limit *= 2
	}

	return rand.N(min(limit, maxWait))
}

// retryAfter returns the wait a Retry-After value asks for: seconds, or an
// HTTP date (RFC 9110, section 10.2.3). A value too large to hold is the
// longest wait.
func retryAfter(v string) (time.Duration, bool) {
	// Seconds: digits only.
	if v != "" && !strings.ContainsFunc(v, func(r rune) bool { return r < '0' || r > '9' }) {
		s, err := strconv.ParseInt(v, 10, 64)
		if err != nil || s > math.MaxInt64/int64(time.Second) {
			return math.MaxInt64, true
		}

		return time.Duration(s) * time.Second, true
	}

	// A date: the wait until then, none if it has passed.
	t, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}

	return max(time.Until(t), 0), true
}

// sleep waits for d, or fails with ctx's error when ctx ends first.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// drain reads up to drainBytes of a retried response's body, so its
// connection can be used again, for drainWait or a Stream's idle, cut so the
// retry still fits. It reports whether wait and another attempt as long as
// took still fit; if not, resp keeps its whole body.
func drain(ctx context.Context, resp *http.Response, wait, took, idle time.Duration) bool {
	limit := drainWait
	if idle > 0 {
		limit = min(limit, idle)
	}

	// Read in the background until the body ends, drainBytes or the limit.
	deadline, _ := ctx.Deadline()
	t := time.NewTimer(min(limit, time.Until(deadline)-took-wait))
	defer t.Stop()

	d := prefetch(resp.Body)
loop:
	for {
		select {
		case b, ok := <-d.chunks:
			if !ok {
				break loop
			}

			d.buf = append(d.buf, b...)
		case <-t.C:
			break loop
		}
	}

	if fits(ctx, wait, took) {
		d.Close()
		return true
	}

	resp.Body = d

	return false
}

// prefetched is a body read up to drainBytes in the background. Read hands
// on the bytes as they come, then reads the rest of the body.
type prefetched struct {
	io.ReadCloser
	// buf holds bytes received and not yet read.
	buf []byte
	// chunks carries what the background read gets, and is closed when it
	// ends; err is its error then, nil at drainBytes.
	chunks chan []byte
	err    error
}

// prefetch starts reading body in the background.
func prefetch(body io.ReadCloser) *prefetched {
	p := &prefetched{ReadCloser: body, chunks: make(chan []byte)}
	go func() {
		defer close(p.chunks)

		for left := drainBytes; left > 0; {
			b := make([]byte, min(left, 32<<10))
			n, err := body.Read(b)
			if n > 0 {
				p.chunks <- b[:n]
				left -= n
			}

			if err != nil {
				p.err = err
				return
			}
		}
	}()

	return p
}

// Read hands on the bytes received, waiting for some; once the background
// read has ended, it fails with its error or reads on from the body.
func (p *prefetched) Read(b []byte) (int, error) {
	for len(p.buf) == 0 {
		chunk, ok := <-p.chunks
		switch {
		case ok:
			p.buf = chunk
		case p.err != nil:
			return 0, p.err
		default:
			return p.ReadCloser.Read(b)
		}
	}

	n := copy(b, p.buf)
	p.buf = p.buf[n:]

	return n, nil
}

// Close closes the body and waits for the background read to end.
func (p *prefetched) Close() error {
	err := p.ReadCloser.Close()
	for range p.chunks {
	}

	return err
}

// transport sends each request with t. It keeps t from resending an unkeyed
// POST or PATCH with a body, and stops a Stream attempt's header clock once
// t returns.
type transport struct{ t *http.Transport }

// RoundTrip sends req with t, without GetBody when t must not resend it. Do
// and redirects read GetBody from their own copy.
func (tr transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.GetBody != nil && !idempotentMethod(req) && !keyed(req.Header) {
		req = new(*req)
		req.GetBody = nil
	}

	resp, err := tr.t.RoundTrip(req)

	if h, ok := req.Context().Value(clockKey{}).(*headerClock); ok {
		h.run(false)
	}

	return resp, err
}

// CloseIdleConnections closes t's idle connections.
func (tr transport) CloseIdleConnections() { tr.t.CloseIdleConnections() }

// keyed reports whether h carries an Idempotency-Key or X-Idempotency-Key.
func keyed(h http.Header) bool {
	return hasHeader(h, "Idempotency-Key") || hasHeader(h, "X-Idempotency-Key")
}
