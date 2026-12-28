package oauthtest

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/oauth"
)

// notes are the messages a recorder keeps, from any goroutine.
type notes struct {
	mu   sync.Mutex
	list []string
}

// add keeps msg.
func (n *notes) add(msg string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.list = append(n.list, msg)
}

// recorder is a T that keeps what a test reports instead of failing, and
// ends the goroutine on a Fatal as testing does.
type recorder struct {
	*testing.T
	notes *notes
	// tempDir, when set, answers TempDir.
	tempDir func() string
	// bubble marks a recorder of a synctest bubble's T.
	bubble bool
}

// Helper does nothing.
func (recorder) Helper() {}

// Error keeps the message.
func (r recorder) Error(args ...any) { r.notes.add(fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r recorder) Errorf(format string, args ...any) { r.notes.add(fmt.Sprintf(format, args...)) }

// Fatal keeps the message and ends the goroutine.
func (r recorder) Fatal(args ...any) {
	r.Error(args...)
	r.end()
}

// Fatalf keeps the message and ends the goroutine.
func (r recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.end()
}

// end ends the goroutine. In a bubble it first lets the bubble's clock run
// an hour, so goroutines the test started finish before the bubble ends.
func (r recorder) end() {
	if r.bubble {
		time.Sleep(time.Hour)
	}

	r.T.SkipNow()
}

// TempDir returns tempDir's folder when set.
func (r recorder) TempDir() string {
	if r.tempDir != nil {
		return r.tempDir()
	}

	return r.T.TempDir()
}

// Bubble runs f in a synctest bubble with a recorder of the bubble's T.
func (r recorder) Bubble(f func(t T)) {
	synctest.Test(r.T, func(t *testing.T) { f(recorder{T: t, notes: r.notes, tempDir: r.tempDir, bubble: true}) })
}

// record runs test with a recorder, which edit may change, and returns
// what it reported.
func record(t *testing.T, test func(t T), edit ...func(r *recorder)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	n := &notes{}
	t.Run("recorded", func(t *testing.T) {
		r := recorder{T: t, notes: n}
		for _, e := range edit {
			e(&r)
		}

		test(r)
	})

	return n.list
}

// errFault is the error a rule fails a statement with.
var errFault = errors.New("fault: refused")

// rule changes one statement: the nth, from 1, whose words hold key, or
// are key after a leading =, or every one when n is 0.
type rule struct {
	key string
	n   int64
	// fail fails it; skip runs nothing and gives one row changed; pre runs
	// first, on its store; post changes what it gives back.
	fail, skip bool
	pre        func(st *store)
	post       func(res *result)
	// after, when set, is a rule that has to match first: this one counts
	// only what comes behind its nth statement.
	after *rule
	// seen counts the statements that matched.
	seen atomic.Int64
}

// quiet are the stores no rule counts or changes.
var quiet sync.Map

// apply puts rules in force until t ends.
func apply(t testing.TB, rules ...*rule) {
	t.Helper()
	setFault(t, func(st *store, q string, args []driver.Value) (*result, error) {
		if _, ok := quiet.Load(st); ok {
			return nil, nil
		}

		// Count the statement for every rule of it, then act on the hits.
		w := words(q)
		var hits []*rule
		for _, r := range rules {
			if exact, ok := strings.CutPrefix(r.key, "="); ok && w != exact || !ok && !strings.Contains(w, r.key) {
				continue
			}

			if r.after != nil && r.after.seen.Load() < r.after.n {
				continue
			}

			if n := r.seen.Add(1); r.n == 0 || n == r.n {
				hits = append(hits, r)
			}
		}

		for _, r := range hits {
			if r.pre != nil {
				r.pre(st)
			}

			switch {
			case r.fail:
				return nil, errFault
			case r.skip:
				return &result{n: 1}, nil
			case r.post != nil:
				res, err := st.exec(q, args)
				if err == nil {
					r.post(&res)
				}

				return &res, err
			}
		}

		return nil, nil
	})
}

// failAt fails the nth statement of key.
func failAt(key string, n int64) *rule { return &rule{key: key, n: n, fail: true} }

// failAfter fails the first statement of key that comes after the nth of
// event. Code that polls runs key as often as the machine is slow, so a
// count from the start would hit another one each time.
func failAfter(key, event string, n int64) []*rule {
	mark := &rule{key: event, n: n}

	return []*rule{mark, {key: key, n: 1, fail: true, after: mark}}
}

// skipAt runs nothing for the nth statement of key, as if it changed a row.
func skipAt(key string, n int64) *rule { return &rule{key: key, n: n, skip: true} }

// alterAt changes what the nth statement of key gives back.
func alterAt(key string, n int64, post func(res *result)) *rule {
	return &rule{key: key, n: n, post: post}
}

// runAt runs pre ahead of the nth statement of key.
func runAt(key string, n int64, pre func(st *store)) *rule {
	return &rule{key: key, n: n, pre: pre}
}

// set returns a post that sets column col of every row to v.
func set(col string, v driver.Value) func(res *result) {
	return func(res *result) {
		for i, c := range res.cols {
			if c == col {
				for _, r := range res.rows {
					r[i] = v
				}
			}
		}
	}
}

// filler are the values a row added by addRow takes, by column.
var filler = map[string]driver.Value{
	"id": "x", "user_id": "u1", "client_id": "cli", "client_name": "", "resource": mcpURL, "scopes": "[]", "redirect_uri": appCB,
	"origin": "app", "name": "x", "uri": "", "logo": "", "redirect_uris": "[]",
	"owner": "u1", "issuer": "https://x.test", "access": "x", "expires_at": time.Now().UTC(), "updated_at": time.Now().UTC(), "created_at": time.Now().UTC(), "used_at": time.Now().UTC(),
}

// addRow is a post that adds a row of filler values.
func addRow(res *result) {
	r := make([]driver.Value, len(res.cols))
	for i, c := range res.cols {
		r[i] = filler[c]
	}

	res.rows = append(res.rows, r)
}

// fresh is a post that makes every token row last an hour from now.
func fresh(res *result) {
	set("expires_at", time.Now().Add(time.Hour).UTC())(res)
	set("updated_at", time.Now().UTC())(res)
}

// count returns a post that gives n rows changed.
func count(n int64) func(res *result) { return func(res *result) { res.n = n } }

// empty is a post that drops every row.
func empty(res *result) { res.rows = nil }

// twice is a post that gives every row twice.
func twice(res *result) { res.rows = append(res.rows, res.rows...) }

// first is a post that keeps the first row only.
func first(res *result) { res.rows = res.rows[:min(len(res.rows), 1)] }

// refuseCalls makes the app's client refuse each call to host until t
// ends; path, when set, limits it to that path.
func refuseCalls(t testing.TB, host, path string) { refuseCallAt(t, host, path, 0) }

// refuseCallAt makes the app's client refuse the nth call to host and
// path, or every one when n is 0, until t ends.
func refuseCallAt(t testing.TB, host, path string, n int64) {
	t.Helper()
	var seen atomic.Int64
	testkit.Events(t, event.Before(func(_ context.Context, c httpclient.Call) error {
		if c.Host != host || path != "" && c.Path != path {
			return nil
		}

		if k := seen.Add(1); n == 0 || k == n {
			return errFault
		}

		return nil
	}))
}

// side returns an env on its own database, which no rule touches, with a
// redeemed grant of public client cli for u1 and a code not redeemed.
func (s *suite) side(t *testing.T) *env {
	t.Helper()

	// Open its own store and keep the rules off it.
	url := openFake(t)
	d := s.openDB(t, url)
	if _, err := db.Migrate(t.Context(), d, os.DirFS(s.dir)); err != nil {
		t.Fatal(err)
	}

	st, _ := stores.Load(url)
	quiet.Store(st, true)
	t.Cleanup(func() { quiet.Delete(st) })

	// Give it a grant.
	x := s.setupOn(t, d, nil)
	x.client(t, "cli", false)
	x.redeem(t, "cli", x.code(t, "cli", "apps:read"))

	return x
}

// replay returns the rules that give the rows of the from-th statement of
// key again as those of the to-th.
func replay(key string, from, to int64) []*rule {
	var kept [][]driver.Value
	return []*rule{
		alterAt(key, from, func(res *result) { kept = res.rows }),
		alterAt(key, to, func(res *result) { res.rows = kept }),
	}
}

// sideConnector returns an env with the Connector, paired with the app's
// own Issuer, on its own database, which no rule touches.
func (s *suite) sideConnector(t *testing.T) *env {
	t.Helper()

	// Open its own store and keep the rules off it.
	url := openFake(t)
	d := s.openDB(t, url)
	if _, err := db.Migrate(t.Context(), d, os.DirFS(s.dir)); err != nil {
		t.Fatal(err)
	}

	st, _ := stores.Load(url)
	quiet.Store(st, true)
	t.Cleanup(func() { quiet.Delete(st) })

	return s.setupOn(t, d, connectorFields(nil), oauth.Pair(mcpURL, iss))
}

// revokeAt returns a rule that, ahead of the nth statement starting with
// prefix, revokes x's grants, which tells GrantRevoked once more.
func revokeAt(x *env, prefix string, n int64) *rule {
	return runAt(prefix, n, func(*store) {
		if err := x.svc.Issuer.RevokeAll(context.Background(), "u1"); err != nil {
			panic(err)
		}
	})
}
