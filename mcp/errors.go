package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/problem"
)

// Error is a JSON-RPC error: one a peer sent, or one a handler returns to
// answer with a given code.
type Error struct {
	// Code is the JSON-RPC error code.
	Code int `json:"code"`
	// Message is a short text for people.
	Message string `json:"message"`
	// Data is more detail, as JSON; nil for none.
	Data jsontext.Value `json:"data,omitzero"`
}

// Error returns the code and the message.
func (e *Error) Error() string { return "mcp: " + strconv.Itoa(e.Code) + " " + e.Message }

// Is reports whether target is an *Error with the same code, so
// errors.Is(err, mcp.ErrVersion) matches any version error.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)

	return ok && t.Code == e.Code
}

// The errors of the JSON-RPC 2.0 and MCP specifications, matched by code.
var (
	ErrParse           = &Error{Code: -32700, Message: "parse error"}
	ErrInvalidRequest  = &Error{Code: -32600, Message: "invalid request"}
	ErrNoMethod        = &Error{Code: -32601, Message: "method not found"}
	ErrInvalidParams   = &Error{Code: -32602, Message: "invalid params"}
	ErrInternal        = &Error{Code: -32603, Message: "internal error"}
	ErrHeaderMismatch  = &Error{Code: -32020, Message: "header mismatch"}
	ErrNeedsCapability = &Error{Code: -32021, Message: "missing required client capability"}
	ErrVersion         = &Error{Code: -32022, Message: "unsupported protocol version"}
)

// ErrClosed is the error of a call on a closed client or transport, or one
// whose server went away.
var ErrClosed = errors.New("mcp: closed")

// The reserved range of MCP error codes; only the specification's codes
// may be sent from it.
const (
	reservedLow  = -32099
	reservedHigh = -32020
)

// maxErrorText is the longest problem text a client reads; longer is cut.
const maxErrorText = 256

// limited is the error a gate returns for a caller over the rate limit:
// the client reads "rate limited" and when to retry; err, the limiter's,
// stays in logs and spans.
type limited struct {
	wait time.Duration
	err  error
}

// Error says the call was rate limited, with the limiter's text.
func (l *limited) Error() string {
	return fmt.Sprintf("mcp: rate limited, retry after %v: %v", l.wait, l.err)
}

// Unwrap returns the limiter's error.
func (l *limited) Unwrap() error { return l.err }

// retryAfter returns d in whole seconds, rounded up, and 0 for d <= 0.
func retryAfter(d time.Duration) int64 {
	d = max(d, 0)

	return int64((d + time.Second - 1) / time.Second)
}

// invalid returns a -32602 error with text.
func invalid(text string) *Error { return &Error{Code: ErrInvalidParams.Code, Message: text} }

// refused returns a -32600 error with text.
func refused(text string) *Error { return &Error{Code: ErrInvalidRequest.Code, Message: text} }

// statusOf returns the HTTP status of a reply with code: 400 for a request
// the client must fix, 404 for an unknown method but 200 on a legacy
// request, which reads 404 as a lost session, and 200 for the rest.
func statusOf(code int, legacy bool) int {
	switch code {
	case ErrParse.Code, ErrInvalidRequest.Code, ErrInvalidParams.Code, ErrHeaderMismatch.Code, ErrNeedsCapability.Code, ErrVersion.Code:
		return http.StatusBadRequest
	case ErrNoMethod.Code:
		if legacy {
			return http.StatusOK
		}

		return http.StatusNotFound
	default:
		return http.StatusOK
	}
}

// toWire returns what a client reads for err, a gate's or a handler's
// error, and the HTTP status. log is true when the client reads less than
// err says, so the server logs err. Only an *Error, a timeout, and the
// texts of problem classes Invalid, NotFound, Unauthenticated and
// Forbidden, cut to 256 bytes, reach the client; a reserved code the
// specification leaves to the framework becomes -32603. A rate-limited
// call reads "rate limited", with retryAfter in seconds when known.
func toWire(err error, legacy bool) (e *Error, status int, log bool) {
	// Over the rate limit: a fixed text, never the limiter's.
	if l, ok := errors.AsType[*limited](err); ok {
		data, _ := json.Marshal(struct {
			RetryAfter int64 `json:"retryAfter"`
		}{retryAfter(l.wait)})

		return &Error{Code: ErrInternal.Code, Message: "rate limited", Data: data}, http.StatusTooManyRequests, true
	}

	// An *Error passes, unless its code is reserved and not -32021.
	if w, ok := errors.AsType[*Error](err); ok {
		if w.Code >= reservedLow && w.Code <= reservedHigh && w.Code != ErrNeedsCapability.Code {
			return ErrInternal, http.StatusOK, true
		}

		return w, statusOf(w.Code, legacy), false
	}

	// A request out of time or cancelled says so.
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Code: ErrInternal.Code, Message: "request timed out"}, http.StatusOK, false
	}

	if errors.Is(err, context.Canceled) {
		return &Error{Code: ErrInternal.Code, Message: "request canceled"}, http.StatusOK, false
	}

	// A problem class picks the code and the status, with its own text.
	c, ok := errors.AsType[*problem.Class](err)
	if !ok {
		return ErrInternal, http.StatusOK, true
	}

	text, _ := aihook.Text(err)
	text = cutText(text, maxErrorText)
	switch c {
	case problem.Invalid, problem.NotFound:
		return invalid(text), http.StatusBadRequest, false
	case problem.Unauthenticated, problem.Forbidden:
		return &Error{Code: ErrInternal.Code, Message: text}, c.Status(), false
	case problem.TooManyRequests:
		return &Error{Code: ErrInternal.Code, Message: "rate limited"}, c.Status(), true
	default:
		return ErrInternal, http.StatusOK, true
	}
}
