// Package config fills an app's typed settings struct, once at boot, from the
// environment and the .env file.
//
// main calls Load, which reads both. A test calls Parse with its own list of
// KEY=value entries, so nothing outside the test changes the result. Each field
// names its key with an env tag; a field with a default tag is optional, and
// a field without one must be provided:
//
//	type Config struct {
//		// Host is the SMTP server (MAIL_HOST, required).
//		Host string `env:"MAIL_HOST"`
//		// Port is the SMTP port (MAIL_PORT, default 587).
//		Port uint16 `env:"MAIL_PORT" default:"587"`
//	}
//
// A field is a string, a bool (true or false), a whole number of any int or
// uint size in base 10, a float64 in decimal notation, a time.Duration with
// its unit, such as 5s or 1m30s, or a Secret. A
// []string or []Secret takes a comma-separated value of up to 1024 items,
// each as written: an empty item or one with space around it is an error. An empty value,
// KEY= in the environment or .env, counts as no value for every field: the
// default applies, and a field without one is required. Fields may share a
// key: each reads the same value and keeps its own default.
//
// Load looks for .env in the current folder, then in each parent up to the
// one with go.mod, or only in the current folder without a go.mod, as on a
// server. Each line is KEY=value, a # comment or blank, and a key is listed
// once. A value may be in single or double quotes; without them it ends at a
// # that starts a word. It has no escapes and no $ expansion. A file over
// 1 MiB, a line over 64 KiB, and a file a user other than the process's or
// root owns, or the group or others may write, fail with ErrFile.
//
// In a source checkout, a folder at or below a go.mod, Load makes the app
// key: when T's AppKey field, a Secret with an env tag and no default, has
// no value in the environment or in the .env file, and the file exists, Load
// writes a new key to it, 32 random bytes in standard base64, uses it, and
// says so on stderr without the value. It never writes over a key the file
// holds, and a file it cannot write fails with ErrFile. Without a go.mod, as
// on a server, or without a .env, AppKey is required as any field. Parse
// never writes.
//
// A struct field without an env tag is a section, such as a subsystem's own
// Config, and is filled in place. Parse calls the Validate method of T or of a
// section once everything inside it is valid. It reports each problem it
// finds as an *Error, all joined with errors.Join; a bad declaration hides
// the problems with values. On any problem it returns the zero value.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.vel.build/velocity/problem"
)

// The conditions Parse reports, each of class problem.Invalid.
var (
	// ErrDeclaration means a field is declared in a way Parse cannot fill.
	ErrDeclaration = problem.New(problem.Invalid, "config: bad declaration")
	// ErrRequired means a field without a default got no value.
	ErrRequired = problem.New(problem.Invalid, "config: required key not set")
	// ErrValue means a value does not parse as its field's type.
	ErrValue = problem.New(problem.Invalid, "config: invalid value")
)

// The reasons a value does not parse, each an ErrValue.
var (
	errBool     = fmt.Errorf("%w: not true or false", ErrValue)
	errDecimal  = fmt.Errorf("%w: not a decimal number", ErrValue)
	errDuration = fmt.Errorf("%w: not a duration such as 5s or 1m30s", ErrValue)
	errRange    = fmt.Errorf("%w: out of range", ErrValue)
	errWhole    = fmt.Errorf("%w: not a whole number", ErrValue)
)

// Error is one problem Parse found.
type Error struct {
	// Err is the condition, or the error a Validate method returned.
	Err error
	// Field is the path of the struct field, such as Mail.Port.
	Field string
	// Key is the field's key, such as MAIL_PORT.
	Key string
	// Value is the bad value, [secret] for a Secret; set only when Err is
	// ErrValue.
	Value string
}

// Error returns one line per problem, each naming the key or the field.
func (e *Error) Error() string {
	// Name the key, with the value when it is bad, or else the field.
	prefix := "config: "
	switch {
	case e.Key != "" && errors.Is(e.Err, ErrValue):
		prefix += e.Key + "=" + strconv.Quote(e.Value) + ": "
	case e.Key != "":
		prefix += e.Key + ": "
	case e.Field != "":
		prefix += "field " + e.Field + ": "
	}

	// Start each line of Err with the prefix, and with config: only once.
	lines := strings.Split(e.Err.Error(), "\n")
	for i, line := range lines {
		lines[i] = prefix + strings.TrimPrefix(line, "config: ")
	}

	return strings.Join(lines, "\n")
}

// Unwrap returns Err.
func (e *Error) Unwrap() error { return e.Err }

// Load fills a T from the environment, then .env, then the default tags, the
// first with a key winning, and sets the .env values in the environment. An
// unreadable .env fails with ErrFile; in a source checkout it first makes a
// missing AppKey.
func Load[T any]() (T, error) {
	var zero T

	// Note whether the environment sets the app key itself, before .env.
	key, makes := appKey(reflect.TypeFor[T]())
	_, preset := os.LookupEnv(key)

	// Add .env to the environment.
	path, _ := findEnv()
	if err := setEnv(path); err != nil {
		return zero, err
	}

	// Write the app key .env lacks.
	if makes {
		if err := makeAppKey(path, key, preset); err != nil {
			return zero, err
		}
	}

	// Fill the struct.
	return Parse[T](os.Environ())
}

// Parse fills a T, which must be a struct, from environ, KEY=value entries
// where the first for a key wins. On a problem it returns the zero T and every
// problem it found.
func Parse[T any](environ []string) (T, error) {
	// T must be a struct.
	var zero, cfg T
	root := reflect.ValueOf(&cfg).Elem()
	if root.Kind() != reflect.Struct {
		return zero, &Error{Err: fmt.Errorf("%w: %s is not a struct", ErrDeclaration, root.Type())}
	}

	// Fill and validate T. A bad declaration hides the other problems.
	p := parser{environ: environ}
	p.walk(root, "")
	if err := cmp.Or(errors.Join(p.bad...), errors.Join(p.errs...)); err != nil {
		return zero, err
	}

	return cfg, nil
}

// validator is a struct that checks itself once its values are filled.
type validator interface{ Validate() error }

// parser fills a struct from environ and keeps the problems it finds.
type parser struct {
	// environ is the list of KEY=value entries.
	environ []string
	// bad holds one error per badly declared field.
	bad []error
	// errs holds the missing and bad values and the Validate errors.
	errs []error
}

// walk fills each field of the struct v, at path, from its key or else its
// default. Then, if nothing inside v has a problem, it calls v's Validate.
func (p *parser) walk(v reflect.Value, path string) {
	// Count the problems so far.
	n := len(p.bad) + len(p.errs)

	// Check and fill each field. An index loop does not allocate, as v.Fields does.
	t := v.Type()
	for i := range t.NumField() {
		sf, dst := t.Field(i), v.Field(i)
		key, tagged := sf.Tag.Lookup("env")
		def, hasDef := sf.Tag.Lookup("default")
		var bad string
		switch {
		case sf.Anonymous:
			bad = "embedded field"
		case !sf.IsExported():
			bad = "unexported field"
		case !tagged && sf.Type.Kind() == reflect.Struct && !hasDef && !secret(sf.Type):
			p.walk(dst, join(path, sf.Name))
		case !tagged:
			bad = "no env tag"
		case !isKey(key):
			bad = fmt.Sprintf("key %q is not upper case letters, digits and _", key)
		case !supported(sf.Type):
			bad = "type " + sf.Type.String() + " is not supported"
		case hasDef && parse(dst, def) != nil:
			// Name the default, but never a Secret's.
			bad = fmt.Sprintf("default %q does not parse", def)
			if secret(sf.Type) {
				bad = "default " + masked + " does not parse"
			}
		default:
			// Set the value over the default. An empty value is no value:
			// the default stays, and a field without one needs a value.
			value := lookup(p.environ, key)
			var err error
			switch {
			case value != "":
				err = parse(dst, value)
			case !hasDef:
				err = ErrRequired
			}

			// Name the bad value, but never a Secret's.
			if value != "" && secret(sf.Type) {
				value = masked
			}

			if err != nil {
				p.errs = append(p.errs, &Error{Err: err, Field: join(path, sf.Name), Key: key, Value: value})
			}
		}

		if bad != "" {
			p.bad = append(p.bad, &Error{Err: fmt.Errorf("%w: %s", ErrDeclaration, bad), Field: join(path, sf.Name)})
		}
	}

	// Validate v if nothing inside it has a problem.
	if len(p.bad)+len(p.errs) > n {
		return
	}

	if val, ok := reflect.TypeAssert[validator](v.Addr()); ok {
		if err := val.Validate(); err != nil {
			p.errs = append(p.errs, &Error{Err: err, Field: path})
		}
	}
}

// join returns the path of the field name in the struct at path, such as
// Mail.Port.
func join(path, name string) string {
	if path == "" {
		return name
	}

	return path + "." + name
}

// isKey reports whether s is a key, such as MAIL_PORT: an upper case letter,
// then upper case letters, digits and _.
func isKey(s string) bool {
	return s != "" && 'A' <= s[0] && s[0] <= 'Z' &&
		strings.TrimLeft(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == ""
}

// kinds are the kinds of field Parse can fill.
var kinds = []reflect.Kind{
	reflect.String, reflect.Bool, reflect.Float64,
	reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
	reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
}

// supported reports whether Parse can fill a field of type t: a Secret, one
// of kinds, or a slice of Secret or of a string kind.
func supported(t reflect.Type) bool {
	if secret(t) {
		return true
	}

	if t.Kind() == reflect.Slice {
		return t.Elem().Kind() == reflect.String
	}

	return slices.Contains(kinds, t.Kind())
}

// secret reports whether t is a Secret or a []Secret, whose values never
// print.
func secret(t reflect.Type) bool {
	if t.Kind() == reflect.Slice {
		t = t.Elem()
	}

	return t == reflect.TypeFor[Secret]()
}

// lookup returns the value of the first entry for key in environ.
func lookup(environ []string, key string) string {
	for _, kv := range environ {
		if len(kv) > len(key) && kv[len(key)] == '=' && strings.HasPrefix(kv, key) {
			return kv[len(key)+1:]
		}
	}

	return ""
}

// parse sets dst from s. Its error never repeats s; after one, dst may hold
// any value.
func parse(dst reflect.Value, s string) error {
	// A duration needs its unit: a bare number would be read as nanoseconds.
	if dst.Type() == reflect.TypeFor[time.Duration]() {
		d, err := time.ParseDuration(s)
		if err != nil {
			return errDuration
		}

		dst.SetInt(int64(d))
		return nil
	}

	switch dst.Kind() {
	case reflect.Slice:
		return parseList(dst, s)
	case reflect.Struct:
		// The one struct Parse fills from a key is a Secret.
		dst.Set(reflect.ValueOf(NewSecret(s)))
	case reflect.String:
		dst.SetString(s)
	case reflect.Bool:
		if s != "true" && s != "false" {
			return errBool
		}

		dst.SetBool(s == "true")
	case reflect.Float64:
		// Take only signs, digits, a point and e: ParseFloat also takes _, hex,
		// NaN and Inf.
		if strings.TrimLeft(s, "+-.0123456789eE") != "" {
			return errDecimal
		}

		n, err := strconv.ParseFloat(s, 64)
		dst.SetFloat(n)
		return number(err, errDecimal)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(s, 10, dst.Type().Bits())
		dst.SetInt(n)
		return number(err, errWhole)
	default:
		n, err := strconv.ParseUint(s, 10, dst.Type().Bits())
		dst.SetUint(n)
		return number(err, errWhole)
	}

	return nil
}

// maxList is the most items a list takes.
const maxList = 1024

// parseList sets the slice dst from s, split at each comma; "" gives nil. It
// takes each item as written, and refuses one that is empty or has space
// around it, naming its place from 1, and more than 1024 items.
func parseList(dst reflect.Value, s string) error {
	// An empty value is no items.
	if s == "" {
		dst.SetZero()
		return nil
	}

	// Refuse more than 1024 items, then check each before setting any.
	if n := strings.Count(s, ",") + 1; n > maxList {
		return fmt.Errorf("%w: has %d items, the most is %d", ErrValue, n, maxList)
	}

	items := strings.Split(s, ",")
	for i, item := range items {
		switch {
		case item == "":
			return fmt.Errorf("%w: item %d is empty", ErrValue, i+1)
		case strings.TrimFunc(item, unicode.IsSpace) != item:
			return fmt.Errorf("%w: item %d has space around it", ErrValue, i+1)
		}
	}

	// Fill a new slice of dst's type.
	list := reflect.MakeSlice(dst.Type(), len(items), len(items))
	for i, item := range items {
		// An item is a string or a Secret, which take any text.
		_ = parse(list.Index(i), item)
	}

	dst.Set(list)

	return nil
}

// number turns err, from strconv, into errRange or else syntax; nil stays nil.
func number(err, syntax error) error {
	switch {
	case errors.Is(err, strconv.ErrRange):
		return errRange
	case err != nil:
		return syntax
	}

	return nil
}
