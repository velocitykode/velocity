package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.vel.build/velocity/internal/authctx"
)

// init lets packages below auth, such as auth/apikey, read the caller from
// a context.
func init() {
	authctx.Caller = func(ctx context.Context) any { return callerFrom(ctx) }
	authctx.With = func(ctx context.Context, user string, caller any, scopes []string) context.Context {
		c, _ := caller.(Caller)

		return context.WithValue(ctx, stateKey{}, &state{user: user, caller: c, scopes: scopes})
	}
	authctx.Expiry = func(ctx context.Context) time.Time {
		st, _ := ctx.Value(stateKey{}).(*state)
		if st == nil || st.user == "" {
			return time.Time{}
		}

		return st.expires
	}
}

// The caller kinds.
const (
	// KindUser is a person acting for themselves.
	KindUser = "user"
	// KindService is a service acting as itself.
	KindService = "service"
	// KindAgent is an agent acting for a user.
	KindAgent = "agent"
)

// Caller is who acted on a request, and for whom. Middleware writes it on
// every log line of the request as caller=Kind:ID, for=For and via=Via.
type Caller struct {
	// Kind is KindUser, KindService or KindAgent.
	Kind string
	// ID is who acted: the user ID, the service's ID, or the agent's name.
	ID string
	// For is the user an agent acts for; "" for a user or a service.
	For string
	// Via is how the request came in, such as session, bearer or
	// apikey:3QZP7TJ4WLMR5XNV.
	Via string
}

// Identity is what an Identifier finds.
type Identity struct {
	// User is whose rights apply: User returns it and policies check it.
	User string
	// Caller is who acted.
	Caller Caller
	// Detail is the driver's own value, such as an apikey.Key.
	Detail any
	// Scopes are what the credential may do, with the scopes they imply.
	// An identity with no Scopes holds no scope: Need refuses it.
	Scopes []string
	// Unscoped makes Need pass whatever the scopes; only Unscoped sets it.
	Unscoped bool
}

// Identifier is a Driver that also says who acted and gives a value of its
// own. Middleware calls Identify in place of Authenticate. A driver that
// wraps another must forward Identify, or the caller and detail are lost.
type Identifier interface {
	Driver
	// Identify returns the request's identity, with the errors Authenticate
	// returns.
	Identify(r *http.Request) (Identity, error)
}

// CallerOf returns who acted on the request, or the zero Caller when no one
// is known. A plain Driver's user is a KindUser caller, via the driver's
// challenge in lower case.
func CallerOf(r *http.Request) Caller { return callerFrom(r.Context()) }

// callerFrom returns the caller of the state in ctx.
func callerFrom(ctx context.Context) Caller {
	// No state or no user is no caller.
	st, _ := ctx.Value(stateKey{}).(*state)
	if st == nil || st.user == "" {
		return Caller{}
	}

	return st.caller
}

// Detail returns the value the request's Identifier gave, such as an
// apikey.Key, or nil.
func Detail(r *http.Request) any {
	// No state or no user is no detail.
	st := stateOf(r)
	if st == nil || st.user == "" {
		return nil
	}

	return st.detail
}

// identify asks d for the request's identity, through Identify when d has
// it. A plain driver's user is a KindUser caller.
func identify(d Driver, r *http.Request) (Identity, error) {
	// Ask an Identifier directly.
	if id, ok := d.(Identifier); ok {
		return id.Identify(r)
	}

	// Make a plain driver's user its own caller.
	user, err := d.Authenticate(r)
	if err != nil {
		return Identity{}, err
	}

	return Identity{User: user, Caller: Caller{Kind: KindUser, ID: user, Via: strings.ToLower(schemeOf(d.Challenge()))}}, nil
}

// logPairs returns the log pairs of c: caller, then for and via when set.
func logPairs(c Caller) []any {
	pairs := []any{"caller", c.Kind + ":" + c.ID}
	if c.For != "" {
		pairs = append(pairs, "for", c.For)
	}

	if c.Via != "" {
		pairs = append(pairs, "via", c.Via)
	}

	return pairs
}

// First returns a driver that asks each of drivers in order and takes the
// first that finds a user. An error that does not wrap ErrNoUser stops it at
// once and fails the request. Its challenge is the first driver's. It panics
// with no drivers or a nil one, at boot rather than per request.
//
//	api := r.Group("/api", auth.Middleware(auth.First(keys, token.New(cfg.APIToken, "api"))), auth.Required)
func First(drivers ...Driver) Driver {
	// Refuse a chain that cannot answer.
	if len(drivers) == 0 {
		panic("auth: First with no drivers")
	}

	for _, d := range drivers {
		if d == nil {
			panic("auth: First with a nil driver")
		}
	}

	return first(drivers)
}

// first is the driver First returns.
type first []Driver

// Challenge returns the first driver's challenge.
func (f first) Challenge() string { return f[0].Challenge() }

// Authenticate returns the user Identify finds.
func (f first) Authenticate(r *http.Request) (string, error) {
	id, err := f.Identify(r)

	return id.User, err
}

// Identify returns the first identity a driver finds. When none does, it
// returns the last driver's error, which wraps ErrNoUser.
func (f first) Identify(r *http.Request) (Identity, error) {
	var err error
	for _, d := range f {
		// Take a found user, and stop on a failure that is not "no user".
		var id Identity
		id, err = identify(d, r)
		if err == nil || !errors.Is(err, ErrNoUser) {
			return id, err
		}
	}

	return Identity{}, err
}
