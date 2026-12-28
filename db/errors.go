package db

import (
	"errors"
	"fmt"
	"strings"

	"go.vel.build/velocity/problem"
)

// The errors both engines report alike, wrapped around the driver's error.
// Each is also its problem class, so the web package answers 404, 409 or 422.
var (
	// ErrNotFound means no row matched. Query never returns it; the app
	// does, when it wants a row and got none.
	ErrNotFound = problem.New(problem.NotFound, "db: not found")
	// ErrUnique means a row with the same unique value exists.
	ErrUnique = problem.New(problem.Conflict, "db: unique violation")
	// ErrForeignKey means a reference points at no row, or a row is still
	// referenced.
	ErrForeignKey = problem.New(problem.Conflict, "db: foreign key violation")
	// ErrNotNull means a column that needs a value got NULL.
	ErrNotNull = problem.New(problem.Invalid, "db: not null violation")
	// ErrCheck means a value broke a CHECK constraint.
	ErrCheck = problem.New(problem.Invalid, "db: check violation")
)

// mapErr returns err with its values cut from its text, wrapped in the
// error drv maps it to, so errors.Is finds both. Any other error stays as
// it is; nil stays nil.
func mapErr(drv Driver, err error) error {
	if err == nil {
		return nil
	}

	kind := drv.Kind(err)
	err = cutValues(err)
	if kind != nil {
		return fmt.Errorf("%w: %w", kind, err)
	}

	return err
}

// valueError is a driver's error with the values it quotes cut from its
// text, as statements never carry their arguments either. Unwrap gives the
// driver's error whole, to code that asks for it with errors.As.
type valueError struct {
	// err is the driver's error; text is its text without values.
	err  error
	text string
}

// Error returns the text without values.
func (e *valueError) Error() string { return e.text }

// Unwrap returns the driver's error.
func (e *valueError) Unwrap() error { return e.err }

// encodeSuffix returns the end of a pgx encode error that names no value,
// such as " into binary format for int4 (OID 23): ?", from rest, the text
// after "unable to encode "; "" when rest has no such end.
func encodeSuffix(rest string) string {
	// Find the suffix from the end, then the OID after it.
	end := max(strings.LastIndex(rest, " into binary format for "), strings.LastIndex(rest, " into text format for "))
	if end < 0 {
		return ""
	}

	tail := rest[end:]
	i := strings.Index(tail, " (OID ")
	if i < 0 {
		return ""
	}

	n := len(" (OID ")
	for n < len(tail[i:]) && '0' <= tail[i+n] && tail[i+n] <= '9' {
		n++
	}

	if n == len(" (OID ") || n == len(tail[i:]) || tail[i+n] != ')' {
		return ""
	}

	// Keep it through the OID; mark a cause that followed.
	keep := tail[:i+n+1]
	if len(tail) > len(keep) {
		keep += ": ?"
	}

	return keep
}

// scanPrefix starts the error database/sql gives for a value that does not
// scan.
const scanPrefix = "sql: Scan error on column index "

// cutValues returns err, or a valueError when its text quotes a value: an
// argument or a row value, such as a token typed where a uuid goes.
func cutValues(err error) error {
	text := err.Error()

	// A scan error names the column, which can be a literal of the query,
	// and a driver's cause can print the value unquoted: keep the column's
	// index, and db's own cause with its quotes cut.
	if rest, ok := strings.CutPrefix(text, scanPrefix); ok {
		index, _, _ := strings.Cut(rest, ",")
		cause := "the value does not fit its field"
		if c := errors.Unwrap(err); c != nil && strings.HasPrefix(c.Error(), "db: ") {
			cause = cutQuotes(c.Error())
		}

		return &valueError{err: err, text: scanPrefix + index + ": " + cause}
	}

	// The value pgx names when it cannot encode an argument ends at pgx's
	// fixed suffix, found from the end, as the value may hold the words
	// itself. The suffix is kept up to its "(OID n)"; the cause after it,
	// which can print the value again, goes, and so does the rest of a text
	// without that shape.
	if before, rest, ok := strings.Cut(text, "unable to encode "); ok {
		text = before + "unable to encode ?" + encodeSuffix(rest)
	}

	// Cut the quoted values.
	text = cutQuotes(text)

	if text == err.Error() {
		return err
	}

	return &valueError{err: err, text: text}
}

// cutQuotes returns text with everything from its first double quote to
// its last made "?", since a value may hold quotes of its own; to the end
// when there is one alone.
func cutQuotes(text string) string {
	i := strings.IndexByte(text, '"')
	if i < 0 {
		return text
	}

	end := len(text)
	if j := strings.LastIndexByte(text, '"'); j > i {
		end = j + 1
	}

	return text[:i] + `"?"` + text[end:]
}
