package trace

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.vel.build/velocity/internal/protowire"
)

// otlpPath is the path OTLP/HTTP takes traces on (OTLP 1.12.0, OTLP/HTTP
// Request).
const otlpPath = "/v1/traces"

// maxReply is the most bytes of an answer read.
const maxReply = 64 << 10

// maxRequest is the most encoded bytes of one export request.
const maxRequest = 4 << 20

// maxRetryAfter is the longest wait a Retry-After is followed for.
const maxRetryAfter = 30 * time.Second

// otlp sends spans to an OTLP/HTTP endpoint as binary protobuf (OTLP
// 1.12.0, Binary Protobuf Encoding). It uses its own HTTP client: the collector often sits
// on a private address, which the app's client refuses, and an export must
// not trace itself.
type otlp struct {
	// url is the endpoint's traces address.
	url string
	// headers are sent with each export.
	headers map[string]string
	// hc sends the exports.
	hc *http.Client
	// resource names the service.
	resource []slog.Attr
	// oversize counts the spans dropped as too big for one request, until
	// the tracer takes the count.
	oversize atomic.Int64
	// buf holds the request; Export runs on one goroutine, so it is reused.
	buf protowire.Buffer
}

// newOTLP returns the exporter for cfg's endpoint: its /v1/traces, unless
// its path already ends so.
func newOTLP(cfg Config) *otlp {
	u := strings.TrimRight(cfg.Endpoint, "/")
	if !strings.HasSuffix(u, otlpPath) {
		u += otlpPath
	}

	// Name the service, or as OTel does when none is set:
	// unknown_service:<executable>.
	service := cmp.Or(cfg.Service, "unknown_service:"+filepath.Base(os.Args[0]))
	attrs := []slog.Attr{
		slog.String("service.name", service),
		slog.String("telemetry.sdk.name", "velocity"),
		slog.String("telemetry.sdk.language", "go"),
	}

	// Follow no redirect: it could carry Headers to another host. A 3xx
	// fails the export.
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	return &otlp{url: u, headers: cfg.Headers, hc: hc, resource: attrs}
}

// Export posts spans as ExportTraceServiceRequests of at most maxRequest
// bytes, and fails unless the endpoint answers 2xx to each. A span over
// maxRequest on its own is dropped. A connection error, 429, 502, 503 or
// 504 is tried again (OTLP 1.12.0, Retryable Response Codes), after the
// wait Retry-After asks for or a backoff with jitter, while the wait fits
// before ctx ends.
func (o *otlp) Export(ctx context.Context, spans []SpanData) error {
	// A buffer grown past one request is let go, so a big batch does not
	// hold its memory for the life of the process.
	defer func() {
		if cap(o.buf.Body()) > maxRequest {
			o.buf = protowire.Buffer{}
		}
	}()

	// Send the spans in runs whose estimated size fits one request, so no
	// encode grows far past maxRequest.
	for len(spans) > 0 {
		n := fitRequest(spans)
		if err := o.export(ctx, spans[:n]); err != nil {
			return err
		}

		spans = spans[n:]
	}

	return nil
}

// fitRequest returns how many spans from the start of spans fit one
// request by their estimated size, at least one.
func fitRequest(spans []SpanData) int {
	size := 0
	for i, sp := range spans {
		if size += estimate(sp); size > maxRequest && i > 0 {
			return i
		}
	}

	return len(spans)
}

// estimate returns about how many bytes sp encodes to: its texts and a
// fixed part for its ids, times and tags.
func estimate(sp SpanData) int {
	n := 96 + len(sp.Name) + len(sp.TraceState)
	for _, a := range sp.Attrs {
		n += 16 + len(a.Key) + len(a.Value.String())
	}

	return n
}

// export encodes spans as one request and sends it; one too big is split
// in halves, sent in turn.
func (o *otlp) export(ctx context.Context, spans []SpanData) error {
	o.buf.Reset()
	o.encode(&o.buf, spans)
	if len(o.buf.Body()) > maxRequest {
		if len(spans) == 1 {
			o.oversize.Add(1)
			return nil
		}

		half := len(spans) / 2
		if err := o.export(ctx, spans[:half]); err != nil {
			return err
		}

		return o.export(ctx, spans[half:])
	}

	return o.send(ctx, o.buf.Body())
}

// send posts body until it is taken, refused for good, or the time is up.
func (o *otlp) send(ctx context.Context, body []byte) error {
	for n := 0; ; n++ {
		wait, err := o.post(ctx, body)
		if err == nil || wait < 0 {
			return err
		}

		// Wait Retry-After, or back off, unless the wait runs past ctx.
		if wait == 0 {
			wait = backoff(n)
		}

		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			return err
		}

		if serr := sleep(ctx, wait); serr != nil {
			return fmt.Errorf("%w (%w)", err, serr)
		}
	}
}

// post sends body once. It returns nil when the endpoint takes it, else the
// error and the wait before trying again: the Retry-After of the answer, 0
// for a backoff, or -1 for an error that must not be tried again.
func (o *otlp) post(ctx context.Context, body []byte) (time.Duration, error) {
	// Build the request with the headers.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url, bytes.NewReader(body))
	if err != nil {
		return -1, refused{fmt.Errorf("trace: export: %w", err)}
	}

	req.Header.Set("Content-Type", "application/x-protobuf")
	for k, v := range o.headers {
		req.Header.Set(k, v)
	}

	// Send it. A connection error is tried again, unless ctx ended.
	resp, err := o.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return -1, fmt.Errorf("trace: export: %w", err)
		}

		return 0, fmt.Errorf("trace: export: %w", err)
	}

	// Read the answer, so the connection is kept.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxReply))
	resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return retryAfter(resp.Header.Get("Retry-After"), time.Now()), fmt.Errorf("trace: export: status %d", resp.StatusCode)
	}

	if resp.StatusCode/100 != 2 {
		return -1, refused{fmt.Errorf("trace: export: status %d", resp.StatusCode)}
	}

	return 0, nil
}

// refused is an export the receiver will never take, such as a 400 answer:
// the backlog drops it rather than try it again.
type refused struct{ error }

func (r refused) Unwrap() error { return r.error }

// The backoff between tries: it starts at retryBase and doubles up to
// retryMax, each wait a random part of that (full jitter). Tests change
// retryBase.
var (
	retryBase = 100 * time.Millisecond
	retryMax  = 5 * time.Second
)

// backoff returns the wait before try n+1.
func backoff(n int) time.Duration {
	top := min(retryMax, retryBase<<min(n, 16))

	return time.Duration(rand.Int64N(int64(top))) + 1
}

// retryAfter returns the wait a Retry-After value asks for, seconds or an
// HTTP date, from now, up to maxRetryAfter; 0 when it is missing or bad.
func retryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}

	// Seconds past the int range count as the most an int holds.
	if secs, err := strconv.Atoi(v); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(max(secs, 0), int(maxRetryAfter/time.Second))) * time.Second
	}

	if at, err := http.ParseTime(v); err == nil {
		return min(max(at.Sub(now), 0), maxRetryAfter)
	}

	return 0
}

// sleep waits d, or until ctx ends with its error.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The OTLP field numbers this exporter writes (opentelemetry-proto,
// collector/trace/v1, trace/v1, resource/v1 and common/v1).
const (
	reqResourceSpans = 1 // ExportTraceServiceRequest.resource_spans

	rsResource   = 1 // ResourceSpans.resource
	rsScopeSpans = 2 // ResourceSpans.scope_spans

	resAttributes = 1 // Resource.attributes

	ssScope = 1 // ScopeSpans.scope
	ssSpans = 2 // ScopeSpans.spans

	scopeName = 1 // InstrumentationScope.name

	spanTraceID    = 1  // Span.trace_id
	spanSpanID     = 2  // Span.span_id
	spanTraceState = 3  // Span.trace_state
	spanParent     = 4  // Span.parent_span_id
	spanName       = 5  // Span.name
	spanKind       = 6  // Span.kind
	spanStart      = 7  // Span.start_time_unix_nano
	spanEnd        = 8  // Span.end_time_unix_nano
	spanAttributes = 9  // Span.attributes
	spanStatus     = 15 // Span.status

	statusCode = 3 // Status.code

	kvKey   = 1 // KeyValue.key
	kvValue = 2 // KeyValue.value

	valString = 1 // AnyValue.string_value
	valBool   = 2 // AnyValue.bool_value
	valInt    = 3 // AnyValue.int_value
	valDouble = 4 // AnyValue.double_value
)

// statusError is Status.code STATUS_CODE_ERROR.
const statusError = 2

// encode writes spans into w as one ExportTraceServiceRequest.
func (o *otlp) encode(w *protowire.Buffer, spans []SpanData) {
	rs := w.Begin(reqResourceSpans)

	// The resource names the service.
	res := w.Begin(rsResource)
	for _, a := range o.resource {
		writeAttr(w, resAttributes, a)
	}
	w.End(res)

	// One scope holds every span.
	ss := w.Begin(rsScopeSpans)
	sc := w.Begin(ssScope)
	w.String(scopeName, "go.vel.build/velocity")
	w.End(sc)

	for i := range spans {
		writeSpan(w, &spans[i])
	}

	w.End(ss)
	w.End(rs)
}

// writeSpan writes s as a Span of the scope.
func writeSpan(w *protowire.Buffer, s *SpanData) {
	sp := w.Begin(ssSpans)
	w.Bytes(spanTraceID, s.TraceID[:])
	w.Bytes(spanSpanID, s.SpanID[:])
	if s.TraceState != "" {
		w.String(spanTraceState, s.TraceState)
	}

	if s.Parent != [8]byte{} {
		w.Bytes(spanParent, s.Parent[:])
	}

	w.String(spanName, s.Name)
	w.Uint64(spanKind, uint64(s.Kind))
	w.Fixed64(spanStart, uint64(s.Start.UnixNano()))
	w.Fixed64(spanEnd, uint64(s.End.UnixNano()))
	for _, a := range s.Attrs {
		writeAttr(w, spanAttributes, a)
	}

	// Only a failed span carries a status; unset is the default.
	if s.Failed {
		st := w.Begin(spanStatus)
		w.Uint64(statusCode, statusError)
		w.End(st)
	}

	w.End(sp)
}

// writeAttr writes a as a KeyValue field: bools, integers and floats as such, a
// uint64 past int64 and other kinds as text.
func writeAttr(w *protowire.Buffer, field int, a slog.Attr) {
	kv := w.Begin(field)
	w.String(kvKey, a.Key)
	val := w.Begin(kvValue)

	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindBool:
		w.Bool(valBool, v.Bool())
	case slog.KindInt64:
		w.Int64(valInt, v.Int64())
	case slog.KindUint64:
		if u := v.Uint64(); u <= math.MaxInt64 {
			w.Int64(valInt, int64(u))
		} else {
			w.String(valString, strconv.FormatUint(u, 10))
		}
	case slog.KindFloat64:
		w.Double(valDouble, v.Float64())
	default:
		w.String(valString, v.String())
	}

	w.End(val)
	w.End(kv)
}
