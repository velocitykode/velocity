// Package httpclient sends HTTP requests to other services, with time and size
// limits on and private addresses refused. New builds a Client from a Config:
//
//	c, err := httpclient.New(httpclient.DefaultConfig(), logger, web.RequestID)
//	resp, err := c.Get(ctx, "https://status.example.com/health")
//
// Every call has a deadline, Timeout, that covers each attempt, the waits
// between them, every redirect and reading the body. A response body stops at
// MaxBody with ErrTooLarge. [Stream] and [MaxBody] change both for one call.
// Response headers stop at 256 KiB. The client opens at most 64 connections
// to one host, so a call past that waits for one to free up, and speaks TLS
// 1.2 or later.
//
// The dial guard checks the IP of every connection after DNS, just before the
// connect, so a name that answers a private address, or changes its answer
// between a check and the connect, still fails with ErrBlocked. It refuses
// every block the IANA special purpose registries mark Globally Reachable
// False, multicast, and IPv6 outside 2000::/3; an IPv4-mapped, 6to4 or NAT64
// address with the well-known prefix 64:ff9b::/96 counts as the IPv4 address
// it carries. Allow opens ranges the app names, such as its VPC. The client
// never uses a proxy from the environment, which would hide the target from
// the guard.
//
// A redirect drops Referer. One to another host keeps the plain headers
// Accept, Accept-Language, Cache-Control, User-Agent, X-Request-Id,
// traceparent and tracestate, and is refused if it would carry the body.
//
// Inside a trace, each call is a span, and its requests carry traceparent
// and tracestate naming it, unless the request has its own traceparent.
//
// Do retries GET, HEAD, OPTIONS, PUT and DELETE on a connection error before
// any response, 429, 502, 503 or 504, with full jitter backoff, or after the
// wait a Retry-After header asks for, when the wait is at most 20s, fits in
// the time left and the body can be made again. A longer Retry-After returns
// the response. Other methods, such as POST and PATCH, are sent
// once, unless the call is given [RetryOn]: then it is retried on the
// statuses RetryOn lists and no others, and never on a connection error, as
// the server may have seen it.
//
// The client keeps Go's transport from sending a POST or PATCH with a body
// again once any of it went out, unless it carries an Idempotency-Key or
// X-Idempotency-Key header, the caller's word that the server runs a resend
// once. Over HTTP/2 the transport may resend a bodyless one whose stream the
// server refused, even after running it; an Idempotency-Key lets the server
// rule out a second run.
//
// [Events] reads a response of server-sent events, such as a model's
// streamed reply, one event at a time; breaking out of the loop closes the
// body and ends the call:
//
//	resp, err := c.Do(req, httpclient.Stream(time.Minute, time.Hour))
//	for e, err := range httpclient.Events(resp, 1<<20) { ... }
//
// Dial of package websocket opens a WebSocket connection through a Client.
// The guard and the time limits hold for its start. Once open, the
// connection has no limit of the Client's and is not one of its 64.
//
// Options given to Do change that call alone; a later request built from the
// same context gets the client's settings.
//
// Errors and the log line carry the scheme and host of a URL only, never its
// path, query or user info: a webhook URL often holds its secret in the path.
package httpclient

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/noredirect"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/log"
)

// Config is the client's settings.
type Config struct {
	// Timeout bounds one whole call: every attempt, wait and redirect, and
	// reading the body.
	Timeout time.Duration
	// DialTimeout bounds opening one connection.
	DialTimeout time.Duration
	// TLSTimeout bounds one TLS handshake.
	TLSTimeout time.Duration
	// HeaderTimeout bounds the wait for response headers once the request
	// is sent. A Stream call waits up to its idle instead.
	HeaderTimeout time.Duration
	// MaxBody is the most response body bytes a caller can read, at most
	// 256 MiB.
	MaxBody int64
	// MaxRedirects is the most redirects one call follows, at most 10. 0
	// follows none.
	MaxRedirects int
	// Retries is how many more attempts a call may get, at most 5: an
	// idempotent request, or any call given RetryOn. 0 sends each call once.
	Retries int
	// Allow lists non-public ranges the client may still reach, such as
	// 10.0.0.0/8 for services inside the VPC.
	Allow []netip.Prefix
	// RootCAs replaces the system roots, for a private CA. nil uses the
	// system roots.
	RootCAs *x509.CertPool
}

// DefaultConfig returns 30s per call, 5s to connect, 5s for TLS, 10s for
// headers, a 1 MiB body, 5 redirects and 2 retries.
func DefaultConfig() Config {
	return Config{
		Timeout:       30 * time.Second,
		DialTimeout:   5 * time.Second,
		TLSTimeout:    5 * time.Second,
		HeaderTimeout: 10 * time.Second,
		MaxBody:       1 << 20,
		MaxRedirects:  5,
		Retries:       2,
	}
}

var (
	// ErrBlocked is the error for an address that is not public and not in
	// Allow. It is checked at connect time, after DNS, and does not name the
	// address.
	ErrBlocked = errors.New("httpclient: address not allowed")
	// ErrTooLarge is the error for a response body over MaxBody.
	ErrTooLarge = errors.New("httpclient: response body too large")
	// ErrRedirects is the error for more than MaxRedirects redirects, a
	// redirect to a scheme other than http or https, one from https to http,
	// or one that would send the body to another host.
	ErrRedirects = errors.New("httpclient: redirect refused")
)

// The errors that stand in for texts that could quote the server's bytes,
// and the one that marks a failed GetBody, which is not retried.
var (
	errBadResponse = errors.New("httpclient: bad response")
	errBodyRead    = errors.New("httpclient: response body read failed")
	errGetBody     = errors.New("httpclient: cannot make the body again")
)

// The headers a call passes on: the request id, and the trace's (W3C Trace
// Context, 3).
const (
	requestIDHeader   = "X-Request-Id"
	traceparentHeader = "Traceparent"
	tracestateHeader  = "Tracestate"
)

// maxHeaderBytes is the most response header bytes the client reads.
const maxHeaderBytes = 256 << 10

// The connections the client keeps to one host: at most maxConns open, of
// them at most maxIdle idle.
const (
	maxConns = 64
	maxIdle  = 16
)

// The upper bounds check puts on Config: MaxBody, MaxRedirects and Retries.
const (
	maxMaxBody   = 256 << 20
	maxRedirects = 10
	maxRetries   = 5
)

// Client sends requests. Many goroutines can use one at once.
type Client struct {
	// cfg is the client's settings.
	cfg Config
	// logger gets one line per call, or is nil for none.
	logger *log.Logger
	// requestID returns the id to send as X-Request-Id, or is nil for none.
	requestID func(ctx context.Context) string
	// hc sends one attempt and follows its redirects.
	hc *http.Client
	// streams is hc for a Stream call, without HeaderTimeout.
	streams *http.Client
}

// New returns a Client that logs each call to logger, never its path, query,
// headers or body, and sends requestID's id as X-Request-Id. Either may be
// nil for none.
func New(cfg Config, logger *log.Logger, requestID func(ctx context.Context) string) (*Client, error) {
	return newNet(cfg, &Client{logger: logger, requestID: requestID}, nil)
}

// newNet returns a Client with the logger and request id of base that
// resolves names with r, or the system resolver when r is nil.
func newNet(cfg Config, base *Client, r *net.Resolver) (*Client, error) {
	if err := check(cfg); err != nil {
		return nil, err
	}

	// Dial through the guard, and never through a proxy. The client keeps its
	// own copies of Allow and RootCAs, so later changes to the caller's do
	// nothing.
	cfg.Allow = slices.Clone(cfg.Allow)
	if cfg.RootCAs != nil {
		cfg.RootCAs = cfg.RootCAs.Clone()
	}

	d := &net.Dialer{Timeout: cfg.DialTimeout, Resolver: r, ControlContext: guard(cfg.Allow)}
	t := &http.Transport{
		DialContext:            d.DialContext,
		TLSClientConfig:        &tls.Config{RootCAs: cfg.RootCAs, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    cfg.TLSTimeout,
		ResponseHeaderTimeout:  cfg.HeaderTimeout,
		MaxResponseHeaderBytes: maxHeaderBytes,
		ForceAttemptHTTP2:      true,
		MaxConnsPerHost:        maxConns,
		MaxIdleConns:           100,
		MaxIdleConnsPerHost:    maxIdle,
		IdleConnTimeout:        90 * time.Second,
		ExpectContinueTimeout:  time.Second,
	}

	return newClient(cfg, base, t), nil
}

// newClient returns base set up to send each attempt with t, or for a Stream
// call with a copy of t that has no header timeout.
func newClient(cfg Config, base *Client, t *http.Transport) *Client {
	st := t.Clone()
	st.ResponseHeaderTimeout = 0

	c := base
	c.cfg = cfg
	c.hc = &http.Client{Transport: transport{t}, CheckRedirect: c.redirect}
	c.streams = &http.Client{Transport: transport{st}, CheckRedirect: c.redirect}

	return c
}

// check returns an error for each limit in cfg it cannot use.
func check(cfg Config) error {
	var errs []error
	for _, s := range []struct {
		name string
		d    time.Duration
	}{{"Timeout", cfg.Timeout}, {"DialTimeout", cfg.DialTimeout}, {"TLSTimeout", cfg.TLSTimeout}, {"HeaderTimeout", cfg.HeaderTimeout}} {
		if s.d <= 0 {
			errs = append(errs, config.Invalid("httpclient", s.name, s.d, "must be above zero"))
		}
	}

	switch {
	case cfg.MaxBody <= 0:
		errs = append(errs, config.Invalid("httpclient", "MaxBody", cfg.MaxBody, "must be above zero"))
	case cfg.MaxBody > maxMaxBody:
		errs = append(errs, config.Invalid("httpclient", "MaxBody", cfg.MaxBody, fmt.Sprintf("must be at most %d", maxMaxBody)))
	}

	// The counts are bounded below and above.
	for _, n := range []struct {
		name     string
		got, max int
	}{{"MaxRedirects", cfg.MaxRedirects, maxRedirects}, {"Retries", cfg.Retries, maxRetries}} {
		switch {
		case n.got < 0:
			errs = append(errs, config.Invalid("httpclient", n.name, n.got, "must not be below zero"))
		case n.got > n.max:
			errs = append(errs, config.Invalid("httpclient", n.name, n.got, fmt.Sprintf("must be at most %d", n.max)))
		}
	}

	for i, p := range cfg.Allow {
		switch {
		case !p.IsValid():
			errs = append(errs, config.Invalid("httpclient", fmt.Sprintf("Allow[%d]", i), p, "is not a valid prefix"))
		case p.Addr().Is4In6():
			errs = append(errs, config.Invalid("httpclient", fmt.Sprintf("Allow[%d]", i), p, "is IPv4-mapped; write it as IPv4"))
		}
	}

	return errors.Join(errs...)
}

// Close closes the idle connections; a call in progress keeps its own.
func (c *Client) Close() error {
	c.hc.CloseIdleConnections()
	c.streams.CloseIdleConnections()

	return nil
}

// Do sends req with opts, retrying an idempotent method or a call given
// RetryOn. The caller closes the response body; reading past MaxBody fails
// with ErrTooLarge.
func (c *Client) Do(req *http.Request, opts ...Option) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("httpclient: nil request")
	}

	// Let the Call listeners stop it.
	if err := checkCall(req); err != nil {
		return nil, err
	}

	// Send it inside its span, then write the log line.
	start := time.Now()
	op := probe.Start(req.Context(), probe.HTTP, req.Method, req.URL.Host, nil)
	resp, attempts, err := c.send(req, opts, op)
	c.report(req, resp, attempts, time.Since(start), op, err)

	return resp, err
}

// report writes the log line of a call that took took, ends its span op and
// emits Called.
func (c *Client) report(req *http.Request, resp *http.Response, attempts int, took time.Duration, op probe.Op, err error) {
	c.log(req, resp, attempts, took, err)

	// End the span: an error, or a 5xx answer, fails it.
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}

	op.End(status, err)
	emitCalled(req, reached(req, resp, err).Host, status, attempts, took, err)
}

// Get sends a GET for url with ctx and opts.
func (c *Client) Get(ctx context.Context, url string, opts ...Option) (*http.Response, error) {
	req, err := newRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	return c.Do(req, opts...)
}

// send makes the attempts for req within Timeout and returns the last
// response, with its body capped, and the number of attempts.
func (c *Client) send(req *http.Request, opts []Option, op probe.Op) (*http.Response, int, error) {
	// The options must be ones Do can keep.
	o, err := collect(req, opts)
	if err != nil {
		return nil, 0, err
	}

	// One deadline for the whole call: Timeout, or Stream's total. The body's
	// Close cancels it. The redirect count is the call's too, across attempts.
	ctx, cancel := context.WithTimeout(req.Context(), cmp.Or(o.total, c.cfg.Timeout))
	ctx = context.WithValue(ctx, hopsKey{}, new(int))

	// Pick the request id and the trace headers once, for every attempt.
	h := c.headers(req, op)
	for n := 1; ; n++ {
		// Send one attempt; a redirect error comes with a closed response.
		start := time.Now()
		resp, err := c.attempt(ctx, req, n, h, o.idle)

		// A refused redirect names the hop that answered it.
		var at *url.URL
		if err != nil {
			if resp != nil && resp.Request != nil {
				at = resp.Request.URL
			}

			resp = nil
		}

		// Return the result unless another attempt is due and still fits
		// after the drain of the response. The retry sees the error before
		// it is redacted.
		took := time.Since(start)
		wait, again := c.retry(ctx, req, o, n, took, resp, err)
		if again && resp != nil {
			again = drain(ctx, resp, wait, took, o.idle)
		}

		if !again {
			if err != nil {
				cancel()
				return nil, n, redact(ctx, err, at)
			}

			resp.Body = newBody(ctx, cancel, resp.Body, cmp.Or(o.maxBody, c.cfg.MaxBody), o.idle)
			return resp, n, nil
		}

		// Wait. A cancel names the host the attempt reached.
		last := clean(reached(req, resp, redact(ctx, err, at)))
		if err := sleep(ctx, wait); err != nil {
			cancel()
			return nil, n, &url.Error{Op: opName(req.Method), URL: last, Err: err}
		}
	}
}

// attempt sends attempt n of req with ctx: a copy, with a fresh body after
// the first and the request id set. A Stream call's idle bounds each wait
// for headers; past it, this attempt fails with ErrIdle.
func (c *Client) attempt(ctx context.Context, req *http.Request, n int, h callHeaders, idle time.Duration) (*http.Response, error) {
	hc, clock := c.hc, (*headerClock)(nil)
	if idle > 0 {
		hc = c.streams
		ctx, clock = withClock(ctx, idle)
	}

	r := req.Clone(ctx)
	if n > 1 && req.GetBody != nil {
		b, err := req.GetBody()
		if err != nil {
			return nil, &url.Error{Op: opName(req.Method), URL: clean(req.URL), Err: fmt.Errorf("%w: %w", errGetBody, err)}
		}

		r.Body = b
	}

	h.set(r)

	// An attempt the clock ended fails with ErrIdle, even when headers came
	// as it ran out, since the cancel killed their body.
	resp, err := hc.Do(r)
	if clock != nil && clock.end() {
		if resp != nil {
			resp.Body.Close()
		}

		return nil, &url.Error{Op: opName(req.Method), URL: reached(req, resp, err).String(), Err: ErrIdle}
	}

	return resp, err
}

// callHeaders are the headers each attempt of a call adds: the request id
// and the trace's traceparent and tracestate, each when not "".
type callHeaders struct {
	id, parent, state string
}

// headers returns the headers a call of req in span op adds: none req has.
func (c *Client) headers(req *http.Request, op probe.Op) callHeaders {
	h := callHeaders{}
	if c.requestID != nil && !hasHeader(req.Header, requestIDHeader) {
		h.id = c.requestID(req.Context())
	}

	if op.Valid() && !hasHeader(req.Header, traceparentHeader) {
		h.parent, h.state = op.Traceparent()
	}

	return h
}

// set adds h's headers to r.
func (h callHeaders) set(r *http.Request) {
	for _, kv := range [...][2]string{{requestIDHeader, h.id}, {traceparentHeader, h.parent}, {tracestateHeader, h.state}} {
		if kv[1] == "" {
			continue
		}

		if r.Header == nil {
			r.Header = http.Header{}
		}

		r.Header.Set(kv[0], kv[1])
	}
}

// hopsKey is the context key of the count of redirects a call followed.
type hopsKey struct{}

// crossHost are the headers a redirect to another host keeps; Go drops
// Authorization and Cookie, and the rest may hold a key too.
var crossHost = []string{"Accept", "Accept-Language", "Cache-Control", "User-Agent", requestIDHeader, traceparentHeader, tracestateHeader}

// hasHeader reports whether h holds key under any case of it.
func hasHeader(h http.Header, key string) bool {
	for k := range h {
		if http.CanonicalHeaderKey(k) == key {
			return true
		}
	}

	return false
}

// redirect refuses a redirect past MaxRedirects, to a scheme other than http
// or https, to http after https, or carrying the body to another host. It
// drops Referer, and across hosts every header but crossHost. A request
// marked by noredirect follows none: the 3xx answer comes back as it is.
func (c *Client) redirect(req *http.Request, via []*http.Request) error {
	if noredirect.On(req.Context()) {
		return http.ErrUseLastResponse
	}

	hops := req.Context().Value(hopsKey{}).(*int)
	*hops++
	if *hops > c.cfg.MaxRedirects {
		return fmt.Errorf("%w: more than %d", ErrRedirects, c.cfg.MaxRedirects)
	}

	// The scheme is the server's text: name it only when it is http.
	switch {
	case req.URL.Scheme != "http" && req.URL.Scheme != "https":
		return fmt.Errorf("%w: to another scheme", ErrRedirects)
	case req.URL.Scheme == "http" && slices.ContainsFunc(via, func(r *http.Request) bool { return r.URL.Scheme == "https" }):
		return fmt.Errorf("%w: https to http", ErrRedirects)
	}

	// Keep the last URL and, across hosts, the caller's keys and body. Keys
	// are matched in canonical form: a raw map key may be in any case.
	other := !strings.EqualFold(req.URL.Host, via[0].URL.Host)
	if other && req.Body != nil && req.Body != http.NoBody {
		return fmt.Errorf("%w: body to another host", ErrRedirects)
	}

	maps.DeleteFunc(req.Header, func(k string, _ []string) bool {
		k = http.CanonicalHeaderKey(k)
		return k == "Referer" || other && !slices.Contains(crossHost, k)
	})

	// Let the Call listeners stop the hop, as they could the first call.
	if err := checkCall(req); err != nil {
		return stopped{err}
	}

	return nil
}

// log writes the call's line: method, host, status, attempts, duration
// and any error, which is already redacted. The handler writes its own time.
func (c *Client) log(req *http.Request, resp *http.Response, attempts int, d time.Duration, err error) {
	if c.logger == nil {
		return
	}

	// Take the status, if any, and the host the call reached, after any
	// redirects.
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}

	host := reached(req, resp, err).Host

	args := []any{"method", req.Method, "host", host, "status", status, "attempts", attempts, "duration", d}
	if err != nil {
		args = append(args, "error", err.Error())
	}

	c.logger.Info(req.Context(), "http call", args...)
}

// body caps a response body, ends a Stream read that waits past idle, and
// ends the call's deadline on Close.
type body struct {
	io.ReadCloser
	// left is how many more bytes may be read; below zero once over.
	left int64
	// ctx is the call's context, whose cause a read error may be.
	ctx context.Context
	// cancel ends the call's context.
	cancel context.CancelFunc
	// idle is a Stream read's longest wait, and timer closes the body when
	// a read waits past it, setting idled; nil without Stream.
	idle  time.Duration
	timer *time.Timer
	idled atomic.Bool
}

// newBody returns rc capped at limit, with idle's clock when it is set.
func newBody(ctx context.Context, cancel context.CancelFunc, rc io.ReadCloser, limit int64, idle time.Duration) *body {
	b := &body{ReadCloser: rc, left: limit, ctx: ctx, cancel: cancel, idle: idle}
	if idle > 0 {
		b.timer = time.AfterFunc(idle, func() {
			b.idled.Store(true)
			rc.Close()
		})
		b.timer.Stop()
	}

	return b
}

// Read reads up to the cap, then fails with ErrTooLarge.
func (b *body) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, ErrTooLarge
	}

	// Read one byte past the cap at most, to see whether more is there.
	if int64(len(p)) > b.left {
		p = p[:b.left+1]
	}

	// The idle clock runs only while the read waits.
	if b.timer != nil {
		b.timer.Reset(b.idle)
		defer b.timer.Stop()
	}

	n, err := b.ReadCloser.Read(p)
	if int64(n) > b.left {
		n, b.left = int(b.left), -1
		return n, ErrTooLarge
	}

	// A read the idle clock cut, and every later one, fails with ErrIdle. A
	// read error that may quote the server's bytes gets a fixed text.
	b.left -= int64(n)
	switch {
	case !errors.Is(err, io.EOF) && b.idled.Load():
		err = ErrIdle
	case err != nil && !safe(b.ctx, err):
		err = errBodyRead
	}

	return n, err
}

// Close stops the idle clock, closes the body and ends the call's context.
func (b *body) Close() error {
	if b.timer != nil {
		b.timer.Stop()
	}

	err := b.ReadCloser.Close()
	b.cancel()

	return err
}

// newRequest returns a request like http.NewRequestWithContext, with a URL
// parse error that leaves the URL out.
func newRequest(ctx context.Context, method, rawURL string, b io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, b)
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return nil, fmt.Errorf("httpclient: bad URL: %w", ue.Err)
	}

	return req, err
}

// redact returns err with the URL of a *url.Error cut to scheme and host: at,
// when set, else the error's own URL. An inner error of a kind that may quote
// the server's bytes, which can hold the path, gets a fixed text.
func redact(ctx context.Context, err error, at *url.URL) error {
	ue, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}

	// Keep only an inner error whose text is the client's own. A refused
	// dial drops the address the net error names.
	inner := ue.Err
	switch {
	case errors.Is(inner, ErrBlocked):
		inner = ErrBlocked
	case strings.HasPrefix(inner.Error(), "failed to parse Location header"):
		inner = errors.New("httpclient: bad Location header in a redirect")
	case !safe(ctx, inner):
		inner = errBadResponse
	}

	if at == nil {
		var perr error
		if at, perr = url.Parse(ue.URL); perr != nil {
			return &url.Error{Op: ue.Op, URL: "", Err: inner}
		}
	}

	return &url.Error{Op: ue.Op, URL: clean(at), Err: inner}
}

// safe reports whether err is of a kind whose text holds none of the
// server's bytes: a context end or the cause the caller gave ctx, a refusal
// of this package, a connection, lookup or certificate error, or a timeout.
func safe(ctx context.Context, err error) bool {
	if cause := context.Cause(ctx); cause != nil && errors.Is(err, cause) {
		return true
	}

	known := []error{context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF, ErrBlocked, ErrRedirects, ErrTooLarge, ErrIdle, errBodyRead, errGetBody}
	if slices.ContainsFunc(known, func(e error) bool { return errors.Is(err, e) }) {
		return true
	}

	if _, ok := errors.AsType[stopped](err); ok {
		return true
	}

	_, op := errors.AsType[*net.OpError](err)
	_, dns := errors.AsType[*net.DNSError](err)
	_, cert := errors.AsType[*tls.CertificateVerificationError](err)
	_, record := errors.AsType[tls.RecordHeaderError](err)
	ne, timeout := errors.AsType[net.Error](err)

	return op || dns || cert || record || timeout && ne.Timeout()
}

// reached returns the URL a call to req reached: the one that answered resp,
// else the one in the redacted err, else req's.
func reached(req *http.Request, resp *http.Response, err error) *url.URL {
	if resp != nil {
		return resp.Request.URL
	}

	if ue, ok := errors.AsType[*url.Error](err); ok {
		if u, perr := url.Parse(ue.URL); perr == nil && u.Host != "" {
			return u
		}
	}

	return req.URL
}

// clean returns u as scheme and host, without user info, path, query or
// fragment.
func clean(u *url.URL) string {
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

// opName returns the Op of a *url.Error for method, as net/http writes it.
func opName(method string) string {
	if method == "" {
		return "Get"
	}

	return method[:1] + strings.ToLower(method[1:])
}

// StatusError is the error for a response that is not 2xx.
type StatusError struct {
	// Status is the response status code, such as 502.
	Status int
	// Method is the request method.
	Method string
	// URL is the scheme and host that answered, after any redirects. The
	// path, query and user info are left out.
	URL string
}

// Error returns the method, URL and status.
func (e *StatusError) Error() string {
	return fmt.Sprintf("httpclient: %s %s: status %d", e.Method, e.URL, e.Status)
}
