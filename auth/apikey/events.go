package apikey

import (
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/probe"
)

// KeyCreated is the after event of Create.
type KeyCreated struct {
	// UserID is the user the key acts as, and KeyID its public id.
	UserID, KeyID string
	// Kind is what acts with it, and Actor the agent's name or "".
	Kind  Kind
	Actor string
	// By is who made it: the caller of Create's request, or the zero
	// Caller outside one.
	By auth.Caller
}

// KeyRevoked is the after event of Revoke, and of each key RevokeAll
// deletes.
type KeyRevoked struct {
	// UserID is the user the key acted as, and KeyID its public id.
	UserID, KeyID string
	// By is who revoked it: the caller of the request, or the zero Caller
	// outside one.
	By auth.Caller
}

// KeyRefused is the after event of a key Identify refused. The secret is
// never in it.
type KeyRefused struct {
	// KeyID is the public id the key named, or "" when it did not parse.
	KeyID string
	// Reason is malformed, checksum, unknown, secret or expired.
	Reason string
}

// The API key event points.
var (
	keyCreated = probe.NewAfter[KeyCreated](nil)
	keyRevoked = probe.NewAfter[KeyRevoked](nil)
	keyRefused = probe.NewAfter[KeyRefused](nil)
)
