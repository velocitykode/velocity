package ratelimit

import (
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Limited is the after event of a request a Limiter refused.
type Limited struct {
	// Limiter is the limiter's Name, such as login.
	Limiter string
	// Key is the hex SHA-256 of the key it counted, never the key, which may
	// be an email; hash a key you know to match it.
	Key string
	// Wait is how long until the key may make a request again.
	Wait time.Duration
}

// limited is the Limited event point.
var limited = probe.NewAfter[Limited](nil)
