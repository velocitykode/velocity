package web_test

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"go.vel.build/velocity/problem"
)

// head is the start of every 422 body for request id abc.
const head = `{"type":"about:blank","title":"Unprocessable Entity","status":422,"class":"invalid","request_id":"abc"`

// answer sends one request to a route that returns err and returns the
// status, the body and the router's log.
func answer(t *testing.T, err error) (int, string, string) {
	t.Helper()
	r, _, out := newRouter(t)
	r.Handle("POST /x", func(http.ResponseWriter, *http.Request) error { return err })
	rec := do(r, "POST", "/x", http.Header{"X-Request-Id": {"abc"}})

	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q", ct)
	}

	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}

	return rec.Code, rec.Body.String(), out.String()
}

// TestFieldsBody checks the errors member a *problem.Fields adds, through
// wrapping, and that each Detail is the only error text the client gets.
func TestFieldsBody(t *testing.T) {
	fields := &problem.Fields{List: []problem.Field{
		{Path: []string{"name"}, Detail: "This field is required."},
		{Path: []string{"address", "city"}, Detail: "Use 40 characters or fewer."},
		{Path: []string{"tags", "1"}, Detail: "This field is required."},
	}}
	err := fmt.Errorf("users: create secret-db-text: %w", fields)

	status, body, log := answer(t, err)
	want := head + `,"errors":[` +
		`{"pointer":"#/name","detail":"This field is required."},` +
		`{"pointer":"#/address/city","detail":"Use 40 characters or fewer."},` +
		`{"pointer":"#/tags/1","detail":"This field is required."}]}` + "\n"
	if status != 422 || body != want {
		t.Errorf("got %d %s\nwant 422 %s", status, body, want)
	}

	// The error's own text goes to the log only.
	if strings.Contains(body, "secret-db-text") || strings.Contains(body, "invalid input") {
		t.Errorf("body leaks the error text: %s", body)
	}

	if !strings.Contains(log, "users: create secret-db-text: invalid input: name: This field is required.") {
		t.Errorf("log lacks the error text: %s", log)
	}
}

// TestFieldsPointer checks each pointer reaches the body as Field.Pointer
// gives it, JSON-escaped. problem tests the pointer itself.
func TestFieldsPointer(t *testing.T) {
	for _, tt := range []struct {
		path []string
		want string
	}{
		{[]string{"x", "a/b~c", "y"}, "#/x/a~1b~0c/y"},
		{nil, "#"},
		{[]string{"ok-_!$&'()*+,;=:@?"}, "#/ok-_!$\\u0026'()*+,;=:@?"},
	} {
		t.Run(strings.Join(tt.path, "."), func(t *testing.T) {
			_, body, _ := answer(t, &problem.Fields{List: []problem.Field{{Path: tt.path, Detail: "d"}}})
			want := head + `,"errors":[{"pointer":"` + tt.want + `","detail":"d"}]}` + "\n"
			if body != want {
				t.Errorf("body = %s\nwant   %s", body, want)
			}
		})
	}
}

// TestFieldsDetailEscaped checks quotes, HTML and newlines in a Detail are
// JSON-escaped.
func TestFieldsDetailEscaped(t *testing.T) {
	detail := "Say \"hi\" <script>alert('x')</script> & go\nnext\tline\\"
	_, body, _ := answer(t, &problem.Fields{List: []problem.Field{{Path: []string{"a\"<b>"}, Detail: detail}}})
	want := head + `,"errors":[{"pointer":"#/a%22%3Cb%3E","detail":` +
		`"Say \"hi\" \u003cscript\u003ealert('x')\u003c/script\u003e \u0026 go\nnext\tline\\"}]}` + "\n"
	if body != want {
		t.Errorf("body = %s\nwant   %s", body, want)
	}
}

// TestFieldsEmpty checks a *problem.Fields with no fields sends today's body.
func TestFieldsEmpty(t *testing.T) {
	for _, err := range []error{&problem.Fields{}, fmt.Errorf("x: %w", &problem.Fields{List: []problem.Field{}})} {
		if status, body, _ := answer(t, err); status != 422 || body != head+"}\n" {
			t.Errorf("%v: got %d %s", err, status, body)
		}
	}
}

// TestProblemBytes pins today's bytes for errors without fields.
func TestProblemBytes(t *testing.T) {
	for _, tt := range []struct {
		err    error
		status int
		want   string
	}{
		{problem.New(problem.Invalid, "bad"), 422, head + "}\n"},
		{fmt.Errorf("wrap: %w", problem.Invalid), 422, head + "}\n"},
		{errors.Join(problem.New(problem.Invalid, "a"), errors.New("b")), 422, head + "}\n"},
		{problem.NotFound, 404, `{"type":"about:blank","title":"Not Found","status":404,"class":"not found","request_id":"abc"}` + "\n"},
		{errors.Join(problem.New(problem.TooLarge, "big"), errors.New("cause")), 413, `{"type":"about:blank","title":"Request Entity Too Large","status":413,"class":"too large","request_id":"abc"}` + "\n"},
		{errors.New("boom"), 500, `{"type":"about:blank","title":"Internal Server Error","status":500,"class":"internal","request_id":"abc"}` + "\n"},
	} {
		if status, body, _ := answer(t, tt.err); status != tt.status || body != tt.want {
			t.Errorf("%v: got %d %q\nwant %d %q", tt.err, status, body, tt.status, tt.want)
		}
	}
}

// TestFieldsTypedNil checks a typed-nil *problem.Fields answers today's 422
// and logs, rather than panicking outside the router's recover.
func TestFieldsTypedNil(t *testing.T) {
	var none *problem.Fields
	for _, err := range []error{none, errors.Join(errors.New("x"), none)} {
		status, body, log := answer(t, err)
		if status != 422 || body != head+"}\n" || !strings.Contains(log, "request failed") {
			t.Errorf("%v: got %d %q, log %q", err, status, body, log)
		}
	}
}

// TestFieldsOnlyOn422 checks the errors member goes only with a 422, the
// status a *problem.Fields stands for.
func TestFieldsOnlyOn422(t *testing.T) {
	f := &problem.Fields{List: []problem.Field{{Path: []string{"a"}, Detail: "d"}}}
	status, body, _ := answer(t, errors.Join(problem.NotFound, f))
	want := `{"type":"about:blank","title":"Not Found","status":404,"class":"not found","request_id":"abc"}` + "\n"
	if status != 404 || body != want {
		t.Errorf("got %d %s", status, body)
	}
}

// many returns n fields f.0 to f.n-1 and the errors member that lists the
// first min(n, MaxFields) of them.
func many(n int) ([]problem.Field, string) {
	list := make([]problem.Field, n)
	var b strings.Builder
	b.WriteString(`,"errors":[`)
	for i := range n {
		list[i] = problem.Field{Path: []string{"f", strconv.Itoa(i)}, Detail: "d"}
		if i >= problem.MaxFields {
			continue
		}

		if i > 0 {
			b.WriteByte(',')
		}

		b.WriteString(`{"pointer":"#/f/` + strconv.Itoa(i) + `","detail":"d"}`)
	}

	b.WriteByte(']')

	return list, b.String()
}

// TestFieldsCap checks the body lists at most MaxFields fields and adds
// errors_truncated only when fields were dropped.
func TestFieldsCap(t *testing.T) {
	atCap, members := many(problem.MaxFields)
	over, overMembers := many(problem.MaxFields + 1)
	three, threeMembers := many(3)
	for _, tt := range []struct {
		name   string
		fields *problem.Fields
		want   string
	}{
		{"exactly MaxFields", &problem.Fields{List: atCap}, head + members + "}\n"},
		{"MaxFields+1 hand-built", &problem.Fields{List: over}, head + overMembers + `,"errors_truncated":true}` + "\n"},
		{"Truncated set", &problem.Fields{List: three, Truncated: true}, head + threeMembers + `,"errors_truncated":true}` + "\n"},
		{"Truncated without fields", &problem.Fields{Truncated: true}, head + "}\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if status, body, _ := answer(t, tt.fields); status != 422 || body != tt.want {
				t.Errorf("got %d %s\nwant 422 %s", status, body, tt.want)
			}
		})
	}
}

// TestFieldsMaxPath checks a hand-built path past MaxPath bytes renders as
// its nearest ancestor that fits.
func TestFieldsMaxPath(t *testing.T) {
	a, b := strings.Repeat("a", 255), strings.Repeat("b", 256)
	for _, tt := range []struct {
		name string
		path []string
		want string
	}{
		{"exactly MaxPath", []string{a, b}, "#/" + a + "/" + b},
		{"one byte over", []string{a, b + "b"}, "#/" + a},
		{"one segment over", []string{strings.Repeat("x", 600)}, "#"},
		{"one segment over, more after", []string{strings.Repeat("x", 600), "y"}, "#"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, body, _ := answer(t, &problem.Fields{List: []problem.Field{{Path: tt.path, Detail: "d"}}})
			want := head + `,"errors":[{"pointer":"` + tt.want + `","detail":"d"}]}` + "\n"
			if body != want {
				t.Errorf("body = %.80s...\nwant   %.80s...", body, want)
			}
		})
	}
}
