package fake

import (
	"fmt"
	"strings"
)

// Name returns a first and a last name, such as Ava Thompson.
func (f *Faker) Name() string { return f.FirstName() + " " + f.LastName() }

// FirstName returns a first name, such as Ava.
func (f *Faker) FirstName() string {
	f.first = Pick(f, firstNames...)

	return f.first
}

// LastName returns a last name, such as Thompson.
func (f *Faker) LastName() string {
	f.last = Pick(f, lastNames...)

	return f.last
}

// Email returns an address from the name made last and n, at example.test:
// ava.thompson7@example.test after Name returned Ava Thompson. A part of the
// name not made yet is made. Different values of n never give the same
// address. It panics when n is negative.
func (f *Faker) Email(n int) string {
	first, last := f.names()

	return fmt.Sprintf("%s.%s%d@example.test", first, last, count(n, "Email"))
}

// Username returns a login name from the name made last and n, such as
// avat7 after Name returned Ava Thompson. A part of the name not made yet is
// made. Different values of n never give the same name. It panics when n is
// negative.
func (f *Faker) Username(n int) string {
	first, last := f.names()

	return fmt.Sprintf("%s%c%d", first, last[0], count(n, "Username"))
}

// Phone returns a number in the 555-0100 to 555-0199 range reserved for
// fiction, with a US area code, such as +1 312 555 0142.
func (f *Faker) Phone() string {
	return fmt.Sprintf("+1 %s 555 01%02d", Pick(f, areaCodes...), f.r.IntN(100))
}

// names returns the first and last names made last in lower case, making
// each one not made yet.
func (f *Faker) names() (string, string) {
	if f.first == "" {
		f.first = Pick(f, firstNames...)
	}

	if f.last == "" {
		f.last = Pick(f, lastNames...)
	}

	return strings.ToLower(f.first), strings.ToLower(f.last)
}

// count returns n, or panics naming fn when it is negative.
func count(n int, fn string) int {
	if n < 0 {
		panic("fake: " + fn + " n is negative")
	}

	return n
}
