package webtest

import (
	"encoding/json/v2"
	"net/url"
	"strings"
	"testing"

	"go.vel.build/velocity/problem"
)

// Problem is an error answer the router wrote.
type Problem struct {
	// Class is the error's class, such as invalid or not found.
	Class string
	// Detail is the body's title, the status text, such as Unprocessable
	// Entity. The router never sends the error's own text, so the title is
	// all the answer says.
	Detail string
	// Fields holds each field's detail on a 422 by its dotted key, such as
	// user.name. A path segment that itself holds a dot cannot be told
	// apart from two segments.
	Fields map[string]string
	// t is the test Field fails.
	t testing.TB
	// req names the request, for failure messages.
	req string
}

// Problem checks that the answer is an application/problem+json error
// with the status code code and returns it.
func (r *Response) Problem(code int) Problem {
	r.t.Helper()

	// Take a problem answer with the status asked for.
	r.Status(code)
	if ct := r.mediaType(); ct != "application/problem+json" {
		r.t.Fatalf("webtest: %s: Content-Type is %q, want application/problem+json", r.req, ct)
	}

	// Read the members, and key each field by its path.
	var body struct {
		Title  string `json:"title"`
		Class  string `json:"class"`
		Errors []struct {
			Pointer string `json:"pointer"`
			Detail  string `json:"detail"`
		} `json:"errors"`
	}

	if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
		r.t.Fatalf("webtest: %s: read the problem body: %v", r.req, err)
	}

	fields := map[string]string{}
	for _, e := range body.Errors {
		fields[key(e.Pointer)] = e.Detail
	}

	return Problem{Class: body.Class, Detail: body.Title, Fields: fields, t: r.t, req: r.req}
}

// Field returns the detail of the field name, a dotted key such as email
// or user.name, or the pointer the body holds, such as #/user/name. It
// fails the test when the answer has no such field.
func (p Problem) Field(name string) string {
	p.t.Helper()

	// Take a pointer by its dotted key.
	if strings.HasPrefix(name, "#") {
		name = key(name)
	}

	d, ok := p.Fields[name]
	if !ok {
		p.t.Fatalf("webtest: %s: no field %q in the errors, got %v", p.req, name, p.Fields)
	}

	return d
}

// key returns the dotted key of an RFC 6901 URI fragment pointer, such as
// user.name for #/user/name, the key a problem.Field gives.
func key(pointer string) string {
	// The whole document has no path.
	rest, ok := strings.CutPrefix(pointer, "#/")
	if !ok {
		return ""
	}

	// Undo each segment's percent-encoding, then ~1 and ~0 (RFC 6901,
	// sections 4 and 6).
	var path []string
	for seg := range strings.SplitSeq(rest, "/") {
		if s, err := url.PathUnescape(seg); err == nil {
			seg = s
		}

		path = append(path, tilde.Replace(seg))
	}

	return problem.Field{Path: path}.Key()
}

// tilde undoes the ~1 and ~0 escapes of a pointer segment.
var tilde = strings.NewReplacer("~1", "/", "~0", "~")
