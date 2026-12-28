package problem

import "strings"

// MaxFields is the most field errors validate collects and web lists in an
// answer. Fields itself applies no cap.
const MaxFields = 100

// MaxPath is the most bytes of a field path, counting segment bytes plus one
// separator between segments. validate and web cut a longer path to its
// nearest ancestor that fits.
const MaxPath = 512

// Field is one input that breaks a rule: where it is and what is wrong.
type Field struct {
	// Path is the path in the input as segments, such as ["user", "name"].
	Path []string
	// Detail is text for the user, such as "This field is required.".
	Detail string
}

// Key returns the segments joined with ".", the form Inertia uses, such as
// user.name.
func (f Field) Key() string { return strings.Join(f.Path, ".") }

// Pointer returns the path as an RFC 6901 URI fragment, such as #/user/name.
// An empty path is the whole document, #.
func (f Field) Pointer() string {
	// The empty path points at the whole document.
	if len(f.Path) == 0 {
		return "#"
	}

	// Escape ~ and / in each segment (RFC 6901, sections 3 and 6), then
	// percent-encode what a fragment cannot hold.
	var b strings.Builder
	b.WriteByte('#')
	for _, seg := range f.Path {
		b.WriteByte('/')
		for i := range len(seg) {
			switch c := seg[i]; {
			case c == '~':
				b.WriteString("~0")
			case c == '/':
				b.WriteString("~1")
			case fragmentByte(c):
				b.WriteByte(c)
			default:
				b.WriteByte('%')
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&15])
			}
		}
	}

	return b.String()
}

// hexDigits are the digits of a percent-encoded byte.
const hexDigits = "0123456789ABCDEF"

// fragmentByte reports whether c may stand unencoded in a URI fragment
// segment: unreserved, sub-delims, ":", "@" and "?" (RFC 3986, section 3.5).
func fragmentByte(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}

	return strings.IndexByte("-._~!$&'()*+,;=:@?", c) >= 0
}

// Fields is an error for input that breaks rules, one entry per field.
// Its class is Invalid, so it answers 422 unless another class comes first
// in the chain.
type Fields struct {
	// List holds the fields in the order they were found.
	List []Field
	// Truncated is true when field errors were dropped past MaxFields.
	Truncated bool
}

// Error returns "invalid input: " and each key and detail, split by "; ".
// A nil *Fields has no fields.
func (f *Fields) Error() string {
	// A typed nil reads as no fields rather than a panic.
	if f == nil {
		return "invalid input: "
	}

	var b strings.Builder
	b.WriteString("invalid input: ")
	for i, fd := range f.List {
		if i > 0 {
			b.WriteString("; ")
		}

		b.WriteString(fd.Key())
		b.WriteString(": ")
		b.WriteString(fd.Detail)
	}

	return b.String()
}

// Unwrap returns Invalid, so errors.Is and errors.AsType find the class.
func (f *Fields) Unwrap() error { return Invalid }
