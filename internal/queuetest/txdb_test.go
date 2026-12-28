package queuetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/queue"
)

// init registers the database driver whose transactions do nothing.
func init() { db.Register(txDB{}) }

// txDB opens a database that runs no statement, whose transactions begin,
// commit and roll back doing nothing.
type txDB struct{}

// Schemes returns queuetest-tx.
func (txDB) Schemes() []string { return []string{"queuetest-tx"} }

// Engine returns SQLite.
func (txDB) Engine() db.Engine { return db.SQLite }

// Open returns a pool of txConns.
func (txDB) Open(context.Context, string) (*sql.DB, func() error, error) {
	return sql.OpenDB(txConn{}), nil, nil
}

// Kind knows no constraint error.
func (txDB) Kind(error) error { return nil }

// txConn is a connection, its own connector and its own transaction.
type txConn struct{}

// Connect returns the connection.
func (c txConn) Connect(context.Context) (driver.Conn, error) { return c, nil }

// Driver returns no driver; the pool never asks for one.
func (txConn) Driver() driver.Driver { return nil }

// Prepare refuses.
func (txConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no statements") }

// Close does nothing.
func (txConn) Close() error { return nil }

// Begin returns the connection as its transaction.
func (c txConn) Begin() (driver.Tx, error) { return c, nil }

// Commit does nothing.
func (txConn) Commit() error { return nil }

// Rollback does nothing.
func (txConn) Rollback() error { return nil }

// txSuite is a suite on txDB databases.
func txSuite() *suite {
	return &suite{open: func(testing.TB) string { return "queuetest-tx://x" }}
}

// countsWrongAt returns a bad store whose kth count, from 1, holds one job
// more.
func countsWrongAt(k int32) func() queue.Store {
	return func() queue.Store {
		var n atomic.Int32
		return &bad{Store: &mem{}, counts: func(s queue.Store, ctx context.Context) ([]queue.Count, error) {
			cs, err := s.Counts(ctx)
			if n.Add(1) == k {
				cs = append(cs, queue.Count{Queue: "default", Name: "welcome_mail", Ready: 1})
			}

			return cs, err
		}}
	}
}

// keptRefused returns a bad store that keeps its first push, yet says it
// refused it, so the queue sends no Pushed event for that job.
func keptRefused() queue.Store {
	var pushes atomic.Int32
	return &bad{Store: &mem{}, push: func(s queue.Store, ctx context.Context, recs ...queue.Record) error {
		err := s.Push(ctx, recs...)
		if pushes.Add(1) == 1 {
			return errBroken
		}

		return err
	}}
}

// TestAfterCommitNotices checks that AfterCommit passes the memory driver,
// and fails a store that counts a job too many, claims none, or says it
// refused a job it kept.
func TestAfterCommitNotices(t *testing.T) {
	s := txSuite()
	cases := []struct {
		name  string
		store func() queue.Store
		want  []string
	}{
		{"sound", func() queue.Store { return &mem{} }, nil},
		{"early", countsWrongAt(1), []string{"a job was sent before its transaction committed"}},
		{"direct", countsWrongAt(4), []string{"without a transaction: <nil>, 3 jobs"}},
		{"unclaimed", func() queue.Store {
			return &bad{Store: &mem{}, claim: func(queue.Store, context.Context, []string, map[string]time.Duration, int) ([]queue.Record, error) {
				return nil, nil
			}}
		}, []string{"Work = 0, <nil>"}},
		{"refused", keptRefused, []string{"2 Pushed events, want 3"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			replaceMem(t, c.store)
			if got := record(t, func(t testing.TB) { s.testAfterCommit(t.(*recorder)) }); !prefixed(got, c.want) {
				t.Errorf("got %q", got)
			}
		})
	}
}

// TestLostNotices checks that Lost fails a store whose push without a
// transaction gives another error.
func TestLostNotices(t *testing.T) {
	saved := lostDriver
	t.Cleanup(func() { lostDriver = saved })
	lostDriver = "memory"
	replaceMem(t, func() queue.Store {
		return &bad{Store: &mem{}, push: func(queue.Store, context.Context, ...queue.Record) error { return errBroken }}
	})

	got := record(t, func(t testing.TB) { txSuite().testLost(t.(*recorder)) })
	want := []string{`lacks "error=\"store down\""`, "Push = queue: push welcome_mail: broken"}
	if !prefixed(got, want) {
		t.Errorf("got %q", got)
	}
}

// TestSetupLogNotices checks that setup fails when its logger cannot be
// made.
func TestSetupLogNotices(t *testing.T) {
	replaceLog(t)
	got := record(t, func(t testing.TB) { txSuite().setup(t, queue.DefaultConfig()) })
	if !prefixed(got, []string{"no logger"}) {
		t.Errorf("got %q", got)
	}
}
