// Package authctx lets packages below auth read the caller auth put in a
// context, without auth's state type.
package authctx

import (
	"context"
	"time"
)

// Caller returns the auth.Caller of ctx as any; auth sets it in init.
var Caller func(ctx context.Context) any

// With returns ctx serving user, with caller (an auth.Caller) and scopes,
// as auth.Middleware would set them: what mcp runs an approved call under.
// auth sets it in init.
var With func(ctx context.Context, user string, caller any, scopes []string) context.Context

// Expiry returns when the credential of ctx stops working, as its driver
// recorded it through Expires, or zero; auth sets it in init.
var Expiry func(ctx context.Context) time.Time

// expiryKey is the context key of the slot Expiring makes.
type expiryKey struct{}

// Expiring returns ctx with a slot for the expiry of the credential a
// driver finds, and a func that reads it: zero when no driver filled it.
// auth calls it before it asks a driver.
func Expiring(ctx context.Context) (context.Context, func() time.Time) {
	exp := new(time.Time)

	return context.WithValue(ctx, expiryKey{}, exp), func() time.Time { return *exp }
}

// Expires records exp as when the credential of ctx stops working, in the
// slot Expiring made; with no slot it does nothing.
func Expires(ctx context.Context, exp time.Time) {
	if p, ok := ctx.Value(expiryKey{}).(*time.Time); ok {
		*p = exp
	}
}
