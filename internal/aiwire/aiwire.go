// Package aiwire sends the ai drivers' provider calls through an HTTP
// client: the in-flight gate, the event idle clock, retries on 429, 503 and
// 529, status to error kind, and error bodies with key values removed.
package aiwire

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/aihook"
)

// retryStatuses are the answers that refuse a call before the model runs:
// rate limited (429) and overloaded (503, 529). A 408 or another 5xx can
// come after work started, so it is not sent again.
var retryStatuses = []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, 529}

// maxErrorBody bounds the error body read from an answer that is not 2xx,
// sse.MaxData, the framework's size for a small payload. redactSlack more
// is read, so a key across the cut is removed before the cut.
const (
	maxErrorBody = 64 << 10
	redactSlack  = 4 << 10
)

// maxRetryAfter is the longest Retry-After a provider error keeps.
const maxRetryAfter = time.Hour

// Gate bounds a client's provider calls in flight; a full gate refuses at
// once with ai.ErrBusy.
type Gate chan struct{}

// NewGate returns a gate of n places.
func NewGate(n int) Gate { return make(Gate, n) }

// take takes a place, reporting false when the gate is full.
func (g Gate) take() bool {
	select {
	case g <- struct{}{}:
		return true
	default:
		return false
	}
}

// Call is one request to a provider.
type Call struct {
	Client *httpclient.Client
	Gate   Gate
	// Provider names the driver in its errors.
	Provider string
	URL      string
	Header   http.Header
	Body     any
	// Idle bounds the header wait and the time between two events Progress
	// accepts, and the whole of a call that does not stream. The call's
	// total is the time left in ctx.
	Idle time.Duration
	// MaxEvent bounds one event, MaxStream every byte read.
	MaxEvent  int
	MaxStream int64
	// Progress reports whether e moves the reply on; nil counts every event.
	Progress func(e httpclient.Event) bool
}

// Events posts c and yields its events. The provider's own end marker is
// the driver's to read.
func Events(ctx context.Context, c Call) iter.Seq2[httpclient.Event, error] {
	return func(yield func(httpclient.Event, error) bool) {
		// Take a place in the gate, or refuse at once.
		if !c.Gate.take() {
			yield(httpclient.Event{}, ai.ErrBusy)
			return
		}
		defer func() { <-c.Gate }()

		// End the call when no event that moves the reply on comes within
		// Idle; the loop's end stops the clock.
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		idle := time.AfterFunc(c.Idle, func() { cancel(httpclient.ErrIdle) })
		defer idle.Stop()

		// Send it.
		resp, err := send(ctx, c, true)
		if err != nil {
			yield(httpclient.Event{}, cause(ctx, err))
			return
		}

		// Hand on each event, restarting the clock on progress.
		for e, err := range httpclient.Events(resp, c.MaxEvent) {
			if err != nil {
				yield(httpclient.Event{}, cause(ctx, err))
				return
			}

			if c.Progress == nil || c.Progress(e) {
				idle.Reset(c.Idle)
			}

			if !yield(e, nil) {
				return
			}
		}
	}
}

// JSON posts c and decodes a 2xx answer into T, for calls that do not
// stream, such as embeddings. Idle bounds the whole call.
func JSON[T any](ctx context.Context, c Call) (T, error) {
	var out T

	// Take a place in the gate, or refuse at once.
	if !c.Gate.take() {
		return out, ai.ErrBusy
	}
	defer func() { <-c.Gate }()

	// A call that does not stream sends nothing until done.
	ctx, cancel := context.WithTimeout(ctx, c.Idle)
	defer cancel()
	resp, err := send(ctx, c, false)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()

	err = json.UnmarshalRead(resp.Body, &out)

	return out, err
}

// send posts c and returns a 2xx answer, or the *ai.ProviderError of
// another.
func send(ctx context.Context, c Call, stream bool) (*http.Response, error) {
	// Build the request with a body RetryOn can send again.
	req, err := httpclient.NewJSON(ctx, http.MethodPost, c.URL, c.Body)
	if err != nil {
		return nil, err
	}

	maps.Copy(req.Header, c.Header)

	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}

	// The call ends with ctx; Stream lifts the client's Timeout and header
	// wait for it.
	total := time.Hour
	if d, ok := ctx.Deadline(); ok {
		total = time.Until(d)
	}

	resp, err := c.Client.Do(req, httpclient.Stream(c.Idle, total), httpclient.MaxBody(c.MaxStream), httpclient.RetryOn(retryStatuses...))
	if err != nil {
		return nil, err
	}

	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return resp, nil
	}

	// Keep a bounded error body for the driver, its key values removed.
	defer resp.Body.Close()
	// Keep its Retry-After within 0 to an hour, so a huge one cannot
	// overflow.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+redactSlack))
	secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	after := time.Duration(min(max(secs, 0), int(maxRetryAfter/time.Second))) * time.Second

	return nil, aihook.ProviderError(c.Provider, kindOf(resp.StatusCode), resp.StatusCode, after, Redact(body, c.Header))
}

// CheckURL refuses a provider URL with no host, or one a key would cross in
// clear: not https, unless it is http to a loopback host such as
// localhost. "" is the driver's own URL. The error names the scheme and
// host, never the rest.
func CheckURL(raw string) error {
	if raw == "" {
		return nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("ai: AIURL is not a URL")
	}

	host := u.Hostname()
	ip := net.ParseIP(host)
	if host != "" && (u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback())) {
		return nil
	}

	return fmt.Errorf("ai: AIURL %s://%s must be https, or http to a loopback host such as localhost", u.Scheme, u.Host)
}

// kindOf returns the error kind of a status.
func kindOf(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status == http.StatusServiceUnavailable, status == 529:
		return "overloaded"
	case status == http.StatusPaymentRequired:
		return "credits"
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return "auth"
	case status >= 400 && status < 500:
		return "invalid"
	}

	return "failed"
}

// cause returns httpclient.ErrIdle for a call the idle clock cut, else err.
func cause(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), httpclient.ErrIdle) {
		return httpclient.ErrIdle
	}

	return err
}

// secretHeaders are the headers a driver puts a key in.
var secretHeaders = []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"}

// Redact returns at most 64 KiB of body, each secret header value of h
// replaced before the cut, so no part of a key is left at it, for a
// provider error a driver reads from a stream. A key is found raw,
// URL-encoded or JSON-escaped, each byte in any of those forms.
func Redact(body []byte, h http.Header) []byte {
	// Replace each key, then cut.
	s := string(body)
	for _, k := range secretHeaders {
		for _, v := range h.Values(k) {
			v, _ = strings.CutPrefix(v, "Bearer ")
			if v != "" {
				s = scrub(s, v)
			}
		}
	}

	return []byte(s[:min(len(s), maxErrorBody)])
}

// scrub returns s with each run that spells key replaced by [redacted]: a
// byte of key may be written as itself, as %XX or \u00XX in either case of
// hex, or for / " and \ as JSON's \c.
func scrub(s, key string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if n := spells(s[i:], key); n > 0 {
			b.WriteString("[redacted]")
			i += n
			continue
		}

		b.WriteByte(s[i])
		i++
	}

	return b.String()
}

// spells returns how many bytes at the start of s spell key, which is not
// empty, or 0. Each byte of key may be written in any of its forms, so
// every width is tried in turn.
func spells(s, key string) int {
	for _, w := range widths(s, key[0]) {
		if len(key) == 1 {
			return w
		}

		if n := spells(s[w:], key[1:]); n > 0 {
			return w + n
		}
	}

	return 0
}

// widths returns how many bytes at the start of s write c, for each form
// that does: c itself, a JSON \c for c of / " or \, %XX, or \u00XX.
func widths(s string, c byte) []int {
	var out []int
	if s != "" && s[0] == c {
		out = append(out, 1)
	}

	if len(s) >= 2 && s[0] == '\\' && s[1] == c && strings.IndexByte(`/"\`, c) >= 0 {
		out = append(out, 2)
	}

	if len(s) >= 3 && s[0] == '%' && hexIs(s[1:3], c) {
		out = append(out, 3)
	}

	if len(s) >= 6 && s[:4] == `\u00` && hexIs(s[4:6], c) {
		out = append(out, 6)
	}

	return out
}

// hexIs reports whether h, two hex digits in either case, is c.
func hexIs(h string, c byte) bool {
	v, err := strconv.ParseUint(h, 16, 8)

	return err == nil && byte(v) == c
}
