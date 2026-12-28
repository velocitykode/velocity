// Package fake makes sample data for seeds and tests: names, emails,
// phone numbers, text, URLs, ids, numbers and times, in English.
//
// A Faker is deterministic: the same seed gives the same values in the same
// order. It draws only on its own source, never on a package-level one, so
// two Fakers never change each other's values.
//
//	f := fake.New(1)
//	name := f.Name()        // such as Ava Thompson
//	email := f.Email(7)     // then ava.thompson7@example.test
//	plan := fake.Pick(f, "free", "pro", "team")
//
// Emails and URLs use example.test and phone numbers the 555-0100 to
// 555-0199 range, both reserved so they reach no one. Email and Username
// build on the name made last, so they match it. Email, Username and Token
// take a number that keeps them unique; the rest can repeat.
//
// A bad argument, such as Int with min above max, is a bug in the calling
// code, so it panics, as math/rand does.
package fake

import (
	"math/rand/v2"
	"time"
)

// Faker makes sample values from one seed. It is not safe for use by more
// than one goroutine at a time; give each its own.
type Faker struct {
	// r is the random source.
	r *rand.Rand
	// first and last are the names made last, for Email and Username.
	first, last string
}

// New returns a Faker for seed.
func New(seed uint64) *Faker {
	return &Faker{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

// Int returns a number from min to max, both included. It panics when min
// is above max.
func (f *Faker) Int(min, max int) int {
	if min > max {
		panic("fake: Int min is above max")
	}

	// Work in uint64, so the full int range does not overflow.
	span := uint64(max) - uint64(min) + 1
	if span == 0 {
		return int(f.r.Uint64())
	}

	return min + int(f.r.Uint64N(span))
}

// Bool returns true or false.
func (f *Faker) Bool() bool { return f.r.IntN(2) == 0 }

// TimeBetween returns a time from from up to to, to excluded, in from's
// location. It returns from when the two are equal and panics when to is
// before from.
func (f *Faker) TimeBetween(from, to time.Time) time.Time {
	d := to.Sub(from)
	switch {
	case d < 0:
		panic("fake: TimeBetween to is before from")
	case d == 0:
		return from
	}

	return from.Add(time.Duration(f.r.Int64N(int64(d))))
}

// Pick returns one of items. It panics when there are none.
func Pick[T any](f *Faker, items ...T) T {
	if len(items) == 0 {
		panic("fake: Pick needs at least one item")
	}

	return items[f.r.IntN(len(items))]
}
