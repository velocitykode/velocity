package mcptest

import (
	"context"
	"database/sql/driver"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/mcp"
)

// fakeSuite returns the suite on new SQLite fake databases, each with h.
func fakeSuite(t *testing.T, h hook) *suite {
	t.Helper()

	return start(t, fakeOpen(fakeScheme, h))
}

// swap sets *p to v for the test and restores it after.
func swap[T any](t *testing.T, p *T, v T) {
	t.Helper()

	// Keep the old value, then set the new.
	old := *p
	t.Cleanup(func() { *p = old })
	*p = v
}

// want fails t unless got are as many as prefixes, each starting with its
// prefix.
func want(t *testing.T, got []string, prefixes ...string) {
	t.Helper()
	if !prefixed(got, prefixes) {
		t.Errorf("got %q, want %q", got, prefixes)
	}
}

// setCol makes a read return v in column col of every row.
func setCol(col string, v driver.Value) hook {
	return func(_ string, _ []driver.Value, next func() answer) answer {
		a := next()
		for i, c := range a.cols {
			if c != col {
				continue
			}

			for _, r := range a.rows {
				r[i] = v
			}
		}

		return a
	}
}

// setArg makes a statement run with v as its argument i, from 0.
func setArg(i int, v driver.Value) hook {
	return func(_ string, args []driver.Value, next func() answer) answer {
		args[i] = v

		return next()
	}
}

// readOf returns a hook that does wrong to the kth and later reads by ID of the nth
// row inserted.
func readOf(nth, k int, wrong hook) hook {
	var inserted, reads atomic.Int64
	var id atomic.Value

	return func(q string, args []driver.Value, next func() answer) answer {
		switch {
		case strings.Contains(q, insertRow):
			if int(inserted.Add(1)) == nth {
				id.Store(args[0])
			}
		case strings.Contains(q, byID) && args[0] == id.Load():
			if int(reads.Add(1)) >= k {
				return wrong(q, args, next)
			}
		}

		return next()
	}
}

// both returns a hook that passes each statement through a, then b.
func both(a, b hook) hook {
	return func(q string, args []driver.Value, next func() answer) answer {
		return a(q, args, func() answer { return b(q, args, next) })
	}
}

// stored makes a read of approvals answer one row with the given columns
// changed from a waiting call of u1's restart.
func stored(change map[string]driver.Value) hook {
	return func(_ string, args []driver.Value, next func() answer) answer {
		a := next()
		row := map[string]driver.Value{"id": strings.Repeat("A", 26), "owner": "u1", "caller": `{"kind":"agent","id":"bot","for":"u1","via":"apikey:ok"}`, "scopes": "", "tool": "restart", "input": "{}", "keyed": false, "state": "waiting", "expires_at": int64(1) << 60, "created_at": int64(1)}
		if len(args) == 4 {
			row["caller"] = args[3]
		}

		maps.Copy(row, change)

		vals := make([]driver.Value, len(a.cols))
		for i, c := range a.cols {
			vals[i] = row[c]
		}

		a.rows = append(a.rows, vals)

		return a
	}
}

// serve swaps mcphook.Serve for the test: f gets each request's number,
// from 1, a func that serves a request on the same server, the server and
// the request, and returns the reply.
func serve(t *testing.T, f func(n int, real func([]byte) []byte, srv *mcp.Server, b []byte) []byte) {
	t.Helper()

	// Number the requests, then hand each to f.
	var n atomic.Int64
	real := mcphook.Serve
	swap(t, &mcphook.Serve, func(ctx context.Context, srv any, b []byte) []byte {
		return f(int(n.Add(1)), func(b []byte) []byte { return real(ctx, srv, b) }, srv.(*mcp.Server), b)
	})
}

// again is a tools/call of restart for app again.
const again = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"restart","arguments":{"app":"again"}}}`

// runAgain makes request n also ask for a new call of restart and approve
// it, as a server that runs a call twice would.
func runAgain(t *testing.T, n int) {
	t.Helper()
	serve(t, func(i int, real func([]byte) []byte, srv *mcp.Server, b []byte) []byte {
		out := real(b)
		if i != n {
			return out
		}

		// Ask, then approve the answer's approval.
		_, rest, _ := strings.Cut(string(real([]byte(again))), "(approval ")
		id, _, _ := strings.Cut(rest, ")")
		if err := srv.Decide(context.Background(), id, "u1", ai.Decision{Approved: true}); err != nil {
			t.Errorf("run again: %v", err)
		}

		return out
	})
}

// otherAnswer makes reply n name an approval no store gave out.
func otherAnswer(t *testing.T, n int) {
	t.Helper()
	serve(t, func(i int, real func([]byte) []byte, _ *mcp.Server, b []byte) []byte {
		out := string(real(b))
		if i == n {
			_, rest, _ := strings.Cut(out, "(approval ")
			id, _, _ := strings.Cut(rest, ")")
			out = strings.ReplaceAll(out, id, otherID)
		}

		return []byte(out)
	})
}

// sameAnswer makes reply to of the same ID as reply from.
func sameAnswer(t *testing.T, from, to int) {
	t.Helper()
	var kept string
	serve(t, func(i int, real func([]byte) []byte, _ *mcp.Server, b []byte) []byte {
		out := string(real(b))
		_, rest, _ := strings.Cut(out, "(approval ")
		id, _, _ := strings.Cut(rest, ")")
		switch i {
		case from:
			kept = id
		case to:
			out = strings.ReplaceAll(out, id, kept)
		}

		return []byte(out)
	})
}

// TestHelperNotices checks the helpers fail the test when what they call
// fails or answers wrong.
func TestHelperNotices(t *testing.T) {
	s := fakeSuite(t, nil)

	// A database that cannot be opened, a server whose settings or tools
	// are refused, and a reply that is not JSON stop the test.
	want(t, record(t, func(t testing.TB) { s.openDB(t, "mcptest-none://x") }), "db: no driver")
	want(t, record(t, func(t testing.TB) { s.setup(t, map[string]any{"MCPApproveURL": "ftp://x"}) }), "config: ")
	e := s.setup(t, nil)
	want(t, record(t, func(t testing.TB) { idOf(t, result{}) }), "not a waiting answer: ")
	want(t, record(t, func(t testing.TB) { e.state(t, "nope") }), "mcp: no such approval")
	t.Run("serve", func(t *testing.T) {
		serve(t, func(int, func([]byte) []byte, *mcp.Server, []byte) []byte { return []byte("nope") })
		want(t, record(t, func(t testing.TB) { e.ask(t, "a", "") }), "reply nope: ")
	})

	e.extra = []string{"bad scope"}
	want(t, record(t, func(t testing.TB) { e.open(t, nil, true) }), "mcp: tool restart")

	// A result with no content has no text.
	if got := (result{}).text(); got != "" {
		t.Errorf("text = %q", got)
	}

	// The restart test's Live check and tool pass everything.
	if ok, err := alive(t.Context(), "k"); !ok || err != nil {
		t.Errorf("alive = %v %v", ok, err)
	}

	if out, err := echo(t.Context(), appIn{App: "a"}); out.App != "a" || err != nil {
		t.Errorf("echo = %+v %v", out, err)
	}
}

// TestTableNotices checks the suite notices a table writer that fails or
// answers wrong.
func TestTableNotices(t *testing.T) {
	// A folder the table cannot be written to stops the suite and the
	// agent tests.
	down := func(context.Context, *db.DB, string) ([]string, error) { return nil, errors.New("no folder") }
	real := mcphook.Table
	swap(t, &mcphook.Table, down)
	want(t, record(t, func(t testing.TB) { start(t, fakeOpen(fakeScheme, nil)) }), "no folder")
	want(t, record(t, func(t testing.TB) { tablesDir(t) }), "no folder")

	// Each case answers the nth call of testTable wrong.
	for _, c := range []struct {
		nth   int
		wrong func(dir string) ([]string, error)
		want  string
	}{
		{1, func(string) ([]string, error) { return nil, nil }, "Table = [] <nil>"},
		{2, func(string) ([]string, error) { return []string{"x"}, nil }, "Table again = [x] <nil>"},
		{3, func(string) ([]string, error) { return nil, nil }, "Table into no folder = <nil>"},
		{5, func(string) ([]string, error) { return nil, errors.New("down") }, "down"},
		{6, func(dir string) ([]string, error) {
			return nil, errors.Join(errors.New("mcp table: this database already has one"), os.WriteFile(filepath.Join(dir, "x.sql"), nil, 0o600))
		}, "wrote 1 files"},
	} {
		mcphook.Table = real
		s := fakeSuite(t, nil)
		var n atomic.Int64
		mcphook.Table = func(ctx context.Context, d *db.DB, dir string) ([]string, error) {
			if int(n.Add(1)) == c.nth {
				return c.wrong(dir)
			}

			return real(ctx, d, dir)
		}

		want(t, record(t, s.testTable), c.want)
	}

	// The agent tests stop when a command cannot write its table.
	mcphook.Table = real
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	want(t, record(t, func(t testing.TB) { tablesDir(&badTemp{TB: t, bad: filepath.Join(file, "dir")}) }), "open ")
}

// badTemp is a T whose first TempDir is a path under a file, where nothing
// can be written.
type badTemp struct {
	testing.TB
	bad  string
	used bool
}

// TempDir returns the bad path the first time, then real folders.
func (b *badTemp) TempDir() string {
	if b.used {
		return b.TB.TempDir()
	}

	b.used = true

	return b.bad
}

// Fragments of statements only the lie cases pick.
const (
	u1Waiting = `WHERE owner = 'u1' AND state = 'waiting'`
	takeRow   = `AND created_at = $4 AND caller = $5`
)

// otherID is an approval ID no store gave out.
var otherID = strings.Repeat("Z", 26)

// TestStoreLies checks that each test of the suite notices a store that
// answers one read wrong or runs one statement on wrong arguments.
func TestStoreLies(t *testing.T) {
	failed := map[string]driver.Value{"state": "failed", "result": `{"content":[{"type":"text","text":"nope"}],"isError":true}`}
	for _, c := range []storeCase{
		{"Ask", at(byID, 1, setCol("tool", "other")), []string{"approval = "}},
		{"Ask", at(pendingRows, 2, setArg(1, "u1")), []string{"u2 pending = "}},
		{"CapRace", at(pendingRows, 1, lose), []string{"two tries of one call = "}},
		{"CapRace", at(u1Waiting, 1, fail), []string{"u1 waiting rows = "}},
		{"CapRace", at(countRows, 2, setCol("count", int64(0))), []string{"u2 asked 2 times"}},
		{"CapRace", at(countRows, 1, fail), nil},
		{"Unkeyed", at(byID, 1, setCol("keyed", true)), []string{"run ID = "}},
		{"Live", readOf(7, 2, setCol("state", "failed")), []string{"state failed, ran 0"}},
		{"Authorize", at(pendingRows, 1, stored(nil)), []string{"pending = "}},
		{"Expiry", at(pendingRows, 1, setArg(2, int64(0))), []string{"pending = "}},
		{"Elsewhere", at(byID, 2, setCol("state", "failed")), []string{"not waiting"}},
		{"Gate", readOf(2, 2, setCol("state", "failed")), []string{"state failed, ran 0"}},
		{"Restart", both(at(byKey, 1, stored(failed)), at(takeRow, 1, lose)), []string{"restart: want the approval answer"}},
	} {
		// Each case runs its test on new databases with the case's hook.
		s := fakeSuite(t, c.h)
		if got := record(t, s.tests()[c.test]); !prefixed(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.test, got, c.want)
		}
	}
}

// TestServerLies checks that the suite notices a server that runs a call
// twice, answers wrong, or reads the wrong caller.
func TestServerLies(t *testing.T) {
	for _, c := range []struct {
		test string
		lie  func(t *testing.T)
		want string
	}{
		{"Keyed", func(t *testing.T) { runAgain(t, 3) }, "ran 2"},
		{"Keyed", func(t *testing.T) { otherAnswer(t, 2) }, "keyed retry = "},
		{"Ask", func(t *testing.T) { sameAnswer(t, 3, 4) }, "two owners share an approval"},
		{"Unkeyed", func(t *testing.T) { sameAnswer(t, 1, 3) }, "second retry = "},
		{"Unkeyed", func(t *testing.T) { otherAnswer(t, 4) }, "retry of the new approval = "},
		{"Expiry", func(t *testing.T) { sameAnswer(t, 1, 3) }, "again = "},
		{"Unknown", func(t *testing.T) { runAgain(t, 4) }, "ran 3"},
		{"Credential", func(t *testing.T) { sameAnswer(t, 1, 2) }, `callId "": two credentials share an approval`},
		{"Credential", func(t *testing.T) { sameAnswer(t, 9, 10) }, "two credentials share an approval"},
		{"Authorize", func(t *testing.T) {
			serve(t, func(i int, real func([]byte) []byte, _ *mcp.Server, b []byte) []byte {
				return []byte(strings.Replace(string(real(b)), "not your app", "yours", 1))
			})
		}, "refused = "},
		{"Deny", func(t *testing.T) {
			dropWith(t, func(user string, c auth.Caller, n int) bool { return user == "u2" && c.Kind == auth.KindUser })
		}, "Decide by u2 = <nil>"},
		{"Deny", func(t *testing.T) {
			dropWith(t, func(_ string, c auth.Caller, n int) bool { return c.Kind == auth.KindAgent && n == 4 })
		}, "Decide by an agent = <nil>"},
		{"Agent", func(t *testing.T) {
			testkit.Events(t, event.Before(func(context.Context, httpclient.Call) error { return errors.New("no calls") }))
		}, "tools = [] "},
	} {
		t.Run(c.test, func(t *testing.T) {
			// Each case lies for its own subtest only.
			s := fakeSuite(t, nil)
			c.lie(t)
			want(t, record(t, s.tests()[c.test]), c.want)
		})
	}
}

// dropWith swaps authctx.With for the test with one that leaves the
// context as it is when drop reports true for the user, the caller and how
// many agent callers came before, counting this one.
func dropWith(t *testing.T, drop func(user string, c auth.Caller, n int) bool) {
	t.Helper()

	// Count the agent callers, then keep or drop each.
	var agents atomic.Int64
	real := authctx.With
	swap(t, &authctx.With, func(ctx context.Context, user string, caller any, scopes []string) context.Context {
		c, _ := caller.(auth.Caller)
		n := 0
		if c.Kind == auth.KindAgent {
			n = int(agents.Add(1))
		}

		if drop(user, c, n) {
			return ctx
		}

		return real(ctx, user, caller, scopes)
	})
}
