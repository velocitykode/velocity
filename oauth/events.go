package oauth

import "go.vel.build/velocity/internal/probe"

// AccessRefused is the after event of a Bearer token the Resource refused,
// beside auth.TokenRejected. Reason is malformed, signature, audience,
// expired or unmapped.
type AccessRefused struct{ Issuer, ClientID, Reason string }

// GrantCreated is the after event of a consent the user approved. By is
// who approved, as the request's caller names them.
type GrantCreated struct {
	User, ClientID, Resource string
	Scopes                   []string
	By                       string
}

// GrantRevoked is the after event of a grant ended. Reason is user,
// refresh-reuse, code-reuse or client-removed.
type GrantRevoked struct{ User, GrantID, Reason string }

// ClientRefused is the after event of a client the Issuer refused. Reason
// is metadata or redirect.
type ClientRefused struct{ ClientID, Reason string }

// Connected is the after event of a connection the Connector stored.
type Connected struct{ Owner, Resource, Issuer string }

// Disconnected is the after event of a connection deleted.
type Disconnected struct{ Owner, Resource, Issuer string }

// The oauth event points. Each is registered here, so an app can listen
// for any of them.
var (
	accessRefused = probe.NewAfter[AccessRefused](nil)
	grantCreated  = probe.NewAfter[GrantCreated](nil)
	grantRevoked  = probe.NewAfter[GrantRevoked](nil)
	clientRefused = probe.NewAfter[ClientRefused](nil)
	connected     = probe.NewAfter[Connected](nil)
	disconnected  = probe.NewAfter[Disconnected](nil)
)
