// Package noredirect marks a request whose redirects httpclient must not
// follow: a 3xx answer comes back to the caller as it is.
package noredirect

import "context"

// key keys the mark in a context.
type key struct{}

// With returns ctx marked: a request made with it follows no redirect.
func With(ctx context.Context) context.Context { return context.WithValue(ctx, key{}, true) }

// On reports whether ctx is marked.
func On(ctx context.Context) bool {
	on, _ := ctx.Value(key{}).(bool)

	return on
}
