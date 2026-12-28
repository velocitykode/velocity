package db

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
)

// Factory makes rows of type T for seeds and tests and inserts them. Row n,
// numbered from 1 per factory for the life of the process, also across
// goroutines, gets values unique to n and the same for the same base seed,
// so a test can count on unique values, not on which rows it gets.
type Factory[T any] struct {
	// insert is the INSERT ... RETURNING the rows go in with.
	insert constant
	// row makes row n from the seed of its source.
	row func(seed uint64, n int) T
	// values returns the arguments of insert for a row, in $n order.
	values func(T) []any
	// base is the seed each row's source starts from.
	base uint64
	// n counts the rows made, shared with the copies Base returns.
	n *atomic.Int64
}

// NewFactory returns a factory that makes row n with defaults, from its own
// source, source(seed), and inserts it with insert. fake.New fits source:
//
//	var Users = db.NewFactory(
//		`INSERT INTO users (name, email) VALUES ($1, $2) RETURNING id, name, email`,
//		fake.New,
//		func(n int, f *fake.Faker) User { return User{Name: f.Name(), Email: f.Email(n)} },
//		func(u User) []any { return []any{u.Name, u.Email} },
//	)
//
// insert is a constant INSERT ... RETURNING whose $1, $2 ... are the
// values values returns for a row, in order. The RETURNING columns are read
// back into the row Create returns, as Query reads them. It panics when
// insert is not an INSERT ... RETURNING, when it skips a number below its
// highest $n, or when that $n is not the number of values for row 1's
// defaults.
func NewFactory[T, S any](insert constant, source func(seed uint64) S, defaults func(n int, s S) T, values func(T) []any) *Factory[T] {
	// The insert must read the row back.
	first, returning, high, gap := insertShape(string(insert))
	if first != "INSERT" || !returning {
		panic("db: NewFactory needs an INSERT ... RETURNING")
	}

	// Its placeholders must be $1 to $high, at most maxArgs, each used, and
	// match the values of a row.
	if high > maxArgs {
		panic(fmt.Sprintf("db: NewFactory: the INSERT uses a $n over $%d", maxArgs))
	}

	if gap > 0 {
		panic(fmt.Sprintf("db: NewFactory: the INSERT uses $%d but not $%d", high, gap))
	}

	row := func(seed uint64, n int) T { return defaults(n, source(seed)) }
	f := &Factory[T]{insert: insert, row: row, values: values, base: 1, n: new(atomic.Int64)}
	if got := len(values(row(f.seed(1), 1))); got != high {
		panic(fmt.Sprintf("db: NewFactory: the INSERT takes %d values ($%d) but values returns %d", high, high, got))
	}

	return f
}

// Base returns a copy of f whose row sources start from seed base, not 1,
// so its rows get other values. The copy shares f's count, so n stays unique.
func (f *Factory[T]) Base(base uint64) *Factory[T] {
	c := *f
	c.base = base

	return &c
}

// Make returns the next row with its defaults and edits, without inserting
// it.
func (f *Factory[T]) Make(edit ...func(*T)) T {
	n := int(f.n.Add(1))
	row := f.row(f.seed(n), n)
	for _, e := range edit {
		e(&row)
	}

	return row
}

// Create makes the next row like Make, inserts it with q and returns the
// row the RETURNING columns read back.
func (f *Factory[T]) Create(ctx context.Context, q Querier, edit ...func(*T)) (T, error) {
	return f.create(ctx, q, f.Make(edit...))
}

// CreateN creates n rows in order, each edit getting the row's index from 0,
// and stops at the first error, returning the rows made before it. Pass a
// *Tx to insert all or none; it panics when n is negative.
func (f *Factory[T]) CreateN(ctx context.Context, q Querier, n int, edit ...func(i int, t *T)) ([]T, error) {
	if n < 0 {
		panic("db: CreateN n is negative")
	}

	out := make([]T, 0, n)
	for i := range n {
		row, err := f.create(ctx, q, f.Make(func(t *T) {
			for _, e := range edit {
				e(i, t)
			}
		}))
		if err != nil {
			return out, err
		}

		out = append(out, row)
	}

	return out, nil
}

// create inserts row and returns what the RETURNING columns read back.
func (f *Factory[T]) create(ctx context.Context, q Querier, row T) (T, error) {
	var zero T
	rows, err := Query[T](ctx, q, f.insert, f.values(row)...)
	switch {
	case err != nil:
		return zero, err
	case len(rows) != 1:
		return zero, fmt.Errorf("db: factory insert returned %d rows, want 1", len(rows))
	}

	return rows[0], nil
}

// seed returns the seed of row n's source: the same for the same base and
// n.
func (f *Factory[T]) seed(n int) uint64 {
	// Mix base and n with SplitMix64, so nearby rows get far apart seeds.
	z := f.base + uint64(n)*0x9e3779b97f4a7c15
	z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
	z = (z ^ z>>27) * 0x94d049bb133111eb

	return z ^ z>>31
}

// insertShape returns the first word of sql in upper case, whether it has
// the word RETURNING, its highest $n placeholder and the lowest number
// below that with no placeholder, or 0, skipping strings, quoted names and
// comments.
func insertShape(sql string) (string, bool, int, int) {
	first, returning, used := "", false, map[int]bool{}
	for i := 0; i < len(sql); {
		c, skip := sql[i], 0
		tag := ""
		if c == '$' {
			tag = dollarTag(sql[i:])
		}

		switch {
		case c == '-' && strings.HasPrefix(sql[i:], "--"):
			skip = lineEnd(sql[i:])
		case c == '/' && strings.HasPrefix(sql[i:], "/*"):
			skip = skipComment(sql[i:], true)
		case c == '\'' || c == '"' || c == '`':
			skip = skipQuoted(sql[i:], c, c == '\'' && escaped(sql, i))
		case tag != "":
			skip = len(tag) + skipTo(sql[i+len(tag):], tag)
		case c == '$':
			// A placeholder: $ and its digits.
			n := 1
			for n < len(sql[i:]) && '0' <= sql[i+n] && sql[i+n] <= '9' {
				n++
			}

			// A number over maxArgs counts as maxArgs+1, so the search for
			// a gap stays short; a $ without digits counts as 0.
			p, err := strconv.Atoi(sql[i+1 : i+n])
			if n > 1 && (err != nil || p > maxArgs) {
				p = maxArgs + 1
			}

			used[p] = true
			i += n
		case wordStart(c):
			// A word: note the first, and RETURNING.
			n := 1
			for n < len(sql[i:]) && wordByte(sql[i+n]) {
				n++
			}

			w := strings.ToUpper(sql[i : i+n])
			if first == "" {
				first = w
			}

			returning = returning || w == "RETURNING"
			i += n
		default:
			i++
		}

		i += skip
	}

	// Find the highest placeholder, then the first number it skips.
	high, gap := 0, 0
	for p := range used {
		high = max(high, p)
	}

	for p := high; p >= 1; p-- {
		if !used[p] {
			gap = p
		}
	}

	return first, returning, high, gap
}
