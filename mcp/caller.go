package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/authctx"
)

// Request is what the client sent with the request a handler serves.
type Request struct {
	// ID is the JSON-RPC id as its JSON text, such as 7 or "a".
	ID string
	// Method is such as tools/call.
	Method string
	// Version is the protocol version of the request.
	Version string
	// Legacy is true for a 2025 client served without a session; it
	// declared no capabilities on the request.
	Legacy bool
	// Client is what the client says it is.
	Client Info
	// Caps are the capabilities it declared for this request.
	Caps ClientCaps
}

// exchangeKey is the context key of the request being served.
type exchangeKey struct{}

// exchange is one request being served, as its handler's ctx carries it.
type exchange struct {
	// req is what RequestOf returns.
	req Request
	// input is true when the route may answer input_required.
	input bool
	// caller is who sent it, as callerOf names them.
	caller string
	// params are the request's params, which a sealed state is bound to.
	params jsontext.Value
	// answers and data are the input round roundOf returns.
	answers map[string]jsontext.Value
	data    []byte

	// mu guards the progress fields, and is held through each notice.
	mu sync.Mutex
	// out sends the notices.
	out sender
	// token is the progress token, or nil when the client asked for none.
	token jsontext.Value
	// done and at are the last notice's progress and time; sent is true
	// once one went.
	done float64
	at   time.Time
	sent bool
	// decided is true once the reply is made: no notice follows it.
	decided bool
}

// exchangeOf returns the request ctx serves, or nil.
func exchangeOf(ctx context.Context) *exchange {
	x, _ := ctx.Value(exchangeKey{}).(*exchange)

	return x
}

// decide marks the reply made, after any notice being sent.
func (x *exchange) decide() {
	x.mu.Lock()
	x.decided = true
	x.mu.Unlock()
}

// RequestOf returns the request ctx serves, and false outside a handler.
// Who the request is for comes from auth.UserOf, never from it.
func RequestOf(ctx context.Context) (Request, bool) {
	x := exchangeOf(ctx)
	if x == nil {
		return Request{}, false
	}

	return x.req, true
}

// callerOf names who sends the request of ctx, as auth found them: the
// user and the caller's kind, id, user acted for and credential. Each part
// is "" when no one is known.
func callerOf(ctx context.Context) string {
	user, _ := auth.UserOf(ctx)
	c, _ := authctx.Caller(ctx).(auth.Caller)

	return strings.Join([]string{user, c.Kind, c.ID, c.For, c.Via}, "\x00")
}

// anonKey is the context key of the client address an HTTP request with
// no user came from.
type anonKey struct{}

// ownerOf names whose counts the requests of ctx count against: a user's,
// whichever credential acts for them, so a user who makes more keys gets
// no more room; a service's own per credential; with no user, the client
// address's, so one anonymous client cannot fill another's room.
func ownerOf(ctx context.Context) string {
	user, _ := auth.UserOf(ctx)
	c, _ := authctx.Caller(ctx).(auth.Caller)
	addr, anon := ctx.Value(anonKey{}).(string)
	switch {
	case c.Kind == auth.KindService:
		return strings.Join([]string{"service", c.ID, c.Via}, "\x00")
	case c.For != "":
		return "user\x00" + c.For
	case user == "" && anon:
		return "anon\x00" + addr
	}

	return "user\x00" + user
}

// errNoReply is what a handler returns once it ended its request itself,
// such as a listen the server cancelled: serve sends no reply.
var errNoReply = errors.New("mcp: request ended without a reply")

// endRequest ends the request ctx serves without a reply: it sends
// notifications/cancelled naming the request, with reason, and returns
// errNoReply for the handler to return. A listen the server ends, by
// shutdown, age or a full buffer, ends this way.
func endRequest(ctx context.Context, reason string) error {
	// Outside a request there is no one to tell.
	x := exchangeOf(ctx)
	if x == nil {
		return errNoReply
	}

	// Name the request by its id as written.
	r, _ := json.Marshal(reason)
	note := fmt.Appendf(nil, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%s,"reason":%s}}`, x.req.ID, r)
	if err := x.out.send(ctx, note); err != nil {
		return fmt.Errorf("%w: %v", errNoReply, err)
	}

	return errNoReply
}
