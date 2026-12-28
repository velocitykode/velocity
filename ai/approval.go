package ai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.vel.build/velocity/problem"
)

// Pause is a turn stopped before tool calls that need a person's approval,
// stored in the ai_pauses table.
type Pause struct {
	ID    string `json:"id"`
	Agent string `json:"agent"`
	Owner string `json:"owner"`
	// Calls are the calls that wait for a decision.
	Calls []ToolCall `json:"calls"`
	State State      `json:"state"`
	// Outcomes are what happened to each resumed call, by call ID.
	Outcomes map[string]Outcome `json:"outcomes,omitzero"`
	// Expires is when a waiting pause lapses.
	Expires time.Time `json:"expires"`
}

// State is where a pause is in its life.
type State string

// The states.
const (
	Waiting State = "waiting" // takes decisions
	Running State = "running" // being resumed, or in doubt if its process died
	Done    State = "done"    // resumed and finished
	Failed  State = "failed"  // the turn failed after its calls; Resume with nil goes on
)

// Outcome is what happened to one resumed call.
type Outcome string

// The outcomes.
const (
	Ran     Outcome = "ran"     // the tool returned, with or without an error
	Denied  Outcome = "denied"  // a person refused it
	Unknown Outcome = "unknown" // it timed out or panicked: it may have acted
	NotRun  Outcome = "not_run" // settled as never run; Resume runs it
)

// Decision is a person's answer to one paused call.
type Decision struct {
	// Approved runs the call; false sends Reason to the model instead.
	Approved bool `json:"approved"`
	// Reason is what the model reads when the call is denied.
	Reason string `json:"reason,omitzero"`
}

// maxReason bounds a denial's reason: the model reads it on every later
// step.
const maxReason = 1024

// The errors of approvals.
var (
	// ErrNoPause means no pause has that ID, agent and owner, or it lapsed.
	ErrNoPause = problem.New(problem.NotFound, "ai: no such pause")
	// ErrDecided means the pause was already resumed.
	ErrDecided = problem.New(problem.Conflict, "ai: pause already resumed")
	// ErrInDoubt means the pause is being resumed, or its resume died.
	ErrInDoubt = problem.New(problem.Conflict, "ai: pause is running or in doubt")
	// ErrStillRunning means Settle came while a resume may still be live.
	ErrStillRunning = problem.New(problem.Conflict, "ai: resume may still be running")
	// ErrNoStore means approvals need app.DB and its ai_pauses table.
	ErrNoStore = errors.New("ai: tool approval needs the app's database")
	// ErrNoOwner means a turn with an Approval rule has no Agent.Owner.
	ErrNoOwner = errors.New("ai: tool approval needs Agent.Owner")
	// ErrNestedApproval means a run inside a tool has a tool with an
	// Approval rule; only the outer turn can pause.
	ErrNestedApproval = errors.New("ai: a nested run cannot pause for approval")
)

// DecisionError names each decision that does not match the pause. It
// unwraps to problem.Invalid, so web answers 422.
type DecisionError struct {
	// Calls maps a call ID to what is wrong.
	Calls map[string]string
}

// Error lists the call IDs and what is wrong with each.
func (e *DecisionError) Error() string {
	var b strings.Builder
	b.WriteString("ai: decisions do not match the pause:")
	for _, id := range slices.Sorted(maps.Keys(e.Calls)) {
		fmt.Fprintf(&b, " %s: %s;", id, e.Calls[id])
	}

	return strings.TrimSuffix(b.String(), ";")
}

// Unwrap returns problem.Invalid.
func (e *DecisionError) Unwrap() error { return problem.Invalid }

// maxKey bounds a call ID a DecisionError repeats from a request, and
// maxExtra how many such IDs it names.
const (
	maxKey   = 64
	maxExtra = 8
)

// checkDecisions returns a DecisionError unless ds holds one decision for
// each of the waiting calls and nothing else, no reason on an approval, and
// no reason over maxReason bytes.
func checkDecisions(waiting []string, ds map[string]Decision) error {
	bad := map[string]string{}
	for _, id := range waiting {
		d, ok := ds[id]
		switch {
		case !ok:
			bad[id] = "needs a decision"
		case d.Approved && d.Reason != "":
			bad[id] = "an approval takes no reason"
		case len(d.Reason) > maxReason:
			bad[id] = fmt.Sprintf("the reason is over %d bytes", maxReason)
		}
	}

	// Name at most maxExtra calls that are not of the pause, in order, and
	// count the rest in one entry.
	extra := 0
	for _, id := range slices.Sorted(maps.Keys(ds)) {
		if slices.Contains(waiting, id) {
			continue
		}

		if extra++; extra <= maxExtra {
			bad[clean(id[:min(len(id), maxKey)])] = "is not a call of this pause"
		}
	}

	if extra > maxExtra {
		bad[fmt.Sprintf("%d others", extra-maxExtra)] = "are not calls of this pause"
	}

	if len(bad) > 0 {
		return &DecisionError{Calls: bad}
	}

	return nil
}

// Always makes every call of a tool wait for approval.
func Always(context.Context, ToolCall) (bool, error) { return true, nil }

// Resume carries on a's turn that made pause id, with one decision per
// paused call keyed by call ID. a's Name and Owner must match the pause's;
// an approved call runs at most once, and on a failed pause nil ds runs
// none again.
func Resume[T any](ctx context.Context, c *Client, a Agent, id string, ds map[string]Decision) (*Result[T], error) {
	s := Stream[T](ctx, c, a)
	s.resume = &resumption{id: id, ds: ds}

	return s.Result()
}

// Pause returns pause id, to show its calls to an approver. It does not
// check who asks: authorize on p.Owner first.
func (c *Client) Pause(ctx context.Context, id string) (Pause, error) {
	if c.store == nil {
		return Pause{}, ErrNoStore
	}

	r, sv, err := c.store.find(ctx, id)
	if err != nil {
		return Pause{}, err
	}

	return r.pause(sv), nil
}

// settleMargin is how long past a claim and AITimeout Settle waits, for
// the clocks of two servers to differ: a chosen bound, not measured.
const settleMargin = time.Minute

// Settle marks a running pause whose resume died as failed, with ran
// saying by call ID whether each call without an outcome ran. It does not
// check who asks: authorize first.
func (c *Client) Settle(ctx context.Context, id string, ran map[string]bool) error {
	if c.store == nil {
		return ErrNoStore
	}

	// Only a running pause whose resume can no longer be live is in doubt.
	r, sv, err := c.store.find(ctx, id)
	if err != nil {
		return err
	}

	if r.State != Running {
		return &DecisionError{Calls: map[string]string{clean(id): "the pause is " + string(r.State) + ", not in doubt"}}
	}

	if c.store.now().Before(time.UnixMilli(*r.Claimed).Add(c.cfg.Timeout + settleMargin)) {
		return ErrStillRunning
	}

	// Each call without a known end needs an answer, and nothing else.
	open := sv.open()
	bad := map[string]string{}
	for _, id := range open {
		if _, ok := ran[id]; !ok {
			bad[id] = "needs an answer"
		}
	}

	for id := range ran {
		if !slices.Contains(open, id) {
			bad[clean(id[:min(len(id), maxKey)])] = "is not a call in doubt"
		}
	}

	if len(bad) > 0 {
		return &DecisionError{Calls: bad}
	}

	// Record the answers; a settle that lost the race changes nothing.
	for id, did := range ran {
		sv.Outcomes[id] = NotRun
		if did {
			sv.Outcomes[id] = Ran
		}
	}

	return c.store.settle(ctx, r, sv)
}
