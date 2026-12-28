package db_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.vel.build/velocity/db"
)

// person is a row the factory tests make.
type person struct {
	ID    int64  `db:"id"`
	Name  string `db:"name"`
	Email string `db:"email"`
}

// source is a small source of sample values, so these tests show that a
// factory takes any source, not only a fake.Faker.
func source(seed uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, seed)) }

// people makes person rows with a random name and an email from n.
func people() *db.Factory[person] {
	return db.NewFactory(`INSERT INTO people (name, email) VALUES ($1, $2) RETURNING id, name, email`, source,
		func(n int, r *rand.Rand) person {
			return person{Name: fmt.Sprintf("person %d", r.Uint64()), Email: fmt.Sprintf("p%d@example.test", n)}
		},
		func(p person) []any { return []any{p.Name, p.Email} })
}

// TestFactoryMake checks that row n has the same values in each factory
// with the same base, that edits run after the defaults, and that Base
// changes the values and shares the count.
func TestFactoryMake(t *testing.T) {
	a, b := people(), people()
	first, second := a.Make(), a.Make()
	if first != b.Make() || second != b.Make() || first == second {
		t.Fatalf("rows differ across factories: %v %v", first, second)
	}

	// Edits run in order, on the defaults.
	edited := people().Make(func(p *person) { p.Name += "!" }, func(p *person) { p.ID = int64(len(p.Name)) })
	if edited.Name != first.Name+"!" || edited.ID != int64(len(first.Name)+1) || edited.Email != first.Email {
		t.Errorf("edited %v; want %v with ! and its length", edited, first)
	}

	// Another base gives other values, counting on from the shared count.
	c := people()
	c.Make()
	third := c.Base(9).Make()
	next := c.Make()
	if third == second || !strings.HasSuffix(third.Email, "2@example.test") || !strings.HasSuffix(next.Email, "3@example.test") {
		t.Errorf("base 9 row 2 %v, then row 3 %v; want row 2 unlike base 1's %v", third, next, second)
	}
}

// TestFactoryParallel checks that goroutines sharing a factory get each n
// once.
func TestFactoryParallel(t *testing.T) {
	f := people()
	var mu sync.Mutex
	var emails []string
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				e := f.Make().Email
				mu.Lock()
				emails = append(emails, e)
				mu.Unlock()
			}
		})
	}

	wg.Wait()
	slices.Sort(emails)
	if len(slices.Compact(emails)) != 400 {
		t.Errorf("%d unique emails of 400", len(emails))
	}
}

// TestNewFactoryPanics checks that NewFactory refuses an insert that is
// not INSERT ... RETURNING, that skips a placeholder, or whose placeholders
// do not match the values, and that CreateN refuses a negative count.
func TestNewFactoryPanics(t *testing.T) {
	values := func(n int) func(person) []any {
		return func(person) []any { return make([]any, n) }
	}
	defaults := func(int, *rand.Rand) person { return person{} }
	for want, fn := range map[string]func(){
		"db: NewFactory needs an INSERT ... RETURNING": func() {
			db.NewFactory(`INSERT INTO people (name) VALUES ($1)`, source, defaults, values(1))
		},
		"db: NewFactory needs an INSERT ... RETURNING ": func() {
			db.NewFactory(`UPDATE people SET name = $1 RETURNING id`, source, defaults, values(1))
		},
		"db: NewFactory: the INSERT uses $3 but not $2": func() {
			db.NewFactory(`INSERT INTO people (name, email) VALUES ($1, $3) RETURNING id`, source, defaults, values(3))
		},
		"db: NewFactory: the INSERT takes 2 values ($2) but values returns 1": func() {
			db.NewFactory(`INSERT INTO people (name, email) VALUES ($1, $2) RETURNING id`, source, defaults, values(1))
		},
		"db: NewFactory: the INSERT uses a $n over $65535": func() {
			db.NewFactory(`INSERT INTO people (name) VALUES ($9223372036854775807) RETURNING id`, source, defaults, values(1))
		},
		"db: NewFactory: the INSERT uses a $n over $65535 ": func() {
			db.NewFactory(`INSERT INTO people (name) VALUES ($99999999999999999999) RETURNING id`, source, defaults, values(1))
		},
		"db: NewFactory: the INSERT uses a $n over $65535  ": func() {
			db.NewFactory(`INSERT INTO people (name) VALUES ($65536) RETURNING id`, source, defaults, values(1))
		},
		"db: CreateN n is negative": func() {
			people().CreateN(t.Context(), nil, -1)
		},
	} {
		func() {
			defer func() {
				if got := fmt.Sprint(recover()); got != strings.TrimRight(want, " ") {
					t.Errorf("got panic %q; want %q", got, want)
				}
			}()

			fn()
		}()
	}
}
