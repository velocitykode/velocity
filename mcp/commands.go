package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"go.vel.build/velocity"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/tablefile"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/web"
)

// stdin is what mcp stdio reads; a test replaces it.
var stdin io.Reader = os.Stdin

// errStdoutLog is mcp stdio's refusal to share stdout with the log.
var errStdoutLog = errors.New("mcp stdio: LogStack lists stdout, which carries the protocol: set LOG_STACK=stderr (or file)")

// Commands returns the mcp command group: mcp stdio serves s on the
// process's stdin and stdout through mw, and refuses to start when the
// app's LogStack lists stdout; mcp table writes the migration files of the
// mcp_approvals and mcp_agent_digests tables.
func (s *Server) Commands(mw ...web.Middleware) []velocity.Command {
	return []velocity.Command{
		{
			Group: "mcp", Name: "stdio", Help: "Serve the MCP server on stdin and stdout.",
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				// The log must not write to stdout.
				lc := log.DefaultConfig()
				_ = appconfig.Read(app, "Log", &lc)
				if slices.Contains(lc.Stack, "stdout") {
					return errStdoutLog
				}

				// It serves, so it checks the tables as the server does.
				if err := tablefile.CheckAll(ctx, app); err != nil {
					return err
				}

				return s.Stdio(ctx, stdin, in.Out, mw...)
			},
		},
		{
			Group: "mcp", Name: "table", Help: "Write the migration files of the mcp_approvals and mcp_agent_digests tables.",
			Flags: []velocity.Flag{{Name: "dir", Help: "The migrations folder.", Value: true, Default: "database/migrations"}},
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				// Refuse a table of the app's own, then write the steps the
				// folder lacks.
				wrote, err := table(ctx, app.DB, in.String("dir"))
				for _, name := range wrote {
					fmt.Fprintln(in.Out, "wrote", name)
				}

				if err == nil && len(wrote) == 0 {
					fmt.Fprintln(in.Out, "the mcp_approvals table's migration files are all there")
				}

				return err
			},
		},
	}
}
