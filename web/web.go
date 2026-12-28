// Package web routes HTTP requests to handlers that return their errors, and
// turns each error into a response and one log line, in one place.
//
//	r, err := web.New(web.DefaultConfig(), logger)
//	r.Handle("GET /users/{id}", func(w http.ResponseWriter, req *http.Request) error {
//		u, err := users.Find(req.Context(), req.PathValue("id"))
//		if err != nil {
//			return err
//		}
//
//		return web.JSON(w, u)
//	})
//
// A handler's error picks the status by the first [problem.Class] in its
// chain: problem.NotFound answers 404, problem.Invalid 422, and so on.
// context.DeadlineExceeded in the chain answers 504 and context.Canceled
// 499, ahead of any class, and anything else or a panic 500. The body is
// RFC 9457 JSON with the status, the class and the request id, never the
// error's text; the log line has the full error. On a 422, a
// [problem.Fields] in the chain adds an errors member with a JSON Pointer
// and the detail of each field, the one text that reaches the client.
//
// Every router refuses a cross-origin browser write with 403, by the rules of
// [http.CrossOriginProtection]: a request of any method but GET, HEAD and
// OPTIONS, such as POST, whose Sec-Fetch-Site or Origin header says another
// origin sent it. GET, HEAD and OPTIONS always pass, so they must not change
// state. A request without
// either header, such as one from curl or another server, passes too. The
// check runs before any middleware, so a refused write runs no app code,
// and again after global middleware, on the method it leaves: middleware
// that changes the method must be global. [CrossOrigin] runs the same check
// on a GET, for a WebSocket upgrade.
//
// [Router.Origins] names the origins to trust, such as a frontend on its own
// domain. Their writes pass, and their pages may read answers by CORS: the
// router answers every preflight itself with 204, before any middleware, and
// adds the CORS headers for a trusted origin to every answer, errors too.
// Without trusted origins it sends no CORS headers and does not answer
// preflights itself: an OPTIONS with no route of its own gets 405.
//
// [Config.Proxies] names the proxies to trust, such as a load balancer's
// subnets. When a request's peer is one of them, the router reads the
// client address from X-Forwarded-For, walking from the right to the first
// address not in Proxies, and [go.vel.build/velocity/ratelimit.ClientIP]
// keys by it. From any other peer the header is ignored. Trust only the
// proxies' own addresses: any host in Proxies chooses the client address.
//
// [Serve] gives each request 30s to arrive, body too, and 60s from its
// headers to the end of the answer, and closes a kept-alive connection idle
// for 120s. A handler that needs longer extends its own deadlines with
// [http.ResponseController]: an event stream clears its write deadline, and
// a WebSocket both.
//
// A traced request whose answer is text/event-stream, or a 101 that
// switches to a WebSocket, ends its trace when the answer starts, so the
// trace holds the time to the start and is sent then, not when the stream
// or the connection ends an hour later. Work after the start records no
// span.
package web

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/clientaddr"
	"go.vel.build/velocity/internal/fieldpath"
	"go.vel.build/velocity/internal/jsonwire"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/trace"
)

// RequestIDHeader is the header that carries the request id.
const RequestIDHeader = "X-Request-Id"

// The server timeouts Serve sets. A stream clears them for its own
// connection: sse and websocket do.
const (
	// readTimeout bounds reading a whole request, its body too.
	readTimeout = 30 * time.Second
	// writeTimeout bounds the time from the end of the request headers to the
	// end of the answer.
	writeTimeout = 60 * time.Second
	// idleTimeout bounds the wait for the next request on a kept-alive
	// connection.
	idleTimeout = 120 * time.Second
)

// statusClientClosed is the status when the client went away, as nginx logs
// it.
const statusClientClosed = 499

// The errors for a request no route matches.
var (
	// errNotFound is for a path no route has.
	errNotFound = problem.New(problem.NotFound, "web: no route")
	// errMethodNotAllowed is for a path whose routes take other methods.
	errMethodNotAllowed = problem.New(problem.MethodNotAllowed, "web: method not allowed")
	// errCrossOrigin is for a write another origin's page sent.
	errCrossOrigin = problem.New(problem.CrossOrigin, "web: cross-origin request refused")
)

// Handler is an HTTP handler that returns its error.
type Handler func(w http.ResponseWriter, r *http.Request) error

// Middleware wraps a handler. It sees the handler's error.
type Middleware func(next Handler) Handler

// Config is the server's settings.
type Config struct {
	// Addr is the address to listen on.
	Addr string
	// ReadHeaderTimeout bounds reading a request's headers.
	ReadHeaderTimeout time.Duration
	// MaxHeaderBytes caps the size of a request's headers.
	MaxHeaderBytes int
	// Shutdown bounds the wait for running requests at shutdown.
	Shutdown time.Duration
	// TrustedOrigins are the Trusted of the router's Origins.
	TrustedOrigins []string
	// CORSMethods are the Methods of the router's Origins.
	CORSMethods []string
	// CORSHeaders are the Headers of the router's Origins.
	CORSHeaders []string
	// CORSCredentials is the Credentials of the router's Origins.
	CORSCredentials bool
	// CORSMaxAge is the MaxAge of the router's Origins.
	CORSMaxAge time.Duration
	// CORSExpose is the Expose of the router's Origins.
	CORSExpose []string
	// Proxies are the proxies whose X-Forwarded-For the router trusts.
	// Give IPv4 prefixes in IPv4 form.
	Proxies []netip.Prefix
}

// DefaultConfig returns port 4000, 5s to read the request headers, at most
// 64 KiB of them, 10s to shut down, no trusted origins or proxies, and the
// CORS answers trusted origins would get.
func DefaultConfig() Config {
	// Fetch has no max age default: without the header a browser keeps a
	// preflight 5 seconds, and it may cap the value (Fetch, CORS-preflight
	// fetch). 2h is Chromium's cap, kMaxTimeout in preflight_result.cc.
	return Config{
		Addr:              ":4000",
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    64 << 10,
		Shutdown:          10 * time.Second,
		CORSMethods:       []string{"GET", "POST", "PUT", "PATCH", "DELETE"},
		CORSHeaders:       []string{"Content-Type", "Authorization"},
		CORSMaxAge:        2 * time.Hour,
		CORSExpose:        []string{RequestIDHeader, "Retry-After"},
	}
}

// Router routes requests to handlers. It is an http.Handler. Add routes and
// middleware before it serves.
type Router struct {
	// routes is what the router and its groups share.
	*routes
	// prefix starts the path of every pattern the router adds.
	prefix string
	// mw is the group middleware, outer group first.
	mw []Middleware
	// group is true for a router Group returned.
	group bool
}

// routes is the state a router shares with its groups.
type routes struct {
	// logger writes the line of each failed request.
	logger *log.Logger
	// mux matches each request to a route.
	mux http.ServeMux
	// global is the middleware Use added.
	global []Middleware
	// chain is global wrapped around dispatch, built by Use.
	chain Handler
	// headers are the security headers every response gets.
	headers *headerSet
	// origins refuses cross-origin browser writes.
	origins *http.CrossOriginProtection
	// cors lets listed origins read answers, or is nil.
	cors *cors
	// src starts and ends each request's trace, or is nil when tracing is
	// off.
	src *probe.Source
	// proxies are the peers whose X-Forwarded-For names the client.
	proxies []netip.Prefix
}

// New returns a router that logs failed requests to logger. It fails if a
// cfg value is bad or logger is nil.
func New(cfg Config, logger *log.Logger) (*Router, error) {
	// Refuse a bad setting, then a router that cannot log.
	if err := check(cfg); err != nil {
		return nil, err
	}

	if logger == nil {
		return nil, errors.New("web: Logger is nil")
	}

	// Build the router and trust cfg's origins and proxies, which check
	// passed.
	s := &routes{logger: logger, headers: compileHeaders(DefaultHeaders()), origins: http.NewCrossOriginProtection(), proxies: slices.Clone(cfg.Proxies)}
	s.chain = s.dispatch
	r := &Router{routes: s}
	r.setOrigins(cfg.origins())

	return r, nil
}

// check returns a SettingError for each value of cfg it cannot use.
func check(cfg Config) error {
	var errs []error
	if cfg.Addr == "" {
		errs = append(errs, config.Invalid("web", "Addr", cfg.Addr, "must be set"))
	}

	for _, s := range []struct {
		name string
		d    time.Duration
	}{{"ReadHeaderTimeout", cfg.ReadHeaderTimeout}, {"Shutdown", cfg.Shutdown}} {
		if s.d <= 0 {
			errs = append(errs, config.Invalid("web", s.name, s.d, "must be above zero"))
		}
	}

	if cfg.MaxHeaderBytes <= 0 {
		errs = append(errs, config.Invalid("web", "MaxHeaderBytes", cfg.MaxHeaderBytes, "must be above zero"))
	}

	// Check each origin and each method and header name, as Origins does.
	for _, rule := range originRules(cfg.origins()) {
		for _, v := range rule.list {
			if err := rule.check(v); err != nil {
				errs = append(errs, config.Invalid("web", rule.field, v, "is refused: "+err.Error()))
			}
		}
	}

	if err := checkMaxAge(cfg.CORSMaxAge); err != nil {
		errs = append(errs, config.Invalid("web", "CORSMaxAge", cfg.CORSMaxAge, "is refused: "+err.Error()))
	}

	// Refuse a proxy prefix that matches nothing.
	for _, p := range cfg.Proxies {
		switch {
		case !p.IsValid():
			errs = append(errs, config.Invalid("web", "Proxies", p, "is not a range such as 10.20.0.0/16"))
		case p.Addr().Is4In6():
			errs = append(errs, config.Invalid("web", "Proxies", p, "is IPv4-mapped; write it as IPv4"))
		}
	}

	return errors.Join(errs...)
}

// origins returns the Origins cfg names.
func (cfg Config) origins() Origins {
	return Origins{
		Trusted:     cfg.TrustedOrigins,
		Methods:     cfg.CORSMethods,
		Headers:     cfg.CORSHeaders,
		Credentials: cfg.CORSCredentials,
		MaxAge:      cfg.CORSMaxAge,
		Expose:      cfg.CORSExpose,
	}
}

// Use adds global middleware, which runs for every request, errors too. It
// panics on a group; middleware that changes the method belongs here.
func (r *Router) Use(mw ...Middleware) {
	// Keep global middleware on the root router.
	if r.group {
		panic("web: Use on a group; call it on the root router")
	}

	r.global = append(r.global, mw...)
	r.chain = wrap(r.dispatch, r.global)
}

// Trace makes each request a trace of t; nil turns tracing off. When the
// client sends no valid X-Request-Id, the request id is the trace id. It
// panics on a group.
func (r *Router) Trace(t *trace.Tracer) {
	if r.group {
		panic("web: Trace on a group; call it on the root router")
	}

	r.src = probe.SourceOf(t)
}

// Group returns a router that shares r's routes and adds prefix and mw; ""
// and "/" add no prefix. It panics on any other prefix that does not start
// with / or that ends with /.
func (r *Router) Group(prefix string, mw ...Middleware) *Router {
	// Take "/x"; "" and "/" mean no prefix.
	if prefix == "/" {
		prefix = ""
	}

	if prefix != "" && (prefix[0] != '/' || strings.HasSuffix(prefix, "/")) {
		panic(fmt.Sprintf("web: Group prefix %q must start with / and not end with /", prefix))
	}

	return &Router{routes: r.routes, prefix: r.prefix + prefix, mw: slices.Concat(r.mw, mw), group: true}
}

// Handle adds h for an http.ServeMux pattern, such as "GET /users/{id}",
// wrapped in mw. It panics on a nil h, and on a bad pattern as ServeMux
// does.
func (r *Router) Handle(pattern string, h Handler, mw ...Middleware) {
	// Refuse a route that cannot answer.
	if h == nil {
		panic("web: nil handler for " + pattern)
	}

	// Put the prefix before the path, after any method and host.
	if i := strings.IndexByte(pattern, '/'); i >= 0 {
		pattern = pattern[:i] + r.prefix + pattern[i:]
	}

	r.mux.Handle(pattern, route(wrap(wrap(h, mw), r.mw)))
}

// ServeHTTP runs the middleware and route for req, and turns an error or
// panic into the error response and log line. It keeps the client's
// X-Request-Id when it is 1 to 64 letters, digits, dots, - and _, else makes
// one, and sends it back in the answer.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// Start the trace when tracing is on; it ends once the answer is out.
	// A traceparent links the trace; a tracestate is kept only from a
	// trusted proxy, so no client's text rides on to other services.
	start := since()
	state := ""
	if r.fromProxy(req) {
		state = req.Header.Get("Tracestate")
	}

	ctx, root := probe.Begin(req.Context(), r.src, probe.Request, req.Header.Get("Traceparent"), state)

	// Take the client's request id, or make one: the trace id when traced.
	id := req.Header.Get(RequestIDHeader)
	switch {
	case validID(id):
	case root.Valid():
		id = root.TraceID()
	default:
		id = rand.Text()
	}

	w.Header().Set(RequestIDHeader, id)

	// Set the security headers before any middleware, so every response
	// has them and a handler can still change its own.
	rs := &response{ResponseWriter: w, id: id, root: root}
	r.headers.apply(w.Header(), rs)
	if root.Valid() {
		root.Request(req.Method, req.URL.Path, id)
		defer finish(root, rs)
	}

	// Set the CORS headers the same way, so error answers carry them too.
	// Answer a preflight with an ok status (Fetch, 3.3.3) before middleware,
	// which could refuse it for its lack of credentials (Fetch, 3.3.5).
	if r.cors != nil && r.cors.apply(w.Header(), req, rs) {
		rs.WriteHeader(http.StatusNoContent)
		return
	}

	// Put the response state, the log pair and, behind a trusted proxy, the
	// client address in the context.
	ctx = log.With(context.WithValue(ctx, responseKey{}, rs), "request_id", id)
	if a, ok := r.client(req); ok {
		ctx = clientaddr.With(ctx, a)
	}

	req = req.WithContext(ctx)
	rs.origins = r.origins

	// Refuse a cross-origin browser write before any middleware, so no app
	// code runs for it; else run the chain. A success that wrote nothing
	// gets its 200 from net/http after this returns, so keep Origin in Vary
	// now.
	var stack []byte
	err := r.origins.Check(req)
	if err != nil {
		err = fmt.Errorf("%w: %w", errCrossOrigin, err)
	} else {
		stack, err = run(r.chain, rs, req)
	}

	if err == nil {
		rs.start()
		handled(ctx, req, rs, start)

		return
	}

	// Read the error; a panic marks the trace.
	f := describe(err)
	panicked := stack != nil || f.panicked
	rs.code = f.code
	if stack != nil {
		rs.code = probe.Panic
	}

	// Log the failure.
	args := []any{"method", req.Method, "path", req.URL.Path, "status", f.status, "error", f.text}
	if stack != nil {
		args = append(args, "stack", string(stack))
	}

	if rs.started {
		args = append(args, "response_started", true)
	}

	write := r.logger.Info
	if f.status >= 500 {
		write = r.logger.Error
	}

	write(ctx, "request failed", args...)

	// Answer, unless the handler already did.
	if !rs.started {
		writeProblem(rs, f, id)
	}

	failed(ctx, req, rs, start, f.status, f.class, panicked)
}

// failure is what the router reads from a handler's error.
type failure struct {
	// status and class answer the request.
	status int
	class  string
	// text is the error's text, for the log line.
	text string
	// code ends the request's trace.
	code probe.Code
	// fields are the field errors a 422 lists, or nil.
	fields *problem.Fields
	// panicked is true when reading the error panicked.
	panicked bool
}

// describe reads err's status, class, text, trace code and field errors.
// An error whose methods panic, such as a nil pointer in an error
// interface, reads as an internal error.
func describe(err error) (f failure) {
	defer func() {
		if p := recover(); p != nil {
			f = failure{status: http.StatusInternalServerError, class: "internal", text: fmt.Sprintf("web: reading the error panicked: %v", p), code: probe.Panic, panicked: true}
		}
	}()

	f.status, f.class = classify(err)
	f.code = probe.CodeOf(err)
	f.text = err.Error()
	f.fields, _ = errors.AsType[*problem.Fields](err)

	return f
}

// client returns the client address X-Forwarded-For names when req's peer
// is one of the router's proxies, and false for any other peer.
func (s *routes) client(req *http.Request) (netip.Addr, bool) {
	if !s.fromProxy(req) {
		return netip.Addr{}, false
	}

	peer, _ := clientaddr.Parse(req.RemoteAddr)

	return clientaddr.Walk(peer, req.Header.Values("X-Forwarded-For"), s.proxies), true
}

// fromProxy reports whether req's peer is one of the router's proxies.
func (s *routes) fromProxy(req *http.Request) bool {
	if len(s.proxies) == 0 {
		return false
	}

	peer, ok := clientaddr.Parse(req.RemoteAddr)

	return ok && clientaddr.Trusted(s.proxies, peer)
}

// finish ends the request's trace with the status sent, 200 when the
// handler wrote nothing, and the route the mux picked, unless an event
// stream or a 101 ended it when it started.
func finish(root probe.Root, rs *response) {
	if p := recover(); p != nil {
		if !rs.ended {
			root.End(rs.pattern, http.StatusInternalServerError, probe.Panic)
		}

		panic(p)
	}

	if !rs.ended {
		root.End(rs.pattern, sentStatus(rs.status), rs.code)
	}
}

// sentStatus returns status, or 200 for none written.
func sentStatus(status int) int {
	if status == 0 {
		return http.StatusOK
	}

	return status
}

// dispatch runs the route the mux picks for r, or returns the error for a
// cross-origin browser write or a request no route matches.
func (s *routes) dispatch(w http.ResponseWriter, r *http.Request) error {
	// Check the write again as global middleware left it, so a method
	// override cannot slip a write past the check.
	if err := s.origins.Check(r); err != nil {
		return fmt.Errorf("%w: %w", errCrossOrigin, err)
	}

	// Let the mux pick the route; the response holds back its 404 and 405.
	rs := stateOf(r.Context())
	rs.routing = true
	s.mux.ServeHTTP(w, r)
	rs.routing = false

	switch rs.missed {
	case http.StatusNotFound:
		return errNotFound
	case http.StatusMethodNotAllowed:
		return errMethodNotAllowed
	}

	return rs.err
}

// route is a handler chain the mux runs. It leaves its error in the response.
type route Handler

// ServeHTTP runs the chain and keeps its error for dispatch.
func (h route) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rs := stateOf(r.Context())
	rs.routing = false
	rs.pattern = r.Pattern
	rs.err = h(w, r)
}

// wrap returns h inside mw, the first outermost.
func wrap(h Handler, mw []Middleware) Handler {
	for _, m := range slices.Backward(mw) {
		h = m(h)
	}

	return h
}

// run calls h and turns a panic into an error and its stack.
// http.ErrAbortHandler passes through.
func run(h Handler, w http.ResponseWriter, r *http.Request) (stack []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}

			stack, err = debug.Stack(), fmt.Errorf("panic: %v", p)
		}
	}()

	return nil, h(w, r)
}

// classify returns the status and class name of err.
func classify(err error) (int, string) {
	// Check the context errors first, then the problem class.
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "timeout"
	case errors.Is(err, context.Canceled):
		return statusClientClosed, "canceled"
	}

	if c, ok := errors.AsType[*problem.Class](err); ok {
		return c.Status(), c.Error()
	}

	return http.StatusInternalServerError, "internal"
}

// problemBody is the RFC 9457 body of an error response.
type problemBody struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Class     string `json:"class"`
	RequestID string `json:"request_id"`
}

// fieldsBody is the error body for a *problem.Fields: the RFC 9457 members,
// the errors member, and errors_truncated when fields were dropped.
type fieldsBody struct {
	problemBody
	Errors    []fieldItem `json:"errors"`
	Truncated bool        `json:"errors_truncated,omitzero"`
}

// fieldItem is one entry of the errors member (RFC 9457, section 3).
type fieldItem struct {
	Pointer string `json:"pointer"`
	Detail  string `json:"detail"`
}

// writeProblem sends the uncached error response for f, without the
// error's text; a 422 lists f's fields.
func writeProblem(w http.ResponseWriter, f failure, id string) {
	status := f.status
	title := http.StatusText(status)
	if status == statusClientClosed {
		title = "Client Closed Request"
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)

	// Send the body; field errors on a 422 add a pointer and detail each.
	body := problemBody{"about:blank", title, status, f.class, id}
	fs := f.fields
	if fs == nil || len(fs.List) == 0 || status != http.StatusUnprocessableEntity {
		jsonwire.Write(w, body)
		return
	}

	// List at most MaxFields, and say when some were dropped.
	list := fs.List[:min(len(fs.List), problem.MaxFields)]
	items := make([]fieldItem, len(list))
	for i, fd := range list {
		fd.Path = fieldpath.Cut(fd.Path)
		items[i] = fieldItem{Pointer: fd.Pointer(), Detail: fd.Detail}
	}

	jsonwire.Write(w, fieldsBody{body, items, fs.Truncated || len(fs.List) > len(list)})
}

// JSON writes v as JSON with status 200 and Content-Type application/json.
// Nothing is written when v cannot be encoded.
func JSON(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")

	return jsonwire.Write(w, v)
}

// JSONStatus writes v as JSON with status and Content-Type application/json.
// Nothing is written when v cannot be encoded.
func JSONStatus(w http.ResponseWriter, status int, v any) error {
	// Encode first, so a failure leaves the response untouched.
	b, err := jsonwire.Marshal(v)
	if err != nil {
		return err
	}

	// Send the header, then the body.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err = w.Write(append(b, '\n'))

	return err
}

// responseKey is the context key of the response state.
type responseKey struct{}

// stateOf returns the response state in ctx, or nil when the router did not
// put one there.
func stateOf(ctx context.Context) *response {
	rs, _ := ctx.Value(responseKey{}).(*response)

	return rs
}

// RequestID returns the request id in ctx, or "".
func RequestID(ctx context.Context) string {
	if rs := stateOf(ctx); rs != nil {
		return rs.id
	}

	return ""
}

// validID reports whether s is 1 to 64 letters, digits, dots, - and _.
func validID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}

	for _, c := range []byte(s) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}

	return true
}

// response is the state of one request: its id, nonce and security header
// values, whether the response has started, and the route's error.
type response struct {
	http.ResponseWriter
	// id is the request id.
	id string
	// nonce is the CSP nonce, or "".
	nonce string
	// vals hold the security header values, so they cost no allocation.
	vals [headerCount]string
	// cors holds the CORS header values, for the same reason.
	cors [corsCount]string
	// started is true once a status or body is written.
	started bool
	// vary is true when CORS sent Vary: Origin, which must stay.
	vary bool
	// routing is true while the mux picks a route.
	routing bool
	// missed is the 404 or 405 the mux answered while routing.
	missed int
	// err is the route's error.
	err error
	// status is the final status written, or 0.
	status int
	// pattern is the route the mux picked, or "".
	pattern string
	// code is how the request ended, for its trace.
	code probe.Code
	// root is the request's trace; ended is true once an event stream or
	// a protocol switch ended it as it started.
	root  probe.Root
	ended bool
	// origins is the router's cross-origin check, for CrossOrigin.
	origins *http.CrossOriginProtection
}

// CrossOrigin returns the router's cross-origin error for r as if r were
// a write, such as a POST: nil from the app's own origin, a trusted one,
// or a client that is not a browser. A browser sends a WebSocket upgrade,
// a GET, with its cookies from any site's page, so the upgrade checks it.
func CrossOrigin(r *http.Request) error {
	// Take the router's check, or outside a router one that trusts none.
	check := http.NewCrossOriginProtection()
	if rs := stateOf(r.Context()); rs != nil && rs.origins != nil {
		check = rs.origins
	}

	// Check a copy of r as a write.
	w := r.WithContext(r.Context())
	w.Method = http.MethodPost
	if err := check.Check(w); err != nil {
		return fmt.Errorf("%w: %w", errCrossOrigin, err)
	}

	return nil
}

// WriteHeader writes the status, with Origin kept in Vary, or holds back the
// mux's 404 or 405. The mux's redirect to a clean path goes out without the
// HTML that net/http gives it. A 1xx other than 101, such as 103 Early Hints, is not the
// answer, so the response has not started after it.
func (rs *response) WriteHeader(status int) {
	if rs.routing && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed) {
		rs.missed = status
		return
	}

	if rs.routing {
		rs.Header().Del("Content-Type")
	}

	// Send an informational status; the final one comes later.
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		rs.ResponseWriter.WriteHeader(status)
		return
	}

	if rs.status == 0 {
		rs.status = status
	}

	rs.start()
	rs.ResponseWriter.WriteHeader(status)
}

// Write writes b, with Origin kept in Vary before the first write, or drops
// a body of the mux's own, which is text or HTML.
func (rs *response) Write(b []byte) (int, error) {
	if rs.routing {
		return len(b), nil
	}

	rs.start()

	return rs.ResponseWriter.Write(b)
}

// Flush marks the response started, with Origin kept in Vary, and sends what
// is buffered to the client.
func (rs *response) Flush() {
	rs.start()
	http.NewResponseController(rs.ResponseWriter).Flush()
}

// start marks the response started, with Origin kept in Vary the first
// time. An event stream or a 101 ends the request's trace there: the trace
// holds the time to the stream's or the connection's start, not its whole
// life.
func (rs *response) start() {
	if rs.started {
		return
	}

	rs.keepVary()
	rs.started = true
	if rs.root.Valid() && (rs.status == http.StatusSwitchingProtocols || eventStream(rs.Header().Get("Content-Type"))) {
		rs.root.End(rs.pattern, sentStatus(rs.status), rs.code)
		rs.ended = true
	}
}

// eventStream reports whether the media type ct is text/event-stream.
func eventStream(ct string) bool {
	mt, _, _ := strings.Cut(ct, ";")

	return strings.EqualFold(strings.TrimSpace(mt), "text/event-stream")
}

// Unwrap returns the underlying writer, for http.ResponseController. Writing
// through it skips the router's bookkeeping: Origin kept in Vary, and
// whether the answer has started.
func (rs *response) Unwrap() http.ResponseWriter { return rs.ResponseWriter }

// Serve answers requests on ln with h until ctx is done, then shuts down,
// waiting up to cfg.Shutdown.
func Serve(ctx context.Context, ln net.Listener, h http.Handler, cfg Config) error {
	// Start the server.
	srv := server(h, cfg)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	// Wait for a failure or the end of ctx.
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	// Let running requests finish, then close what is left.
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Shutdown)
	defer cancel()

	if err := srv.Shutdown(stop); err != nil {
		srv.Close()
		<-errc

		return fmt.Errorf("web: shutdown: %w", err)
	}

	<-errc

	return nil
}

// server returns the server of h with cfg's settings and the read, write
// and idle timeouts.
func server(h http.Handler, cfg Config) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
	}
}
