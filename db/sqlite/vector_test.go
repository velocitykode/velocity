package sqlite_test

import (
	"errors"
	"math"
	"strings"
	"testing"

	"go.vel.build/velocity/db"
)

// num is one REAL or NULL result.
type num struct {
	V *float64 `db:"v"`
}

// v reads the one number, or nil for NULL, a query gave.
func v(t *testing.T, rows []num, err error) (*float64, error) {
	t.Helper()

	if err != nil {
		return nil, err
	}

	return rows[0].V, nil
}

func TestVectorFunctions(t *testing.T) {
	each(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		a, b := db.Vector{1, 2, 3}, db.Vector{4, -5, 6}

		// Each function's value against the hand-computed one.
		check := func(name string, w float64, rows []num, err error) {
			t.Helper()
			got, err := v(t, rows, err)
			if err != nil || got == nil || math.Abs(*got-w) > 1e-6 {
				t.Fatalf("%s = %v, %v; want %v", name, got, err, w)
			}
		}

		rows, err := db.Query[num](ctx, d, `SELECT cosine_distance($1, $2) AS v`, a, b)
		check("cosine", 1-12/(math.Sqrt(14)*math.Sqrt(77)), rows, err)
		rows, err = db.Query[num](ctx, d, `SELECT l2_distance($1, $2) AS v`, a, b)
		check("l2", math.Sqrt(9+49+9), rows, err)
		rows, err = db.Query[num](ctx, d, `SELECT inner_product($1, $2) AS v`, a, b)
		check("inner", 12, rows, err)
		rows, err = db.Query[num](ctx, d, `SELECT vector_dims($1) AS v`, a)
		check("dims", 3, rows, err)

		// The cosine stays in range for a vector and itself.
		rows, err = db.Query[num](ctx, d, `SELECT cosine_distance($1, $1) AS v`, db.Vector{0.1, 0.7, 0.3})
		if got, err := v(t, rows, err); err != nil || *got < 0 {
			t.Fatalf("self = %v, %v", got, err)
		}

		// NULL in each place gives NULL; a zero vector has no cosine.
		var none *db.Vector
		nulls := [][]num{}
		rows, err = db.Query[num](ctx, d, `SELECT cosine_distance($1, $2) AS v`, a, none)
		nulls = append(nulls, rows)
		rows2, err2 := db.Query[num](ctx, d, `SELECT l2_distance($1, $2) AS v`, none, a)
		nulls = append(nulls, rows2)
		rows3, err3 := db.Query[num](ctx, d, `SELECT vector_dims($1) AS v`, none)
		nulls = append(nulls, rows3)
		rows4, err4 := db.Query[num](ctx, d, `SELECT cosine_distance($1, $2) AS v`, a, db.Vector{0, 0, 0})
		nulls = append(nulls, rows4)
		for i, e := range []error{err, err2, err3, err4} {
			if e != nil || nulls[i][0].V != nil {
				t.Fatalf("null case %d = %v, %v", i, nulls[i], e)
			}
		}

		// Text, the wrong length and a BLOB past MaxDims fail.
		bad := func(want string) func([]num, error) {
			return func(_ []num, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want %q", err, want)
				}
			}
		}

		bad("want a db.Vector BLOB")(db.Query[num](ctx, d, `SELECT cosine_distance($1, '[1,2,3]') AS v`, a))
		bad("want a db.Vector BLOB")(db.Query[num](ctx, d, `SELECT inner_product('[1,2,3]', $1) AS v`, a))
		bad("different vector dimensions 3 and 2")(db.Query[num](ctx, d, `SELECT l2_distance($1, $2) AS v`, a, db.Vector{1, 2}))
		bad("64004 bytes")(db.Query[num](ctx, d, `SELECT vector_dims(zeroblob(64004)) AS v`))
		bad("3 bytes")(db.Query[num](ctx, d, `SELECT vector_dims(x'010203') AS v`))
		bad("want a db.Vector BLOB")(db.Query[num](ctx, d, `SELECT vector_dims('x') AS v`))
	})
}

// TestVectorSearch ranks rows by distance, a zero row last, and holds a
// column to one length with a CHECK.
func TestVectorSearch(t *testing.T) {
	each(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		if _, err := db.Exec(ctx, d, `CREATE TABLE docs (id INTEGER PRIMARY KEY, embedding vector(3) NOT NULL CHECK (vector_dims(embedding) = 3))`); err != nil {
			t.Fatal(err)
		}

		for i, v := range []db.Vector{{0, 0, 0}, {1, 0, 0}, {0.9, 0.1, 0}, {0, 1, 0}} {
			if _, err := db.Exec(ctx, d, `INSERT INTO docs (id, embedding) VALUES ($1, $2)`, i+1, v); err != nil {
				t.Fatal(err)
			}
		}

		type hit struct {
			ID       int64    `db:"id"`
			Distance *float64 `db:"distance"`
		}
		hits, err := db.Query[hit](ctx, d, `SELECT id, cosine_distance(embedding, $1) AS distance FROM docs ORDER BY distance NULLS LAST LIMIT 4`, db.Vector{1, 0, 0})
		if err != nil {
			t.Fatal(err)
		}

		if len(hits) != 4 || hits[0].ID != 2 || hits[1].ID != 3 || hits[2].ID != 4 || hits[3].ID != 1 || hits[3].Distance != nil {
			t.Fatalf("hits = %+v", hits)
		}

		// A vector of another length breaks the column's CHECK.
		if _, err := db.Exec(ctx, d, `INSERT INTO docs (id, embedding) VALUES ($1, $2)`, 9, db.Vector{1, 2}); !errors.Is(err, db.ErrCheck) {
			t.Fatalf("short = %v", err)
		}
	})
}
