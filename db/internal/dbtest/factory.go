package dbtest

import (
	"errors"
	"strings"

	"go.vel.build/velocity/db"
	pub "go.vel.build/velocity/dbtest"
	"go.vel.build/velocity/fake"
)

// person is a row of the people table.
type person struct {
	ID    int64  `db:"id"`
	Name  string `db:"name"`
	Email string `db:"email"`
}

// peopleTable makes the people table on each engine.
func peopleTable(t T, d *db.DB) {
	t.Helper()

	var err error
	if d.Engine() == db.Postgres {
		_, err = db.Exec(t.Context(), d, `CREATE TABLE people (id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL, email TEXT NOT NULL UNIQUE)`)
	} else {
		_, err = db.Exec(t.Context(), d, `CREATE TABLE people (id INTEGER PRIMARY KEY, name TEXT NOT NULL, email TEXT NOT NULL UNIQUE)`)
	}

	if err != nil {
		t.Fatal(err)
	}
}

// newPerson and personValues are the defaults and values of a person.
var (
	newPerson    = func(n int, f *fake.Faker) person { return person{Name: f.Name(), Email: f.Email(n)} }
	personValues = func(p person) []any { return []any{p.Name, p.Email} }
)

// people makes person rows.
func people() *db.Factory[person] {
	return db.NewFactory(`INSERT INTO people (name, email) VALUES ($1, $2) RETURNING id, name, email`, fake.New, newPerson, personValues)
}

func testFactory(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		peopleTable(t, d)
		ctx := t.Context()
		f := people()

		// Create inserts the row and returns it with its new id.
		p, err := f.Create(ctx, d, func(p *person) { p.Name = "Ada Lovelace" })
		if err != nil || p.ID == 0 || p.Name != "Ada Lovelace" || !strings.HasSuffix(p.Email, "1@example.test") {
			t.Fatalf("Create: %+v, %v", p, err)
		}

		// CreateN inserts in order, each edit getting the index.
		ps, err := f.CreateN(ctx, d, 3, func(i int, p *person) { p.Name = strings.Repeat("x", i+1) })
		if err != nil || len(ps) != 3 || ps[0].Name != "x" || ps[2].Name != "xxx" || ps[0].ID >= ps[2].ID {
			t.Fatalf("CreateN: %+v, %v", ps, err)
		}

		// A unique clash fails Create, and stops CreateN after the rows
		// before it.
		if _, err := f.Create(ctx, d, func(q *person) { q.Email = p.Email }); !errors.Is(err, db.ErrUnique) {
			t.Errorf("Create clash: %v; want ErrUnique", err)
		}

		ps, err = f.CreateN(ctx, d, 3, func(i int, q *person) {
			if i == 1 {
				q.Email = p.Email
			}
		})
		if !errors.Is(err, db.ErrUnique) || len(ps) != 1 {
			t.Errorf("CreateN clash: %d rows, %v; want 1 and ErrUnique", len(ps), err)
		}

		// In a transaction that fails, CreateN adds nothing.
		before := countPeople(t, d)
		err = d.Tx(ctx, func(tx *db.Tx) error {
			_, err := f.CreateN(ctx, tx, 3, func(i int, q *person) {
				if i == 2 {
					q.Email = p.Email
				}
			})
			return err
		})
		if !errors.Is(err, db.ErrUnique) || countPeople(t, d) != before {
			t.Errorf("CreateN in a tx: %v, %d rows; want ErrUnique and %d", err, countPeople(t, d), before)
		}

		// An insert that returns no row is an error.
		skip := db.NewFactory(`INSERT INTO people (name, email) VALUES ($1, $2) ON CONFLICT (email) DO NOTHING RETURNING id, name, email`, fake.New, newPerson, personValues)
		if _, err := skip.Create(ctx, d, func(q *person) { q.Email = p.Email }); err == nil || err.Error() != "db: factory insert returned 0 rows, want 1" {
			t.Errorf("no row: %v", err)
		}
	})
}

func testFactoryInTestTx(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		peopleTable(t, d)

		// Rows made in a test's transaction are gone when the test ends.
		t.Run("in tx", func(t T) {
			tx := pub.Tx(t, d)
			if _, err := people().CreateN(t.Context(), tx, 5); err != nil {
				t.Fatal(err)
			}

			if n, err := db.Query[int64](t.Context(), tx, `SELECT count(*) FROM people`); err != nil || n[0] != 5 {
				t.Fatalf("in tx: %v rows, %v", n, err)
			}
		})

		if n := countPeople(t, d); n != 0 {
			t.Errorf("after the test: %d rows; want 0", n)
		}
	})
}

// countPeople returns the number of rows in people.
func countPeople(t T, d *db.DB) int64 {
	t.Helper()

	n, err := db.Query[int64](t.Context(), d, `SELECT count(*) FROM people`)
	if err != nil {
		t.Fatal(err)
	}

	return n[0]
}
