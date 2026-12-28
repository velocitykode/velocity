package web

import (
	"context"
	"net/http"
	"time"

	"go.vel.build/velocity/internal/probe"
)

// RequestHandled is the after event of a request whose handler returned no
// error.
type RequestHandled struct {
	// Method and Path are the request's.
	Method, Path string
	// Route is the pattern that matched, such as GET /users/{id}, or "".
	Route string
	// Status is the status sent; 200 when the handler wrote none.
	Status int
	// Duration is how long the request took.
	Duration time.Duration
}

// RequestFailed is the after event of a request whose handler returned an
// error or panicked.
type RequestFailed struct {
	// Method and Path are the request's.
	Method, Path string
	// Route is the pattern that matched, or "".
	Route string
	// Status is the status of the error, such as 404 or 500.
	Status int
	// Class is the error's problem class, such as not found or internal.
	Class string
	// Panic is true when the handler panicked.
	Panic bool
	// Duration is how long the request took.
	Duration time.Duration
}

// The web event points.
var (
	requestHandled = probe.NewAfter[RequestHandled](nil)
	requestFailed  = probe.NewAfter[RequestFailed](nil)
)

// since returns the time now when a listener waits for a request's end,
// else the zero time.
func since() time.Time {
	if requestHandled.On() || requestFailed.On() {
		return time.Now()
	}

	return time.Time{}
}

// handled emits RequestHandled for req.
func handled(ctx context.Context, req *http.Request, rs *response, start time.Time) {
	if requestHandled.On() {
		requestHandled.Emit(ctx, RequestHandled{Method: req.Method, Path: req.URL.Path, Route: rs.pattern, Status: sentStatus(rs.status), Duration: time.Since(start)})
	}
}

// failed emits RequestFailed for req.
func failed(ctx context.Context, req *http.Request, rs *response, start time.Time, status int, class string, panicked bool) {
	if requestFailed.On() {
		requestFailed.Emit(ctx, RequestFailed{Method: req.Method, Path: req.URL.Path, Route: rs.pattern, Status: status, Class: class, Panic: panicked, Duration: time.Since(start)})
	}
}
