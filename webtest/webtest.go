// Package webtest sends requests to an app's http.Handler inside a test
// and checks the answers, with no server and no socket.
//
//	c := webtest.New(t, app.Web)
//	c.SignIn("/login", map[string]string{"email": "ada@example.test", "password": "secret"})
//	c.Visit("/orders").Is("Orders/Index")
//	c.PostJSON("/api/orders", order).Problem(422).Field("total")
//
// A Client keeps the cookies the app sets, such as the session cookie, and
// sends them back, as a browser does. Every request goes to
// https://example.test, so a Secure cookie such as __Host-session is kept.
// A POST, PUT, PATCH or DELETE carries Sec-Fetch-Site: same-origin, so the
// router's cross-origin check lets it through as it lets a browser's own
// page. The client never follows a redirect: Response.Redirect checks it.
//
// Stream reads an event stream as a browser's EventSource does, while the
// app still sends it:
//
//	s := c.Stream("/events")
//	s.Next().Is("order.updated").JSON(&order)
//
// Socket speaks to a route of package websocket over an in-memory
// connection, as a page does: it joins, sends, reads events and answers
// pings.
//
//	ws := c.Socket("/ws")
//	ws.Join("chat")
//	ws.Send("chat", "say", `{"text":"hi"}`)
//	ws.Next().Is("said")
//
// A check that fails ends the test with t.Fatal, naming the request and
// what came back.
package webtest

import (
	"bytes"
	"crypto/tls"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
)

// host is the host every request goes to, over https.
const host = "example.test"

// origin is the scheme and host every request goes to.
const origin = "https://" + host

// remoteAddr is the client address a request comes from, in the range
// reserved for documentation (RFC 5737).
const remoteAddr = "192.0.2.1:1234"

// Client sends requests to one handler and keeps its cookies. Bearer and
// Header return a copy, so a header set for one call stays off the others.
type Client struct {
	// t is the test the checks fail.
	t testing.TB
	// h is the app under test.
	h http.Handler
	// jar keeps the cookies the app sets, shared by every copy.
	jar *cookiejar.Jar
	// header is sent with every request of this copy.
	header http.Header
}

// New returns a client for h with an empty cookie jar.
func New(t testing.TB, h http.Handler) *Client {
	t.Helper()

	jar, _ := cookiejar.New(nil)

	return &Client{t: t, h: h, jar: jar, header: http.Header{}}
}

// Bearer returns a copy of c that sends Authorization: Bearer token.
func (c *Client) Bearer(token string) *Client {
	return c.Header("Authorization", "Bearer "+token)
}

// Header returns a copy of c that sends the header k with the value v.
func (c *Client) Header(k, v string) *Client {
	cp := *c
	cp.header = c.header.Clone()
	cp.header.Set(k, v)

	return &cp
}

// Get sends GET path.
func (c *Client) Get(path string) *Response {
	c.t.Helper()

	return c.send(http.MethodGet, path, nil)
}

// Delete sends DELETE path.
func (c *Client) Delete(path string) *Response {
	c.t.Helper()

	return c.send(http.MethodDelete, path, nil)
}

// PostJSON sends POST path with body as JSON.
func (c *Client) PostJSON(path string, body any) *Response {
	c.t.Helper()

	return c.sendJSON(http.MethodPost, path, body)
}

// PutJSON sends PUT path with body as JSON.
func (c *Client) PutJSON(path string, body any) *Response {
	c.t.Helper()

	return c.sendJSON(http.MethodPut, path, body)
}

// PatchJSON sends PATCH path with body as JSON.
func (c *Client) PatchJSON(path string, body any) *Response {
	c.t.Helper()

	return c.sendJSON(http.MethodPatch, path, body)
}

// SignIn posts body as JSON to path, the app's login route, and checks
// that it answers with a 302 or 303; the session cookie it sets goes with
// every later request.
func (c *Client) SignIn(path string, body any) *Response {
	c.t.Helper()

	r := c.PostJSON(path, body)
	if r.Code != http.StatusFound && r.Code != http.StatusSeeOther {
		c.t.Fatalf("webtest: sign in at %s: got %d, want 302 or 303: %s", path, r.Code, snippet(r.Body))
	}

	return r
}

// Do sends req as it is, with the client's cookies and headers. A request
// with no scheme and host goes to https://example.test.
func (c *Client) Do(req *http.Request) *Response {
	c.t.Helper()

	// Run the app, and keep the cookies it sets.
	req = c.prepare(req)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, req)
	res := w.Result()
	c.jar.SetCookies(req.URL, res.Cookies())

	return &Response{Code: res.StatusCode, Header: res.Header, Body: w.Body.String(), t: c.t, req: req.Method + " " + req.URL.RequestURI()}
}

// prepare aims req at the test origin, as a request from the app's own
// page, with the client's headers and cookies.
func (c *Client) prepare(req *http.Request) *http.Request {
	// Aim it at the test origin, as a request from the app's own page.
	if req.URL.Host == "" {
		u := *req.URL
		u.Scheme, u.Host = "https", host
		req.URL = &u
	}

	req.Host = req.URL.Host
	if req.URL.Scheme == "https" && req.TLS == nil {
		req.TLS = &tls.ConnectionState{}
	}

	if req.RemoteAddr == "" {
		req.RemoteAddr = remoteAddr
	}

	if req.Body == nil {
		req.Body = http.NoBody
	}

	// Add the client's headers, then the cookies it keeps.
	for k, v := range c.header {
		if _, set := req.Header[k]; !set {
			req.Header[k] = v
		}
	}

	if unsafe(req.Method) && req.Header.Get("Sec-Fetch-Site") == "" {
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}

	for _, ck := range c.jar.Cookies(req.URL) {
		req.AddCookie(ck)
	}

	return req
}

// send sends method path with body.
func (c *Client) send(method, path string, body io.Reader) *Response {
	c.t.Helper()

	req := httptest.NewRequest(method, origin+path, body)

	return c.Do(req)
}

// sendJSON sends method path with body encoded as JSON.
func (c *Client) sendJSON(method, path string, body any) *Response {
	c.t.Helper()

	b, err := json.Marshal(body)
	if err != nil {
		c.t.Fatalf("webtest: %s %s: encode the body: %v", method, path, err)
	}

	req := httptest.NewRequest(method, origin+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")

	return c.Do(req)
}

// unsafe reports whether method changes state, so a browser marks where it
// came from.
func unsafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}

	return true
}

// redirect reports whether code sends the client elsewhere.
func redirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}

	return false
}

// snippet returns body cut to 300 bytes, for a failure message.
func snippet(body string) string {
	if len(body) > 300 {
		return body[:300] + "..."
	}

	return strings.TrimSpace(body)
}
