package mcp

import (
	"context"
	"io"
	"net/http"
	"slices"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/web"
)

// stdioRootKey is the context key of a stdio request's root, which is its
// MCP span.
type stdioRootKey struct{}

// Stdio answers the client on in and out, one JSON-RPC message per line,
// until in ends or ctx is done. Once in ends, running requests get
// MCPGrace to finish before they are cancelled; Stdio waits for them. Each
// request first runs through mw, as on the HTTP route, with MCPToken as its
// Bearer credential.
//
// Writes to out have no deadline: the process that started this one owns
// the pipe, unlike MCPWrite, which bounds HTTP writes.
func (s *Server) Stdio(ctx context.Context, in io.Reader, out io.Writer, mw ...web.Middleware) error {
	return s.d.serveStream(ctx, stream{in: in, out: out, wrap: s.stdioWrap(mw)})
}

// stdioWrap returns the wrap of each stdio request: its root span, then mw
// on a POST /mcp carrying MCPToken, then serve. An error mw returns, or an
// answer mw writes itself, is the request's error reply.
func (s *Server) stdioWrap(mw []web.Middleware) func(context.Context, message, func(context.Context) (message, bool)) (message, bool) {
	return func(ctx context.Context, m message, serve func(context.Context) (message, bool)) (message, bool) {
		// The request is the root of its own trace, or of the trace its
		// _meta names, named now so a refusal before serve keeps its name;
		// serve names it again with the version it agreed. It ends on every
		// path, a panic's too, which goes on to the stream's recover.
		mt, _ := metaOf(m.Params)
		ctx, root := probe.Begin(ctx, s.src, probe.MCP, mt.traceparent, mt.tracestate)
		root.MCP(spanText(m.Method), mt.spanTarget(m.Method), spanText(idText(string(m.ID))), spanText(mt.version))
		ctx = context.WithValue(ctx, stdioRootKey{}, root)
		defer func() {
			if p := recover(); p != nil {
				root.End("", http.StatusInternalServerError, probe.Panic)
				panic(p)
			}
		}()

		// Run it through mw as a POST /mcp with the token.
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/mcp", http.NoBody)
		if s.cfg.Token != (config.Secret{}) {
			req.Header.Set("Authorization", "Bearer "+s.cfg.Token.Reveal())
		}

		var reply message
		ok, served := false, false
		h := web.Handler(func(_ http.ResponseWriter, r *http.Request) error {
			reply, ok = serve(r.Context())
			served = true

			return nil
		})
		for _, f := range slices.Backward(mw) {
			h = f(h)
		}

		rw := &stdioWriter{header: http.Header{}, status: http.StatusOK}
		err := h(rw, req)

		// mw's refusal is the reply: its error, else the status it wrote.
		status := http.StatusOK
		switch {
		case served:
		case err != nil:
			var e *Error
			var logIt bool
			e, status, logIt = toWire(err, false)
			if logIt {
				s.log.Error(ctx, "mcp: request failed", "method", m.Method, "id", string(m.ID), "error", err)
			}

			reply, ok = errReply(m.ID, e), true
		default:
			status = rw.status
			reply, ok = errReply(m.ID, &Error{Code: ErrInternal.Code, Message: http.StatusText(status)}), true
		}

		// End the root with how it went.
		var rerr error
		if reply.Err != nil {
			rerr = reply.Err
		}

		root.End("", status, probe.CodeOf(rerr))

		return reply, ok
	}
}

// stdioWriter takes what mw writes for a stdio request: only its status
// counts.
type stdioWriter struct {
	header http.Header
	status int
}

func (w *stdioWriter) Header() http.Header         { return w.header }
func (w *stdioWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *stdioWriter) WriteHeader(status int)      { w.status = status }
