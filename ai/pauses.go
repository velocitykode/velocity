package ai

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// store keeps the pauses in app.DB's ai_pauses table.
type store struct {
	d   *db.DB
	ttl time.Duration
	// now is the clock; tests replace it.
	now func() time.Time
	// checked is set once the table was read.
	checked atomic.Bool
}

// check reads every column of the ai_pauses table, once. A turn that can
// pause checks it before any model call: Open sees no tools, so it cannot
// know the app needs the table and have it checked at the server's start.
func (s *store) check(ctx context.Context) error {
	if s.checked.Load() {
		return nil
	}

	err := tablefile.Check(ctx, s.d, "ai: table ai_pauses is missing or lacks a column; run ./app ai table, then ./app db migrate", func(ctx context.Context) error {
		_, err := db.Exec(ctx, s.d, pauseColumns)
		return err
	})
	s.checked.Store(err == nil)

	return err
}

// row is one ai_pauses row. Times are Unix milliseconds, which both
// engines compare exactly.
type row struct {
	ID      string `db:"id"`
	Agent   string `db:"agent"`
	Owner   string `db:"owner"`
	State   State  `db:"state"`
	Body    string `db:"body"`
	Expires int64  `db:"expires_at"`
	Claimed *int64 `db:"claimed_at"`
}

// saved is a pause's body: what the turn needs to go on.
type saved struct {
	// History is the turn so far, ending with the reply that called.
	History []Message `json:"history"`
	// Calls are every call of that reply, in its order.
	Calls []ToolCall `json:"calls"`
	// Waiting are the IDs of the calls that need a decision.
	Waiting []string `json:"waiting"`
	// Refused are the results of calls refused before any ran.
	Refused map[string]ToolResult `json:"refused,omitzero"`
	// Step is the reply's step.
	Step int `json:"step"`
	// Decisions, Outcomes and Results are filled in as the turn resumes.
	Decisions map[string]Decision   `json:"decisions,omitzero"`
	Outcomes  map[string]Outcome    `json:"outcomes,omitzero"`
	Results   map[string]ToolResult `json:"results,omitzero"`
}

// encode returns sv as JSON. Its messages went to the model as JSON before
// each call, and the rest are plain values, so it cannot fail.
func (sv *saved) encode() string {
	b, _ := json.Marshal(sv)

	return string(b)
}

// open returns the IDs of the approved calls whose end is not known: the
// ones Settle answers.
func (sv *saved) open() []string {
	var ids []string
	for _, c := range sv.Calls {
		if o := sv.Outcomes[c.ID]; sv.Decisions[c.ID].Approved && (o == "" || o == Unknown) {
			ids = append(ids, c.ID)
		}
	}

	return ids
}

// toRun returns the IDs of the calls a resume answers: each one waiting
// with no outcome yet, or settled as never run.
func (sv *saved) toRun() []string {
	var ids []string
	for _, c := range sv.Calls {
		if o := sv.Outcomes[c.ID]; slices.Contains(sv.Waiting, c.ID) && (o == "" || o == NotRun) {
			ids = append(ids, c.ID)
		}
	}

	return ids
}

// pause returns r as a Pause.
func (r row) pause(sv *saved) Pause {
	p := Pause{ID: r.ID, Agent: r.Agent, Owner: r.Owner, State: r.State, Expires: time.UnixMilli(r.Expires).UTC()}
	if len(sv.Outcomes) > 0 {
		p.Outcomes = sv.Outcomes
	}

	for _, c := range sv.Calls {
		if slices.Contains(sv.Waiting, c.ID) {
			p.Calls = append(p.Calls, c)
		}
	}

	return p
}

// insert stores a new pause of agent for owner, deleting up to 100 lapsed
// waiting, done or failed rows, so the trim needs no goroutine and bounds
// an insert's extra work, and ending the pause it went on from, all in one
// transaction. It returns the new row.
func (s *store) insert(ctx context.Context, id, agent, owner, from string, sv *saved) (row, error) {
	now := s.now()
	r := row{ID: id, Agent: agent, Owner: owner, State: Waiting, Body: sv.encode(), Expires: now.Add(s.ttl).UnixMilli()}
	err := s.d.Tx(ctx, func(tx *db.Tx) error {
		// A running row's calls may still be going, so it stays; a failed
		// one goes once it lapses, as the others do.
		if _, err := db.Exec(ctx, tx, `DELETE FROM ai_pauses WHERE id IN (SELECT id FROM ai_pauses WHERE state IN ('waiting', 'done', 'failed') AND expires_at < $1 LIMIT 100)`, now.UnixMilli()); err != nil {
			return err
		}

		if _, err := db.Exec(ctx, tx, `INSERT INTO ai_pauses (id, agent, owner, state, body, expires_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`, r.ID, agent, owner, string(Waiting), r.Body, r.Expires, now.UnixMilli()); err != nil {
			return err
		}

		if from != "" {
			_, err := db.Exec(ctx, tx, `UPDATE ai_pauses SET state = 'done' WHERE id = $1 AND state = 'running'`, from)

			return err
		}

		return nil
	})

	return r, err
}

// find returns pause id and its body.
func (s *store) find(ctx context.Context, id string) (row, *saved, error) {
	if err := s.check(ctx); err != nil {
		return row{}, nil, err
	}

	rows, err := db.Query[row](ctx, s.d, `SELECT id, agent, owner, state, body, expires_at, claimed_at FROM ai_pauses WHERE id = $1`, id)
	if err != nil {
		return row{}, nil, err
	}

	if len(rows) == 0 {
		return row{}, nil, ErrNoPause
	}

	sv := &saved{}
	if err := json.Unmarshal([]byte(rows[0].Body), sv); err != nil {
		return row{}, nil, err
	}

	if sv.Outcomes == nil {
		sv.Outcomes = map[string]Outcome{}
	}

	if sv.Results == nil {
		sv.Results = map[string]ToolResult{}
	}

	return rows[0], sv, nil
}

// claim moves r from its state and claim to running with sv's body, the
// compare-and-set that lets one resume of two go on.
func (s *store) claim(ctx context.Context, r *row, sv *saved) error {
	now, old := s.now().UnixMilli(), int64(0)
	if r.Claimed != nil {
		old = *r.Claimed
	}

	n, err := db.Exec(ctx, s.d, `UPDATE ai_pauses SET state = 'running', claimed_at = $1, body = $2 WHERE id = $3 AND state = $4 AND COALESCE(claimed_at, 0) = $5`, now, sv.encode(), r.ID, string(r.State), old)
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrInDoubt
	}

	r.State, r.Claimed = Running, &now

	return nil
}

// errLost is the error of a save whose claim another process took.
var errLost = errors.New("ai: the pause's claim was taken")

// save writes sv to the running row r, matched on its claim.
func (s *store) save(ctx context.Context, r row, sv *saved) error {
	n, err := db.Exec(ctx, s.d, `UPDATE ai_pauses SET body = $1 WHERE id = $2 AND state = 'running' AND claimed_at = $3`, sv.encode(), r.ID, *r.Claimed)
	if err == nil && n == 0 {
		err = errLost
	}

	return err
}

// end moves the running row r to state.
func (s *store) end(ctx context.Context, r row, state State) error {
	_, err := db.Exec(ctx, s.d, `UPDATE ai_pauses SET state = $1 WHERE id = $2 AND state = 'running' AND claimed_at = $3`, string(state), r.ID, *r.Claimed)

	return err
}

// settle writes the settled sv and moves r to failed, matched on its
// claim, so of two settles one wins.
func (s *store) settle(ctx context.Context, r row, sv *saved) error {
	n, err := db.Exec(ctx, s.d, `UPDATE ai_pauses SET state = 'failed', body = $1 WHERE id = $2 AND state = 'running' AND claimed_at = $3`, sv.encode(), r.ID, *r.Claimed)
	if err == nil && n == 0 {
		err = ErrDecided
	}

	return err
}
