package apikeytest

import (
	"context"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/apikey"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/webtest"
)

// recorder is a T that keeps what a test reports instead of failing, ends
// the goroutine on a Fatal as testing does, and can hand out set temporary
// folders and a set context.
type recorder struct {
	*testing.T
	msgs *[]string
	// dirs are what the next TempDir calls return; "" is a real one.
	dirs *[]string
	// ctx, when not nil, gives what Context returns.
	ctx func() context.Context
}

// Helper does nothing.
func (r recorder) Helper() {}

// Error keeps the message.
func (r recorder) Error(args ...any) { *r.msgs = append(*r.msgs, fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r recorder) Errorf(format string, args ...any) {
	*r.msgs = append(*r.msgs, fmt.Sprintf(format, args...))
}

// Fatal keeps the message and ends the goroutine.
func (r recorder) Fatal(args ...any) {
	r.Error(args...)
	r.T.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.T.SkipNow()
}

// TempDir returns the next set folder, else a new one.
func (r recorder) TempDir() string {
	if len(*r.dirs) > 0 {
		d := (*r.dirs)[0]
		*r.dirs = (*r.dirs)[1:]
		if d != "" {
			return d
		}
	}

	return r.T.TempDir()
}

// Context returns the set context, else the test's.
func (r recorder) Context() context.Context {
	if r.ctx != nil {
		return r.ctx()
	}

	return r.T.Context()
}

// opts are how record sets up its recorder.
type opts struct {
	// dirs are the TempDir answers to give first.
	dirs []string
	// ctx gives the context to give.
	ctx func() context.Context
}

// record runs test in a subtest with a recorder and returns what it
// reported.
func record(t *testing.T, o opts, test func(t testing.TB)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	var msgs []string
	t.Run("recorded", func(t *testing.T) {
		test(recorder{T: t, msgs: &msgs, dirs: &o.dirs, ctx: o.ctx})
	})

	return msgs
}

// expect fails t unless got is one message per want, each starting with it.
func expect(t *testing.T, got []string, want ...string) {
	t.Helper()

	ok := len(got) == len(want)
	for i := range min(len(got), len(want)) {
		ok = ok && strings.HasPrefix(got[i], want[i])
	}

	if !ok {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// notDir returns a path no folder can be made at: one inside a file.
func notDir(t *testing.T) string {
	t.Helper()

	// Make a file, then name a path inside it.
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	return filepath.Join(f, "dir")
}

// TestRunOnFake checks the suite passes on the fake database, which is
// correct when no swap is set. TableClash is left out: nope opens here.
func TestRunOnFake(t *testing.T) {
	s := newSuite(t, fakeOpen)
	for name, test := range map[string]func(t testing.TB){
		"Table":      s.testTable,
		"Kinds":      s.testKinds,
		"InRequest":  s.testInRequest,
		"Refused":    s.testRefused,
		"LastUsed":   s.testLastUsed,
		"WriteFails": s.testWriteFails,
		"DBError":    s.testDBError,
		"List":       s.testList,
		"Revoke":     s.testRevoke,
		"Live":       s.testLive,
		"Scope":      s.testScope,
		"First":      s.testFirst,
		"Concurrent": s.testConcurrent,
	} {
		t.Run(name, func(t *testing.T) { test(t) })
	}
}

// errBroken is the error a swapped statement fails with.
var errBroken = errors.New("fake: broken")

// failing returns a swap that fails the statements starting with prefix.
func failing(prefix string) wrongFunc {
	return func(c call) (answer, bool) {
		return answer{err: errBroken}, strings.HasPrefix(c.sql, prefix)
	}
}

// failingNth returns a swap that fails the nth statement starting with
// prefix, counting from 1.
func failingNth(prefix string, n int32) wrongFunc {
	var seen atomic.Int32

	return func(c call) (answer, bool) {
		return answer{err: errBroken}, strings.HasPrefix(c.sql, prefix) && seen.Add(1) == n
	}
}

// editing returns a swap that changes, with edit, the correct answer to the
// statements starting with prefix.
func editing(prefix string, edit func(c call, a *answer)) wrongFunc {
	return func(c call) (answer, bool) {
		if !strings.HasPrefix(c.sql, prefix) {
			return answer{}, false
		}

		a := c.next()
		edit(c, &a)

		return a, true
	}
}

// before returns a swap that runs f once, before the first statement
// starting with prefix, then lets the store answer.
func before(prefix string, f func()) wrongFunc {
	var done atomic.Bool

	return func(c call) (answer, bool) {
		if strings.HasPrefix(c.sql, prefix) && done.CompareAndSwap(false, true) {
			f()
		}

		return answer{}, false
	}
}

// byID is apikey's lookup of one key.
const byID = keySelect + " WHERE id = $1"

// byUser is apikey's list of a user's keys.
const byUser = keySelect + " WHERE user_id = $1"

// setConfig sets testConfig for the test and restores it after.
func setConfig(t *testing.T, cfg apikey.Config) {
	t.Helper()

	// Keep it, then change it.
	saved := testConfig
	t.Cleanup(func() { testConfig = saved })
	testConfig = cfg
}

// insideCtx returns a context as a listener gets it, under which no Before
// listener runs.
func insideCtx(t *testing.T) context.Context {
	t.Helper()

	// Catch the context of a Statement listener.
	var got context.Context
	stop := testkit.Events(t, event.Before(func(ctx context.Context, _ db.Statement) error {
		got = ctx

		return nil
	}))

	// Run one statement, which hands the listener its context.
	s := &suite{open: fakeOpen}
	_, _ = db.Exec(context.Background(), s.openDB(t, fakeOpen(t)), "SELECT 1 FROM api_keys WHERE 1 = 0")
	stop()

	return got
}

// other returns keys on a database of their own, to make the events a
// broken store would.
func other(t *testing.T) *env {
	t.Helper()

	return newSuite(t, fakeOpen).setup(t, testConfig)
}

// garbage is a request whose Bearer token is a malformed key under the
// prefix.
func garbage(t *testing.T) *http.Request {
	t.Helper()

	return bearer(t, "shop_k_short")
}

// notice is one recorded run of a suite test against a broken store.
type notice struct {
	name string
	// prep sets the case and its recorder up, and returns its swap, nil
	// for none.
	prep func(t *testing.T, s *suite, o *opts) wrongFunc
	// want are the messages' starts.
	want []string
}

// check records each case on test, on a new suite each.
func check(t *testing.T, test func(s *suite) func(t testing.TB), cases []notice) {
	t.Helper()

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Set the case up on its own suite.
			s := newSuite(t, fakeOpen)
			var o opts
			if c.prep != nil {
				if f := c.prep(t, s, &o); f != nil {
					swap(t, f)
				}
			}

			expect(t, record(t, o, test(s)), c.want...)
		})
	}
}

// dirs returns n real folders, then last.
func dirs(n int, last string) []string {
	return append(make([]string, n), last)
}

// TestTableNotices checks Table fails on a wrong folder and on each
// command that misbehaves.
func TestTableNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testTable }, []notice{
		{"no files", func(t *testing.T, s *suite, _ *opts) wrongFunc {
			s.dir = t.TempDir()

			return nil
		}, []string{"files []"}},
		{"second fails", func(t *testing.T, _ *suite, o *opts) wrongFunc {
			o.dirs = dirs(0, notDir(t))

			return nil
		}, []string{"second apikey table = "}},
		{"second writes", func(_ *testing.T, s *suite, o *opts) wrongFunc {
			o.dirs = dirs(0, s.dir)

			return nil
		}, []string{"second apikey table wrote: "}},
		{"no folder", func(t *testing.T, _ *suite, o *opts) wrongFunc {
			o.dirs = dirs(2, notDir(t))

			return nil
		}, []string{"apikey table into no folder = "}},
	})
}

// TestTableClashNotices checks TableClash fails on each database step and
// command that misbehaves.
func TestTableClashNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testTableClash }, []notice{
		{"create fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing("CREATE TABLE api_keys")
		}, []string{"fake: broken"}},
		{"clash missed", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(keySelect+" WHERE 1 = 0", func(_ call, a *answer) { *a = answer{cols: keyColumns} })
		}, []string{"apikey table on the app's api_keys = <nil>"}},
		{"clash writes", func(t *testing.T, _ *suite, o *opts) wrongFunc {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "x"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			o.dirs = dirs(0, d)

			return nil
		}, []string{"apikey table wrote 1 files"}},
		{"own refused", func(*testing.T, *suite, *opts) wrongFunc {
			return failing(keySelect + " WHERE 1 = 0")
		}, []string{"apikey table = "}},
		{"nope opens", nil, []string{"apikey table on nope = <nil>"}},
	})
}

// TestKindsNotices checks Kinds fails on a key under another prefix, a
// lookup that misses or changes the row, and a Create that names a caller.
func TestKindsNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testKinds }, []notice{
		{"prefix", func(t *testing.T, _ *suite, _ *opts) wrongFunc {
			setConfig(t, apikey.Config{Prefix: "other", LastUsed: time.Minute})

			return nil
		}, []string{"Create = "}},
		{"lookup misses", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byID, func(_ call, a *answer) { a.rows = nil })
		}, []string{"Authenticate = "}},
		{"expiry added", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byID, func(_ call, a *answer) {
				if a.rows[0][9] == nil {
					a.rows[0][9] = time.Now().Add(2 * time.Hour)
				}
			})
		}, []string{"recorded expiry "}},
		{"scopes changed", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byID, func(_ call, a *answer) { a.rows[0][6] = "zzz" })
		}, []string{"who = "}},
		{"caller named", func(t *testing.T, _ *suite, o *opts) wrongFunc {
			ctx := authctx.With(t.Context(), "x", auth.Caller{Kind: "user", ID: "x"}, nil)
			o.ctx = func() context.Context { return ctx }

			return nil
		}, []string{"created "}},
	})
}

// TestInRequestNotices checks InRequest fails on an extra KeyCreated and
// an extra KeyRevoked.
func TestInRequestNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testInRequest }, []notice{
		{"extra created", func(t *testing.T, _ *suite, _ *opts) wrongFunc {
			o := other(t)

			return before("INSERT INTO api_keys", func() {
				_, _, _ = o.keys.Create(context.Background(), o.d, "u1", apikey.Options{Name: "extra"})
			})
		}, []string{"created "}},
		{"extra revoked", func(t *testing.T, _ *suite, _ *opts) wrongFunc {
			o := other(t)
			key, _ := o.create(t, "u1", apikey.Options{Name: "extra"})

			return before("DELETE FROM api_keys", func() {
				_ = o.keys.Revoke(context.Background(), "u1", key.ID)
			})
		}, []string{"revoked "}},
	})
}

// TestRefusedNotices checks Refused fails when the expiry cannot be set, on
// an extra KeyRefused and on a refusal with the wrong reason.
func TestRefusedNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testRefused }, []notice{
		{"expire fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing("UPDATE api_keys SET expires_at")
		}, []string{"fake: broken"}},
		{"extra refused", func(t *testing.T, _ *suite, _ *opts) wrongFunc {
			o, req := other(t), garbage(t)

			return before(byID, func() { _, _ = o.keys.Identify(req) })
		}, []string{"refused "}},
		{"wrong reason", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byID, func(_ call, a *answer) { a.rows = nil })
		}, []string{"refused[3] = "}},
	})
}

// TestLastUsedNotices checks LastUsed fails on each last-used write and
// lookup that misbehaves.
func TestLastUsedNotices(t *testing.T) {
	const when = "UPDATE api_keys SET last_used_at = $1 WHERE id = $2 AND"
	const set = "UPDATE api_keys SET last_used_at = $1 WHERE id = $2"
	check(t, func(s *suite) func(t testing.TB) { return s.testLastUsed }, []notice{
		{"new key used", func(*testing.T, *suite, *opts) wrongFunc {
			return editing("SELECT last_used_at", func(_ call, a *answer) {
				a.rows = [][]driver.Value{{time.Now()}}
			})
		}, []string{"a new key has a last use"}},
		{"first not written", func(*testing.T, *suite, *opts) wrongFunc {
			return func(c call) (answer, bool) { return answer{}, strings.HasPrefix(c.sql, when) }
		}, []string{"first use not written"}},
		{"clear fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing("UPDATE api_keys SET last_used_at = NULL")
		}, []string{"fake: broken"}},
		{"clear ignored", func(*testing.T, *suite, *opts) wrongFunc {
			return func(c call) (answer, bool) {
				return answer{n: 1}, strings.HasPrefix(c.sql, "UPDATE api_keys SET last_used_at = NULL")
			}
		}, []string{"use inside the window written"}},
		{"restore fails", func(*testing.T, *suite, *opts) wrongFunc {
			return func(c call) (answer, bool) {
				return answer{err: errBroken}, c.sql == set
			}
		}, []string{"fake: broken"}},
		{"other fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failingNth(byID, 3)
		}, []string{"apikey: find key: fake: broken"}},
		{"window ignored", func(*testing.T, *suite, *opts) wrongFunc {
			return func(c call) (answer, bool) {
				if !strings.HasPrefix(c.sql, when) {
					return answer{}, false
				}

				return c.as(set, c.args[:2]), true
			}
		}, []string{"last use "}},
		{"tiny fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failingNth(byID, 4)
		}, []string{"apikey: find key: fake: broken"}},
		{"tiny not written", func(*testing.T, *suite, *opts) wrongFunc {
			return func(c call) (answer, bool) {
				if !strings.HasPrefix(c.sql, when) {
					return answer{}, false
				}

				// Write only a key never written.
				if r := c.as("SELECT last_used_at FROM api_keys WHERE id = $1", c.args[1:2]).rows; r[0][0] != nil {
					return answer{}, true
				}

				return c.as(set, c.args[:2]), true
			}
		}, []string{"last use "}},
		{"off fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failingNth(byID, 5)
		}, []string{"LastUsed 0 wrote a use: "}},
	})
}

// TestWriteFailsNotices checks WriteFails fails when no warning is logged.
func TestWriteFailsNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testWriteFails }, []notice{
		{"no write", func(t *testing.T, _ *suite, _ *opts) wrongFunc {
			setConfig(t, apikey.Config{Prefix: "shop"})

			return nil
		}, []string{"warning lines "}},
	})
}

// TestDBErrorNotices checks DBError fails on each call that gets no guard
// error, as calls inside a listener do: the guard does not run there.
func TestDBErrorNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testDBError }, []notice{
		{"unguarded", func(t *testing.T, _ *suite, o *opts) wrongFunc {
			ctx := insideCtx(t)
			o.ctx = func() context.Context { return ctx }

			return nil
		}, []string{"call 0 = <nil>", "call 1 = <nil>", "call 2 = apikey: no such key", "call 3 = <nil>", "call 4 = <nil>"}},
	})
}

// TestListNotices checks List fails on a list that fails or holds the
// wrong rows.
func TestListNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testList }, []notice{
		{"fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing(byUser)
		}, []string{"List = "}},
		{"scopes", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byUser, func(_ call, a *answer) {
				for _, r := range a.rows {
					r[6] = "q"
				}
			})
		}, []string{"listed a = "}},
		{"actor", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byUser, func(_ call, a *answer) {
				for _, r := range a.rows {
					r[5] = ""
				}
			})
		}, []string{"listed b = "}},
		{"stranger", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byUser, func(c call, a *answer) {
				if c.args[0] == "u3" {
					a.rows = append(a.rows, []driver.Value{"X", "u3", "n", []byte{}, "user", "", "", time.Now(), nil, nil})
				}
			})
		}, []string{"List(u3) = "}},
	})
}

// TestLiveNotices checks Live fails on each step that misbehaves.
func TestLiveNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testLive }, []notice{
		{"expire fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing("UPDATE api_keys SET expires_at")
		}, []string{"fake: broken"}},
		{"lookup misses", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byID, func(_ call, a *answer) { a.rows = nil })
		}, []string{"Live(", "Live("}},
		{"revoke fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing("DELETE FROM api_keys WHERE id")
		}, []string{"apikey: revoke: fake: broken"}},
		{"revoke keeps", func(*testing.T, *suite, *opts) wrongFunc {
			return func(c call) (answer, bool) {
				return answer{n: 1}, strings.HasPrefix(c.sql, "DELETE FROM api_keys WHERE id")
			}
		}, []string{"Live after Revoke = true"}},
	})
}

// TestRevokeNotices checks Revoke fails on each delete that misbehaves.
func TestRevokeNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testRevoke }, []notice{
		{"another's", func(*testing.T, *suite, *opts) wrongFunc {
			return func(c call) (answer, bool) {
				return answer{n: 1}, strings.HasPrefix(c.sql, "DELETE FROM api_keys WHERE id")
			}
		}, []string{"Revoke of another's key = <nil>"}},
		{"all fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing("DELETE FROM api_keys WHERE user_id")
		}, []string{"apikey: revoke all: fake: broken"}},
		{"extra id", func(*testing.T, *suite, *opts) wrongFunc {
			return editing("DELETE FROM api_keys WHERE user_id", func(_ call, a *answer) {
				a.rows = append(a.rows, []driver.Value{"EXTRA"})
			})
		}, []string{"revoked "}},
	})
}

// TestFirstNotices checks First fails on a key that names another user and
// on an extra KeyRefused.
func TestFirstNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testFirst }, []notice{
		{"user", func(*testing.T, *suite, *opts) wrongFunc {
			return editing(byID, func(_ call, a *answer) { a.rows[0][1] = "u9" })
		}, []string{"shared token: "}},
		{"extra refused", func(t *testing.T, _ *suite, _ *opts) wrongFunc {
			o, req := other(t), garbage(t)

			return before(byID, func() { _, _ = o.keys.Identify(req) })
		}, []string{"refused "}},
	})
}

// TestConcurrentNotices checks Concurrent fails when a lookup fails.
func TestConcurrentNotices(t *testing.T) {
	check(t, func(s *suite) func(t testing.TB) { return s.testConcurrent }, []notice{
		{"lookup fails", func(*testing.T, *suite, *opts) wrongFunc {
			return failing(byID)
		}, []string{"request 0 refused"}},
	})
}

// TestHelperNotices checks each helper fails t when its step fails.
func TestHelperNotices(t *testing.T) {
	// A folder of migrations that db.Migrate refuses.
	refused := t.TempDir()
	if err := os.WriteFile(filepath.Join(refused, "0001_x.sql"), []byte("BEGIN;"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newSuite(t, fakeOpen)
	e := s.setup(t, testConfig)
	bad := &suite{open: fakeOpen, dir: refused}
	for _, tc := range []struct {
		name string
		o    opts
		run  func(t testing.TB)
		want string
	}{
		{"newSuite", opts{dirs: dirs(0, notDir(t))}, func(t testing.TB) { newSuite(t, fakeOpen) }, ""},
		{"setup", opts{}, func(t testing.TB) { s.setup(t, apikey.Config{Prefix: "B"}) }, ""},
		{"migrated", opts{}, func(t testing.TB) { bad.migrated(t) }, ""},
		{"migratedURL", opts{}, func(t testing.TB) { bad.migratedURL(t) }, ""},
		{"openDB", opts{}, func(t testing.TB) { s.openDB(t, "nope2://x") }, ""},
		{"create", opts{}, func(t testing.TB) { e.create(t, "", apikey.Options{}) }, "apikey"},
		{"lastUsed", opts{}, func(t testing.TB) { e.lastUsed(t, "NOPE") }, "last_used_at of NOPE: <nil>, 0 rows"},
		{"keysOn", opts{}, func(t testing.TB) { s.keysOn(t, e, apikey.Config{Prefix: "B"}) }, ""},
		{"bearer", opts{ctx: func() context.Context { return nil }}, func(t testing.TB) { bearer(t, "k") }, "net/http: nil Context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, record(t, tc.o, tc.run), tc.want)
		})
	}

	// flip turns an A into a B.
	if got := flip('A'); got != "B" {
		t.Errorf("flip('A') = %q", got)
	}

	// A Create that fails inside POST /keys fails the request.
	swap(t, failing("INSERT INTO api_keys"))
	webtest.New(t, e.r).Bearer("admin-secret-0123456789abcdef0123456789abcdef").PostJSON("/keys", nil).Status(http.StatusInternalServerError)
}

// TestBench checks Bench runs its loop, and stops on a failed lookup.
func TestBench(t *testing.T) {
	// Run each benchmark once.
	bt := flag.Lookup("test.benchtime")
	saved := bt.Value.String()
	t.Cleanup(func() { _ = bt.Value.Set(saved) })
	if err := bt.Value.Set("1x"); err != nil {
		t.Fatal(err)
	}

	if r := testing.Benchmark(func(b *testing.B) { Bench(b, fakeOpen) }); r.N != 1 {
		t.Fatalf("ran %d times, want 1", r.N)
	}

	// A failed lookup stops it.
	swap(t, failing(byID))
	if r := testing.Benchmark(func(b *testing.B) { Bench(b, fakeOpen) }); r.N != 0 {
		t.Fatalf("failed bench ran %d times, want 0", r.N)
	}
}
