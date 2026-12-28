package mcp

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/problem"
)

// Approval is a tool call waiting for, or done after, a person's answer.
type Approval struct {
	// ID is the last segment of ApproveURL.
	ID   string
	Tool string
	// Input is the checked arguments as canonical JSON, every rune outside
	// printable ASCII written as \uXXXX.
	Input string
	// Owner is the user the call acts for.
	Owner string
	// Caller is who asked: agent, client and the credential, in Via.
	Caller  auth.Caller
	State   ai.State
	Expires time.Time
}

// The errors of approvals.
var (
	// ErrNoApproval means owner has no approval with that ID, or it lapsed.
	ErrNoApproval = problem.New(problem.NotFound, "mcp: no such approval")
	// ErrDecided means the approval was already answered.
	ErrDecided = problem.New(problem.Conflict, "mcp: approval already answered")
	// ErrInDoubt means the approved call is running, or its run died.
	ErrInDoubt = problem.New(problem.Conflict, "mcp: approval is running or in doubt")
	// ErrNotLive means no Live check gave a definite yes for the
	// credential that asked: revoked, expired, or of a kind with no check.
	ErrNotLive = problem.New(problem.Forbidden, "mcp: the credential that asked is not known to be live")
)

// errNotOwner is the answer to Decide or Settle from a ctx whose identity
// is not the owner: one acting for someone, an agent, or another user.
var errNotOwner = problem.New(problem.Forbidden, "mcp: only the approval's owner, or the app itself, answers it")

// errNoTool is Decide's answer when Allow no longer lets the caller that
// asked call the tool.
var errNoTool = problem.New(problem.Forbidden, "mcp: the caller that asked may no longer call this tool")

// errNotInDoubt is Settle's answer to an approval still waiting.
var errNotInDoubt = problem.New(problem.Conflict, "mcp: approval is waiting, not in doubt")

// The bounds of approvals.
const (
	// kept is how long a decided approval's result stays for the client's
	// next try.
	kept = time.Hour
	// settleMargin is how long past a claim and the tool's time Settle
	// waits, for the clocks of two servers to differ, as ai's Settle.
	settleMargin = time.Minute
	// trimEvery is how often one process trims lapsed rows, and trimRows
	// the most it deletes at once.
	trimEvery = time.Minute
	trimRows  = 100
	// maxReason is the longest denial reason the client reads, as ai's.
	maxReason = 1024
	// askKey is the key of the approval page in an input_required result.
	askKey = "approval"
)

// The texts a client reads for a call that waits, or waited.
const (
	waitText    = "This call waits for the user's approval in the app (approval %s). Call it again with the same arguments once they approved it."
	doubtText   = "This call was approved, but its run did not finish (approval %s). A person checks whether it ran before it can be called again."
	fullText    = "You have %d calls waiting for the user's approval, the most there may be. Wait until they answer some, then call again."
	argsText    = "The arguments are %d bytes; a call that waits for approval takes at most %d."
	noUserText  = "This call waits for a person's approval, which needs a signed-in user."
	deniedText  = "The user denied this call."
	noToolText  = "This call was refused: the caller that asked may no longer call this tool."
	notLiveText = "This call was refused: the credential that asked is no longer known to be live."
	ranText     = "A person settled this call: it ran, but its result was lost."
	notRanText  = "A person settled this call: it did not run."
)

// approvalCols are the columns an approval is read with.
const approvalCols = `id, owner, caller, scopes, tool, input, keyed, state, run_id, result, expires_at, created_at, claimed_at`

// approvalRow is one mcp_approvals row. Times are Unix milliseconds, which
// both engines compare exactly.
type approvalRow struct {
	ID      string   `db:"id"`
	Owner   string   `db:"owner"`
	Caller  string   `db:"caller"`
	Scopes  string   `db:"scopes"`
	Tool    string   `db:"tool"`
	Input   string   `db:"input"`
	Keyed   bool     `db:"keyed"`
	State   ai.State `db:"state"`
	RunID   *string  `db:"run_id"`
	Result  *string  `db:"result"`
	Expires int64    `db:"expires_at"`
	Created int64    `db:"created_at"`
	Claimed *int64   `db:"claimed_at"`
}

// lapsed reports whether r has passed its time at now; a running row never
// does, since its call may have acted.
func (r approvalRow) lapsed(now int64) bool { return r.State != ai.Running && r.Expires <= now }

// approval returns r as an Approval.
func (r approvalRow) approval() Approval {
	var c auth.Caller
	_ = json.Unmarshal([]byte(r.Caller), &c)

	return Approval{ID: r.ID, Tool: r.Tool, Input: r.Input, Owner: r.Owner, Caller: c, State: r.State, Expires: time.UnixMilli(r.Expires).UTC()}
}

// now returns the approvals' clock in Unix milliseconds.
func now() int64 { return mcphook.Now().UnixMilli() }

// row returns owner's approval id of this server; found is false for none.
func (s *Server) row(ctx context.Context, id, owner string) (approvalRow, bool, error) {
	rows, err := db.Query[approvalRow](ctx, s.db, `SELECT `+approvalCols+` FROM mcp_approvals WHERE id = $1 AND server = $2 AND owner = $3`, id, s.name, owner)
	if err != nil || len(rows) == 0 {
		return approvalRow{}, false, err
	}

	return rows[0], true, nil
}

// callerRow returns the approval of owner's call key that caller, as JSON,
// asked for: another credential of the owner never reads it.
func (s *Server) callerRow(ctx context.Context, key, owner, caller string) (approvalRow, bool, error) {
	rows, err := db.Query[approvalRow](ctx, s.db, `SELECT `+approvalCols+` FROM mcp_approvals WHERE call_key = $1 AND server = $2 AND owner = $3 AND caller = $4`, key, s.name, owner, caller)
	if err != nil || len(rows) == 0 {
		return approvalRow{}, false, err
	}

	return rows[0], true, nil
}

// gated answers a call the Approval rule picked, found by its call key:
// the stored result of a decided approval, the same answer while it waits,
// "in doubt" while its run is not known to have ended, else a new approval.
func (s *Server) gated(ctx context.Context, t *tool, call ai.ToolCall, key, owner string, keyed bool) (any, error) {
	if owner == "" {
		return errorResult(noUserText), nil
	}

	// An approval of this call by this caller already there.
	c, _ := authctx.Caller(ctx).(auth.Caller)
	cj, _ := json.Marshal(c)
	r, found, err := s.callerRow(ctx, key, owner, string(cj))
	switch {
	case err != nil:
		return nil, err
	case !found || r.lapsed(now()):
	case r.State == ai.Running:
		return errorResult(fmt.Sprintf(doubtText, r.ID)), nil
	case r.State == ai.Waiting:
		return s.waiting(ctx, t, r.ID)
	default:
		if res, ok, err := s.take(ctx, r); err != nil || ok {
			return res, err
		}
	}

	return s.store(ctx, t, call, key, owner, keyed)
}

// take returns the result of r, a decided approval: to every try of a
// keyed call, and to one try of an unkeyed one, which deletes the row. ok
// is false when another try took it first.
func (s *Server) take(ctx context.Context, r approvalRow) (jsontext.Value, bool, error) {
	if !r.Keyed {
		n, err := db.Exec(ctx, s.db, `DELETE FROM mcp_approvals WHERE id = $1 AND server = $2 AND state = $3 AND created_at = $4 AND caller = $5`, r.ID, s.name, string(r.State), r.Created, r.Caller)
		if err != nil || n == 0 {
			return nil, false, err
		}
	}

	return jsontext.Value(*r.Result), true, nil
}

// store stores a new waiting approval of call under its call key, within
// the owner's MaxWaiting and MaxResult, and emits ApprovalAsked when the
// owner had no other waiting. A keyed approval's ID is its call key, which
// the client's retries share; an unkeyed one's is fresh each time, so an
// old link never opens a newer approval of the same call.
func (s *Server) store(ctx context.Context, t *tool, call ai.ToolCall, key, owner string, keyed bool) (any, error) {
	// The stored form is canonical JSON (RFC 8785, integers exact) with
	// hidden runes escaped, and is what must fit.
	canon := call.Input.Clone()
	_ = canon.Canonicalize(jsontext.CanonicalizeRawInts(false))
	input := asciiJSON(canon)
	if len(input) > s.cfg.MaxResult {
		return errorResult(fmt.Sprintf(argsText, len(input), s.cfg.MaxResult)), nil
	}

	// Who asked, and what their credential may do.
	c, _ := authctx.Caller(ctx).(auth.Caller)
	scopes, _ := auth.Scopes((&http.Request{}).WithContext(ctx))
	cj, _ := json.Marshal(c)
	sj, _ := json.Marshal(scopes)

	// The approval's ID.
	id := key
	if !keyed {
		id = rand.Text()
	}

	// In one transaction: clear this call's lapsed row and trim others,
	// count the owner's waiting rows, and insert unless at the cap.
	at := now()
	var waiting int64
	inserted := false
	err := s.db.Tx(ctx, func(tx *db.Tx) error {
		// On Postgres, one owner's calls take turns here, so concurrent
		// calls cannot pass MaxWaiting; SQLite runs one writer at a time.
		if tx.Engine() == db.Postgres {
			if _, err := db.Exec(ctx, tx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "mcp_approvals:"+s.name+":"+owner); err != nil {
				return err
			}
		}

		if _, err := db.Exec(ctx, tx, `DELETE FROM mcp_approvals WHERE call_key = $1 AND server = $2 AND state <> 'running' AND expires_at <= $3`, key, s.name, at); err != nil {
			return err
		}

		if last := s.trimmed.Load(); at-last >= trimEvery.Milliseconds() && s.trimmed.CompareAndSwap(last, at) {
			if _, err := db.Exec(ctx, tx, `DELETE FROM mcp_approvals WHERE id IN (SELECT id FROM mcp_approvals WHERE server = $1 AND state <> 'running' AND expires_at <= $2 LIMIT 100)`, s.name, at); err != nil {
				return err
			}
		}

		counts, err := db.Query[int64](ctx, tx, `SELECT COUNT(*) FROM mcp_approvals WHERE server = $1 AND owner = $2 AND state = 'waiting' AND expires_at > $3`, s.name, owner, at)
		if err != nil {
			return err
		}

		if waiting = counts[0]; waiting >= int64(s.cfg.MaxWaiting) {
			return nil
		}

		n, err := db.Exec(ctx, tx, `INSERT INTO mcp_approvals (id, call_key, server, owner, caller, scopes, tool, input, keyed, state, expires_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'waiting', $10, $11) ON CONFLICT (call_key) DO NOTHING`,
			id, key, s.name, owner, string(cj), string(sj), t.Name, input, keyed, at+s.cfg.ApproveTTL.Milliseconds(), at)
		if inserted = n == 1; err != nil || inserted {
			return err
		}

		// Another try of the call stored it first: name that approval.
		ids, err := db.Query[string](ctx, tx, `SELECT id FROM mcp_approvals WHERE call_key = $1`, key)
		if len(ids) == 1 {
			id = ids[0]
		}

		return err
	})

	switch {
	case err != nil:
		return nil, err
	case waiting >= int64(s.cfg.MaxWaiting):
		return errorResult(fmt.Sprintf(fullText, waiting)), nil
	case inserted && waiting == 0:
		approvalAsked.Emit(ctx, ApprovalAsked{Server: s.name, Owner: owner, Tool: t.Name, ID: id})
	}

	return s.waiting(ctx, t, id)
}

// waiting answers a call whose approval waits: a request to open the
// approval page when the client declared URL input, ApproveURL is set and
// state can be sealed, unless this try answered one; else a tool error
// that names the approval and no URL.
func (s *Server) waiting(ctx context.Context, t *tool, id string) (any, error) {
	req, _ := RequestOf(ctx)
	responses, _ := roundOf(ctx)
	if _, answered := responses[askKey]; s.cfg.ApproveURL != "" && req.Caps.URL && s.keys != nil && !answered {
		params, _ := json.Marshal(struct {
			Mode string `json:"mode"`
			Text string `json:"message"`
			URL  string `json:"url"`
			ID   string `json:"elicitationId"`
		}{"url", "Approve the call of " + t.Name + " in the app.", strings.TrimSuffix(s.cfg.ApproveURL, "/") + "/" + id, id})

		return nil, askInput(map[string]inputRequest{askKey: {Method: "elicitation/create", Params: params}}, nil)
	}

	return errorResult(fmt.Sprintf(waitText, id)), nil
}

// asciiJSON returns b, JSON, with every rune outside printable ASCII
// written as \uXXXX, as a surrogate pair past U+FFFF: such runes are only
// inside strings, where the escape means the same.
func asciiJSON(b []byte) string {
	var out strings.Builder
	for _, r := range string(b) {
		switch {
		case r >= 0x20 && r < 0x7f:
			out.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&out, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}

	return out.String()
}

// Approval returns approval id of owner, to show its call to the person.
// Another owner's ID is ErrNoApproval.
func (s *Server) Approval(ctx context.Context, id, owner string) (Approval, error) {
	if s.db == nil {
		return Approval{}, ErrNoApproval
	}

	r, found, err := s.row(ctx, id, owner)
	switch {
	case err != nil:
		return Approval{}, err
	case !found || r.lapsed(now()):
		return Approval{}, ErrNoApproval
	}

	return r.approval(), nil
}

// Pending returns owner's waiting approvals, newest first, at most
// MaxWaiting.
func (s *Server) Pending(ctx context.Context, owner string) ([]Approval, error) {
	if s.db == nil {
		return []Approval{}, nil
	}

	rows, err := db.Query[approvalRow](ctx, s.db, `SELECT `+approvalCols+` FROM mcp_approvals WHERE server = $1 AND owner = $2 AND state = 'waiting' AND expires_at > $3 ORDER BY created_at DESC, id DESC LIMIT $4`, s.name, owner, now(), s.cfg.MaxWaiting)
	if err != nil {
		return nil, err
	}

	out := make([]Approval, len(rows))
	for i, r := range rows {
		out[i] = r.approval()
	}

	return out, nil
}

// Decide answers approval id for owner, who must be its Owner. An approved
// call runs now, once, as the caller that asked, after the Live check of
// its credential gives a definite yes and the tool's Authorize passes; the
// client's next try of the call gets its result.
func (s *Server) Decide(ctx context.Context, id, owner string, d ai.Decision) error {
	if err := answerer(ctx, owner); err != nil {
		return err
	}

	// Only a waiting approval of owner takes an answer.
	r, err := s.waitingRow(ctx, id, owner)
	if err != nil {
		return err
	}

	// A denial ends it with the reason.
	if !d.Approved {
		text := deniedText
		if d.Reason != "" {
			text += " Their reason: " + cutText(d.Reason, maxReason)
		}

		return s.fail(ctx, r, text, nil)
	}

	// The tool must be on this server; else another process may run it.
	t := s.cat.Load().tools[r.Tool]
	if t == nil {
		return fmt.Errorf("mcp: approval %s is of tool %s, which this server does not have", r.ID, r.Tool)
	}

	// Only a definite yes from the Live check of the credential's scheme
	// lets it run; a check that fails leaves it waiting.
	a := r.approval()
	scheme, cid, _ := strings.Cut(a.Caller.Via, ":")
	live := s.lives[scheme]
	if live == nil || cid == "" {
		return s.fail(ctx, r, notLiveText, ErrNotLive)
	}

	ok, err := live(ctx, cid)
	switch {
	case err != nil:
		return fmt.Errorf("mcp: Live check of %s: %w", scheme, err)
	case !ok:
		return s.fail(ctx, r, notLiveText, ErrNotLive)
	}

	// It runs as the caller that asked, apart from the approver's request.
	var scopes []string
	_ = json.Unmarshal([]byte(r.Scopes), &scopes)
	ictx := authctx.With(context.WithoutCancel(ctx), r.Owner, a.Caller, scopes)

	// The tool's gate again, on the stored identity: Allow and the scopes.
	allow, err := s.allowOf(ictx)
	if err != nil {
		return err
	}

	if !allow(Feature{Kind: KindTool, Name: t.Name}) {
		return s.fail(ctx, r, noToolText, errNoTool)
	}

	if err := need(ictx, t.Scopes); err != nil {
		text, _ := aihook.Text(err)

		return s.fail(ctx, r, text, err)
	}

	// Claim the row this Decide read, while it has not lapsed, so it runs
	// once, under a run ID:
	// the approval's own for a keyed call, which the client's retries
	// share, else a fresh one.
	runID := rand.Text()
	if r.Keyed {
		runID = r.ID
	}

	claimed := now()
	n, err := db.Exec(ctx, s.db, `UPDATE mcp_approvals SET state = 'running', run_id = $1, claimed_at = $2 WHERE id = $3 AND server = $4 AND owner = $5 AND state = 'waiting' AND expires_at > $2 AND created_at = $6`, runID, claimed, r.ID, s.name, r.Owner, r.Created)
	switch {
	case err != nil:
		return err
	case n == 0 && claimed >= r.Expires:
		return ErrNoApproval
	case n == 0:
		return ErrDecided
	}

	// Authorize and the run share one bound, the tool's Timeout, else the
	// server's, from the claim: the time Settle waits past.
	rctx, cancel := context.WithTimeout(ictx, s.runLimit(t))
	defer cancel()

	call := ai.ToolCall{ID: runID, Name: t.Name, Input: jsontext.Value(r.Input)}
	var result jsontext.Value
	var authErr error
	if t.Authorize != nil {
		authErr = t.Authorize(rctx, call)
	}

	// Authorize, on today's data, may refuse it still. A run that may have
	// acted without a known end stays running, in doubt, for Settle.
	if authErr != nil {
		result = s.errText(rctx, t, authErr)
	} else if out, unknown, err := aihook.Run(rctx, &t.Tool.Tool, call); unknown {
		s.log.Error(ctx, "mcp: approved run ended without a known outcome; it is in doubt until Settle", "approval", r.ID, "tool", t.Name, "error", err)

		return ErrInDoubt
	} else if err != nil {
		result = s.errText(rctx, t, err)
	} else {
		result = s.render(rctx, t, out)
	}

	// Keep the result for the client's next try, while the claim is ours,
	// on the detached ctx: an approver who left does not lose it.
	state := ai.Done
	if authErr != nil {
		state = ai.Failed
	}

	if _, err := db.Exec(ictx, s.db, `UPDATE mcp_approvals SET state = $1, result = $2, expires_at = $3 WHERE id = $4 AND server = $5 AND state = 'running' AND run_id = $6 AND claimed_at = $7`, string(state), string(result), now()+kept.Milliseconds(), r.ID, s.name, runID, claimed); err != nil {
		return err
	}

	return authErr
}

// answerer refuses a ctx whose identity may not answer owner's approval:
// one acting for someone, an agent, or a user other than owner. A ctx with
// no identity, such as a job's or a command's, is the app itself.
func answerer(ctx context.Context, owner string) error {
	user, _ := auth.UserOf(ctx)
	c, _ := authctx.Caller(ctx).(auth.Caller)
	if c.For != "" || c.Kind == auth.KindAgent || user != "" && user != owner {
		return errNotOwner
	}

	return nil
}

// runLimit is how long an approved run of t may take: its Timeout, else
// the server's.
func (s *Server) runLimit(t *tool) time.Duration {
	if t != nil && t.Timeout > 0 {
		return t.Timeout
	}

	return s.cfg.Timeout
}

// waitingRow returns owner's approval id when it waits: ErrNoApproval for
// none or a lapsed one, ErrInDoubt while running, ErrDecided once done.
func (s *Server) waitingRow(ctx context.Context, id, owner string) (approvalRow, error) {
	if s.db == nil {
		return approvalRow{}, ErrNoApproval
	}

	r, found, err := s.row(ctx, id, owner)
	switch {
	case err != nil:
		return r, err
	case !found || r.lapsed(now()):
		return r, ErrNoApproval
	case r.State == ai.Running:
		return r, ErrInDoubt
	case r.State != ai.Waiting:
		return r, ErrDecided
	}

	return r, nil
}

// fail ends r, still waiting, as failed with text for the client, and
// returns why, or ErrDecided when another answer came first.
func (s *Server) fail(ctx context.Context, r approvalRow, text string, why error) error {
	n, err := db.Exec(ctx, s.db, `UPDATE mcp_approvals SET state = 'failed', result = $1, expires_at = $2 WHERE id = $3 AND server = $4 AND owner = $5 AND state = 'waiting'`, string(errorResult(text)), now()+kept.Milliseconds(), r.ID, s.name, r.Owner)
	switch {
	case err != nil:
		return err
	case n == 0:
		return ErrDecided
	}

	return why
}

// Settle ends the doubt on a running approval of owner whose run died: ran
// says whether the call ran.
func (s *Server) Settle(ctx context.Context, id, owner string, ran bool) error {
	if err := answerer(ctx, owner); err != nil {
		return err
	}

	if s.db == nil {
		return ErrNoApproval
	}

	// Only a running approval is in doubt.
	r, found, err := s.row(ctx, id, owner)
	switch {
	case err != nil:
		return err
	case !found || r.lapsed(now()):
		return ErrNoApproval
	case r.State == ai.Waiting:
		return errNotInDoubt
	case r.State != ai.Running:
		return ErrDecided
	}

	// Its run must be past its time, with a margin.
	limit := s.runLimit(s.cat.Load().tools[r.Tool])

	claimed := int64(0)
	if r.Claimed != nil {
		claimed = *r.Claimed
	}

	if now() < claimed+(limit+settleMargin).Milliseconds() {
		return ErrInDoubt
	}

	// Record what the person found; of two settles one wins.
	state, text := ai.Failed, notRanText
	if ran {
		state, text = ai.Done, ranText
	}

	n, err := db.Exec(ctx, s.db, `UPDATE mcp_approvals SET state = $1, result = $2, expires_at = $3 WHERE id = $4 AND server = $5 AND owner = $6 AND state = 'running' AND claimed_at = $7`, string(state), string(errorResult(text)), now()+kept.Milliseconds(), r.ID, s.name, r.Owner, claimed)
	switch {
	case err != nil:
		return err
	case n == 0:
		return ErrDecided
	}

	return nil
}
