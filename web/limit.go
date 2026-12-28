package web

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"go.vel.build/velocity/problem"
)

// Limiter counts requests by key, as a *ratelimit.Limiter does.
type Limiter interface {
	// Allow counts one request of key and reports whether it may go ahead
	// and, if not, how long until one may; an error refuses it.
	Allow(ctx context.Context, key string) (bool, time.Duration, error)
}

// errLimited is the error of a request over the limit.
var errLimited = problem.New(problem.TooManyRequests, "web: over the rate limit")

// Limit returns middleware that counts each request with l under key(r) and
// answers as Allow says: 429 with Retry-After over the limit, 503 when l
// fails. It panics if l or key is nil.
func Limit(l Limiter, key func(*http.Request) string) Middleware {
	// Refuse a limit that cannot count.
	if l == nil || key == nil {
		panic("web: Limit with a nil Limiter or key")
	}

	return func(next Handler) Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			// Count the request; over the limit or on a failure, refuse it.
			if err := Allow(w, r, l, key(r)); err != nil {
				return err
			}

			return next(w, r)
		}
	}
}

// Allow counts one request of r with l under key and returns nil under the
// limit. Over it, it sets Retry-After and returns an error of class
// problem.TooManyRequests (429); when l fails, one of class
// problem.Unavailable (503), or the request context's error (499 or 504)
// when that is done. A handler calls it for a key it knows only after
// reading the body, such as the email of a sign in.
func Allow(w http.ResponseWriter, r *http.Request, l Limiter, key string) error {
	// Count the request. On a failure, a gone or late request keeps its own
	// error, so 499 or 504; else 503, with l's error as text so its own
	// timeout is not read as the request's deadline.
	ok, wait, err := l.Allow(r.Context(), key)
	if err != nil {
		if ctxErr := r.Context().Err(); ctxErr != nil {
			return fmt.Errorf("web: limit: %w (limiter: %v)", ctxErr, err)
		}

		return fmt.Errorf("web: limit: %w: %v", problem.Unavailable, err)
	}

	// Refuse it when over the limit.
	if !ok {
		w.Header().Set("Retry-After", retryAfter(wait))
		return errLimited
	}

	return nil
}

// retryAfter returns d as delay-seconds, rounded up to a whole second, and
// "0" for d <= 0.
func retryAfter(d time.Duration) string {
	d = max(d, 0)
	s := d / time.Second
	if d%time.Second != 0 {
		s++
	}

	return strconv.FormatInt(int64(s), 10)
}
