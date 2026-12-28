// Package mcphook holds package mcp's hooks for the approvals suite the db
// drivers run: the approvals' clock, the mcp_approvals table's migration
// files, and one message served without a transport.
package mcphook

import (
	"context"
	"time"

	"go.vel.build/velocity/db"
)

// Now is the clock mcp's approvals read; a test replaces it.
var Now = time.Now

// Table writes the mcp_approvals migration files dir lacks and returns
// their names. With a database d it first refuses an mcp_approvals table
// mcp did not make.
var Table func(ctx context.Context, d *db.DB, dir string) ([]string, error)

// Serve answers b, one JSON-RPC message, on srv, an *mcp.Server, and
// returns the reply, or nil for none.
var Serve func(ctx context.Context, srv any, b []byte) []byte
