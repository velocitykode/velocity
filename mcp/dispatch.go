package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
)

// replyRoom is what MaxReply keeps free for the reply's envelope: a result
// over MaxReply less it is a server error.
const replyRoom = 4 << 10

// The cache hint of server/discover: an hour, the same for every caller.
const discoverTTL = 3600000

// handler serves one method: it decodes params and returns a result that
// encodes as a JSON object with no resultType and no _meta.
type handler func(ctx context.Context, params jsontext.Value) (any, error)

// gate checks a request may run before anything is sent for it: find the
// feature, Allow, auth.Need, the rate limit. It returns the ctx run gets.
type gate func(ctx context.Context, params jsontext.Value) (context.Context, error)

// route is one method a server serves.
type route struct {
	gate   gate // nil lets every request through
	run    handler
	input  bool // may answer input_required: tools/call, prompts/get, resources/read
	listen bool // subscriptions/listen: no Timeout, no slot, ends by cancel or shutdown
}

// sender writes notices for one request: HTTP's response stream or stdio lines.
type sender interface {
	start()                                   // the gate passed: the transport may commit the response
	send(ctx context.Context, b []byte) error // one notice
}

// dispatcher serves the requests of one server, whatever carries them.
type dispatcher struct {
	// cfg is the server's settings.
	cfg Config
	// caps returns the capabilities the server declares now.
	caps func() ServerCaps
	// routes are the methods served, the built-ins included.
	routes map[string]route
	// keys seals request state; nil leaves input required unavailable.
	keys *crypt.Keyring
	// log takes the errors a client may not read.
	log *log.Logger
	// info is the serverInfo, and meta every result's _meta member, as
	// JSON.
	info infoWire
	meta []byte
}

// newDispatcher returns the dispatcher of routes, which gains the
// built-ins: server/discover, a legacy initialize, and ping. info is the
// serverInfo every result carries; caps nil declares none.
func newDispatcher(cfg Config, info Info, caps func() ServerCaps, routes map[string]route, keys *crypt.Keyring, lg *log.Logger) *dispatcher {
	if caps == nil {
		caps = func() ServerCaps { return ServerCaps{} }
	}

	// Make every result's _meta once.
	d := &dispatcher{cfg: cfg, caps: caps, routes: map[string]route{}, keys: keys, log: lg, info: wireOf(info)}
	server, _ := json.Marshal(d.info)
	d.meta = fmt.Appendf(nil, `"_meta":{"io.modelcontextprotocol/serverInfo":%s}`, server)

	// Add the built-ins, then the server's routes.
	d.routes["server/discover"] = route{run: d.discover}
	d.routes["initialize"] = route{run: d.initialize}
	d.routes["ping"] = route{run: func(context.Context, jsontext.Value) (any, error) { return struct{}{}, nil }}
	maps.Copy(d.routes, routes)

	return d
}

// route returns the route of method for a request of its era:
// server/discover is modern only, initialize legacy only.
func (d *dispatcher) route(method string, isLegacy bool) (route, bool) {
	if (method == "server/discover" && isLegacy) || (method == "initialize" && !isLegacy) {
		return route{}, false
	}

	r, ok := d.routes[method]

	return r, ok
}

// serve answers m, a request decode read, with the reply and its HTTP
// status; ok is false for a notification, which gets none (202). hint is
// the legacy version the transport agreed. The route's gate runs before
// out.start(), so a refusal never meets a committed response.
func (d *dispatcher) serve(ctx context.Context, m message, hint era, out sender) (reply message, status int, ok bool) {
	// A notification gets no reply.
	if m.ID == nil {
		return message{}, http.StatusAccepted, false
	}

	// Read _meta, the version, and the route.
	mt, bad := metaOf(m.Params)
	if bad != nil {
		return errReply(m.ID, bad), http.StatusBadRequest, true
	}

	version, isLegacy, bad := versionOf(mt, m.Method, hint, d.cfg.Legacy)
	if bad != nil {
		return errReply(m.ID, bad), http.StatusBadRequest, true
	}

	r, found := d.route(m.Method, isLegacy)
	if !found {
		return errReply(m.ID, ErrNoMethod), statusOf(ErrNoMethod.Code, isLegacy), true
	}

	// Serve it in its exchange, traced and bounded.
	start := time.Now()
	x := &exchange{
		req:   Request{ID: string(m.ID), Method: m.Method, Version: version, Legacy: isLegacy, Client: mt.client, Caps: mt.caps},
		input: r.input, caller: callerOf(ctx), params: m.Params, out: out, token: mt.progress,
	}
	ctx = context.WithValue(ctx, exchangeKey{}, x)
	op := d.trace(ctx, x, mt)
	ctx = op.Inside(ctx)
	defer func() {
		if p := recover(); p != nil {
			op.End(http.StatusInternalServerError, fmt.Errorf("mcp: %s panicked: %v", x.req.Method, p))
			panic(p)
		}
	}()
	if !r.listen {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.cfg.Timeout)
		defer cancel()
	}

	result, err := d.run(ctx, x, r, mt)
	x.decide()

	// A request the handler ended itself, such as a listen it cancelled,
	// gets no reply.
	if errors.Is(err, errNoReply) {
		op.End(http.StatusOK, nil)
		d.served(ctx, x, mt, start, err, nil)

		return message{}, http.StatusOK, false
	}

	// Answer.
	reply, status = d.answer(ctx, x, m.ID, result, err)
	op.End(status, err)
	d.served(ctx, x, mt, start, err, reply.Err)

	return reply, status, true
}

// served emits the Served event of x, answered with e, nil for a result,
// after err; the name is cut as a span's is.
func (d *dispatcher) served(ctx context.Context, x *exchange, mt meta, start time.Time, err error, e *Error) {
	if !served.On() {
		return
	}

	served.Emit(ctx, Served{Method: x.req.Method, Name: mt.spanTarget(x.req.Method), Version: x.req.Version, Legacy: x.req.Legacy, Duration: time.Since(start), Error: errorClass(err, e)})
}

// errorClass returns the class of the reply e for Served: "" for a result,
// canceled or timeout for a request out of time, a problem class's name,
// invalid for a request the client must fix, else internal.
func errorClass(err error, e *Error) string {
	switch {
	case e == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}

	if _, ok := errors.AsType[*limited](err); ok {
		return problem.TooManyRequests.Error()
	}

	if c, ok := errors.AsType[*problem.Class](err); ok {
		return c.Error()
	}

	if statusOf(e.Code, false) != http.StatusOK {
		return "invalid"
	}

	return "internal"
}

// idText returns a request id as a span shows it: a string's text without
// its quotes, a number as written.
func idText(id string) string {
	var s string
	if json.Unmarshal([]byte(id), &s) == nil {
		return s
	}

	return id
}

// maxSpanText is the longest client text, such as a tool name or a URI,
// that a span keeps; longer is cut, so a long name cannot grow the
// backlog.
const maxSpanText = 256

// spanTarget returns the target of a request of method, as the client
// sends it, as a span names it: a resources/read URI through uriText, any
// other through spanText.
func spanTarget(method, target string) string {
	if method == "resources/read" {
		return uriText(target)
	}

	return spanText(target)
}

// uriText returns uri as a span or an event names it, through spanText:
// it loses its userinfo, query and fragment, which can carry secrets, and
// one that does not parse is left out.
func uriText(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || uri == "" {
		return ""
	}

	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""

	return spanText(u.String())
}

// spanText returns s for a span: control characters as ?, cut to
// maxSpanText bytes. It always copies, so the span keeps no request alive.
func spanText(s string) string {
	return cutText(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}

		return r
	}, s), maxSpanText)
}

// cutText returns a copy of s up to n bytes, cut on a character boundary
// with ... after when cut.
func cutText(s string, n int) string {
	if len(s) <= n {
		return strings.Clone(s)
	}

	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	return strings.Clone(s[:n]) + "..."
}

// trace starts the span of x, a child of the HTTP request's root. On
// stdio the root is the request's own MCP span: trace names it and opens
// no second one.
func (d *dispatcher) trace(ctx context.Context, x *exchange, mt meta) probe.Op {
	if root, ok := ctx.Value(stdioRootKey{}).(probe.Root); ok {
		root.MCP(x.req.Method, mt.spanTarget(x.req.Method), spanText(idText(x.req.ID)), spanText(x.req.Version))

		return probe.Op{}
	}

	name, args := x.req.Method, []any{"mcp.method.name", x.req.Method, "mcp.protocol.version", x.req.Version, "jsonrpc.request.id", spanText(idText(x.req.ID))}
	if t := mt.spanTarget(x.req.Method); t != "" {
		name += " " + t
	}

	if x.req.Method == "tools/call" && mt.name != "" {
		args = append(args, "gen_ai.tool.name", spanText(mt.name))
	}

	return probe.Start(ctx, probe.MCP, name, "", args)
}

// run opens the request's input round, runs the gate, starts the response
// and runs the handler, a panic recovered as an error.
func (d *dispatcher) run(ctx context.Context, x *exchange, r route, mt meta) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			result, err = nil, fmt.Errorf("mcp: %s panicked: %v", x.req.Method, p)
		}
	}()

	// A retry brings the last round's answers in a sealed state.
	if r.input && mt.state != "" {
		if err := d.unseal(x, mt); err != nil {
			return nil, err
		}
	}

	// The gate decides before anything is committed.
	if r.gate != nil {
		if ctx, err = r.gate(ctx, x.params); err != nil {
			return nil, err
		}
	}

	x.out.start()

	return r.run(ctx, x.params)
}

// answer returns the reply to the request with id: result in its
// envelope, an input_required result, or err as the client may read it.
func (d *dispatcher) answer(ctx context.Context, x *exchange, id jsontext.Value, result any, err error) (message, int) {
	// An error: input required, or one toWire maps.
	if err != nil {
		if need, ok := errors.AsType[*inputNeeded](err); ok {
			return d.ask(ctx, x, id, need)
		}

		// Data must be JSON, and the error must fit in a reply.
		e, status, logIt := toWire(err, x.req.Legacy)
		if (e.Data != nil && !e.Data.IsValid()) || len(e.Data)+len(e.Message) > MaxReply-replyRoom {
			e, status, logIt = ErrInternal, http.StatusOK, true
		}

		if logIt {
			d.fail(ctx, x, status, err)
		}

		return errReply(id, e), status
	}

	// A result must be a JSON object without the envelope's members.
	b, err := marshalResult(result)
	switch {
	case err != nil:
	case jsontext.Value(b).Kind() != '{':
		err = fmt.Errorf("mcp: %s result is %s, not an object", x.req.Method, jsontext.Value(b).Kind())
	case hasEnvelope(b):
		err = fmt.Errorf("mcp: %s result holds resultType or _meta", x.req.Method)
	}

	if err != nil {
		d.fail(ctx, x, http.StatusOK, err)

		return errReply(id, ErrInternal), http.StatusOK
	}

	return d.result(ctx, x, id, "complete", b)
}

// ask returns the input_required reply for need: refused when the route
// cannot ask, the client lacks a capability, or no state can be sealed.
func (d *dispatcher) ask(ctx context.Context, x *exchange, id jsontext.Value, need *inputNeeded) (message, int) {
	// Only an input route may ask, and only what the client can show.
	if !x.input {
		d.fail(ctx, x, http.StatusOK, errNoAsk)

		return errReply(id, ErrInternal), http.StatusOK
	}

	missing, err := missingCaps(x.req.Caps, need.requests)
	if err != nil {
		d.fail(ctx, x, http.StatusOK, err)

		return errReply(id, ErrInternal), http.StatusOK
	}

	if missing != nil {
		return errReply(id, missing), http.StatusBadRequest
	}

	// Seal the state the retry brings back.
	state, err := d.seal(x, need.data)
	if err != nil {
		d.fail(ctx, x, http.StatusOK, err)

		return errReply(id, ErrInternal), http.StatusOK
	}

	b, _ := json.Marshal(inputResult{Requests: need.requests, State: state}, json.Deterministic(true))

	return d.result(ctx, x, id, "input_required", b)
}

// result returns the reply with b, a JSON object, as a result of kind,
// with resultType and _meta first; a reply over MaxReply less replyRoom is
// a server error.
func (d *dispatcher) result(ctx context.Context, x *exchange, id jsontext.Value, kind string, b []byte) (message, int) {
	// Put the envelope's members before b's.
	out := make([]byte, 0, len(b)+len(d.meta)+64)
	out = fmt.Appendf(out, `{"resultType":%q,`, kind)
	out = append(out, d.meta...)
	if len(b) > 2 {
		out = append(out, ',')
	}

	out = append(out, b[1:]...)

	// Refuse a reply too large to send.
	if len(out) > MaxReply-replyRoom {
		d.fail(ctx, x, http.StatusOK, fmt.Errorf("mcp: %s reply of %d bytes is over MaxReply", x.req.Method, len(out)))

		return errReply(id, ErrInternal), http.StatusOK
	}

	return message{ID: id, Result: out}, http.StatusOK
}

// marshalResult returns result as JSON, a panic while it encodes recovered
// as an error.
func marshalResult(result any) (b []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			b, err = nil, fmt.Errorf("mcp: result encoding panicked: %v", p)
		}
	}()

	return json.Marshal(result, json.Deterministic(true))
}

// hasEnvelope reports whether b, a JSON object, has a resultType or _meta
// member of its own, which the envelope writes: a handler's result that
// does is refused, so a reply never holds a name twice.
func hasEnvelope(b []byte) bool {
	dec := jsontext.NewDecoder(bytes.NewReader(b))
	_, _ = dec.ReadToken()
	for dec.PeekKind() == '"' {
		name, _ := dec.ReadToken()
		if k := name.String(); k == "resultType" || k == "_meta" {
			return true
		}

		_ = dec.SkipValue()
	}

	return false
}

// fail logs err, which the client reads as an internal error.
func (d *dispatcher) fail(ctx context.Context, x *exchange, status int, err error) {
	// A client's own doing, such as a rate limit, logs at INFO, as web
	// does for a 4xx.
	logf := d.log.Error
	if status >= 400 && status < 500 {
		logf = d.log.Info
	}

	logf(ctx, "mcp: request failed", "method", x.req.Method, "id", x.req.ID, "error", err)
}

// discoverResult is the result of server/discover.
type discoverResult struct {
	Versions     []string `json:"supportedVersions"`
	Caps         capsOut  `json:"capabilities"`
	Instructions string   `json:"instructions,omitzero"`
	TTL          int      `json:"ttlMs"`
	Scope        string   `json:"cacheScope"`
}

// discover serves server/discover.
func (d *dispatcher) discover(context.Context, jsontext.Value) (any, error) {
	return discoverResult{Versions: modern, Caps: capsOf(d.caps(), false), Instructions: d.cfg.Instructions, TTL: discoverTTL, Scope: "public"}, nil
}

// initResult is the result of a legacy initialize.
type initResult struct {
	Version      string   `json:"protocolVersion"`
	Caps         capsOut  `json:"capabilities"`
	Server       infoWire `json:"serverInfo"`
	Instructions string   `json:"instructions,omitzero"`
}

// initialize serves a legacy initialize without a session: it agrees the
// version and declares no notices.
func (d *dispatcher) initialize(ctx context.Context, _ jsontext.Value) (any, error) {
	req, _ := RequestOf(ctx)

	return initResult{Version: req.Version, Caps: capsOf(d.caps(), true), Server: d.info, Instructions: d.cfg.Instructions}, nil
}
