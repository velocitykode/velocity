package dbtest

import (
	"errors"
	"math"
	"slices"

	"go.vel.build/velocity/db"
)

// doc is a row of the docs table.
type doc struct {
	ID  int64      `db:"id"`
	Emb db.Vector  `db:"emb"`
	Opt *db.Vector `db:"opt"`
}

// docsTable makes the docs table on d, or skips t on a Postgres server
// without the pgvector extension.
func docsTable(t T, d *db.DB) {
	t.Helper()

	// Postgres needs pgvector; SQLite keeps the BLOB a Vector binds as.
	ctx := t.Context()
	if d.Engine() == db.Postgres {
		if _, err := db.Exec(ctx, d, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
			t.Skipf("pgvector is not installed on the test server: %v", err)
		}
	}

	if _, err := db.Exec(ctx, d, `CREATE TABLE docs (id BIGINT PRIMARY KEY, emb vector(3) NOT NULL, opt vector(3))`); err != nil {
		t.Fatal(err)
	}
}

// testVector writes Vectors and reads them back exactly, NULL included,
// and refuses a bad one before the SQL runs.
func testVector(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		docsTable(t, d)
		ctx := t.Context()

		// Write a Vector, a *Vector and a nil *Vector.
		v := db.Vector{0.9, -1.5e-7, math.MaxFloat32}
		opt := db.Vector{1, 2, 3}
		if _, err := db.Exec(ctx, d, `INSERT INTO docs (id, emb, opt) VALUES ($1, $2, $3)`, 1, v, &opt); err != nil {
			t.Fatal(err)
		}

		var none *db.Vector
		if _, err := db.Exec(ctx, d, `INSERT INTO docs (id, emb, opt) VALUES ($1, $2, $3)`, 2, v, none); err != nil {
			t.Fatal(err)
		}

		// Read them back to the bit.
		rows, err := db.Query[doc](ctx, d, `SELECT id, emb, opt FROM docs ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}

		if len(rows) != 2 || !slices.Equal(rows[0].Emb, v) || rows[0].Opt == nil || !slices.Equal(*rows[0].Opt, opt) || rows[1].Opt != nil {
			t.Fatalf("rows = %+v", rows)
		}

		// The nearest row comes first, by the engine's own form.
		if _, err := db.Exec(ctx, d, `INSERT INTO docs (id, emb) VALUES ($1, $2)`, 3, db.Vector{1, 2, 3}); err != nil {
			t.Fatal(err)
		}

		near, err := db.Query[doc](ctx, d, `SELECT id, emb, opt FROM docs ORDER BY cosine_distance(emb, $1) LIMIT 1`, db.Vector{1, 2, 3.1})
		if d.Engine() == db.Postgres {
			near, err = db.Query[doc](ctx, d, `SELECT id, emb, opt FROM docs ORDER BY emb <=> $1 LIMIT 1`, db.Vector{1, 2, 3.1})
		}

		if err != nil || len(near) != 1 || near[0].ID != 3 {
			t.Fatalf("nearest = %+v, %v", near, err)
		}

		// A NaN, an empty vector and one past MaxDims fail before the SQL,
		// as does an Inf in a query, so no row is added.
		var refused []error
		for _, bad := range []db.Vector{{float32(math.NaN())}, {}, make(db.Vector, db.MaxDims+1)} {
			_, err := db.Exec(ctx, d, `INSERT INTO docs (id, emb) VALUES ($1, $2)`, 4, bad)
			refused = append(refused, err)
		}

		_, err = db.Query[doc](ctx, d, `SELECT id, emb, opt FROM docs WHERE emb = $1`, db.Vector{float32(math.Inf(1))})
		refused = append(refused, err)

		n, err := db.Query[int64](ctx, d, `SELECT count(*) FROM docs`)
		if slices.ContainsFunc(refused, notVector) || err != nil || n[0] != 3 {
			t.Fatalf("bad vectors, then an Inf in a query: %v; then %v rows, %v; want each ErrVector, then 3 rows", refused, n, err)
		}
	})
}

// notVector reports whether err is not ErrVector.
func notVector(err error) bool { return !errors.Is(err, db.ErrVector) }
