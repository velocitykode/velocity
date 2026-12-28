package problem_test

import (
	"errors"
	"fmt"
	"testing"

	"go.vel.build/velocity/problem"
)

// New gives an app error a class; errors.Is then matches the error
// and its class through wrapping, and no other class.
func ExampleNew() {
	ErrClosed := problem.New(problem.Conflict, "orders: order is closed")
	err := fmt.Errorf("orders: cancel A1: %w", ErrClosed)
	fmt.Println(err)
	fmt.Println(errors.Is(err, ErrClosed), errors.Is(err, problem.Conflict), errors.Is(err, problem.NotFound))
	// Output:
	// orders: cancel A1: orders: order is closed
	// true true false
}

// Status gives the HTTP status code for a class; the edge finds the class
// with errors.AsType and answers with its code.
func ExampleClass_Status() {
	err := fmt.Errorf("users: show 7: %w", problem.New(problem.NotFound, "users: no such user"))
	if c, ok := errors.AsType[*problem.Class](err); ok {
		fmt.Println(c, c.Status())
	}

	for _, c := range []*problem.Class{problem.Invalid, problem.NotFound, problem.MethodNotAllowed, problem.TooLarge, problem.UnsupportedMediaType, problem.Conflict, problem.Unauthenticated, problem.Forbidden, problem.CrossOrigin, problem.Unavailable} {
		fmt.Println(c, c.Status())
	}
	// Output:
	// not found 404
	// invalid 422
	// not found 404
	// method not allowed 405
	// too large 413
	// unsupported media type 415
	// conflict 409
	// unauthenticated 401
	// forbidden 403
	// cross origin 403
	// unavailable 503
}

// Class.Error returns the class's name, so a class prints as its name.
func ExampleClass_Error() {
	fmt.Println(problem.NotFound.Error())
	fmt.Println(problem.Invalid)
	// Output:
	// not found
	// invalid
}

// TestNewNilClass checks that New refuses a nil class.
func TestNewNilClass(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New(nil, text) did not panic")
		}
	}()

	problem.New(nil, "orders: order is closed")
}

// Fields lists each input field that breaks a rule; its class is Invalid, so
// errors.Is finds the class and errors.AsType finds the fields.
func ExampleFields() {
	err := fmt.Errorf("users: create: %w", &problem.Fields{List: []problem.Field{
		{Path: []string{"name"}, Detail: "This field is required."},
		{Path: []string{"address", "city"}, Detail: "Use 40 characters or fewer."},
	}})
	fmt.Println(err)
	fmt.Println(errors.Is(err, problem.Invalid))
	if f, ok := errors.AsType[*problem.Fields](err); ok {
		fmt.Println(f.List[1].Path)
	}
	// Output:
	// users: create: invalid input: name: This field is required.; address.city: Use 40 characters or fewer.
	// true
	// [address city]
}

// Key joins the segments with dots, as Inertia names a field; Pointer is
// the RFC 6901 fragment, where a dot inside a segment stays in that segment.
func ExampleField_Key() {
	for _, f := range []problem.Field{
		{Path: []string{"user", "name"}},
		{Path: []string{"tags", "0"}},
		{Path: []string{"m", "a.b"}},
		{Path: []string{"a/b", "c~d", "é"}},
		{},
	} {
		fmt.Printf("%q %q\n", f.Key(), f.Pointer())
	}
	// Output:
	// "user.name" "#/user/name"
	// "tags.0" "#/tags/0"
	// "m.a.b" "#/m/a.b"
	// "a/b.c~d.é" "#/a~1b/c~0d/%C3%A9"
	// "" "#"
}

// TestFieldPointer checks each path becomes an RFC 6901 pointer, with ~ and
// / escaped in each segment and what a fragment cannot hold percent-encoded.
func TestFieldPointer(t *testing.T) {
	for _, tt := range []struct {
		path []string
		want string
	}{
		{[]string{"name"}, "#/name"},
		{[]string{"user", "name"}, "#/user/name"},
		{[]string{"tags", "0"}, "#/tags/0"},
		{[]string{"a~b"}, "#/a~0b"},
		{[]string{"a/b"}, "#/a~1b"},
		{[]string{"~1"}, "#/~01"},
		{[]string{"x", "a/b~c", "y"}, "#/x/a~1b~0c/y"},
		{[]string{"~/"}, "#/~0~1"},
		{nil, "#"},
		{[]string{}, "#"},
		{[]string{""}, "#/"},
		{[]string{"a", "", "b"}, "#/a//b"},
		{[]string{"a.b"}, "#/a.b"},
		{[]string{"a b%\"<"}, "#/a%20b%25%22%3C"},
		{[]string{"é"}, "#/%C3%A9"},
		{[]string{"\x01\n"}, "#/%01%0A"},
		{[]string{"ok-_!$&'()*+,;=:@?"}, "#/ok-_!$&'()*+,;=:@?"},
	} {
		if got := (problem.Field{Path: tt.path}).Pointer(); got != tt.want {
			t.Errorf("Pointer(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

// TestFields checks the text of Fields and that its class is Invalid and
// only Invalid.
func TestFields(t *testing.T) {
	for _, tt := range []struct {
		name string
		list []problem.Field
		want string
	}{
		{"empty", nil, "invalid input: "},
		{"one", []problem.Field{{[]string{"name"}, "This field is required."}}, "invalid input: name: This field is required."},
		{"two", []problem.Field{{[]string{"a"}, "x"}, {[]string{"b", "c"}, "y"}}, "invalid input: a: x; b.c: y"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &problem.Fields{List: tt.list}
			if got := f.Error(); got != tt.want {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}

			// The class is Invalid, through wrapping too.
			err := fmt.Errorf("wrap: %w", f)
			if !errors.Is(err, problem.Invalid) || errors.Is(err, problem.NotFound) {
				t.Errorf("errors.Is: Invalid %v, NotFound %v", errors.Is(err, problem.Invalid), errors.Is(err, problem.NotFound))
			}

			if c, ok := errors.AsType[*problem.Class](err); !ok || c != problem.Invalid || c.Status() != 422 {
				t.Errorf("class = %v, %v", c, ok)
			}

			if got, ok := errors.AsType[*problem.Fields](err); !ok || got != f {
				t.Errorf("AsType = %v, %v", got, ok)
			}
		})
	}
}

// TestFieldsNil checks a typed-nil *Fields reads as no fields.
func TestFieldsNil(t *testing.T) {
	var f *problem.Fields
	if got := f.Error(); got != "invalid input: " {
		t.Errorf("Error() = %q", got)
	}

	if !errors.Is(f, problem.Invalid) {
		t.Error("typed nil lost its class")
	}
}

// TestTooManyRequests checks the rate-limit class's name and status.
func TestTooManyRequests(t *testing.T) {
	err := problem.New(problem.TooManyRequests, "rate limited")
	if c, ok := errors.AsType[*problem.Class](err); !ok || c.Error() != "too many requests" || c.Status() != 429 {
		t.Errorf("class = %v, %v", c, ok)
	}
}
