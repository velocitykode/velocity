package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/noredirect"
	"go.vel.build/velocity/log"
)

// Transport carries a client's requests to one server. Connect makes the
// HTTP one for its URL; Stdio and Handler make the others, for Over.
type Transport interface {
	// Send sends req and yields what the server sends for it, the response
	// last. Leaving the loop early cancels the request: it closes the HTTP
	// stream, or sends notifications/cancelled on stdio.
	Send(ctx context.Context, req Outgoing) iter.Seq2[Incoming, error]
	// Close ends the transport and what runs on it.
	Close() error
}

// Outgoing is one request or notification a client sends.
type Outgoing struct {
	// Method is such as tools/call; Name feeds Mcp-Name.
	Method, Name string
	Params       any
	// Meta are extra _meta keys, such as build.vel/callId.
	Meta map[string]any
	Caps ClientCaps
	// Headers are Mcp-Param-{name} values, unencoded.
	Headers map[string]string
	// Token is sent as Authorization: Bearer; "" sends none.
	Token config.Secret
	// Session is a legacy server's Mcp-Session-Id; "" sends none.
	Session string

	// legacy is the 2025 version a legacy request speaks, "" for a modern
	// one: it sends no modern _meta, and names the version in the header.
	legacy string
}

// Incoming is one message a server sent for a request.
type Incoming struct {
	// Method and Params are a notification, or a legacy server's request.
	Method string
	Params jsontext.Value
	// Result and Err are the response.
	Result jsontext.Value
	Err    *Error
	// Session is the Mcp-Session-Id a legacy server's initialize named.
	Session string
	// Answer is set for a request a legacy server sent in the call's
	// stream; it posts the result or err on the session.
	Answer func(ctx context.Context, result any, err *Error) error
}

// HTTPError is a refusal before any JSON-RPC answer, such as a 401 or 403.
// Response keeps its headers; its body is read and closed.
type HTTPError struct{ Response *http.Response }

// Error names the status.
func (e *HTTPError) Error() string {
	return fmt.Sprintf("mcp: HTTP %d %s", e.Response.StatusCode, http.StatusText(e.Response.StatusCode))
}

// The bounds of what a transport takes.
const (
	// maxListenEvent bounds one event of a listen stream.
	maxListenEvent = 64 << 10
	// maxRefusal bounds the body of a refusal kept for HTTPError.
	maxRefusal = 64 << 10
	// callBuffer is how many messages one stdio call may fall behind by.
	callBuffer = 64
)

// binding is what Connect tells a transport it made or was given: the
// server's URL, the settings and the log.
type binding struct {
	url string
	cfg ClientConfig
	log *log.Logger
}

// binder is a transport Connect configures.
type binder interface{ bind(b binding) }

// ids numbers the requests of one transport.
type ids struct{ n atomic.Int64 }

// next returns the next id as JSON.
func (i *ids) next() jsontext.Value { return jsontext.Value(strconv.FormatInt(i.n.Add(1), 10)) }

// notification reports whether method is a notification, which has no id
// and gets no response.
func notification(method string) bool { return strings.HasPrefix(method, "notifications/") }

// rawOpts keeps raw JSON values, such as a requestState, byte for byte when
// the params are encoded.
var rawOpts = json.JoinOptions(json.Deterministic(true), jsontext.PreserveRawStrings(true), jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false))

// encodeOutgoing returns o as a JSON-RPC message with id, nil for a
// notification. A modern request's _meta names the version, the client's
// capabilities and, as its progress token, the request's id. Raw values in
// the params go as they came.
func encodeOutgoing(o Outgoing, id jsontext.Value) ([]byte, error) {
	// The params are an object.
	params := map[string]jsontext.Value{}
	if o.Params != nil {
		b, err := json.Marshal(o.Params, rawOpts)
		if err != nil {
			return nil, err
		}

		if err := json.Unmarshal(b, &params); err != nil {
			return nil, fmt.Errorf("mcp: %s params are not an object", o.Method)
		}
	}

	// Add the _meta keys.
	meta := maps.Clone(o.Meta)
	if meta == nil {
		meta = map[string]any{}
	}

	if id != nil {
		meta["progressToken"] = id
	}

	if o.legacy == "" && !notification(o.Method) {
		meta["io.modelcontextprotocol/protocolVersion"] = Latest
		meta["io.modelcontextprotocol/clientCapabilities"] = capsOfClient(o.Caps)
	}

	if len(meta) > 0 {
		b, err := json.Marshal(meta, json.Deterministic(true))
		if err != nil {
			return nil, err
		}

		params["_meta"] = b
	}

	// Write the message; a notification has no id.
	p, _ := json.Marshal(params, rawOpts)
	method, _ := json.Marshal(o.Method)
	if id == nil {
		return fmt.Appendf(nil, `{"jsonrpc":"2.0","method":%s,"params":%s}`, method, p), nil
	}

	return fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"method":%s,"params":%s}`, id, method, p), nil
}

// clientCapsWire is a client's capabilities as JSON.
type clientCapsWire struct {
	Elicitation *elicitCaps `json:"elicitation,omitzero"`
}

// elicitCaps are the elicitation modes a client shows.
type elicitCaps struct {
	Form *struct{} `json:"form,omitzero"`
	URL  *struct{} `json:"url,omitzero"`
}

// capsOfClient returns c as JSON.
func capsOfClient(c ClientCaps) clientCapsWire {
	if !c.Form && !c.URL {
		return clientCapsWire{}
	}

	e := &elicitCaps{}
	if c.Form {
		e.Form = &struct{}{}
	}

	if c.URL {
		e.URL = &struct{}{}
	}

	return clientCapsWire{Elicitation: e}
}

// readMessage reads one message a server sent: a response, which has an
// id and a result or an error, a notification, or a request of its own.
func readMessage(b []byte) (w wire, err error) {
	if err := json.Unmarshal(b, &w); err != nil || w.JSONRPC != "2.0" {
		return wire{}, fmt.Errorf("mcp: the server sent a message that is not JSON-RPC 2.0")
	}

	return w, nil
}

// encodeHeader encodes v for a header: as is when it is printable ASCII
// with no space at either end and not the sentinel's shape, else as
// =?base64?...?=.
func encodeHeader(v string) string {
	plain := v == strings.TrimSpace(v) && !(strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?="))
	for i := range len(v) {
		plain = plain && v[i] >= 0x20 && v[i] < 0x7f
	}

	if plain {
		return v
	}

	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

// httpTransport sends each request as a POST to one URL.
type httpTransport struct {
	// client sends; url is the endpoint; release frees a client made for
	// a private host.
	client  *httpclient.Client
	url     string
	release func() error
	// cfg bounds the calls.
	cfg ClientConfig
	ids ids
	// memory is true for the transport Handler made, whose host is made
	// up: only it takes the bound URL's path.
	memory bool
}

// Handler returns a transport to h in memory, such as the app's router,
// for tests: requests go through h's middleware and the MCP endpoint as
// over HTTP, with no socket.
func Handler(h http.Handler) Transport {
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "error"}, io.Discard)
	c, err := httpclient.NewTest(httpclient.DefaultConfig(), lg, nil, h)
	if err != nil {
		panic("mcp: Handler: " + err.Error())
	}

	return &httpTransport{client: c, url: "http://mcp.test/mcp", release: c.Close, cfg: DefaultClientConfig(), memory: true}
}

// bind takes the client's settings; the in-memory transport also takes
// the URL's path. Any other keeps the exact URL it was made for.
func (t *httpTransport) bind(b binding) {
	t.cfg = b.cfg
	if t.memory && b.url != "" {
		u, _ := url.Parse(b.url)
		t.url = "http://mcp.test" + u.RequestURI()
	}
}

// Close releases the client made for the transport.
func (t *httpTransport) Close() error { return t.release() }

// Send posts o and yields what comes back: one JSON response, or the
// events of a stream, the response last.
func (t *httpTransport) Send(ctx context.Context, o Outgoing) iter.Seq2[Incoming, error] {
	return func(yield func(Incoming, error) bool) {
		// Post it; leaving the loop cancels it.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		var id jsontext.Value
		if !notification(o.Method) {
			id = t.ids.next()
			noteID(ctx, id)
		}

		resp, err := t.post(ctx, o, id)
		if err != nil {
			yield(Incoming{}, err)

			return
		}
		defer resp.Body.Close()

		// A refusal, a notification's 202, JSON or a stream.
		session := resp.Header.Get("Mcp-Session-Id")
		ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			yield(Incoming{}, refusal(resp))
		case id == nil && resp.StatusCode == http.StatusAccepted:
		case ct == "application/json":
			t.readJSON(resp, id, session, yield)
		case ct == "text/event-stream" && resp.StatusCode == http.StatusOK:
			t.readStream(ctx, o, resp, id, session, yield)
		default:
			yield(Incoming{}, refusal(resp))
		}
	}
}

// post sends o with id, with every header the transport adds.
func (t *httpTransport) post(ctx context.Context, o Outgoing, id jsontext.Value) (*http.Response, error) {
	body, err := encodeOutgoing(o, id)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(noredirect.With(ctx), http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	// A redirect never gets the body again.
	req.GetBody = nil
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/event-stream")
	if o.Token != (config.Secret{}) {
		h.Set("Authorization", "Bearer "+o.Token.Reveal())
	}

	if o.Session != "" {
		h.Set("Mcp-Session-Id", o.Session)
	}

	if o.legacy != "" {
		h.Set(headerVersion, o.legacy)
	} else {
		h.Set(headerVersion, Latest)
		h.Set(headerMethod, o.Method)
		if o.Name != "" {
			h.Set(headerName, encodeHeader(o.Name))
		}

		for k, v := range o.Headers {
			h.Set("Mcp-Param-"+k, encodeHeader(v))
		}
	}

	// A call's reply is bounded at Timeout and twice MaxResult in all; a
	// listen runs until cancelled, each event bounded on its own.
	total, limit := t.cfg.Timeout, int64(2*t.cfg.MaxResult+1)
	if o.Method == "subscriptions/listen" {
		total, limit = time.Duration(math.MaxInt64), math.MaxInt64
	}

	// A redirect is never followed: its 3xx comes back as a refusal.
	return t.client.Do(req, httpclient.Stream(t.cfg.Idle, total), httpclient.MaxBody(limit))
}

// limit is the most bytes one message of o's reply may be.
func (t *httpTransport) limit(o Outgoing) int {
	if o.Method == "subscriptions/listen" {
		return maxListenEvent
	}

	return t.cfg.MaxResult
}

// refusal returns resp as an *HTTPError, its body read, bounded, and
// closed, kept for the reader.
func refusal(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusal))
	resp.Body.Close()

	return httpError(resp, b)
}

// httpError returns resp as an *HTTPError with body b, its request kept
// without the token.
func httpError(resp *http.Response, b []byte) *HTTPError {
	resp.Body = io.NopCloser(bytes.NewReader(b))
	if resp.Request != nil {
		req := *resp.Request
		req.Header = resp.Request.Header.Clone()
		req.Header.Del("Authorization")
		resp.Request = &req
	}

	return &HTTPError{Response: resp}
}

// readJSON yields the one response of a JSON reply; a body that is not a
// response to id, or one with a status but 200 and no JSON-RPC error, is
// the HTTP refusal.
func (t *httpTransport) readJSON(resp *http.Response, id jsontext.Value, session string, yield func(Incoming, error) bool) {
	// A body cut short reads as what came, which then does not parse.
	b, _ := io.ReadAll(io.LimitReader(resp.Body, int64(t.cfg.MaxResult)+1))
	switch {
	case len(b) > t.cfg.MaxResult:
		yield(Incoming{}, fmt.Errorf("mcp: reply over %d bytes", t.cfg.MaxResult))

		return
	}

	w, err := readMessage(b)
	if err != nil || idKey(w.ID) != idKey(id) || (w.Result == nil) == (w.Error == nil) || resp.StatusCode != http.StatusOK && w.Error == nil {
		yield(Incoming{}, httpError(resp, b))

		return
	}

	yield(Incoming{Result: w.Result, Err: w.Error, Session: session}, nil)
}

// readStream yields each message of an event stream until the response
// to id: notifications, and a legacy server's requests with their Answer.
func (t *httpTransport) readStream(ctx context.Context, o Outgoing, resp *http.Response, id jsontext.Value, session string, yield func(Incoming, error) bool) {
	for e, err := range httpclient.Events(resp, t.limit(o)) {
		if err != nil {
			yield(Incoming{}, err)

			return
		}

		w, err := readMessage([]byte(e.Data))
		if err != nil {
			yield(Incoming{}, err)

			return
		}

		// The response ends it; a request gets its answer; a notice passes.
		in := Incoming{Method: w.Method, Params: w.Params, Session: session}
		switch {
		case w.Method == "" && idKey(w.ID) == idKey(id):
			yield(Incoming{Result: w.Result, Err: w.Error, Session: session}, nil)

			return
		case w.Method == "":
			continue
		case w.ID != nil:
			in.Answer = t.answerer(o, w.ID)
		}

		if !yield(in, nil) {
			return
		}
	}

	yield(Incoming{}, fmt.Errorf("mcp: the stream ended before the response: %w", ErrClosed))
}

// answerer returns the Answer of a legacy server's request id: it posts
// the response on o's session with o's token.
func (t *httpTransport) answerer(o Outgoing, id jsontext.Value) func(ctx context.Context, result any, err *Error) error {
	return func(ctx context.Context, result any, rerr *Error) error {
		// The client's answers are plain values: they always encode.
		m := message{ID: id, Err: rerr}
		if rerr == nil {
			m.Result, _ = json.Marshal(result, json.Deterministic(true))
		}

		req, _ := http.NewRequestWithContext(noredirect.With(ctx), http.MethodPost, t.url, bytes.NewReader(encode(m)))
		req.GetBody = nil
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(headerVersion, o.legacy)
		req.Header.Set("Mcp-Session-Id", o.Session)
		if o.Token != (config.Secret{}) {
			req.Header.Set("Authorization", "Bearer "+o.Token.Reveal())
		}

		resp, err := t.client.Do(req)
		switch {
		case err != nil:
			return err
		case resp.StatusCode >= 300:
			return refusal(resp)
		}

		resp.Body.Close()

		return nil
	}
}

// endSession ends a legacy session with a DELETE, best effort. It sends
// no token: the credential the session was opened with may be gone.
func (t *httpTransport) endSession(ctx context.Context, session string) {
	req, _ := http.NewRequestWithContext(noredirect.With(ctx), http.MethodDelete, t.url, nil)
	req.Header.Set("Mcp-Session-Id", session)
	if resp, err := t.client.Do(req); err == nil {
		resp.Body.Close()
	}
}

// sessionEnder is a transport that can end a legacy session.
type sessionEnder interface {
	endSession(ctx context.Context, session string)
}
