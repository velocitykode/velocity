// Package validate checks input values and reports each field that breaks a
// rule. A rule is a function that returns "" when the value passes, or the
// text to show the user.
//
//	func (in newUser) Validate() error {
//		var errs validate.Errors
//		errs.Check("name", validate.Required(in.Name), validate.MaxLen(in.Name, 100))
//		errs.Check("email", validate.Required(in.Email), validate.Email(in.Email))
//
//		return errs.Err()
//	}
//
// A handler reads the body with [JSON], which runs Validate. The error is a
// [problem.Fields], so web answers 422 and lists each field. A body over the
// limit is [ErrTooLarge], so web answers 413, and one not sent as JSON is
// [ErrMediaType], so web answers 415.
package validate

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.vel.build/velocity/internal/fieldpath"
	"go.vel.build/velocity/problem"
)

// MaxBody is the most bytes JSON reads by default.
const MaxBody = 1 << 20

// The errors JSON returns for a body it cannot take.
var (
	// ErrBody is the error for a body that is not JSON.
	ErrBody = problem.New(problem.Invalid, "validate: body is not JSON")
	// ErrTooLarge is the error for a body over the size limit.
	ErrTooLarge = problem.New(problem.TooLarge, "validate: body too large")
	// ErrMediaType is the error for a body that is not JSON by its
	// Content-Type.
	ErrMediaType = problem.New(problem.UnsupportedMediaType, "validate: body is not application/json")
)

// The errors for a call to JSON that is a bug in the app. They have no
// class, so web answers 500.
var (
	// errTarget is for a v that is not a non-nil pointer.
	errTarget = errors.New("validate: JSON needs a non-nil pointer")
	// errLimit is for a limit that is not above zero.
	errLimit = errors.New("validate: JSONLimit needs a limit above zero")
)

// Errors collects the fields that break a rule. The zero value is ready.
type Errors struct {
	// list holds the fields in the order they were checked.
	list []problem.Field
	// truncated is true once a field was dropped past problem.MaxFields.
	truncated bool
}

// Check records the first non-empty detail for a dotted path, such as
// user.name, unless path has one. A path over problem.MaxPath bytes is cut
// to its nearest ancestor that fits. Past problem.MaxFields a new path is
// dropped, and Err reports it.
func (e *Errors) Check(path string, details ...string) {
	// Once a field was dropped, every later one is dropped too.
	if e.truncated {
		return
	}

	// Record the first rule that failed.
	for _, d := range details {
		if d != "" {
			e.add(fieldpath.Cut(split(path)), d)
			return
		}
	}
}

// Add records detail for path, unless path has one.
func (e *Errors) Add(path, detail string) { e.Check(path, detail) }

// Has reports whether path has a detail. Once fields were dropped past
// problem.MaxFields it reports true for every path, so it never calls an
// unchecked field clean.
func (e *Errors) Has(path string) bool { return e.truncated || e.has(fieldpath.Cut(split(path))) }

// Err returns nil, or a *problem.Fields with every recorded field.
func (e *Errors) Err() error {
	if len(e.list) == 0 {
		return nil
	}

	return &problem.Fields{List: e.list, Truncated: e.truncated}
}

// add records detail for path, unless path has one or the list is full.
func (e *Errors) add(path []string, detail string) {
	// Keep the first detail a path gets.
	if e.has(path) {
		return
	}

	// Past MaxFields, note the drop instead of growing.
	if len(e.list) >= problem.MaxFields {
		e.truncated = true
		return
	}

	e.list = append(e.list, problem.Field{Path: path, Detail: detail})
}

// has reports whether path has a detail. The list holds at most
// problem.MaxFields fields, so a scan stays cheap.
func (e *Errors) has(path []string) bool {
	for _, f := range e.list {
		if slices.Equal(f.Path, path) {
			return true
		}
	}

	return false
}

// split turns a dotted path such as user.name into its segments. "" is the
// whole document, no segments. It reads one byte past problem.MaxPath at
// most: fieldpath.Cut drops anything longer, so a huge path costs no more.
func split(path string) []string {
	if path == "" {
		return nil
	}

	if len(path) > problem.MaxPath+1 {
		path = path[:problem.MaxPath+1]
	}

	return strings.Split(path, ".")
}

// JSON reads the request body into v, a non-nil pointer, then runs v's
// Validate method if it has one. A body not sent as application/json or
// application/*+json, in one Content-Type header, is ErrMediaType and is not
// read. A body over MaxBody is ErrTooLarge, a value of the wrong type is a
// *problem.Fields naming its field, and other bad JSON, arrays or objects
// nested deeper than 64 included, is ErrBody.
func JSON(w http.ResponseWriter, r *http.Request, v any) error {
	return JSONLimit(w, r, v, MaxBody)
}

// JSONLimit is JSON with limit in place of MaxBody, for a route that takes
// bigger or smaller bodies.
func JSONLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	// Refuse a call that cannot work before reading the body.
	if limit <= 0 {
		return errLimit
	}

	if rv := reflect.ValueOf(v); rv.Kind() != reflect.Pointer || rv.IsNil() {
		return errTarget
	}

	// Take JSON only, so a cross-site form's text/plain is never parsed,
	// and name the type to send (RFC 9110, section 15.5.16).
	if ct := r.Header.Values("Content-Type"); len(ct) != 1 || !isJSON(ct[0]) {
		w.Header().Set("Accept", "application/json")
		return ErrMediaType
	}

	// Read the body, stopping at the first bracket past maxDepth. After an
	// error, read on to the limit, so a body over it is too large whatever
	// error the decoder stopped at first.
	body := http.MaxBytesReader(w, r.Body, limit)
	nest := &depthReader{r: body}
	if err := json.UnmarshalRead(nest, v); err != nil {
		_, rerr := io.Copy(io.Discard, body)
		if _, ok := errors.AsType[*http.MaxBytesError](rerr); ok {
			return errors.Join(ErrTooLarge, rerr)
		}

		if nest.over {
			return errors.Join(ErrBody, errDepth)
		}

		// A value of the wrong type names its field; at the top level it has
		// no field, so the body is not what the route takes. The log gets the
		// JSON kind and the Go type, never the value, which may be a secret.
		se, ok := errors.AsType[*json.SemanticError](err)
		if !ok {
			return errors.Join(ErrBody, err)
		}

		cause := fmt.Sprintf("cannot decode JSON %v into Go %v", se.JSONKind, se.GoType)
		if se.JSONPointer == "" {
			return errors.Join(ErrBody, errors.New(cause))
		}

		path := fieldpath.Cut(slices.Collect(se.JSONPointer.Tokens()))
		fields := &problem.Fields{List: []problem.Field{{Path: path, Detail: "This value has the wrong type."}}}

		return fmt.Errorf("%w: %s", fields, cause)
	}

	// Run the value's own rules.
	if c, ok := v.(interface{ Validate() error }); ok {
		return c.Validate()
	}

	return nil
}

// Required fails an empty string or one of only white space.
func Required(s string) string {
	if strings.TrimSpace(s) == "" {
		return "This field is required."
	}

	return ""
}

// MinLen fails a non-empty string of fewer than n characters (runes).
func MinLen(s string, n int) string {
	if s != "" && utf8.RuneCountInString(s) < n {
		return "Use at least " + strconv.Itoa(n) + " characters."
	}

	return ""
}

// MaxLen fails a string of more than n characters (runes).
func MaxLen(s string, n int) string {
	if utf8.RuneCountInString(s) > n {
		return "Use " + strconv.Itoa(n) + " characters or fewer."
	}

	return ""
}

// Min fails a value below n. Zero is a value: a missing number is checked
// as 0.
func Min[T cmp.Ordered](v, n T) string {
	if v < n {
		return fmt.Sprintf("Must be at least %v.", n)
	}

	return ""
}

// Max fails a value above n.
func Max[T cmp.Ordered](v, n T) string {
	if v > n {
		return fmt.Sprintf("Must be at most %v.", n)
	}

	return ""
}

// OneOf fails a non-zero value that is not in set.
func OneOf[T comparable](v T, set ...T) string {
	var zero T
	if v == zero || slices.Contains(set, v) {
		return ""
	}

	return "Choose one of the listed values."
}

// Email fails a non-empty string that is not a valid email address as the
// HTML standard defines it, the check a browser runs on type=email, or is
// longer than 254 bytes.
func Email(s string) string {
	if s != "" && !validEmail(s) {
		return "Enter an email address such as name@example.com."
	}

	return ""
}

// URL fails a non-empty string that is not an absolute http or https URL
// with a host.
func URL(s string) string {
	if s == "" {
		return ""
	}

	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "Enter a web address that starts with https://."
	}

	return ""
}

// maxDepth is the deepest a JSON body may nest arrays and objects.
const maxDepth = 64

// errDepth is the cause joined to ErrBody for a body nested past maxDepth.
var errDepth = fmt.Errorf("validate: JSON nested deeper than %d", maxDepth)

// depthReader passes r's bytes on until an array or object opens past
// maxDepth, then fails, so a deep body never reaches the decoder. Brackets
// inside strings do not count.
type depthReader struct {
	r io.Reader
	// depth is the open arrays and objects; str and esc track a string and
	// a backslash inside it; over is set once depth passed maxDepth.
	depth    int
	str, esc bool
	over     bool
}

// Read reads from r and scans what came, up to the bracket past maxDepth.
func (d *depthReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	for i, c := range p[:n] {
		// Skip a string's bytes, escapes included.
		if d.str {
			switch {
			case d.esc:
				d.esc = false
			case c == '\\':
				d.esc = true
			case c == '"':
				d.str = false
			}

			continue
		}

		// Count the brackets.
		switch c {
		case '"':
			d.str = true
		case '[', '{':
			if d.depth++; d.depth > maxDepth {
				d.over = true
				return i, errDepth
			}
		case ']', '}':
			d.depth--
		}
	}

	return n, err
}

// maxEmail is the longest email address, in bytes (RFC 5321, section 4.5.3.1).
const maxEmail = 254

// validEmail reports whether s is at most maxEmail bytes and matches the HTML
// standard's email production.
func validEmail(s string) bool {
	if len(s) > maxEmail {
		return false
	}

	// Split at the first @; both sides must be there.
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" {
		return false
	}

	// The local part is atext and dots.
	for _, c := range []byte(local) {
		if !atext(c) && c != '.' {
			return false
		}
	}

	// The domain is labels split by dots.
	for label := range strings.SplitSeq(domain, ".") {
		if !validLabel(label) {
			return false
		}
	}

	return true
}

// atext reports whether c is an RFC 5322 atext byte.
func atext(c byte) bool {
	return letDig(c) || strings.IndexByte("!#$%&'*+/=?^_`{|}~-", c) >= 0
}

// letDig reports whether c is an ASCII letter or digit.
func letDig(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

// validLabel reports whether l is 1 to 63 letters, digits and inner hyphens.
func validLabel(l string) bool {
	// Check the length and the ends.
	if l == "" || len(l) > 63 || !letDig(l[0]) || !letDig(l[len(l)-1]) {
		return false
	}

	// Check every byte.
	for _, c := range []byte(l) {
		if !letDig(c) && c != '-' {
			return false
		}
	}

	return true
}

// isJSON reports whether ctype is application/json or application/*+json,
// with any parameters.
func isJSON(ctype string) bool {
	// Parse it; a malformed type is not JSON.
	mt, _, err := mime.ParseMediaType(ctype)
	if err != nil {
		return false
	}

	sub, ok := strings.CutPrefix(mt, "application/")

	return ok && (sub == "json" || len(sub) > len("+json") && strings.HasSuffix(sub, "+json"))
}
