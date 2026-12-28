package sqlite_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/web"
)

// BenchmarkTrace serves a request that runs 5 queries on SQLite through the
// router, with tracing off, on with the trace not sent, and on with every
// trace sent to a local OTLP receiver.
func BenchmarkTrace(b *testing.B) {
	// A table with a few rows.
	d, err := dbOpen(b.Context(), "sqlite://:memory:")
	if err != nil {
		b.Fatal(err)
	}
	defer d.Close()

	ctx := b.Context()
	if _, err := db.Exec(ctx, d, `CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		b.Fatal(err)
	}

	for i := range 5 {
		if _, err := db.Exec(ctx, d, `INSERT INTO items (id, name) VALUES ($1, 'item')`, i+1); err != nil {
			b.Fatal(err)
		}
	}

	// A receiver that takes every export.
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
	}))
	defer recv.Close()

	// A route that runs 5 queries.
	route := func(w http.ResponseWriter, r *http.Request) error {
		var n int
		for i := range 5 {
			ids, err := db.Query[int64](r.Context(), d, `SELECT id FROM items WHERE id = $1`, i+1)
			if err != nil {
				return err
			}

			n += len(ids)
		}

		return web.JSON(w, n)
	}

	for _, bc := range []struct {
		name string
		send []string
		on   bool
	}{{"off", nil, false}, {"not-sent", []string{"errors"}, true}, {"sent", []string{"all"}, true}} {
		b.Run(bc.name, func(b *testing.B) {
			r := testkit.Router(b)
			r.Handle("GET /items", route)

			// Turn tracing on, to the receiver.
			var tr *trace.Tracer
			if bc.on {
				cfg := trace.DefaultConfig()
				cfg.Endpoint, cfg.Send, cfg.Rate = recv.URL, bc.send, 0
				if tr, err = trace.New(cfg, nil); err != nil {
					b.Fatal(err)
				}

				r.Trace(tr)
			}

			req := httptest.NewRequest("GET", "/items", nil)
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("status %d", w.Code)
				}
			}

			// Send what waits.
			b.StopTimer()
			if err := tr.Close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}
