package validate_test

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"

	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
)

// Check keeps the first rule that fails for each field; Err returns them as
// one *problem.Fields.
func ExampleErrors_Check() {
	name, email, age := "  ", "ada@", 12

	var errs validate.Errors
	errs.Check("name", validate.Required(name), validate.MaxLen(name, 100))
	errs.Check("email", validate.Required(email), validate.Email(email))
	errs.Check("age", validate.Min(age, 18), validate.Max(age, 130))

	f, _ := errors.AsType[*problem.Fields](errs.Err())
	for _, fd := range f.List {
		fmt.Printf("%s: %s\n", fd.Key(), fd.Detail)
	}
	// Output:
	// name: This field is required.
	// email: Enter an email address such as name@example.com.
	// age: Must be at least 18.
}

// Add turns a check only the store can make into a field error.
func ExampleErrors_Add() {
	var errs validate.Errors
	errs.Add("email", "That email is already in use.")
	fmt.Println(errs.Err())
	fmt.Println(errs.Has("email"), errs.Has("name"))
	// Output:
	// invalid input: email: That email is already in use.
	// true false
}

// rename is the form a page sends.
type rename struct {
	Name string `json:"name"`
}

// Validate checks the form.
func (in rename) Validate() error {
	var errs validate.Errors
	errs.Check("name", validate.Required(in.Name), validate.MaxLen(in.Name, 100))

	return errs.Err()
}

// JSON reads the body, then runs Validate; a value of the wrong type is a
// field error before Validate runs.
func ExampleJSON() {
	for _, body := range []string{`{"name":"Ada"}`, `{"name":" "}`, `{"name":7}`, `nope`} {
		r := httptest.NewRequest("PUT", "/users/7", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		var in rename
		err := validate.JSON(httptest.NewRecorder(), r, &in)
		fmt.Println(err == nil, errors.Is(err, problem.Invalid), errors.Is(err, validate.ErrBody))
	}
	// Output:
	// true false false
	// false true false
	// false true false
	// false true true
}

// JSONLimit takes a cap other than MaxBody; a body over it is ErrTooLarge,
// which web answers with 413.
func ExampleJSONLimit() {
	for _, body := range []string{`{"name":"Ada"}`, `{"name":"Ada Lovelace"}`} {
		r := httptest.NewRequest("PUT", "/users/7", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		var in rename
		err := validate.JSONLimit(httptest.NewRecorder(), r, &in, 16)
		fmt.Println(err == nil, errors.Is(err, validate.ErrTooLarge), errors.Is(err, problem.TooLarge))
	}
	// Output:
	// true false false
	// false true true
}

// Email runs the HTML standard's check, the one a browser runs on
// type=email; an empty value passes.
func ExampleEmail() {
	for _, s := range []string{"ada@example.com", "a@b", "Ada <ada@example.com>", "a@[127.0.0.1]", ""} {
		fmt.Printf("%q %q\n", s, validate.Email(s))
	}
	// Output:
	// "ada@example.com" ""
	// "a@b" ""
	// "Ada <ada@example.com>" "Enter an email address such as name@example.com."
	// "a@[127.0.0.1]" "Enter an email address such as name@example.com."
	// "" ""
}

// MaxLen counts characters, not bytes.
func ExampleMaxLen() {
	fmt.Printf("%q\n", validate.MaxLen("héllo", 5))
	fmt.Printf("%q\n", validate.MaxLen("héllo!", 5))
	// Output:
	// ""
	// "Use 5 characters or fewer."
}

// URL passes only absolute http and https addresses with a host.
func ExampleURL() {
	for _, s := range []string{"https://example.com/p", "javascript:alert(1)", "http://"} {
		fmt.Printf("%q\n", validate.URL(s))
	}
	// Output:
	// ""
	// "Enter a web address that starts with https://."
	// "Enter a web address that starts with https://."
}

// OneOf passes a value in the set, and the zero value.
func ExampleOneOf() {
	fmt.Printf("%q\n", validate.OneOf("admin", "admin", "member"))
	fmt.Printf("%q\n", validate.OneOf("owner", "admin", "member"))
	fmt.Printf("%q\n", validate.OneOf("", "admin", "member"))
	// Output:
	// ""
	// "Choose one of the listed values."
	// ""
}
