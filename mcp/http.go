package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/web"
)

// The headers a modern request mirrors its body in.
const (
	headerVersion = "MCP-Protocol-Version"
	headerMethod  = "Mcp-Method"
	headerName    = "Mcp-Name"
)

// namedMethods are the methods whose Mcp-Name mirrors params.name or
// params.uri.
var namedMethods = []string{"tools/call", "resources/read", "prompts/get"}

// Handler returns the handler of the MCP endpoint, for a POST route. The
// route's middleware, such as the token check, runs as for any route; the
// router answers GET and DELETE with 405. A request with an Origin header
// must name an origin the router trusted at Open, or it gets 403.
func (s *Server) Handler() web.Handler {
	return s.serveHTTP
}

// serveHTTP answers one POST: the origin, the content type and the body
// first, then the mirrored headers, then the caller's bounds, then the
// request, as JSON or as an event stream.
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) error {
	// Only a trusted page, or no page at all, may send.
	if origins := r.Header.Values("Origin"); len(origins) > 0 && !s.trusted(origins) {
		return writeJSON(w, http.StatusForbidden, errReply(nil, refused("origin not allowed")))
	}

	// The body is one JSON message within MaxMessage.
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)

		return nil
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(s.cfg.MaxMessage)))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return writeJSON(w, http.StatusBadRequest, errReply(nil, refused("message too long")))
	}

	if err != nil {
		return err
	}

	m, bad := decode(body)
	switch {
	case bad != nil:
		return writeJSON(w, statusOf(bad.Code, false), errReply(m.ID, bad))
	case m.ID == nil:
		// A notification does nothing over HTTP: closing a stream cancels.
		w.WriteHeader(http.StatusAccepted)

		return nil
	}

	// A modern request's headers must match its body; a legacy one's
	// version header names its era.
	mt, _ := metaOf(m.Params)
	hint := era("")
	if mt.modern {
		if e := mirrored(r.Header, m.Method, mt); e != nil {
			return writeJSON(w, http.StatusBadRequest, errReply(m.ID, e))
		}
	} else {
		hint = era(r.Header.Get(headerVersion))
	}

	// A listen needs an event stream to carry its notices.
	listen := m.Method == "subscriptions/listen"
	stream := accepts(r.Header, "text/event-stream")
	if listen && !stream {
		return writeJSON(w, http.StatusBadRequest, errReply(m.ID, refused("subscriptions/listen needs Accept: text/event-stream")))
	}

	// The owner's open requests and listens are bounded: a user's across
	// every credential, a service's per credential, an anonymous client's
	// per address.
	if user, _ := auth.UserOf(r.Context()); user == "" {
		r = r.WithContext(context.WithValue(r.Context(), anonKey{}, ratelimit.ClientIP(r)))
	}

	caller := ownerOf(r.Context())
	release, e := s.admit(caller, listen)
	if e != nil {
		return writeJSON(w, http.StatusTooManyRequests, errReply(m.ID, e))
	}

	defer release()

	return s.reply(w, r, m, hint, stream)
}

// trusted reports whether origins is one origin, not null, that the
// router trusts.
func (s *Server) trusted(origins []string) bool {
	return len(origins) == 1 && origins[0] != "null" && slices.ContainsFunc(s.origins, func(o string) bool { return strings.EqualFold(o, origins[0]) })
}

// mirrored returns the -32020 error when a modern request's headers do not
// match its body: the version, the method, and for a named method the
// field it acts on, params.uri for resources/read and params.name for
// tools/call and prompts/get, each header required once. Mcp-Param-* are ignored: the server marks
// none.
func mirrored(h http.Header, method string, mt meta) *Error {
	// Each header is required, once, and must say what the body says.
	for _, k := range []string{headerVersion, headerMethod, headerName} {
		if len(h.Values(k)) > 1 {
			return mismatch(k)
		}
	}

	switch {
	case h.Get(headerVersion) != mt.version:
		return mismatch(headerVersion)
	case h.Get(headerMethod) != method:
		return mismatch(headerMethod)
	}

	if !slices.Contains(namedMethods, method) {
		return nil
	}

	name, ok := headerValue(h.Get(headerName))
	if !ok || name != mt.target(method) {
		return mismatch(headerName)
	}

	return nil
}

// mismatch returns the -32020 error naming header.
func mismatch(header string) *Error {
	return &Error{Code: ErrHeaderMismatch.Code, Message: ErrHeaderMismatch.Message + ": " + header}
}

// headerValue returns v decoded: a =?base64?...?= value is the UTF-8 it
// encodes. ok is false for one that does not decode.
func headerValue(v string) (string, bool) {
	inner, ok := strings.CutPrefix(v, "=?base64?")
	if !ok || !strings.HasSuffix(inner, "?=") {
		return v, true
	}

	b, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(inner, "?="))

	return string(b), err == nil
}

// accepts reports whether the Accept headers list media type want.
func accepts(h http.Header, want string) bool {
	for _, v := range h.Values("Accept") {
		for part := range strings.SplitSeq(v, ",") {
			if mt, _, err := mime.ParseMediaType(strings.TrimSpace(part)); err == nil && mt == want {
				return true
			}
		}
	}

	return false
}

// admit counts one open request of caller, a listen when listen is set,
// and returns the func that frees it; past MaxInFlight, MaxPerUser or
// MaxStreams it refuses with -32603.
func (s *Server) admit(caller string, listen bool) (func(), *Error) {
	s.fmu.Lock()
	defer s.fmu.Unlock()

	// A listen counts against the caller's listens and the process's.
	if listen {
		if s.listens[caller] >= s.cfg.MaxPerUser || s.nStreams >= s.cfg.MaxStreams {
			return nil, &Error{Code: ErrInternal.Code, Message: "too many listens"}
		}

		s.listens[caller]++
		s.nStreams++

		return func() { s.free(s.listens, caller, true) }, nil
	}

	if s.flight[caller] >= s.cfg.MaxInFlight {
		return nil, &Error{Code: ErrInternal.Code, Message: "too many requests in flight"}
	}

	s.flight[caller]++

	return func() { s.free(s.flight, caller, false) }, nil
}

// free takes one from caller's count in counts, a listen's from the
// process's too, and forgets a caller with none.
func (s *Server) free(counts map[string]int, caller string, listen bool) {
	s.fmu.Lock()
	defer s.fmu.Unlock()

	if counts[caller]--; counts[caller] == 0 {
		delete(counts, caller)
	}

	if listen {
		s.nStreams--
	}
}

// writeJSON writes m as the whole answer, with status.
func writeJSON(w http.ResponseWriter, status int, m message) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err := io.Copy(w, bytes.NewReader(encode(m)))

	return err
}
