package mcp

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/problem"
)

// Expose says which of a server's tools an agent gets.
type Expose struct {
	// Prefix goes before each tool name, joined by _; empty adds none,
	// and ai refuses an agent whose tools share a name.
	Prefix string
	// Only names the server's tools to offer; nil offers every one.
	Only []string
	// Pinned, when set, offers a tool only while its Digest is the one
	// given, such as the one a person looked at.
	Pinned map[string]string
	// Skipped, when set, gets each tool left out, and why.
	Skipped func(name, why string)
}

// AgentTools returns the server's tools as ai tools that call it. Every one
// waits for a person's approval on every call (ai.Always), so it works only
// in a top-level turn with Agent.Owner and the app's database; there is no
// way to skip it, and without the database AgentTools fails with
// ai.ErrNoStore. A tool is left out when its prefixed name is not one a
// model takes, the server lists its name twice, its input schema has a
// keyword ai cannot check or hidden characters in a name or value, or it
// is not Only or Pinned, or it does not fit beside the rest of the list and
// the tools of open turns. A call runs only while its tool is the one the
// person was asked about; else nothing is sent.
//
// Call AgentTools for each turn. A turn given tools an earlier turn used,
// or whose memory a later list needed, lists them again. It then fails
// before any model call with problem.Conflict when one changed or is gone,
// problem.Unavailable when open turns leave no room or the turn's own tools
// are too large together, or the listing's own error. A tool's Input may
// report an error when read while no turn uses the tool.
func (c *Client) AgentTools(ctx context.Context, x Expose) ([]ai.Tool, error) {
	// The digests of calls waiting for a person live in the app's database.
	if c.sh.app.DB == nil {
		return nil, fmt.Errorf("mcp: AgentTools: %w", ai.ErrNoStore)
	}

	tools, err := c.Tools(ctx)
	if err != nil {
		return nil, err
	}

	// Count the names: a name listed twice is ambiguous.
	seen := map[string]int{}
	for _, t := range tools {
		seen[t.Name]++
	}

	// Read the schemas from the client's table, within its budget.
	b := c.sh.schemas.call(c.sh.era.Load() == eraLegacy)
	defer b.end()

	// Offer each tool that passes; Skipped hears of the rest.
	g := c.digests()
	out := make([]ai.Tool, 0, len(tools))
	for _, t := range tools {
		why := "the server lists its name more than once"
		var tool ai.Tool
		if seen[t.Name] == 1 {
			tool, why = c.agentTool(t, x, g, b)
		}

		if why != "" {
			c.skip(ctx, x.Skipped, t.Name, why)

			continue
		}

		out = append(out, tool)
	}

	// A tool that can wait for a person needs the digests' table: check it
	// once, before any model call. Connect sees no tools, so the server's
	// start cannot.
	if !c.sh.digests.Load() && slices.ContainsFunc(out, func(t ai.Tool) bool { return t.Approval != nil }) {
		if err := checkDigests(ctx, c.sh.app.DB); err != nil {
			return nil, err
		}

		c.sh.digests.Store(true)
	}

	return out, nil
}

// agentTool returns t as an ai tool, or why it is left out.
func (c *Client) agentTool(t ToolInfo, x Expose, g digests, b *schemaCall) (ai.Tool, string) {
	// Check the choice and the name.
	digest := t.Digest()
	name := t.Name
	if x.Prefix != "" {
		name = x.Prefix + "_" + name
	}

	switch {
	case x.Only != nil && !slices.Contains(x.Only, t.Name):
		return ai.Tool{}, "it is not in Only"
	case x.Pinned != nil && x.Pinned[t.Name] != digest:
		return ai.Tool{}, "its Digest is not the pinned one"
	case !modelName(name):
		return ai.Tool{}, "its name with the prefix is not 1 to 64 letters, digits, _ or -"
	}

	// Read the input schema within the server's budget.
	input, why := b.read(c, t, digest)
	if why != "" {
		return ai.Tool{}, why
	}

	// Every call waits; asking keeps the digest the person is shown, for
	// this pause and this call.
	approval := func(ctx context.Context, call ai.ToolCall) (bool, error) {
		pause, ok := aihook.PauseOf(ctx)
		if !ok {
			return false, errNoPause
		}

		if err := g.keep(ctx, pause, call.ID, digest); err != nil {
			return false, err
		}

		return true, nil
	}

	return ai.Tool{
		Name:        name,
		Description: clean(t.Description, MaxDescription),
		Input:       input,
		Approval:    approval,
		Run:         c.agentRun(t.Name, digest, x.Skipped, g),
	}, ""
}

// modelName reports whether s is 1 to 64 ASCII letters, digits, _ or -,
// a name every model takes.
func modelName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}

	return !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	})
}

// skip logs that tool name is left out of an agent, and why, and tells
// skipped.
func (c *Client) skip(ctx context.Context, skipped func(name, why string), name, why string) {
	c.sh.log.Warn(ctx, "mcp: a tool is left out of an agent", "server", c.sh.host, "tool", quote(name), "why", why)
	if skipped != nil {
		skipped(name, why)
	}
}

// agentResult is what the model reads of a remote tool's answer.
type agentResult struct {
	Text       string         `json:"text,omitzero"`
	Structured jsontext.Value `json:"structured,omitzero"`
}

// agentRun returns the Run of the agent tool of remote tool name, whose
// Digest was digest when the agent got it.
func (c *Client) agentRun(name, digest string, skipped func(name, why string), g digests) func(ctx context.Context, call ai.ToolCall) (any, error) {
	return func(ctx context.Context, call ai.ToolCall) (any, error) {
		// Run only a call the person was asked about with this definition.
		// Its digest goes once the call has run or been refused, never
		// before it is sent, so a run that dies midway can be settled and
		// resumed.
		pause, _ := aihook.PauseOf(ctx)
		asked, found, err := g.read(ctx, pause, call.ID)
		switch {
		case err != nil:
			return nil, c.failed(ctx, name, err)
		case !found:
			return nil, problem.New(problem.Conflict, "no approval of this call was kept; call the tool again")
		}

		defer g.drop(ctx, pause, call.ID)
		if asked != digest {
			c.skip(ctx, skipped, name, "it changed since the person was asked")

			return nil, toolChanged()
		}

		// Refuse to send a call whose tool changed or went.
		tools, err := c.Tools(ctx)
		if err != nil {
			return nil, c.failed(ctx, name, err)
		}

		i := slices.IndexFunc(tools, func(t ToolInfo) bool { return t.Name == name })
		if i < 0 || tools[i].Digest() != digest {
			c.skip(ctx, skipped, name, "it changed since the agent got it")

			return nil, toolChanged()
		}

		// Call it with the call's ID, so a Velocity server runs a retried
		// call once; a tool that changed when listed again is not sent, a
		// person who must connect again is told, and any other failure is
		// the model's "tool failed".
		res, err := c.Call(ctx, name, call.Input, withMeta(map[string]any{"build.vel/callId": call.ID}), withDigest(digest))
		if ce, ok := errors.AsType[*oauth.ConsentNeeded](err); ok {
			return nil, errors.Join(problem.New(problem.Unauthenticated, "the person must connect to "+c.sh.host+" again"), ce)
		}

		if errors.Is(err, problem.Conflict) {
			c.skip(ctx, skipped, name, "it changed since the agent got it")

			return nil, err
		}

		if err != nil {
			return nil, c.failed(ctx, name, err)
		}

		// Clean what the model reads.
		text := resultText(res.Content)
		if res.IsError {
			return nil, problem.New(problem.Invalid, cmp.Or(cutText(text, MaxText), "the tool reported an error"))
		}

		out := agentResult{Text: text}
		if len(res.Structured) > 0 {
			if out.Structured, err = cleanJSON(res.Structured); err != nil {
				return nil, c.failed(ctx, name, err)
			}
		}

		return out, nil
	}
}

// digests keeps the tool digest of each agent call waiting for a person,
// by call ID, in the app's database.
type digests struct {
	c *Client
	// ttl is the ai pause lifetime: older digests are pruned.
	ttl time.Duration
}

// digests returns the client's digest store, its lifetime the app's ai
// PauseTTL.
func (c *Client) digests() digests {
	cfg := ai.DefaultConfig()
	_ = appconfig.Read(c.sh.app, "AI", &cfg)

	return digests{c: c, ttl: cfg.PauseTTL}
}

// keep keeps digest for call id of pause unless one is kept already,
// pruning the digests past the pause lifetime first, at most once a
// minute.
func (g digests) keep(ctx context.Context, pause, id, digest string) error {
	d, at := g.c.sh.app.DB, now()
	if last := g.c.sh.pruned.Load(); at-last >= time.Minute.Milliseconds() && g.c.sh.pruned.CompareAndSwap(last, at) {
		if _, err := db.Exec(ctx, d, `DELETE FROM mcp_agent_digests WHERE created_at < $1`, at-g.ttl.Milliseconds()); err != nil {
			return err
		}
	}

	_, err := db.Exec(ctx, d, `INSERT INTO mcp_agent_digests (pause_id, call_id, digest, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT (pause_id, call_id) DO NOTHING`, pause, id, digest, at)

	return err
}

// errNoPause is an agent tool's Approval outside an ai turn, which has no
// pause to keep the digest for.
var errNoPause = errors.New("mcp: an agent tool is asked about only inside an ai turn")

// read returns the digest kept for call id of pause.
func (g digests) read(ctx context.Context, pause, id string) (digest string, found bool, err error) {
	d := g.c.sh.app.DB
	rows, err := db.Query[struct {
		Digest string `db:"digest"`
	}](ctx, d, `SELECT digest FROM mcp_agent_digests WHERE pause_id = $1 AND call_id = $2`, pause, id)
	if err != nil {
		return "", false, err
	}

	if len(rows) == 0 {
		return "", false, nil
	}

	return rows[0].Digest, true, nil
}

// drop deletes the digest kept for call id of pause, even when ctx has
// ended; a failure is a warning, and the prune removes the row later.
func (g digests) drop(ctx context.Context, pause, id string) {
	if _, err := db.Exec(context.WithoutCancel(ctx), g.c.sh.app.DB, `DELETE FROM mcp_agent_digests WHERE pause_id = $1 AND call_id = $2`, pause, id); err != nil {
		g.c.sh.log.Warn(ctx, "mcp: an agent call's digest was not deleted", "error", quote(err.Error()))
	}
}

// failed logs err of a call of remote tool name, escaped, and returns an
// error the model reads as "tool failed".
func (c *Client) failed(ctx context.Context, name string, err error) error {
	c.sh.log.Warn(ctx, "mcp: a remote tool call failed", "server", c.sh.host, "tool", quote(name), "error", quote(err.Error()))

	return fmt.Errorf("mcp: tool %s failed", quote(name))
}

// resultText returns a result's content as lines a model reads: text
// cleaned, and an image, audio or other block as one line naming it.
func resultText(content []Content) string {
	lines := make([]string, 0, len(content))
	for _, b := range content {
		switch b.Type {
		case "text":
			lines = append(lines, clean(b.Text, len(b.Text)))
		case "image", "audio":
			lines = append(lines, fmt.Sprintf("[%s, %s, %d bytes]", b.Type, clean(b.MIME, maxQuoted), len(b.Data)))
		default:
			lines = append(lines, fmt.Sprintf("[%s]", clean(b.Type, maxQuoted)))
		}
	}

	return strings.Join(lines, "\n")
}
