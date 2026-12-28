package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"go.vel.build/velocity/internal/probe"
)

// constant is SQL text. It is unexported, so an untyped string constant
// converts to it and a string variable does not. Generic code whose type
// parameter is ~string, and reflect through Exec's or Query's type, can
// still convert to it.
type constant string

// ErrColumns means the columns of a result do not fit the type Query reads
// them into.
var ErrColumns = errors.New("db: columns do not fit")

// Query runs query, a constant, with args and returns its rows as T: a
// struct whose db tags name the columns, or one value for a one-column
// result. No rows gives an empty slice, never nil.
func Query[T any](ctx context.Context, q Querier, query constant, args ...any) ([]T, error) {
	// Learn T's columns before touching the database.
	rt, err := rowTypeOf(reflect.TypeFor[T]())
	if err != nil {
		return nil, err
	}

	// Let the Statement listeners stop it.
	if err := checkQuery(ctx, q, string(query)); err != nil {
		return nil, err
	}

	// Run the query and read its rows inside its span.
	var start time.Time
	if watched() {
		start = time.Now()
	}

	op := probe.Start(ctx, probe.DB, string(query), engineName(q), nil)
	out, err := query1[T](ctx, q, rt, query, args)
	op.End(0, err)
	ranQuery(ctx, q, string(query), start, err)

	return out, err
}

// engineName returns the engine q runs on, as a span names it.
func engineName(q Querier) string {
	if !probe.On() {
		return ""
	}

	return q.Engine().String()
}

// query1 runs query with args and reads its rows as T, whose columns rt
// knows.
func query1[T any](ctx context.Context, q Querier, rt *rowType, query constant, args []any) ([]T, error) {
	// Run the query.
	bound, err := bindArgs(q.Engine(), args)
	if err != nil {
		return nil, err
	}

	rows, err := q.query(ctx, string(query), bound)
	if err != nil {
		return nil, mapErr(q.drv(), err)
	}
	defer rows.Close()

	// Match each column to its field by name. Columns fails only when the
	// rows closed under a context that just ended.
	cols, err := rows.Columns()
	var paths [][]int
	if err == nil {
		paths, err = rt.match(cols)
	}

	if err != nil {
		return nil, err
	}

	// Read each row into a new T.
	out := []T{}
	dests := make([]any, len(paths))
	for rows.Next() {
		var v T
		row := reflect.ValueOf(&v).Elem()
		for i, path := range paths {
			f := row
			if path != nil {
				f = row.FieldByIndex(path)
			}

			dests[i] = dest(f.Addr().Interface())
		}

		if err := rows.Scan(dests...); err != nil {
			return nil, cutValues(err)
		}

		out = append(out, v)
	}

	return out, mapErr(q.drv(), rows.Err())
}

// Exec runs query, a constant as for Query, with args and returns the number
// of rows it changed.
func Exec(ctx context.Context, q Querier, query constant, args ...any) (int64, error) {
	return exec(ctx, q, string(query), args)
}

// exec runs query with args inside its span and returns the number of rows
// it changed.
func exec(ctx context.Context, q Querier, query string, args []any) (int64, error) {
	// Let the Statement listeners stop it.
	if err := checkQuery(ctx, q, query); err != nil {
		return 0, err
	}

	// Run it inside its span.
	var start time.Time
	if watched() {
		start = time.Now()
	}

	op := probe.Start(ctx, probe.DB, query, engineName(q), nil)
	n, err := exec1(ctx, q, query, args)
	op.End(0, err)
	ranQuery(ctx, q, query, start, err)

	return n, err
}

// exec1 runs query with args and returns the number of rows it changed.
func exec1(ctx context.Context, q Querier, query string, args []any) (int64, error) {
	bound, err := bindArgs(q.Engine(), args)
	if err != nil {
		return 0, err
	}

	res, err := q.exec(ctx, query, bound)
	if err != nil {
		return 0, mapErr(q.drv(), err)
	}

	return res.RowsAffected()
}

// maxArgs is the most arguments a statement takes: the most Postgres's
// protocol carries.
const maxArgs = 65535

// bindArgs returns args as engine e stores them: each time in UTC and cut
// to the microsecond, which is all Postgres keeps, and each Vector in e's
// form. It fails with ErrVector for a Vector e cannot store, and for more
// than 65535 args.
func bindArgs(e Engine, args []any) ([]any, error) {
	// Refuse more arguments than a statement takes, before the driver.
	if len(args) > maxArgs {
		return nil, fmt.Errorf("db: %d arguments, the most is %d", len(args), maxArgs)
	}

	// Put each in the engine's form.
	out := make([]any, len(args))
	for i, a := range args {
		var err error
		switch v := a.(type) {
		case time.Time:
			out[i] = v.UTC().Truncate(time.Microsecond)
		case *time.Time:
			if v != nil {
				out[i] = v.UTC().Truncate(time.Microsecond)
			}
		case Vector:
			out[i], err = v.bind(e)
		case *Vector:
			if v != nil {
				out[i], err = v.bind(e)
			}
		default:
			out[i] = a
		}

		if err != nil {
			return nil, fmt.Errorf("db: argument $%d: %w", i+1, err)
		}
	}

	return out, nil
}

// rowType is what Query knows of a type: its fields by column, or nil for
// a single value.
type rowType struct {
	// fields are the field index paths by column name.
	fields map[string][]int
}

// rowEntry is a rowTypes value: what Query knows of a type, or why it
// cannot read it.
type rowEntry struct {
	rt  *rowType
	err error
}

// rowTypes caches a rowEntry per reflect.Type.
var rowTypes sync.Map

// rowTypeOf returns what Query knows of t, reading its tags once.
func rowTypeOf(t reflect.Type) (*rowType, error) {
	if v, ok := rowTypes.Load(t); ok {
		e := v.(rowEntry)
		return e.rt, e.err
	}

	rt, err := newRowType(t)
	v, _ := rowTypes.LoadOrStore(t, rowEntry{rt, err})
	e := v.(rowEntry)

	return e.rt, e.err
}

// scannerType is sql.Scanner, which a type reads itself with.
var scannerType = reflect.TypeFor[sql.Scanner]()

// newRowType reads t's db tags, or returns an error for a tag Query cannot
// use.
func newRowType(t reflect.Type) (*rowType, error) {
	// A non-struct, a time or a type that scans itself is a single value.
	if t.Kind() != reflect.Struct || t == reflect.TypeFor[time.Time]() || reflect.PointerTo(t).Implements(scannerType) {
		return &rowType{}, nil
	}

	// Map each tagged field by its column. A field of an embedded pointer
	// cannot be set on a zero T.
	rt := &rowType{fields: map[string][]int{}}
	for _, f := range reflect.VisibleFields(t) {
		col, ok := f.Tag.Lookup("db")
		switch {
		case !ok || col == "-":
		case col == "":
			return nil, fmt.Errorf("db: %s.%s has an empty db tag", t, f.Name)
		case !f.IsExported():
			return nil, fmt.Errorf("db: %s.%s is unexported", t, f.Name)
		case viaPointer(t, f.Index):
			return nil, fmt.Errorf("db: %s.%s is in an embedded pointer", t, f.Name)
		case rt.fields[col] != nil:
			return nil, fmt.Errorf("db: %s has two fields for column %q", t, col)
		default:
			rt.fields[col] = f.Index
		}
	}

	return rt, nil
}

// viaPointer reports whether the field at index in t passes through an
// embedded pointer.
func viaPointer(t reflect.Type, index []int) bool {
	for _, i := range index[:len(index)-1] {
		f := t.Field(i)
		if f.Type.Kind() == reflect.Pointer {
			return true
		}

		t = f.Type
	}

	return false
}

// match returns the field index path of each column, in column order. A
// single value takes one column, at the empty path.
func (rt *rowType) match(cols []string) ([][]int, error) {
	// A single value is the one column.
	if rt.fields == nil {
		if len(cols) != 1 {
			return nil, fmt.Errorf("%w: a single value takes 1 column, got %d", ErrColumns, len(cols))
		}

		return [][]int{nil}, nil
	}

	// Each column needs its own field.
	paths := make([][]int, len(cols))
	seen := map[string]bool{}
	for i, col := range cols {
		path, ok := rt.fields[col]
		switch {
		case !ok:
			return nil, fmt.Errorf("%w: column %q has no field", ErrColumns, col)
		case seen[col]:
			return nil, fmt.Errorf("%w: column %q appears twice", ErrColumns, col)
		}

		seen[col] = true
		paths[i] = path
	}

	return paths, nil
}

// dest returns where Scan writes a field: p itself, or a timeDest when the
// field is a time, so times come back alike from both engines.
func dest(p any) any {
	switch t := p.(type) {
	case *time.Time:
		return &timeDest{t: t}
	case **time.Time:
		return &timeDest{ptr: t}
	}

	return p
}

// timeDest reads a time into t, or into ptr when NULL is allowed.
type timeDest struct {
	// t is a time field.
	t *time.Time
	// ptr is a *time.Time field.
	ptr **time.Time
}

// timeFormats are the forms SQLite returns a time in when the column has no
// time type, such as an expression.
var timeFormats = []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"}

// Scan reads src, a time or SQLite's text of one, in UTC to the microsecond.
func (d *timeDest) Scan(src any) error {
	// NULL fits only a pointer.
	if src == nil {
		if d.ptr == nil {
			return errors.New("db: NULL into a time; use *time.Time")
		}

		*d.ptr = nil

		return nil
	}

	// Take a time as it is, or parse SQLite's text.
	t, err := parseTime(src)
	if err != nil {
		return err
	}

	t = t.UTC().Truncate(time.Microsecond)
	if d.ptr != nil {
		*d.ptr = &t
	} else {
		*d.t = t
	}

	return nil
}

// parseTime returns src as a time: a time, or text in one of timeFormats.
func parseTime(src any) (time.Time, error) {
	// A time needs no parsing.
	if t, ok := src.(time.Time); ok {
		return t, nil
	}

	// Parse text in each form SQLite writes.
	s, ok := src.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("db: %T into a time", src)
	}

	for _, f := range timeFormats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}

	return time.Time{}, fmt.Errorf("db: %q is not a time", s)
}
