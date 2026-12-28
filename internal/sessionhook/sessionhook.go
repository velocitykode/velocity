// Package sessionhook lets packages above session check that a request's
// session still holds its user, without session's types: mcp ends a
// listen of a session sign-in after the user logs out. It also lets a
// store driver tell a signed-in record from an anonymous one.
package sessionhook

import "context"

// Live returns, for the session of ctx, a check that it still exists, has
// not expired and still names user; nil when ctx has no session. With the
// cookie driver, which keeps no server state, the check sees only expiry.
// session sets it in init.
var Live func(ctx context.Context, user string) func(ctx context.Context) (bool, error)

// HasUser reports whether a store record, as Store.Save gets it, belongs to
// a signed-in user: its data names one, or it is the marker a signed-in
// session left. session sets it in init.
var HasUser func(record []byte) bool
