package webtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
)

// Page is the page object a page route rendered: the component the client
// shows and its props.
type Page struct {
	// Component is the page component, such as Orders/Index.
	Component string
	// URL is the page's URL, such as /orders?page=2.
	URL string
	// Props holds the props by name, decoded as JSON into Go's plain types.
	Props map[string]any
	// raw is the props object as JSON, for Decode.
	raw jsontext.Value
	// t is the test the checks fail.
	t testing.TB
	// req names the request, for failure messages.
	req string
}

// Visit sends GET path as a first visit from a browser and returns the
// page object from the HTML. It fails the test when the answer is not a
// 200 HTML page with one, such as a redirect to the login page.
func (c *Client) Visit(path string) Page {
	c.t.Helper()

	// Load the page as a browser does, with no Inertia header.
	r := c.Get(path)
	if r.Code != http.StatusOK || r.mediaType() != "text/html" {
		c.t.Fatalf("webtest: visit %s: got %d %q to %q, want a 200 HTML page: %s", path, r.Code, r.Header.Get("Content-Type"), r.Header.Get("Location"), snippet(r.Body))
	}

	// Find the page object in its script element.
	_, rest, ok := strings.Cut(r.Body, "<script data-page=")
	if ok {
		_, rest, ok = strings.Cut(rest, ">")
	}

	text, _, closed := strings.Cut(rest, "</script>")
	if !ok || !closed {
		c.t.Fatalf("webtest: visit %s: the HTML has no data-page script", path)
	}

	// Read it.
	var obj struct {
		Component string         `json:"component"`
		URL       string         `json:"url"`
		Props     jsontext.Value `json:"props"`
	}

	if err := json.Unmarshal([]byte(text), &obj); err != nil {
		c.t.Fatalf("webtest: visit %s: read the page object: %v", path, err)
	}

	props := map[string]any{}
	if err := json.Unmarshal(obj.Props, &props); err != nil {
		c.t.Fatalf("webtest: visit %s: read the props: %v", path, err)
	}

	return Page{Component: obj.Component, URL: obj.URL, Props: props, raw: obj.Props, t: c.t, req: r.req}
}

// Is checks that the page shows component.
func (p Page) Is(component string) Page {
	p.t.Helper()

	if p.Component != component {
		p.t.Fatalf("webtest: %s: page is %q, want %q", p.req, p.Component, component)
	}

	return p
}

// Decode reads the props into v, a pointer to a struct whose json tags
// name the props, case and all.
func (p Page) Decode(v any) Page {
	p.t.Helper()

	if err := json.Unmarshal(p.raw, v); err != nil {
		p.t.Fatalf("webtest: %s: read the props: %v", p.req, err)
	}

	return p
}
