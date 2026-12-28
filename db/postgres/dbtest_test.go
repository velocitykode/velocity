package postgres_test

import (
	"fmt"
	"strings"
	"testing"

	"go.vel.build/velocity/db"
	pub "go.vel.build/velocity/dbtest"
)

// recorder is a testing.TB that keeps what Errorf says.
type recorder struct {
	testing.TB
	msgs []string
}

// Helper does nothing.
func (r *recorder) Helper() {}

// Errorf keeps the message.
func (r *recorder) Errorf(format string, args ...any) {
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

// TestDBTestTx checks that Tx works on Postgres: a test's rows are gone
// after it, and a rollback that fails is reported.
func TestDBTestTx(t *testing.T) {
	each(t, func(t *testing.T, d *db.DB) {
		if _, err := db.Exec(t.Context(), d, `CREATE TABLE notes (id INTEGER PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}

		// The test's insert is rolled back when it ends.
		t.Run("insert", func(t *testing.T) {
			tx := pub.Tx(t, d)
			if _, err := db.Exec(t.Context(), tx, `INSERT INTO notes (id) VALUES (1)`); err != nil {
				t.Fatal(err)
			}
		})

		if n, err := db.Query[int64](t.Context(), d, `SELECT count(*) FROM notes`); err != nil || n[0] != 0 {
			t.Errorf("after the test: %v rows, %v; want 0", n, err)
		}

		// A connection that ends under the transaction fails the rollback.
		r := &recorder{}
		t.Run("ended", func(t *testing.T) {
			r.TB = t
			tx := pub.Tx(r, d)
			if _, err := db.Exec(t.Context(), tx, `SELECT pg_terminate_backend(pg_backend_pid())`); err == nil {
				t.Error("terminate: no error")
			}
		})

		if len(r.msgs) != 1 || !strings.HasPrefix(r.msgs[0], "dbtest: rollback: ") {
			t.Errorf("ended: %q", r.msgs)
		}
	})
}
