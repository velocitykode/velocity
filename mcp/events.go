package mcp

import (
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Served is the after event of a request a server answered, for audit
// logs. Error is a class, such as invalid, forbidden, internal or
// canceled; "" when it succeeded.
type Served struct {
	Method string
	// Name is the tool or prompt name, or the resource URI.
	Name     string
	Version  string
	Legacy   bool
	Duration time.Duration
	Error    string
}

// ApprovalAsked is the after event of a user's first call that starts
// waiting for them; while any wait, more calls emit none. A listener tells
// the user, by mail or on the app's own page.
type ApprovalAsked struct{ Server, Owner, Tool, ID string }

// The server's event points; the server emits them.
var (
	served        = probe.NewAfter[Served](nil)
	approvalAsked = probe.NewAfter[ApprovalAsked](nil)
)
