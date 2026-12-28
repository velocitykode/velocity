package sqlite_test

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/queuetest"
)

// hookLog keeps the messages of one recorded run, and the check that
// reported each.
type hookLog struct {
	mu    sync.Mutex
	list  []string
	where []string
}

// keep adds msg, reported by the check that called the recorder's method.
func (l *hookLog) keep(msg string) {
	// Skip keep and the recorder's method.
	at := "?"
	if pc, file, line, ok := runtime.Caller(2); ok {
		at = checkAt(runtime.FuncForPC(pc), file, line)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.list = append(l.list, msg)
	l.where = append(l.where, at)
}

// all returns a copy of the messages kept.
func (l *hookLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.list)
}

// first returns the check that reported first, or "-" when none did.
func (l *hookLog) first() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.where) == 0 {
		return "-"
	}

	return l.where[0]
}

// sources keeps the lines of each suite file read, by path.
var sources sync.Map

// checkAt names the check at file:line of fn by its function, its line of
// source and, past the first, which of the function's lines that alike it
// is, so the name holds while lines move.
func checkAt(fn *runtime.Func, file string, line int) string {
	if fn == nil {
		return fmt.Sprintf("%s:%d", filepath.Base(file), line)
	}

	// Read the file once; without it, the line number names the check.
	name := path.Base(fn.Name())
	src, ok := sources.Load(file)
	if !ok {
		b, err := os.ReadFile(file)
		if err != nil {
			return fmt.Sprintf("%s: %s:%d", name, filepath.Base(file), line)
		}

		src, _ = sources.LoadOrStore(file, strings.Split(string(b), "\n"))
	}

	// Count the alike lines from the function's start to the check's.
	lines := src.([]string)
	text := strings.TrimSpace(lines[line-1])
	text = strings.ReplaceAll(text, "`", "'")
	_, start := fn.FileLine(fn.Entry())
	nth := 0
	for _, l := range lines[min(start, line)-1 : line] {
		if strings.TrimSpace(l) == text {
			nth++
		}
	}

	if nth > 1 {
		return fmt.Sprintf("%s: %s #%d", name, text, nth)
	}

	return name + ": " + text
}

// updateSweep rewrites the sweeps' records of which check notices each
// failed call.
var updateSweep = flag.Bool("update-sweep", false, "rewrite the sweep records in *_sweep_test.go from this run")

// sweep is the record of one sweep: the Go file and the constant that hold
// it, the test that refreshes it, and the record itself.
type sweep struct {
	file, name, test, record string
}

// sweepRecord compares got, one line per failed call, with sw's record, or
// rewrites sw's file under -update-sweep. A record line may name several
// checks, split by " || ", any of which may notice first. A line keyed
// "Test *" holds for each call of Test with no line of its own: for calls
// whose place in the order depends on how goroutines interleave.
func sweepRecord(t *testing.T, sw sweep, got []string) {
	t.Helper()

	// Read the record, keyed by test and call, or by test for "Test *".
	want := map[string]string{}
	for l := range strings.SplitSeq(strings.TrimSpace(sw.record), "\n") {
		key, checks, _ := strings.Cut(l, " | ")
		want[key] = checks
	}

	// holds reports whether check is one the record names for key, and
	// whether a "Test *" line gave it.
	holds := func(key, check string) (ok, wild bool) {
		w, own := want[key]
		if !own {
			test, _, _ := strings.Cut(key, " ")
			w, wild = want[test+" *"]
		}

		return slices.Contains(strings.Split(w, " || "), check), wild
	}

	// Rewrite the file: a package line, a doc comment and the record as a
	// raw string, keeping the lines whose checks still hold.
	if *updateSweep {
		var lines []string
		written := map[string]bool{}
		for _, l := range got {
			key, check, _ := strings.Cut(l, " | ")
			test, _, _ := strings.Cut(key, " ")
			ok, wild := holds(key, check)
			switch {
			case ok && wild:
				if !written[test] {
					lines = append(lines, test+" * | "+want[test+" *"])
					written[test] = true
				}
			case ok:
				lines = append(lines, key+" | "+want[key])
			default:
				lines = append(lines, l)
			}
		}

		src := fmt.Sprintf("package sqlite_test\n\n// %s is the recorded first check per fault index; refresh it with go test -run %s -update-sweep.\nconst %s = `\n%s\n`\n",
			sw.name, sw.test, sw.name, strings.Join(lines, "\n"))
		if err := os.WriteFile(sw.file, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}

		return
	}

	// Each failed call is first noticed by a check recorded for it.
	for _, l := range got {
		key, check, _ := strings.Cut(l, " | ")
		if ok, _ := holds(key, check); !ok {
			t.Errorf("%s: first noticed by %s, want %s", key, check, cmp.Or(want[key], "a line in "+sw.file))
		}

		delete(want, key)
	}

	for _, key := range slices.Sorted(maps.Keys(want)) {
		if !strings.HasSuffix(key, " *") {
			t.Errorf("%s: in %s, not run", key, sw.file)
		}
	}
}

// nthCall matches the nth call match takes, or each one when nth is 0.
func nthCall(match func(c call) bool, nth int) func(c call) bool {
	var seen atomic.Int64
	return func(c call) bool {
		if !match(c) {
			return false
		}

		n := seen.Add(1)

		return nth == 0 || n == int64(nth)
	}
}

// ruleEdit replaces old with new in the SQL of the calls match takes.
func ruleEdit(match func(c call) bool, old, new string) rule {
	return func(c call) (string, error) {
		if !match(c) {
			return c.Query, nil
		}

		return strings.Replace(c.Query, old, new, 1), nil
	}
}

// ruleFail fails the calls match takes with err.
func ruleFail(match func(c call) bool, err error) rule {
	return func(c call) (string, error) {
		if match(c) {
			return "", err
		}

		return c.Query, nil
	}
}

// ruleDo runs do on the calls match takes, before they run as they are.
func ruleDo(match func(c call) bool, do func()) rule {
	return func(c call) (string, error) {
		if match(c) {
			do()
		}

		return c.Query, nil
	}
}

// ruleChain applies each rule in turn, each to the SQL the one before gave.
func ruleChain(rs ...rule) rule {
	return func(c call) (string, error) {
		for _, r := range rs {
			q, err := r(c)
			if err != nil {
				return "", err
			}

			c.Query = q
		}

		return c.Query, nil
	}
}

// claimEngine makes the faulty driver claim engine from now on, for every
// database open.
func claimEngine(engine db.Engine) func() {
	return func() { current.Store(&suiteFaults{engine: engine}) }
}

// The SQL of the queue suite and the database driver the rules match.
const (
	qRows      = `SELECT id, state, attempts, last_error FROM jobs ORDER BY id`
	qClaim     = "RETURNING id, queue, name, substr(payload"
	qCheck     = "tracestate, last_error, created_at, failed_at FROM jobs WHERE 1 = 0"
	qRename    = `ALTER TABLE jobs RENAME TO jobs_off`
	qDueIn     = "julianday(run_at)"
	qPayload   = "substr(payload, 1, 65537) AS payload"
	qByQueue   = "AND queue IN (SELECT value FROM json_each($3))"
	qAttempts  = "AS payload, attempts,"
	qBackoff   = "SET state = 'ready', run_at = strftime"
	qRevive    = "attempts = 0, run_at = strftime"
	qPGDue     = "EXTRACT(EPOCH FROM run_at - now())"
	qPGMakeDue = `UPDATE jobs SET run_at = now() - interval '1 second'`
	qMakeDue   = `UPDATE jobs SET run_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 seconds')`
)

// queueRecorder is a queuetest.T that keeps what the suite reports instead
// of failing, and ends the goroutine on a Fatal as testing does.
type queueRecorder struct {
	*testing.T
	log *hookLog
	// dir, when set, makes each folder TempDir returns, by its count from 1.
	dir func(t *testing.T, n int) string
	n   *atomic.Int64
}

// Helper does nothing.
func (r queueRecorder) Helper() {}

// Error keeps the message.
func (r queueRecorder) Error(args ...any) { r.log.keep(fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r queueRecorder) Errorf(format string, args ...any) { r.log.keep(fmt.Sprintf(format, args...)) }

// Fatal keeps the message and ends the goroutine.
func (r queueRecorder) Fatal(args ...any) {
	r.log.keep(fmt.Sprint(args...))
	r.T.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r queueRecorder) Fatalf(format string, args ...any) {
	r.log.keep(fmt.Sprintf(format, args...))
	r.T.SkipNow()
}

// TempDir returns the folder dir makes, or a new one of the test's.
func (r queueRecorder) TempDir() string {
	n := r.n.Add(1)
	if r.dir == nil {
		return r.T.TempDir()
	}

	return r.dir(r.T, int(n))
}

// Bubble runs f in a synctest bubble with a recorder that shares the
// messages.
func (r queueRecorder) Bubble(f func(t queuetest.T)) {
	synctest.Test(r.T, func(t *testing.T) {
		r.T = t
		f(r)
	})
}

// faultyURL names a new faulty database file of t's.
func faultyURL(t testing.TB) string {
	return "faulty://" + filepath.Join(t.TempDir(), "test.db")
}

// queueCase is one queue suite test on faulty databases.
type queueCase struct {
	test string
	rule rule
	// open, when set, names the nth database the test asks for, from 1.
	open func(t testing.TB, n int) string
	// dir, when set, makes the nth folder the test asks for, from 1.
	dir func(t *testing.T, n int) string
}

// queueRun runs c's test on faulty databases with c's rule, and returns
// what it reported, the check that reported first, and how many calls it
// made.
func queueRun(t *testing.T, tests map[string]func(t queuetest.T), c queueCase) ([]string, string, int) {
	t.Helper()

	// Each database the test opens goes through the same faults.
	f := &suiteFaults{engine: db.SQLite}
	f.rule.Store(&c.rule)
	log := &hookLog{}
	t.Run(c.test, func(t *testing.T) {
		current.Store(f)
		tests[c.test](queueRecorder{T: t, log: log, dir: c.dir, n: &atomic.Int64{}})
	})

	return log.all(), log.first(), int(f.n.Load())
}

// queueTests returns the queue suite's tests on the databases c opens.
func queueTests(t *testing.T, c queueCase) map[string]func(t queuetest.T) {
	t.Helper()

	// Count the databases asked for, each faulty unless c names it.
	var opens atomic.Int64
	return queuetest.Tests(t, func(t testing.TB) string {
		n := int(opens.Add(1))
		if c.open != nil {
			return c.open(t, n)
		}

		return faultyURL(t)
	})
}

// slowSweep are the tests that wait out leases or deadlines when a call
// fails, so the sweep leaves them out; TestQueueSuiteCatches covers them.
var slowSweep = []string{"Concurrent"}

// unnoticed are the tests whose every call failing goes unnoticed: they
// make no call, or check another store.
var unnoticed = []string{"New", "OtherCommands"}

// TestQueueSuiteNotices checks, for each test of the queue suite, that it
// passes on a sound database, and that each call failing is first noticed
// by the check recorded for it in queueSweep.
func TestQueueSuiteNotices(t *testing.T) {
	tests := queuetest.Tests(t, faultyURL)
	var record []string
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		// A sound database passes.
		got, _, n := queueRun(t, tests, queueCase{test: name, rule: pass})
		if len(got) != 0 {
			t.Errorf("%s on a sound database: %q", name, got)
			continue
		}

		if slices.Contains(slowSweep, name) {
			continue
		}

		// Fail each call in turn and keep the check that noticed first.
		noticed := 0
		for k := range n {
			got, first, _ := queueRun(t, tests, queueCase{test: name, rule: failAt(k + 1)})
			if len(got) != 0 {
				noticed++
			}

			record = append(record, fmt.Sprintf("%s %d | %s", name, k+1, first))
		}

		if noticed == 0 && !slices.Contains(unnoticed, name) {
			t.Errorf("%s noticed none of %d failed calls", name, n)
		}
	}

	sweepRecord(t, sweep{"queuetest_sweep_test.go", "queueSweep", "QueueSuiteNotices", queueSweep}, record)
}

// withEntry makes each folder hold a folder named name.
func withEntry(name string) func(t *testing.T, n int) string {
	return func(t *testing.T, _ int) string {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}

		return dir
	}
}

// TestQueueSuiteCatches checks that each test of the queue suite fails on
// a database or a folder that gets one of its cases wrong.
func TestQueueSuiteCatches(t *testing.T) {
	// The claim gives each job back as user 1's.
	asUser1 := ruleEdit(holds(qClaim), qPayload, `'{"user_id":1}' AS payload`)

	// The claim gives each job back on another queue, or at its 0th try.
	otherQueue := ruleEdit(holds(qClaim), "RETURNING id, queue,", "RETURNING id, 'other' AS queue,")
	zeroTries := ruleEdit(holds(qClaim), qAttempts, "AS payload, 0 AS attempts,")

	// The first read of the rows claims Postgres, so dueIn and makeDue
	// write its SQL, swapped back for SQLite's.
	var pgRetry rule = ruleChain(
		ruleDo(nthCall(is(qRows), 1), claimEngine(db.Postgres)),
		swap(holds(qPGDue), 0, "SELECT 20.0"),
		ruleDo(is(qPGMakeDue), claimEngine(db.SQLite)),
		swap(is(qPGMakeDue), 0, qMakeDue),
	)

	// The second claim leaves Postgres claimed, for the check after it.
	pgClaims := ruleDo(nthCall(holds(qClaim), 2), claimEngine(db.Postgres))

	// From the bare database on, status finds a table, with no jobs.
	bareStatus := func(t testing.TB, n int) string {
		if n == 2 {
			f := &suiteFaults{engine: db.SQLite}
			var r rule = ruleChain(
				swap(nthCall(holds(qCheck), 2), 0, "SELECT 1"),
				swap(holds("count(*) AS n FROM jobs"), 0, "SELECT 'default' AS queue, 'welcome_mail' AS name, 'ready' AS state, 0 AS n"),
				swap(holds("WHERE state = 'failed' ORDER BY"), 0, "SELECT 1 AS id, 'default' AS queue, 'welcome_mail' AS name, 0 AS attempts, '' AS last_error LIMIT 0"),
			)
			f.rule.Store(&r)
			current.Store(f)
		}

		return faultyURL(t)
	}

	// A second folder that is not set.
	noStorage := func(t *testing.T, n int) string {
		if n == 2 {
			return ""
		}

		return t.TempDir()
	}

	cases := []struct {
		queueCase
		want string
	}{
		{queueCase{test: "Decode", rule: swap(is(qRows), 0, qRows+" LIMIT 0")}, "0 jobs, want 1"},
		{queueCase{test: "Retry", rule: pgRetry}, ""},
		{queueCase{test: "PushWork", rule: otherQueue}, "events = "},
		{queueCase{test: "Rollback", rule: swap(holds("rollback"), 0, "commit")}, "a rolled back job ran"},
		{queueCase{test: "Retry", rule: swap(holds(qDueIn), 0, "SELECT 100.0")}, "due in 100s"},
		{queueCase{test: "Retry", rule: swap(holds(qRevive), 0, "UPDATE jobs SET state = 'ready', attempts = 0")}, "retried row = "},
		{queueCase{test: "Retry", rule: otherQueue}, "failed events = "},
		{queueCase{test: "Panic", rule: ruleFail(holds(qBackoff), errors.New("stack="))}, "logs hold the stack"},
		{queueCase{test: "Timeout", rule: zeroTries}, "failed events = "},
		{queueCase{test: "Decode", rule: asUser1}, "ran a job that does not decode"},
		{queueCase{test: "Stopped", rule: zeroTries}, "ran a job past its tries"},
		{queueCase{test: "Fence", rule: swap(is(qRows), 0, "SELECT id, 'ready' AS state, attempts, last_error FROM jobs ORDER BY id")}, "row = "},
		{queueCase{test: "DBError", rule: swap(is(qRename), 0, "SELECT 1")}, "Work recorded into a table that is gone"},
		{queueCase{test: "Delay", rule: ruleEdit(holds("INSERT INTO jobs"), "'+' || $4", "'-' || $4")}, "a delayed job ran"},
		{queueCase{test: "Delay", rule: swap(holds(qDueIn), 0, "SELECT 0.0")}, "due in 0s"},
		{queueCase{test: "PushNoTable", rule: swap(is(qRename), 0, "SELECT 1")}, "<nil>"},
		{queueCase{test: "Trace", rule: pass, dir: noStorage}, "Dir"},
		{queueCase{test: "Trace", rule: ruleEdit(holds(qClaim), "substr(traceparent, 1, 65537) AS traceparent", "'' AS traceparent")}, "push = "},
		{queueCase{test: "Commands", rule: pass, dir: withEntry("none")}, "queue table wrote into a folder that is not there"},
		{queueCase{test: "Commands", rule: pass, open: bareStatus}, "[status] on a database without the table = nil"},
		{queueCase{test: "Down", rule: ruleChain(
			swap(nthCall(holds(qClaim), 1), 0, "SELECT 1 AS id, 'default' AS queue, 'welcome_mail' AS name, '{}' AS payload, 1 AS attempts, '' AS traceparent, '' AS tracestate"),
			swap(nthCall(is(qRename), 1), 0, "SELECT 1"),
		)}, "failed claims in 7s, want 4"},
		{queueCase{test: "Concurrent", rule: ruleEdit(nthCall(holds(qClaim), 1), qPayload, `'{"user_id":1}' AS payload`)}, "job 1 ran"},
		{queueCase{test: "Queues", rule: ruleEdit(nthCall(holds(qClaim), 1), qByQueue, "AND $3 = $3")}, "work --queue billing = <nil>, 0 left"},
		{queueCase{test: "Queues", rule: ruleEdit(nthCall(holds(qClaim), 3), qByQueue, "AND $3 = $3")}, "Work on other = 1"},
		{queueCase{test: "TableClash", rule: pass, dir: withEntry("x")}, "queue table wrote 1 files"},
		{queueCase{test: "ClaimBytes", rule: ruleEdit(holds(qClaim), qPayload, "payload")}, "over 64 MiB"},
		{queueCase{test: "ClaimBytes", rule: pgClaims}, "claims took [17 0] rows, want [15 2]"},
	}
	for _, c := range cases {
		got, _, _ := queueRun(t, queueTests(t, c.queueCase), c.queueCase)
		if c.want == "" && len(got) != 0 || c.want != "" && !slices.ContainsFunc(got, func(m string) bool { return strings.Contains(m, c.want) }) {
			t.Errorf("%s: %q; want %q", c.test, got, c.want)
		}
	}
}

// TestQueueBenchDB checks that BenchDB opens a queue on a faulty database,
// and stops the benchmark when the queue cannot open.
func TestQueueBenchDB(t *testing.T) {
	// Run each benchmark once.
	f := flag.Lookup("test.benchtime")
	saved := f.Value.String()
	t.Cleanup(func() { f.Value.Set(saved) })
	if err := f.Value.Set("1x"); err != nil {
		t.Fatal(err)
	}

	// A sound database opens a queue; one that does not make the table stops
	// the benchmark.
	for _, c := range []struct {
		rule rule
		ok   bool
	}{
		{pass, true},
		{ruleFail(holds("CREATE TABLE jobs"), errFault), false},
	} {
		faults := &suiteFaults{engine: db.SQLite}
		faults.rule.Store(&c.rule)
		current.Store(faults)
		opened := false
		testing.Benchmark(func(b *testing.B) {
			queuetest.BenchDB(faultyURL)(b)()
			opened = true
		})

		if opened != c.ok {
			t.Errorf("opened = %v, want %v", opened, c.ok)
		}
	}
}
