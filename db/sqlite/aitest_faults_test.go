package sqlite_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/aitest"
)

// aiRecorder is an aitest.T that keeps what the suite reports instead of
// failing, and ends the goroutine on a Fatal as testing does.
type aiRecorder struct {
	*testing.T
	log *hookLog
}

// Helper does nothing.
func (r aiRecorder) Helper() {}

// Error keeps the message.
func (r aiRecorder) Error(args ...any) { r.log.keep(fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r aiRecorder) Errorf(format string, args ...any) { r.log.keep(fmt.Sprintf(format, args...)) }

// Fatal keeps the message and ends the goroutine.
func (r aiRecorder) Fatal(args ...any) {
	r.log.keep(fmt.Sprint(args...))
	r.T.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r aiRecorder) Fatalf(format string, args ...any) {
	r.log.keep(fmt.Sprintf(format, args...))
	r.T.SkipNow()
}

// Run runs f as a subtest with a recorder that shares the messages.
func (r aiRecorder) Run(name string, f func(t aitest.T)) bool {
	return r.T.Run(name, func(t *testing.T) { f(aiRecorder{T: t, log: r.log}) })
}

// aiURL names a new faulty database file of t's.
func aiURL(t aitest.T) string { return faultyURL(t) }

// aiRun runs the approval suite's test name on faulty databases with
// rule, and returns what it reported, the check that reported first, and
// how many calls it made.
func aiRun(t *testing.T, name string, r rule) ([]string, string, int) {
	t.Helper()

	// Each database the test opens goes through the same faults.
	f := &suiteFaults{engine: db.SQLite}
	f.rule.Store(&r)
	log := &hookLog{}
	t.Run(name, func(t *testing.T) {
		current.Store(f)
		aitest.Tests()[name](aiRecorder{T: t, log: log}, aiURL)
	})

	return log.all(), log.first(), int(f.n.Load())
}

// TestApprovalSuiteNotices checks, for each test of the approval suite,
// that it passes on a sound database, and that each call failing is first
// noticed by the check recorded for it in approvalSweep.
func TestApprovalSuiteNotices(t *testing.T) {
	var record []string
	for _, name := range slices.Sorted(maps.Keys(aitest.Tests())) {
		// A sound database passes.
		got, _, n := aiRun(t, name, pass)
		if len(got) != 0 {
			t.Errorf("%s on a sound database: %q", name, got)
			continue
		}

		// Fail each call in turn and keep the check that noticed first.
		noticed := 0
		for k := range n {
			got, first, _ := aiRun(t, name, failAt(k+1))
			if len(got) != 0 {
				noticed++
			}

			record = append(record, fmt.Sprintf("%s %d | %s", name, k+1, first))
		}

		if noticed == 0 {
			t.Errorf("%s noticed none of %d failed calls", name, n)
		}
	}

	sweepRecord(t, sweep{"aitest_sweep_test.go", "approvalSweep", "ApprovalSuiteNotices", approvalSweep}, record)
}

// TestApprovalSuiteCatches checks that each test of the approval suite
// fails on a database that gets one of its cases wrong.
func TestApprovalSuiteCatches(t *testing.T) {
	// The read of the pause, and the same read with a column swapped.
	const read = "SELECT id, agent, owner, state, body, expires_at, claimed_at FROM ai_pauses WHERE id = $1"
	readWith := func(column, as string) string { return strings.Replace(read, column+",", as+" AS "+column+",", 1) }

	// From the failed settle on, each read gives call b as order 6.
	var settled atomic.Bool
	var afterSettle rule = ruleChain(
		ruleDo(holds("SET state = 'failed', body"), func() { settled.Store(true) }),
		func(c call) (string, error) {
			if c.Query != read || !settled.Load() {
				return c.Query, nil
			}

			return readWith("body", `replace(body, '"order":8', '"order":6')`), nil
		},
	)

	// The save the trigger refuses leaves Postgres claimed, so the test
	// drops its trigger as on Postgres, swapped back for SQLite's.
	const pgDrop = "DROP TRIGGER ai_refuse ON ai_pauses"
	var pgDoubt rule = ruleChain(
		ruleDo(nthCall(holds("UPDATE ai_pauses SET body = $1"), 1), claimEngine(db.Postgres)),
		ruleDo(is(pgDrop), claimEngine(db.SQLite)),
		swap(is(pgDrop), 0, "DROP TRIGGER ai_refuse"),
	)

	// The table exists, though not as ai made it.
	var clash rule = ruleChain(
		swap(is("SELECT 1 FROM ai_pauses WHERE 1 = 0"), 0, "SELECT 1"),
		ruleFail(holds("claimed_at FROM ai_pauses WHERE 1 = 0"), errFault),
	)

	// Each trigger and each change the test makes by hand does nothing.
	var noTriggers rule = ruleChain(
		swap(holds("CREATE TRIGGER ai_refuse"), 0, "SELECT 1"),
		swap(holds("SET body = '{bad'"), 0, "SELECT 1"),
	)

	// The bad body is never written, yet the next read fails; the table is
	// never dropped.
	var badRead atomic.Bool
	var keptTable rule = ruleChain(
		ruleDo(holds("SET body = '{bad'"), func() { badRead.Store(true) }),
		swap(holds("SET body = '{bad'"), 0, "SELECT 1"),
		ruleFail(func(c call) bool { return c.Query == read && badRead.CompareAndSwap(true, false) }, errFault),
		swap(is("DROP TABLE ai_pauses"), 0, "SELECT 1"),
	)

	cases := []struct {
		test string
		rule rule
		want string
	}{
		{"Deny", clash, "ai table: this database already has a table named ai_pauses"},
		{"PauseResume", swap(nthCall(is(read), 2), 0, readWith("body", `replace(body, '"order":9', '"order":8')`)), "results = "},
		{"PauseResume", swap(nthCall(is(read), 4), 0, readWith("state", "'waiting'")), "state = waiting"},
		{"Decisions", swap(nthCall(is(read), 5), 0, readWith("state", "'done'")), "a bad decision changed the pause"},
		{"Doubt", pgDoubt, ""},
		{"Doubt", swap(nthCall(is(read), 3), 0, readWith("body", `replace(body, '"name":"refund"', '"name":"note"')`)), "in doubt event = "},
		{"Doubt", afterSettle, "after settle = "},
		{"StoreFails", noTriggers, "insert = "},
		{"StoreFails", noTriggers, "trim passed"},
		{"StoreFails", noTriggers, "claim = <nil>"},
		{"StoreFails", noTriggers, "unread claim = <nil>"},
		{"StoreFails", noTriggers, "settle = <nil>"},
		{"StoreFails", noTriggers, "bad body = <nil>"},
		{"StoreFails", keptTable, "no table = <nil>"},
	}
	for _, c := range cases {
		got, _, _ := aiRun(t, c.test, c.rule)
		if c.want == "" && len(got) != 0 || c.want != "" && !slices.ContainsFunc(got, func(m string) bool { return strings.Contains(m, c.want) }) {
			t.Errorf("%s: %q; want %q", c.test, got, c.want)
		}
	}
}
