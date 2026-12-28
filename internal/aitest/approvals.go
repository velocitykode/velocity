package aitest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/problem"
)

// rig is an app on a database with the ai_pauses table, a client on a
// scripted model, and the tool runs it counts.
type rig struct {
	app   *velocity.App
	c     *ai.Client
	m     *Model
	runs  atomic.Int32
	agent ai.Agent
	evs   chan any
}

// RefundIn is the refund tool's arguments.
type RefundIn struct {
	Order int `json:"order" schema:"min=1"`
}

// newRig returns a rig on the database url opens, the ai_pauses table
// written by ai table and migrated, with fields added.
func newRig(t T, url string, fields map[string]any, as ...Answer) *rig {
	t.Helper()

	// Build the app on the database.
	all := map[string]any{"DBURL": config.NewSecret(url)}
	maps.Copy(all, fields)

	// ai table writes the files from an app of its own, as Run closes it.
	dir := t.TempDir()
	cmd := apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret(url)})
	cmd.Commands(ai.Commands()...)
	old := os.Args
	os.Args = []string{"app", "ai", "table", "--dir", dir}
	err := cmd.Run(t.Context())
	os.Args = old
	if err != nil {
		t.Fatal(err)
	}

	app := apptest.New(t, nil, all)

	if _, err := db.Migrate(t.Context(), app.DB, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}

	// The client, its refund tool gated, and the events.
	r := &rig{app: app, m: NewModel(as...), evs: make(chan any, 256)}
	if r.c, err = ai.NewClient(app, r.m); err != nil {
		t.Fatal(err)
	}

	refund := ai.Func("refund", "Refund an order.", func(ctx context.Context, in RefundIn) (string, error) {
		r.runs.Add(1)
		c, _ := ai.CallOf(ctx)

		return fmt.Sprintf("refunded %d with key %s", in.Order, c.ID), nil
	})
	refund.Approval = func(_ context.Context, c ai.ToolCall) (bool, error) {
		var in RefundIn
		if err := c.Decode(&in); err != nil {
			return false, err
		}

		if in.Order == 666 {
			return false, errors.New("rule broke")
		}

		return in.Order != 1, nil
	}

	note := ai.Tool{Name: "note", Run: func(context.Context, ai.ToolCall) (any, error) { return "noted", nil }}
	r.agent = ai.Agent{Name: "support", Owner: "u1", Tools: []ai.Tool{refund, note}}
	app.Events(
		event.After(func(_ context.Context, e ai.Finished) { r.evs <- e }),
		event.After(func(_ context.Context, e ai.InDoubt) { r.evs <- e }),
	)

	return r
}

// next waits for the next event of type T.
func next[T any](t testing.TB, ch chan any) T {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e := <-ch:
			if v, ok := e.(T); ok {
				return v
			}
		case <-timeout:
			var zero T
			t.Fatalf("no %T", zero)
		}
	}
}

// state returns pause id's state as stored.
func (r *rig) state(t testing.TB, id string) ai.State {
	t.Helper()
	p, err := r.c.Pause(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	return p.State
}

// pause runs a on r's client and returns its result, which must pause.
func (r *rig) pause(t T, a ai.Agent) *ai.Result[string] {
	t.Helper()
	res, err := ai.Run[string](t.Context(), r.c, a, ai.User("x"))
	if err != nil || res.Pause == nil {
		t.Fatalf("run = %+v, %v; want a pause", res, err)
	}

	return res
}

// approve is one approval of id.
func approve(id string) map[string]ai.Decision { return map[string]ai.Decision{id: {Approved: true}} }

// approveAll approves every call of p.
func approveAll(p *ai.Pause) map[string]ai.Decision {
	ds := map[string]ai.Decision{}
	for _, c := range p.Calls {
		ds[c.ID] = ai.Decision{Approved: true}
	}

	return ds
}

// clock moves ai's clock by d for the rest of the test.
func clock(t T, d time.Duration) {
	old := aihook.Now
	aihook.Now = func() time.Time { return time.Now().Add(d) }
	t.Cleanup(func() { aihook.Now = old })
}

// T is the part of *testing.T the suite uses, so the suite's own tests can
// record its failures.
type T interface {
	testing.TB

	// Run runs f as a subtest named name.
	Run(name string, f func(t T)) bool
}

// Approvals runs the approval suite on the database url gives.
func Approvals(t *testing.T, url func(t *testing.T) string) {
	for name, run := range Tests() {
		t.Run(name, func(t *testing.T) {
			// The suite hands url only the tt it was given.
			run(tt{t}, func(t T) string { return url(t.(tt).T) })
		})
	}
}

// Tests returns the approval suite's tests by name, each on the database
// url gives.
func Tests() map[string]func(t T, url func(t T) string) {
	return map[string]func(t T, url func(t T) string){
		"PauseResume":   testPauseResume,
		"Deny":          testDeny,
		"Decisions":     testDecisions,
		"NotYours":      testNotYours,
		"Race":          testRace,
		"Unknown":       testUnknown,
		"Doubt":         testDoubt,
		"FailedAfter":   testFailedAfter,
		"LapsedFailed":  testLapsedFailed,
		"PauseAgain":    testPauseAgain,
		"Trim":          testTrim,
		"LostSave":      testLostSave,
		"Gate":          testGate,
		"Table":         testTable,
		"StreamStopped": testStreamStopped,
		"StoreFails":    testStoreFails,
	}
}

// tt is a *testing.T as a T.
type tt struct{ *testing.T }

// Run runs f as a subtest named name.
func (t tt) Run(name string, f func(t T)) bool {
	return t.T.Run(name, func(t *testing.T) { f(tt{t}) })
}

// testPauseResume pauses before a gated call, shows the pause, resumes it
// with an approval that runs the call once, and refuses a second resume.
func testPauseResume(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`, "note", `{}`, "note", `{bad`), Text("Refunded."))
	res, err := ai.Run[string](t.Context(), r.c, r.agent, ai.User("refund 9"))
	if err != nil || res.Pause == nil || res.Stop != ai.StopPaused || r.runs.Load() != 0 || len(res.Pause.Calls) != 2 || res.Pause.Calls[1].Name != "note" || res.Pause.Owner != "u1" {
		t.Fatalf("paused = %+v, %v", res, err)
	}

	if f := next[ai.Finished](t, r.evs); f.Stop != ai.StopPaused || f.Pause != res.Pause.ID {
		t.Fatalf("finished = %+v", f)
	}

	p, err := r.c.Pause(t.Context(), res.Pause.ID)
	if err != nil || p.Agent != "support" || p.State != ai.Waiting || p.Calls[0].Name != "refund" || p.Outcomes != nil || !p.Expires.After(time.Now().Add(167*time.Hour)) {
		t.Fatalf("pause = %+v, %v", p, err)
	}

	// The approval runs the call once, with its stored ID as the key.
	id := res.Pause.Calls[0].ID
	res2, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approveAll(res.Pause))
	if err != nil || res2.Output != "Refunded." || r.runs.Load() != 1 || res2.Pause != nil {
		t.Fatalf("resumed = %+v, %v", res2, err)
	}

	results := res2.Messages[2].Results
	if len(results) != 3 || results[0].Content != `"refunded 9 with key `+id+`"` || results[1].Content != `"noted"` || !results[2].Error {
		t.Fatalf("results = %+v", results)
	}

	if f := next[ai.Finished](t, r.evs); f.Resumed != res.Pause.ID || f.Error != "" {
		t.Fatalf("resumed finished = %+v", f)
	}

	if s := r.state(t, res.Pause.ID); s != ai.Done {
		t.Fatalf("state = %s", s)
	}

	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approveAll(res.Pause)); !errors.Is(err, ai.ErrDecided) || !errors.Is(err, problem.Conflict) {
		t.Fatalf("second = %v", err)
	}
}

// testDeny denies a call: the model reads the reason, and nothing runs.
func testDeny(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`), Text("ok"))
	res := r.pause(t, r.agent)
	id := res.Pause.Calls[0].ID
	res2, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, map[string]ai.Decision{id: {Reason: "Past 30 days."}})
	if err != nil || r.runs.Load() != 0 || res2.Messages[2].Results[0].Content != "Past 30 days." || !res2.Messages[2].Results[0].Error {
		t.Fatalf("denied = %+v, %v", res2, err)
	}

	p, _ := r.c.Pause(t.Context(), res.Pause.ID)
	if p.Outcomes[id] != ai.Denied {
		t.Fatalf("outcomes = %v", p.Outcomes)
	}
}

// testDecisions refuses decisions that do not match, changing nothing.
func testDecisions(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`))
	res := r.pause(t, r.agent)
	id := res.Pause.Calls[0].ID
	for _, ds := range []map[string]ai.Decision{
		{},
		{id: {Approved: true}, "other\nid": {Approved: true}},
		{id: {Approved: true, Reason: "why"}},
		{id: {Reason: strings.Repeat("x", 1025)}},
	} {
		_, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, ds)
		de, ok := errors.AsType[*ai.DecisionError](err)
		if !ok || !errors.Is(err, problem.Invalid) || len(de.Calls) == 0 || strings.Contains(err.Error(), "\n") {
			t.Fatalf("decisions %v = %v", ds, err)
		}
	}

	if r.runs.Load() != 0 || r.state(t, res.Pause.ID) != ai.Waiting {
		t.Fatal("a bad decision changed the pause")
	}
}

// testNotYours finds no pause for another owner, another agent, an
// unknown ID, or once it lapsed.
func testNotYours(t T, url func(T) string) {
	r := newRig(t, url(t), map[string]any{"AIPauseTTL": time.Hour}, Calls("refund", `{"order":9}`))
	res := r.pause(t, r.agent)
	ds := approve(res.Pause.Calls[0].ID)
	other, agent := r.agent, r.agent
	other.Owner, agent.Name = "u2", "billing"
	for _, a := range []ai.Agent{other, agent} {
		if _, err := ai.Resume[string](t.Context(), r.c, a, res.Pause.ID, ds); !errors.Is(err, ai.ErrNoPause) {
			t.Fatalf("agent %+v = %v", a, err)
		}
	}

	if _, err := r.c.Pause(t.Context(), "nope"); !errors.Is(err, ai.ErrNoPause) {
		t.Fatalf("unknown = %v", err)
	}

	clock(t, 2*time.Hour)
	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, ds); !errors.Is(err, ai.ErrNoPause) || !errors.Is(err, problem.NotFound) {
		t.Fatalf("lapsed = %v", err)
	}
}

// testRace resumes one pause twice at once: the call runs once.
func testRace(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`), Text("a"), Text("b"))
	res := r.pause(t, r.agent)
	ds := approve(res.Pause.Calls[0].ID)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() { _, errs[i] = ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, ds) })
	}

	wg.Wait()
	if r.runs.Load() != 1 || (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("runs %d, errs %v", r.runs.Load(), errs)
	}

	for _, err := range errs {
		if err != nil && !errors.Is(err, ai.ErrDecided) && !errors.Is(err, ai.ErrInDoubt) {
			t.Fatalf("loser = %v", err)
		}
	}
}

// testUnknown resumes a call that times out: its outcome is unknown, and
// the model is told it may have run.
func testUnknown(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("slow", `{}`), Text("ok"))
	slow := ai.Tool{Name: "slow", Approval: ai.Always, Timeout: time.Millisecond, Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	a := r.agent
	a.Tools = []ai.Tool{slow}
	res := r.pause(t, a)
	id := res.Pause.Calls[0].ID
	res2, err := ai.Resume[string](t.Context(), r.c, a, res.Pause.ID, approve(id))
	if err != nil || !strings.Contains(res2.Messages[2].Results[0].Content, "may have run") {
		t.Fatalf("unknown = %+v, %v", res2, err)
	}

	if p, _ := r.c.Pause(t.Context(), res.Pause.ID); p.Outcomes[id] != ai.Unknown {
		t.Fatalf("outcomes = %v", p.Outcomes)
	}
}

// testDoubt loses the save after a call ran, as a process that died
// would: a resume is refused in doubt, Settle waits out the resume's time,
// takes an answer for each open call, and a resume then runs only the
// calls settled as not run. A denied call is never open.
func testDoubt(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`, "refund", `{"order":8}`, "refund", `{"order":7}`, "note", `{bad`), Text("ok"))
	res := r.pause(t, r.agent)
	a, b, c := res.Pause.Calls[0].ID, res.Pause.Calls[1].ID, res.Pause.Calls[2].ID
	refuse(t, r.app.DB, "save")
	ds := map[string]ai.Decision{a: {Approved: true}, b: {Approved: true}, c: {Reason: "no"}}
	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, ds); err == nil || r.runs.Load() != 1 {
		t.Fatalf("lost save = %v, runs %d", err, r.runs.Load())
	}

	drop := func() error {
		if r.app.DB.Engine() == db.Postgres {
			_, err := db.Exec(t.Context(), r.app.DB, `DROP TRIGGER ai_refuse ON ai_pauses`)
			return err
		}

		_, err := db.Exec(t.Context(), r.app.DB, `DROP TRIGGER ai_refuse`)

		return err
	}
	if err := drop(); err != nil {
		t.Fatal(err)
	}

	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, nil); !errors.Is(err, ai.ErrInDoubt) {
		t.Fatalf("in doubt = %v", err)
	}

	if d := next[ai.InDoubt](t, r.evs); d.Pause != res.Pause.ID || len(d.Tools) != 1 || d.Tools[0] != "refund" || d.Owner != "u1" {
		t.Fatalf("in doubt event = %+v", d)
	}

	// Too soon, then the wrong answers, then the right ones.
	if err := r.c.Settle(t.Context(), res.Pause.ID, map[string]bool{a: true, b: false}); !errors.Is(err, ai.ErrStillRunning) {
		t.Fatalf("too soon = %v", err)
	}

	clock(t, 7*time.Minute)
	for _, wrong := range []map[string]bool{{a: true}, {a: true, b: false, c: false}} {
		if err := r.c.Settle(t.Context(), res.Pause.ID, wrong); !errors.As(err, new(*ai.DecisionError)) {
			t.Fatalf("wrong answers %v = %v", wrong, err)
		}
	}

	if err := r.c.Settle(t.Context(), res.Pause.ID, map[string]bool{a: true, b: false}); err != nil {
		t.Fatal(err)
	}

	if err := r.c.Settle(t.Context(), res.Pause.ID, map[string]bool{a: true, b: false}); !errors.As(err, new(*ai.DecisionError)) {
		t.Fatalf("settle twice = %v", err)
	}

	// a ran, its result not kept; b runs now; c stays denied.
	res2, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, nil)
	if err != nil {
		t.Fatal(err)
	}

	got := res2.Messages[2].Results
	if r.runs.Load() != 2 || !strings.Contains(got[0].Content, "not kept") || !strings.Contains(got[1].Content, "refunded 8") || got[2].Content != "no" || !got[3].Error {
		t.Fatalf("after settle = %+v, runs %d", got, r.runs.Load())
	}
}

// setBody gives pause id one approved call, c, of outcome, "" for none,
// in state, claimed at 1.
func setBody(t T, r *rig, id, state, outcome string) {
	t.Helper()
	body := `{"history":[],"calls":[{"id":"c","name":"refund","input":{"order":9}}],"waiting":["c"],"step":1,"decisions":{"c":{"approved":true}}` + map[bool]string{true: "", false: `,"outcomes":{"c":` + outcome + `}`}[outcome == ""] + `}`
	if _, err := db.Exec(t.Context(), r.app.DB, `UPDATE ai_pauses SET state = $1, body = $2, claimed_at = 1 WHERE id = $3`, state, body, id); err != nil {
		t.Fatal(err)
	}
}

// testLapsedFailed checks that a failed pause whose calls may still run
// lapses, while one whose calls all ended goes on.
func testLapsedFailed(t T, url func(T) string) {
	r := newRig(t, url(t), map[string]any{"AIPauseTTL": time.Hour}, Calls("refund", `{"order":9}`), Answer{Err: errors.New("down")}, Text("ok"))
	res := r.pause(t, r.agent)
	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approveAll(res.Pause)); err == nil {
		t.Fatal("resume passed")
	}

	// Every call ended: it goes on after its time.
	clock(t, 2*time.Hour)
	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, nil); err != nil {
		t.Fatalf("ended calls = %v", err)
	}

	// A call settled as not run lapses with the pause.
	clock(t, 0)
	r = newRig(t, url(t), map[string]any{"AIPauseTTL": time.Hour}, Calls("refund", `{"order":9}`))
	res = r.pause(t, r.agent)
	setBody(t, r, res.Pause.ID, "failed", `"not_run"`)
	clock(t, 2*time.Hour)
	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, nil); !errors.Is(err, ai.ErrNoPause) {
		t.Fatalf("lapsed failed = %v", err)
	}
}

// testFailedAfter fails the model after the resumed calls: the pause is
// failed, a resume with decisions is refused, and one with none goes on
// without running a call again.
func testFailedAfter(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`), Answer{Err: errors.New("provider down")}, Text("ok"))
	res := r.pause(t, r.agent)
	ds := approve(res.Pause.Calls[0].ID)
	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, ds); err == nil || r.state(t, res.Pause.ID) != ai.Failed {
		t.Fatalf("failed after = %v", err)
	}

	if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, ds); !errors.Is(err, ai.ErrDecided) {
		t.Fatalf("decisions again = %v", err)
	}

	res2, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, nil)
	if err != nil || res2.Output != "ok" || r.runs.Load() != 1 || r.state(t, res.Pause.ID) != ai.Done {
		t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
	}
}

// testPauseAgain resumes a turn that pauses once more: the new pause
// waits, and the first is done.
func testPauseAgain(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`), Calls("refund", `{"order":8}`))
	res := r.pause(t, r.agent)
	res2, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approve(res.Pause.Calls[0].ID))
	if err != nil || res2.Pause == nil || res2.Pause.ID == res.Pause.ID || r.state(t, res.Pause.ID) != ai.Done || r.state(t, res2.Pause.ID) != ai.Waiting {
		t.Fatalf("again = %+v, %v", res2, err)
	}
}

// testTrim deletes lapsed waiting, done and failed rows on the next pause,
// never running ones, whose calls may still be going.
func testTrim(t T, url func(T) string) {
	r := newRig(t, url(t), nil)
	for i, state := range []string{"waiting", "done", "running", "failed"} {
		if _, err := db.Exec(t.Context(), r.app.DB, `INSERT INTO ai_pauses (id, agent, owner, state, body, expires_at, created_at) VALUES ($1, 'support', 'u1', $2, '{}', 1, 1)`, fmt.Sprint("old", i), state); err != nil {
			t.Fatal(err)
		}
	}

	r.m.Add(Calls("refund", `{"order":9}`))
	if _, err := ai.Run[string](t.Context(), r.c, r.agent, ai.User("x")); err != nil {
		t.Fatal(err)
	}

	type left struct {
		ID string `db:"id"`
	}
	rows, err := db.Query[left](t.Context(), r.app.DB, `SELECT id FROM ai_pauses WHERE id LIKE 'old%' ORDER BY id`)
	if err != nil || len(rows) != 1 || rows[0].ID != "old2" {
		t.Fatalf("left = %+v, %v", rows, err)
	}

	// The table refuses a pause without an owner.
	if _, err := db.Exec(t.Context(), r.app.DB, `INSERT INTO ai_pauses (id, agent, owner, state, body, expires_at, created_at) VALUES ('x', 'a', '', 'waiting', '{}', 1, 1)`); !errors.Is(err, db.ErrCheck) {
		t.Fatalf("no owner = %v", err)
	}
}

// testLostSave loses the claim during a call: the pause stays running,
// for a person to settle.
func testLostSave(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("steal", `{}`), Text("ok"))
	steal := ai.Tool{Name: "steal", Approval: ai.Always, Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		_, err := db.Exec(ctx, r.app.DB, `UPDATE ai_pauses SET claimed_at = 0`)
		return 1, err
	}}
	a := r.agent
	a.Tools = []ai.Tool{steal}
	res := r.pause(t, a)
	if _, err := ai.Resume[string](t.Context(), r.c, a, res.Pause.ID, approve(res.Pause.Calls[0].ID)); err == nil || r.state(t, res.Pause.ID) != ai.Running {
		t.Fatalf("lost save = %v, state %s", err, r.state(t, res.Pause.ID))
	}
}

// testGate checks a rule that says no, a call whose arguments do not
// check, and a rule that fails.
func testGate(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":1}`, "refund", `{"order":0}`), Text("ok"), Calls("refund", `{"order":666}`))
	res, err := ai.Run[string](t.Context(), r.c, r.agent, ai.User("x"))
	if err != nil || res.Pause != nil || r.runs.Load() != 1 || !res.Messages[2].Results[1].Error {
		t.Fatalf("not gated = %+v, %v", res, err)
	}

	if _, err := ai.Run[string](t.Context(), r.c, r.agent, ai.User("x")); err == nil || err.Error() != "rule broke" {
		t.Fatalf("rule error = %v", err)
	}
}

// testTable writes the files once, then finds them there, and refuses a
// table of the app's own.
func testTable(t T, url func(T) string) {
	u := url(t)
	newRig(t, u, nil)
	run := func(app *velocity.App, dir string) error {
		old := os.Args
		defer func() { os.Args = old }()
		os.Args = []string{"app", "ai", "table", "--dir", dir}

		return app.Run(t.Context())
	}

	// A second run finds the table ai made, and writes into a new folder.
	again := apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret(u)})
	again.Commands(ai.Commands()...)
	dir := t.TempDir()
	if err := run(again, dir); err != nil {
		t.Fatal(err)
	}

	again = apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret(u)})
	again.Commands(ai.Commands()...)
	if err := run(again, dir); err != nil {
		t.Fatal(err)
	}

	other := apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret(url(t))})
	other.Commands(ai.Commands()...)
	if _, err := db.Exec(t.Context(), other.DB, `CREATE TABLE ai_pauses (x integer)`); err != nil {
		t.Fatal(err)
	}

	if err := run(other, t.TempDir()); err == nil || !strings.Contains(err.Error(), "ai did not make") {
		t.Fatalf("clash = %v", err)
	}
}

// testStreamStopped leaves a stream at its approval event, and a resumed
// stream at its first result.
func testStreamStopped(t T, url func(T) string) {
	r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`), Text("ok"))
	s := ai.Stream[string](t.Context(), r.c, r.agent, ai.User("x"))
	var id string
	for e := range s.Events() {
		if e.Kind == ai.KindApproval {
			id = e.Pause.ID
			break
		}
	}

	p, err := r.c.Pause(t.Context(), id)
	if err != nil || p.State != ai.Waiting {
		t.Fatalf("pause = %+v, %v", p, err)
	}

	rs, err := ai.Resume[string](t.Context(), r.c, r.agent, id, approve(p.Calls[0].ID))
	if err != nil || rs.Output != "ok" {
		t.Fatalf("resume = %+v, %v", rs, err)
	}
}

// refuse makes the database refuse what kind names: insert, delete,
// claim, save or settle; skipclaim and skipsettle change no row instead,
// as a lost race does.
func refuse(t testing.TB, d *db.DB, kind string) {
	t.Helper()
	ctx := t.Context()
	var err error
	if d.Engine() == db.Postgres {
		if _, err = db.Exec(ctx, d, `CREATE OR REPLACE FUNCTION ai_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`); err != nil {
			t.Fatal(err)
		}

		if _, err = db.Exec(ctx, d, `CREATE OR REPLACE FUNCTION ai_skip() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`); err != nil {
			t.Fatal(err)
		}

		if _, err = db.Exec(ctx, d, `CREATE OR REPLACE FUNCTION ai_garble() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.body := 'x'; RETURN NEW; END $$`); err != nil {
			t.Fatal(err)
		}

		switch kind {
		case "garble":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses FOR EACH ROW WHEN (NEW.state = 'running' AND OLD.state <> 'running') EXECUTE FUNCTION ai_garble()`)
		case "skipclaim":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses FOR EACH ROW WHEN (NEW.state = 'running' AND OLD.state <> 'running') EXECUTE FUNCTION ai_skip()`)
		case "skipsettle":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses FOR EACH ROW WHEN (NEW.state = 'failed') EXECUTE FUNCTION ai_skip()`)
		case "insert":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE INSERT ON ai_pauses FOR EACH ROW EXECUTE FUNCTION ai_refuse()`)
		case "delete":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE DELETE ON ai_pauses FOR EACH ROW EXECUTE FUNCTION ai_refuse()`)
		case "claim":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses FOR EACH ROW WHEN (NEW.state = 'running' AND OLD.state <> 'running') EXECUTE FUNCTION ai_refuse()`)
		case "save":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses FOR EACH ROW WHEN (OLD.state = 'running' AND NEW.state = 'running' AND NEW.body <> OLD.body) EXECUTE FUNCTION ai_refuse()`)
		default:
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses FOR EACH ROW WHEN (NEW.state = 'failed') EXECUTE FUNCTION ai_refuse()`)
		}
	} else {
		switch kind {
		case "garble":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse AFTER UPDATE ON ai_pauses WHEN NEW.state = 'running' AND OLD.state <> 'running' BEGIN UPDATE ai_pauses SET body = 'x' WHERE id = NEW.id; END`)
		case "skipclaim":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses WHEN NEW.state = 'running' AND OLD.state <> 'running' BEGIN SELECT RAISE(IGNORE); END`)
		case "skipsettle":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses WHEN NEW.state = 'failed' BEGIN SELECT RAISE(IGNORE); END`)
		case "insert":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE INSERT ON ai_pauses BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		case "delete":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE DELETE ON ai_pauses BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		case "claim":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses WHEN NEW.state = 'running' AND OLD.state <> 'running' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		case "save":
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses WHEN OLD.state = 'running' AND NEW.state = 'running' AND NEW.body <> OLD.body BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		default:
			_, err = db.Exec(ctx, d, `CREATE TRIGGER ai_refuse BEFORE UPDATE ON ai_pauses WHEN NEW.state = 'failed' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		}
	}

	if err != nil {
		t.Fatal(err)
	}
}

// testStoreFails checks each way the database can fail a pause, a resume
// or a settle.
func testStoreFails(t T, url func(T) string) {
	paused := func(t T) (*rig, *ai.Result[string]) {
		r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`), Text("ok"))

		return r, r.pause(t, r.agent)
	}

	t.Run("insert", func(t T) {
		r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`))
		refuse(t, r.app.DB, "insert")
		if res, err := ai.Run[string](t.Context(), r.c, r.agent, ai.User("x")); err == nil || res != nil && res.Pause != nil {
			t.Fatalf("insert = %+v, %v", res, err)
		}
	})

	t.Run("delete", func(t T) {
		r := newRig(t, url(t), nil, Calls("refund", `{"order":9}`))
		if _, err := db.Exec(t.Context(), r.app.DB, `INSERT INTO ai_pauses (id, agent, owner, state, body, expires_at, created_at) VALUES ('old', 'a', 'u', 'waiting', '{}', 1, 1)`); err != nil {
			t.Fatal(err)
		}

		refuse(t, r.app.DB, "delete")
		if _, err := ai.Run[string](t.Context(), r.c, r.agent, ai.User("x")); err == nil {
			t.Fatal("trim passed")
		}
	})

	t.Run("claim", func(t T) {
		r, res := paused(t)
		refuse(t, r.app.DB, "claim")
		if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approve(res.Pause.Calls[0].ID)); err == nil || errors.Is(err, ai.ErrInDoubt) || r.runs.Load() != 0 {
			t.Fatalf("claim = %v", err)
		}
	})

	t.Run("unread claim", func(t T) {
		r, res := paused(t)
		refuse(t, r.app.DB, "garble")
		if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approve(res.Pause.Calls[0].ID)); err == nil || r.runs.Load() != 0 {
			t.Fatalf("unread claim = %v", err)
		}
	})

	t.Run("lost claim", func(t T) {
		r, res := paused(t)
		refuse(t, r.app.DB, "skipclaim")
		if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approve(res.Pause.Calls[0].ID)); !errors.Is(err, ai.ErrInDoubt) || r.runs.Load() != 0 {
			t.Fatalf("lost claim = %v", err)
		}

		if _, err := ai.Resume[string](t.Context(), r.c, r.agent, "nope", nil); !errors.Is(err, ai.ErrNoPause) {
			t.Fatalf("unknown = %v", err)
		}
	})

	t.Run("lost settle", func(t T) {
		r, res := paused(t)
		setBody(t, r, res.Pause.ID, "running", "")
		refuse(t, r.app.DB, "skipsettle")
		if err := r.c.Settle(t.Context(), res.Pause.ID, map[string]bool{"c": false}); !errors.Is(err, ai.ErrDecided) {
			t.Fatalf("lost settle = %v", err)
		}
	})

	t.Run("save", func(t T) {
		r, res := paused(t)
		refuse(t, r.app.DB, "save")
		if _, err := ai.Resume[string](t.Context(), r.c, r.agent, res.Pause.ID, approve(res.Pause.Calls[0].ID)); err == nil || r.state(t, res.Pause.ID) != ai.Running {
			t.Fatalf("save = %v", err)
		}
	})

	t.Run("settle", func(t T) {
		r, res := paused(t)
		setBody(t, r, res.Pause.ID, "running", "")
		refuse(t, r.app.DB, "settle")
		if err := r.c.Settle(t.Context(), res.Pause.ID, map[string]bool{"c": false}); err == nil || errors.As(err, new(*ai.DecisionError)) {
			t.Fatalf("settle = %v", err)
		}

		if err := r.c.Settle(t.Context(), "nope", nil); !errors.Is(err, ai.ErrNoPause) {
			t.Fatalf("unknown = %v", err)
		}
	})

	t.Run("find", func(t T) {
		r, res := paused(t)
		if _, err := db.Exec(t.Context(), r.app.DB, `UPDATE ai_pauses SET body = '{bad' WHERE id = $1`, res.Pause.ID); err != nil {
			t.Fatal(err)
		}

		if _, err := r.c.Pause(t.Context(), res.Pause.ID); err == nil || errors.Is(err, ai.ErrNoPause) {
			t.Fatalf("bad body = %v", err)
		}

		if _, err := db.Exec(t.Context(), r.app.DB, `DROP TABLE ai_pauses`); err != nil {
			t.Fatal(err)
		}

		if _, err := r.c.Pause(t.Context(), res.Pause.ID); err == nil || errors.Is(err, ai.ErrNoPause) {
			t.Fatalf("no table = %v", err)
		}
	})
}
