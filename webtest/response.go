package webtest

import (
	"encoding/json/v2"
	"mime"
	"net/http"
	"testing"
)

// Response is what the app answered to one request.
type Response struct {
	// Code is the status code, such as 200.
	Code int
	// Header is the response header.
	Header http.Header
	// Body is the response body.
	Body string
	// t is the test the checks fail.
	t testing.TB
	// req names the request, such as GET /orders, for failure messages.
	req string
}

// Status checks that the answer has the status code code.
func (r *Response) Status(code int) *Response {
	r.t.Helper()

	if r.Code != code {
		r.t.Fatalf("webtest: %s: got %d, want %d: %s", r.req, r.Code, code, snippet(r.Body))
	}

	return r
}

// Redirect checks that the answer sends the client to to: a 301, 302,
// 303, 307 or 308 with that Location.
func (r *Response) Redirect(to string) *Response {
	r.t.Helper()

	if loc := r.Header.Get("Location"); !redirect(r.Code) || loc != to {
		r.t.Fatalf("webtest: %s: got %d to %q, want a redirect to %q", r.req, r.Code, loc, to)
	}

	return r
}

// HeaderIs checks that the header k has the value v.
func (r *Response) HeaderIs(k, v string) *Response {
	r.t.Helper()

	if got := r.Header.Get(k); got != v {
		r.t.Fatalf("webtest: %s: header %s is %q, want %q", r.req, k, got, v)
	}

	return r
}

// JSON checks that the answer is a 2xx JSON body and reads it into v, a
// pointer. Struct fields match by their json tags, case and all, as
// validate.JSON reads a request.
func (r *Response) JSON(v any) *Response {
	r.t.Helper()

	// Take a successful JSON answer only.
	if r.Code < 200 || r.Code > 299 {
		r.t.Fatalf("webtest: %s: got %d, want a 2xx JSON answer: %s", r.req, r.Code, snippet(r.Body))
	}

	if ct := r.mediaType(); ct != "application/json" {
		r.t.Fatalf("webtest: %s: Content-Type is %q, want application/json", r.req, ct)
	}

	// Read it.
	if err := json.Unmarshal([]byte(r.Body), v); err != nil {
		r.t.Fatalf("webtest: %s: read the JSON body: %v", r.req, err)
	}

	return r
}

// mediaType returns the Content-Type without its parameters.
func (r *Response) mediaType() string {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))

	return ct
}
