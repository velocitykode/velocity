package validate_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
)

// The messages the rules return.
const (
	required = "This field is required."
	badEmail = "Enter an email address such as name@example.com."
	badURL   = "Enter a web address that starts with https://."
	badOneOf = "Choose one of the listed values."
	badType  = "This value has the wrong type."
)

// fields returns the list in err's *problem.Fields, or fails.
func fields(t *testing.T, err error) []problem.Field {
	t.Helper()
	f, ok := errors.AsType[*problem.Fields](err)
	if !ok {
		t.Fatalf("err = %v, want *problem.Fields", err)
	}

	return f.List
}

// same reports whether two field lists have the same paths and details.
func same(a, b []problem.Field) bool {
	return slices.EqualFunc(a, b, func(x, y problem.Field) bool {
		return slices.Equal(x.Path, y.Path) && x.Detail == y.Detail
	})
}

// TestRules checks each rule on values that pass and values that fail.
func TestRules(t *testing.T) {
	for _, tt := range []struct {
		name string
		got  string
		want string
	}{
		{"Required empty", validate.Required(""), required},
		{"Required spaces", validate.Required("  \t\n "), required},
		{"Required text", validate.Required(" a "), ""},
		{"MinLen short", validate.MinLen("ab", 3), "Use at least 3 characters."},
		{"MinLen enough", validate.MinLen("abc", 3), ""},
		{"MinLen runes", validate.MinLen("héllo", 5), ""},
		{"MinLen runes short", validate.MinLen("hé", 3), "Use at least 3 characters."},
		{"MaxLen long", validate.MaxLen("abcdef", 5), "Use 5 characters or fewer."},
		{"MaxLen fits", validate.MaxLen("abcde", 5), ""},
		{"MaxLen runes", validate.MaxLen("héllo", 5), ""},
		{"MaxLen runes long", validate.MaxLen("héllo!", 5), "Use 5 characters or fewer."},
		{"Min below", validate.Min(12, 18), "Must be at least 18."},
		{"Min at", validate.Min(18, 18), ""},
		{"Min negative", validate.Min(-1, 0), "Must be at least 0."},
		{"Min float", validate.Min(1.5, 2.5), "Must be at least 2.5."},
		{"Min string", validate.Min("a", "b"), "Must be at least b."},
		{"Max above", validate.Max(131, 130), "Must be at most 130."},
		{"Max at", validate.Max(130, 130), ""},
		{"Max float", validate.Max(3.5, 2.5), "Must be at most 2.5."},
		{"Min zero is a value", validate.Min(0, 18), "Must be at least 18."},
		{"Max zero is a value", validate.Max(0, -5), "Must be at most -5."},
		{"OneOf in", validate.OneOf("admin", "admin", "member"), ""},
		{"OneOf out", validate.OneOf("owner", "admin", "member"), badOneOf},
		{"OneOf int", validate.OneOf(3, 1, 2), badOneOf},
		{"OneOf empty set", validate.OneOf("a"), badOneOf},
		{"URL https", validate.URL("https://ex.com/p"), ""},
		{"URL http", validate.URL("http://ex.com"), ""},
		{"URL javascript", validate.URL("javascript:alert(1)"), badURL},
		{"URL no host", validate.URL("http://"), badURL},
		{"URL relative", validate.URL("foo"), badURL},
		{"URL ftp", validate.URL("ftp://ex.com"), badURL},
		{"URL parse error", validate.URL("https://ex.com/%zz"), badURL},
	} {
		if tt.got != tt.want {
			t.Errorf("%s = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

// TestEmptyPasses checks that the text and set rules pass an empty value.
// Min and Max treat zero as a value.
func TestEmptyPasses(t *testing.T) {
	for _, tt := range []struct {
		name string
		got  string
	}{
		{"MinLen", validate.MinLen("", 3)},
		{"MaxLen", validate.MaxLen("", 3)},
		{"OneOf", validate.OneOf("", "a", "b")},
		{"OneOf int", validate.OneOf(0, 1, 2)},
		{"Email", validate.Email("")},
		{"URL", validate.URL("")},
	} {
		if tt.got != "" {
			t.Errorf("%s on empty = %q, want pass", tt.name, tt.got)
		}
	}

	if validate.Required("") == "" {
		t.Error(`Required("") passed`)
	}
}

// TestEmail checks the HTML standard's rule for a valid email address.
func TestEmail(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	label64 := strings.Repeat("a", 64)
	for _, tt := range []struct {
		in   string
		pass bool
	}{
		{"a@b.c", true},
		{"a@b", true},
		{"first.last+tag@ex-ample.com", true},
		{"A.Z!#$%&'*+/=?^_`{|}~-@Ex4mple.COM", true},
		{".a.@b", true},
		{"a@" + label63 + ".com", true},
		{"Ali <a@b.c>", false},
		{"a@[127.0.0.1]", false},
		{" a@b.c", false},
		{"a@b.c ", false},
		{"\"x y\"@b.c", false},
		{"a@-b.c", false},
		{"a@b-.c", false},
		{"a@b..c", false},
		{"a@b.c.", false},
		{"a@b_c.d", false},
		{"@b.c", false},
		{"a@", false},
		{"a", false},
		{"a@b@c", false},
		{"é@b.c", false},
		{"a@bé.c", false},
		{"a@" + label64 + ".com", false},
		{strings.Repeat("a", 64) + "@" + strings.Repeat(label63+".", 2) + strings.Repeat("b", 59) + ".c", true},
		{strings.Repeat("a", 64) + "@" + strings.Repeat(label63+".", 2) + strings.Repeat("b", 60) + ".c", false},
	} {
		got := validate.Email(tt.in)
		if (got == "") != tt.pass {
			t.Errorf("Email(%q) = %q, want pass %v", tt.in, got, tt.pass)
		}

		if got != "" && got != badEmail {
			t.Errorf("Email(%q) = %q", tt.in, got)
		}
	}
}

// TestErrors checks Check, Add, Has and Err.
func TestErrors(t *testing.T) {
	// The zero value is ready and empty.
	var errs validate.Errors
	if errs.Err() != nil || errs.Has("name") {
		t.Fatalf("zero Errors: Err %v, Has %v", errs.Err(), errs.Has("name"))
	}

	// Passing rules record nothing.
	errs.Check("name", "", "")
	errs.Check("email")
	if errs.Err() != nil || errs.Has("name") || errs.Has("email") {
		t.Fatalf("after passing checks: Err %v", errs.Err())
	}

	// The first failure per field wins, and a later Check or Add is skipped.
	errs.Check("name", validate.Required(""), validate.MaxLen("", 1))
	errs.Check("name", "second")
	errs.Add("name", "third")
	errs.Check("age", "", validate.Min(3, 18), "later")
	errs.Add("user.email", "That email is already in use.")
	errs.Add("user.email", "again")
	errs.Check("tags.0", "")

	want := []problem.Field{
		{Path: []string{"name"}, Detail: required},
		{Path: []string{"age"}, Detail: "Must be at least 18."},
		{Path: []string{"user", "email"}, Detail: "That email is already in use."},
	}
	err := errs.Err()
	if got := fields(t, err); !same(got, want) {
		t.Errorf("fields = %v, want %v", got, want)
	}

	if !errors.Is(err, problem.Invalid) {
		t.Errorf("Err() = %v, not Invalid", err)
	}

	// Has reports exactly the recorded paths.
	for path, want := range map[string]bool{"name": true, "age": true, "user.email": true, "user": false, "tags.0": false, "email": false} {
		if got := errs.Has(path); got != want {
			t.Errorf("Has(%q) = %v, want %v", path, got, want)
		}
	}
}

// address is part of signup.
type address struct {
	City string `json:"city"`
}

// signup is a body with rules.
type signup struct {
	Name string   `json:"name"`
	Age  int      `json:"age"`
	Addr address  `json:"addr"`
	Tags []string `json:"tags"`
	Odd  int      `json:"a/b~c"`
}

// Validate checks the body.
func (in signup) Validate() error {
	var errs validate.Errors
	errs.Check("name", validate.Required(in.Name), validate.MaxLen(in.Name, 5))
	errs.Check("addr.city", validate.Required(in.Addr.City))

	return errs.Err()
}

// plain is a body without a Validate method.
type plain struct {
	Name string `json:"name"`
}

// read sends body to JSON with v.
func read(body string, v any) error {
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")

	return validate.JSON(httptest.NewRecorder(), r, v)
}

// TestJSON checks what JSON returns for each kind of body.
func TestJSON(t *testing.T) {
	for _, tt := range []struct {
		name    string
		body    string
		fields  []problem.Field
		notJSON bool
	}{
		{"valid", `{"name":"Ada","addr":{"city":"Oslo"}}`, nil, false},
		{"Validate called", `{"name":"  ","addr":{"city":""}}`, []problem.Field{{Path: []string{"name"}, Detail: required}, {Path: []string{"addr", "city"}, Detail: required}}, false},
		{"wrong type", `{"name":5}`, []problem.Field{{Path: []string{"name"}, Detail: badType}}, false},
		{"wrong type nested", `{"name":"Ada","addr":{"city":5}}`, []problem.Field{{Path: []string{"addr", "city"}, Detail: badType}}, false},
		{"wrong type in list", `{"tags":["a",7]}`, []problem.Field{{Path: []string{"tags", "1"}, Detail: badType}}, false},
		{"wrong type escaped name", `{"a/b~c":"x"}`, []problem.Field{{Path: []string{"a/b~c"}, Detail: badType}}, false},
		{"wrong top-level type", `[1]`, nil, true},
		{"not JSON", `nope`, nil, true},
		{"empty", ``, nil, true},
		{"duplicate keys", `{"name":"a","name":"b"}`, nil, true},
		{"bad UTF-8", "{\"name\":\"\xff\"}", nil, true},
		{"two values", `{} {}`, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var in signup
			err := read(tt.body, &in)

			// A body that is not JSON is ErrBody, with the cause joined.
			if tt.notJSON {
				if !errors.Is(err, validate.ErrBody) || !errors.Is(err, problem.Invalid) {
					t.Fatalf("err = %v, want ErrBody", err)
				}

				if _, ok := errors.AsType[*problem.Fields](err); ok {
					t.Errorf("err = %v has fields", err)
				}

				return
			}

			// Otherwise the fields, or nil.
			if tt.fields == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}

				return
			}

			if got := fields(t, err); !same(got, tt.fields) {
				t.Errorf("fields = %v, want %v", got, tt.fields)
			}
		})
	}
}

// TestJSONMaxBody checks a body of exactly MaxBody bytes is read.
func TestJSONMaxBody(t *testing.T) {
	body := `{"name":"Ada","addr":{"city":"` + strings.Repeat("a", validate.MaxBody-40) + `"}}`
	body += strings.Repeat(" ", validate.MaxBody-len(body))
	var in signup
	if err := read(body, &in); err != nil {
		t.Fatalf("err = %v", err)
	}

	// One byte more is too large.
	if err := read(body+" ", &in); !errors.Is(err, validate.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

// TestJSONNoValidate checks JSON fills a value without a Validate method.
func TestJSONNoValidate(t *testing.T) {
	var in plain
	if err := read(`{"name":""}`, &in); err != nil {
		t.Fatalf("err = %v", err)
	}

	if err := read(`{"name":"Ada"}`, &in); err != nil || in.Name != "Ada" {
		t.Fatalf("err = %v, name %q", err, in.Name)
	}
}

// TestJSONTooLarge checks a body over the limit is ErrTooLarge, class
// TooLarge and not ErrBody, and that the cap tells the server to close the
// connection.
func TestJSONTooLarge(t *testing.T) {
	for _, body := range []string{strings.Repeat(" ", validate.MaxBody+1), `{"name":"` + strings.Repeat("a", validate.MaxBody) + `"}`} {
		var in plain
		err := read(body, &in)
		if !errors.Is(err, validate.ErrTooLarge) || !errors.Is(err, problem.TooLarge) || errors.Is(err, validate.ErrBody) || errors.Is(err, problem.Invalid) {
			t.Errorf("err = %v, want ErrTooLarge only", err)
		}

		if c, ok := errors.AsType[*problem.Class](err); !ok || c != problem.TooLarge || c.Status() != 413 {
			t.Errorf("class = %v, want TooLarge", c)
		}

		if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
			t.Error("want *http.MaxBytesError in the chain")
		}
	}
}

// TestJSONTooLargeAfterError checks a body over the limit is too large even
// when the decoder stops at an error before the end, with and without a
// Content-Length, and that a body at the limit keeps its first error.
func TestJSONTooLargeAfterError(t *testing.T) {
	pad := strings.Repeat(" ", validate.MaxBody)
	for _, tt := range []struct {
		name string
		body string
	}{
		{"wrong type", `{"name":5,"addr":{"city":"` + strings.Repeat("a", validate.MaxBody) + `"}}`},
		{"wrong type then spaces", `{"name":5}` + pad},
		{"not JSON", `nope` + pad},
		{"top-level wrong type", `[1]` + pad},
	} {
		for _, length := range []bool{true, false} {
			r := httptest.NewRequest("POST", "/", strings.NewReader(tt.body))
			r.Header.Set("Content-Type", "application/json")
			if !length {
				r.ContentLength = -1
			}

			var in signup
			if err := validate.JSON(httptest.NewRecorder(), r, &in); !errors.Is(err, validate.ErrTooLarge) || errors.Is(err, problem.Invalid) {
				t.Errorf("%s, length %v: err = %v, want ErrTooLarge", tt.name, length, err)
			}
		}
	}

	// At the limit the first error stands.
	body := `{"name":5}`
	body += strings.Repeat(" ", validate.MaxBody-len(body))
	var in signup
	if got := fields(t, read(body, &in)); !same(got, []problem.Field{{Path: []string{"name"}, Detail: badType}}) {
		t.Errorf("fields = %v", got)
	}

	body = "nope" + strings.Repeat(" ", validate.MaxBody-4)
	if err := read(body, &in); !errors.Is(err, validate.ErrBody) {
		t.Errorf("err = %v, want ErrBody", err)
	}
}

// TestJSONLimit checks JSONLimit raises and lowers the cap, to the byte.
func TestJSONLimit(t *testing.T) {
	for _, limit := range []int64{16, validate.MaxBody + 64} {
		// A body of exactly limit bytes is read.
		body := `{"name":"Ada"}`
		body += strings.Repeat(" ", int(limit)-len(body))
		var in plain
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if err := validate.JSONLimit(httptest.NewRecorder(), r, &in, limit); err != nil || in.Name != "Ada" {
			t.Fatalf("limit %d: err = %v, name %q", limit, err, in.Name)
		}

		// One byte more is too large.
		r = httptest.NewRequest("POST", "/", strings.NewReader(body+" "))
		r.Header.Set("Content-Type", "application/json")
		if err := validate.JSONLimit(httptest.NewRecorder(), r, &in, limit); !errors.Is(err, validate.ErrTooLarge) {
			t.Fatalf("limit %d: err = %v, want ErrTooLarge", limit, err)
		}
	}
}

// TestJSONWrongTypeCause checks a wrong-type field error carries the
// decoder's cause for the log, and stays a *problem.Fields of class Invalid.
func TestJSONWrongTypeCause(t *testing.T) {
	var in signup
	err := read(`{"name":5}`, &in)
	if !errors.Is(err, problem.Invalid) || errors.Is(err, validate.ErrBody) {
		t.Fatalf("err = %v, want Invalid without ErrBody", err)
	}

	if got := fields(t, err); !same(got, []problem.Field{{Path: []string{"name"}, Detail: badType}}) {
		t.Errorf("fields = %v", got)
	}

	if msg := err.Error(); msg != "invalid input: name: "+badType+": cannot decode JSON number into Go string" {
		t.Errorf("Error() = %q", msg)
	}
}

// TestJSONCauseHidesValue checks the log text never holds the client's
// value, which may be a secret.
func TestJSONCauseHidesValue(t *testing.T) {
	var in struct {
		Pin  int8      `json:"pin"`
		When time.Time `json:"when"`
	}

	for _, body := range []string{`{"pin":12345}`, `{"when":"secret-not-a-time"}`} {
		err := read(body, &in)
		if !errors.Is(err, problem.Invalid) {
			t.Fatalf("%s: err = %v", body, err)
		}

		if msg := err.Error(); strings.Contains(msg, "12345") || strings.Contains(msg, "secret") {
			t.Errorf("%s: Error() leaks the value: %q", body, msg)
		}
	}

	// A wrong value at the top level is ErrBody, and its log text names the
	// kind and the type only, even when the type's own error quotes it.
	for _, v := range []any{new(time.Time), new(int8), new(echo), new(uint8)} {
		err := read(`"secret-value"`, v)
		if !errors.Is(err, validate.ErrBody) {
			t.Fatalf("%T: err = %v, want ErrBody", v, err)
		}

		if msg := err.Error(); strings.Contains(msg, "secret") || !strings.Contains(msg, "cannot decode JSON string into Go ") {
			t.Errorf("%T: Error() = %q", v, msg)
		}
	}
}

// echo is a type whose own decode error quotes the client's value.
type echo struct{}

// UnmarshalJSON fails with the raw value in its text.
func (*echo) UnmarshalJSON(b []byte) error { return errors.New("bad value " + string(b)) }

// TestJSONBadCall checks a call that is a bug in the app returns a plain
// error with no class, without reading the body.
func TestJSONBadCall(t *testing.T) {
	var typedNil *plain
	var in plain
	for _, tt := range []struct {
		name  string
		v     any
		limit int64
	}{
		{"nil", nil, validate.MaxBody},
		{"not a pointer", in, validate.MaxBody},
		{"typed nil", typedNil, validate.MaxBody},
		{"zero limit", &in, 0},
		{"negative limit", &in, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := &countReader{r: strings.NewReader(`{"name":"Ada"}`)}
			r := httptest.NewRequest("POST", "/", body)
			err := validate.JSONLimit(httptest.NewRecorder(), r, tt.v, tt.limit)
			if err == nil || !strings.HasPrefix(err.Error(), "validate: JSON") {
				t.Fatalf("err = %v, want a bad-call error", err)
			}

			if _, ok := errors.AsType[*problem.Class](err); ok {
				t.Errorf("err = %v has a class", err)
			}

			if body.n != 0 {
				t.Errorf("read %d bytes of the body", body.n)
			}
		})
	}

	// JSON refuses the same targets.
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	if err := validate.JSON(httptest.NewRecorder(), r, in); err == nil || errors.Is(err, problem.Invalid) {
		t.Errorf("JSON(non-pointer) = %v", err)
	}
}

// countReader counts the bytes read from r.
type countReader struct {
	r io.Reader
	n int
}

// Read reads from r and counts the bytes.
func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n

	return n, err
}

// TestAllocs reports what a Validate method allocates.
func TestAllocs(t *testing.T) {
	good := signup{Name: "Ada", Addr: address{City: "Oslo"}}
	if n := testing.AllocsPerRun(100, func() { _ = good.Validate() }); n != 0 {
		t.Errorf("passing Validate allocs = %v, want 0", n)
	}
}

// TestErrorsLong checks a long list still keeps the first
// detail per path, and that many failing fields stay fast.
func TestErrorsLong(t *testing.T) {
	// Fill 40 paths, then check every path again.
	var errs validate.Errors
	for i := range 40 {
		errs.Check("tags."+strconv.Itoa(i), "first")
	}

	for i := range 40 {
		errs.Check("tags."+strconv.Itoa(i), "second")
		if !errs.Has("tags." + strconv.Itoa(i)) {
			t.Fatalf("Has(tags.%d) = false", i)
		}
	}

	f, ok := errors.AsType[*problem.Fields](errs.Err())
	if !ok || len(f.List) != 40 || f.List[39].Detail != "first" || errs.Has("tags.40") {
		t.Fatalf("got %v", errs.Err())
	}

	// 200,000 failing fields took minutes with a linear Has and no cap.
	start := time.Now()
	var many validate.Errors
	for i := range 200_000 {
		many.Check("tags."+strconv.Itoa(i), validate.Required(""))
	}

	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("200000 checks took %v", d)
	}
}

// keyed is a body whose map keys are the client's own.
type keyed struct {
	M map[string]int `json:"m"`
}

// TestJSONSegments checks a client key keeps its dots, slashes, tildes,
// percent signs and non-ASCII bytes inside one segment.
func TestJSONSegments(t *testing.T) {
	for _, tt := range []struct {
		k       string
		key     string
		pointer string
	}{
		{"a.b", "m.a.b", "#/m/a.b"},
		{"a/b", "m.a/b", "#/m/a~1b"},
		{"a~b", "m.a~b", "#/m/a~0b"},
		{"~1", "m.~1", "#/m/~01"},
		{"a%b", "m.a%b", "#/m/a%25b"},
		{"é", "m.é", "#/m/%C3%A9"},
		{"", "m.", "#/m/"},
	} {
		t.Run(tt.k, func(t *testing.T) {
			var in keyed
			got := fields(t, read(`{"m":{"`+tt.k+`":"x"}}`, &in))
			want := []problem.Field{{Path: []string{"m", tt.k}, Detail: badType}}
			if !same(got, want) || got[0].Key() != tt.key || got[0].Pointer() != tt.pointer {
				t.Errorf("got %q %q %q, want %q %q", got, got[0].Key(), got[0].Pointer(), tt.key, tt.pointer)
			}
		})
	}
}

// TestErrorsDotted checks Check splits a dotted path at each dot, and that
// "" is the whole document.
func TestErrorsDotted(t *testing.T) {
	var errs validate.Errors
	errs.Check("", "whole")
	errs.Check("a..b", "empty segment")
	errs.Check("user.name", "nested")

	want := []problem.Field{
		{Path: nil, Detail: "whole"},
		{Path: []string{"a", "", "b"}, Detail: "empty segment"},
		{Path: []string{"user", "name"}, Detail: "nested"},
	}
	if got := fields(t, errs.Err()); !same(got, want) {
		t.Errorf("fields = %q, want %q", got, want)
	}

	if !errs.Has("") || !errs.Has("a..b") || errs.Has("a.b") || errs.Has("user") {
		t.Error("Has does not match the dotted split")
	}
}

// TestErrorsCap checks Errors keeps at most problem.MaxFields fields and
// reports the drop.
func TestErrorsCap(t *testing.T) {
	// Exactly MaxFields fields are all kept.
	var errs validate.Errors
	for i := range problem.MaxFields {
		errs.Check("f."+strconv.Itoa(i), "d")
	}

	errs.Check("f.0", "again")
	f, ok := errors.AsType[*problem.Fields](errs.Err())
	if !ok || len(f.List) != problem.MaxFields || f.Truncated {
		t.Fatalf("at the cap: %d fields, truncated %v", len(f.List), f.Truncated)
	}

	// One more path is dropped and noted; a passing check notes nothing.
	errs.Check("f.extra", "")
	errs.Check("f.extra", "d")
	errs.Add("f.more", "d")
	f, _ = errors.AsType[*problem.Fields](errs.Err())
	if len(f.List) != problem.MaxFields || !f.Truncated || !errs.Has("f.extra") || !errs.Has("never.checked") {
		t.Fatalf("past the cap: %d fields, truncated %v", len(f.List), f.Truncated)
	}

	if f.List[problem.MaxFields-1].Key() != "f.99" {
		t.Errorf("last field = %q", f.List[problem.MaxFields-1].Key())
	}
}

// TestErrorsMaxPath checks a path past problem.MaxPath bytes names its
// nearest ancestor that fits.
func TestErrorsMaxPath(t *testing.T) {
	a, b := strings.Repeat("a", 255), strings.Repeat("b", 256)
	for _, tt := range []struct {
		name string
		path string
		want []string
	}{
		{"exactly MaxPath", a + "." + b, []string{a, b}},
		{"one byte over", a + "." + b + "b", []string{a}},
		{"one segment over", strings.Repeat("x", 600), nil},
		{"one segment at", strings.Repeat("x", problem.MaxPath), []string{strings.Repeat("x", problem.MaxPath)}},
		{"cut after many", "u." + strings.Repeat("y", 509) + ".z", []string{"u", strings.Repeat("y", 509)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var errs validate.Errors
			errs.Check(tt.path, "d")
			got := fields(t, errs.Err())
			if !same(got, []problem.Field{{Path: tt.want, Detail: "d"}}) || !errs.Has(tt.path) {
				t.Errorf("path = %d segments, want %d", len(got[0].Path), len(tt.want))
			}

			if len(tt.want) == 0 && got[0].Pointer() != "#" {
				t.Errorf("Pointer = %q, want #", got[0].Pointer())
			}
		})
	}

	// Two long paths with the same ancestor keep the first detail.
	var errs validate.Errors
	errs.Check(a+"."+b+".one", "first")
	errs.Check(a+"."+b+".two", "second")
	if got := fields(t, errs.Err()); len(got) != 1 || got[0].Detail != "first" {
		t.Errorf("fields = %v", got)
	}
}

// TestJSONMediaType checks that JSON reads only a body sent as one
// application/json or application/*+json, and refuses the rest unread.
func TestJSONMediaType(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ctype []string
		ok    bool
	}{
		{"json", []string{"application/json"}, true},
		{"charset", []string{"application/json; charset=utf-8"}, true},
		{"upper case", []string{"Application/JSON"}, true},
		{"merge patch", []string{"application/merge-patch+json"}, true},
		{"none", nil, false},
		{"empty", []string{""}, false},
		{"text plain", []string{"text/plain"}, false},
		{"form", []string{"application/x-www-form-urlencoded"}, false},
		{"multipart", []string{"multipart/form-data; boundary=x"}, false},
		{"text json", []string{"text/json"}, false},
		{"json prefix", []string{"application/jsonx"}, false},
		{"bare suffix", []string{"application/+json"}, false},
		{"bad parameter", []string{"application/json; charset"}, false},
		{"list in one value", []string{"application/json, text/plain"}, false},
		{"two values", []string{"application/json", "application/json"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := &countReader{r: strings.NewReader(`{"name":"Ada"}`)}
			r := httptest.NewRequest("POST", "/", body)
			r.Header["Content-Type"] = tt.ctype
			w := httptest.NewRecorder()

			var in plain
			err := validate.JSON(w, r, &in)
			if tt.ok {
				if err != nil || in.Name != "Ada" || w.Header().Get("Accept") != "" {
					t.Fatalf("err = %v, name %q, Accept %q", err, in.Name, w.Header().Get("Accept"))
				}

				return
			}

			if !errors.Is(err, validate.ErrMediaType) || !errors.Is(err, problem.UnsupportedMediaType) || body.n != 0 {
				t.Fatalf("err = %v, read %d bytes; want ErrMediaType, unread", err, body.n)
			}

			if got := w.Header().Values("Accept"); len(got) != 1 || got[0] != "application/json" {
				t.Errorf("Accept = %q, want application/json", got)
			}
		})
	}
}

// TestJSONDepth checks that a body nested 64 deep is read and one nested 65
// deep is ErrBody, before it reaches the decoder.
func TestJSONDepth(t *testing.T) {
	var v any
	if err := read(strings.Repeat("[", 64)+strings.Repeat("]", 64), &v); err != nil {
		t.Fatalf("64 deep = %v", err)
	}

	for _, body := range []string{
		strings.Repeat("[", 65) + strings.Repeat("]", 65),
		`{"a":` + strings.Repeat(`{"b":`, 64) + "1" + strings.Repeat("}", 65),
		strings.Repeat("[", 10000),
	} {
		var v any
		err := read(body, &v)
		if !errors.Is(err, validate.ErrBody) || !strings.Contains(err.Error(), "nested deeper than 64") {
			t.Fatalf("%.20s: err = %v, want ErrBody", body, err)
		}
	}

	// Brackets inside strings, escaped quotes included, do not count.
	in := struct{ S string }{}
	body := `{"S":"` + strings.Repeat("[{", 100) + `\"` + strings.Repeat("[", 100) + `"}`
	if err := read(body, &in); err != nil || len(in.S) != 301 {
		t.Fatalf("brackets in a string = %v, %d", err, len(in.S))
	}
}
