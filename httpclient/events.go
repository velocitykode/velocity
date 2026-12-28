package httpclient

import (
	"net/http"
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Call is the before event of a call Do sends, and of each redirect it
// follows. A listener's error stops the call and comes back from Do.
type Call struct {
	// Method is the request's method, such as GET.
	Method string
	// Host is the host it goes to, with its port when the URL has one.
	Host string
	// Path is the URL's path, without its query. It can hold a secret, such
	// as a webhook's key: a listener that logs or exports it leaks it.
	Path string
}

// Called is the after event of a call Do sent.
type Called struct {
	// Method is the request's method.
	Method string
	// Host is the host it reached, after any redirect.
	Host string
	// Status is the last answer's status, or 0 when none came.
	Status int
	// Attempts is how many times it was sent.
	Attempts int
	// Duration is how long the call took, every attempt included.
	Duration time.Duration
	// Error is how it failed: error, timeout or canceled, never the
	// message; "" when an answer came.
	Error string
}

// stopped is a Call listener's error that stopped a redirect: the app's own,
// so Do keeps it.
type stopped struct{ err error }

func (s stopped) Error() string { return s.err.Error() }

func (s stopped) Unwrap() error { return s.err }

// The httpclient event points.
var (
	callCheck = probe.NewBefore[Call]()
	called    = probe.NewAfter[Called](nil)
)

// checkCall runs the Call listeners for req.
func checkCall(req *http.Request) error {
	if !callCheck.On() {
		return nil
	}

	return callCheck.Check(req.Context(), Call{Method: req.Method, Host: req.URL.Host, Path: req.URL.Path})
}

// emitCalled emits Called for req, which reached host.
func emitCalled(req *http.Request, host string, status, attempts int, took time.Duration, err error) {
	if called.On() {
		called.Emit(req.Context(), Called{Method: req.Method, Host: host, Status: status, Attempts: attempts, Duration: took, Error: probe.ErrorKind(err)})
	}
}
