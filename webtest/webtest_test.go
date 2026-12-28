package webtest_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.vel.build/velocity/webtest"
)

// recorder is a testing.TB that keeps what Fatalf says and ends the
// goroutine, as the testing package does.
type recorder struct {
	testing.TB
	msg string
}

// Helper does nothing.
func (r *recorder) Helper() {}

// Fatalf keeps the message and ends the goroutine.
func (r *recorder) Fatalf(format string, args ...any) {
	r.msg = fmt.Sprintf(format, args...)
	r.TB.SkipNow()
}

// fails runs fn with a recorder in a subtest and returns what it failed
// with, or "" when it did not fail.
func fails(t *testing.T, fn func(tb testing.TB)) string {
	t.Helper()

	r := &recorder{}
	t.Run("fails", func(t *testing.T) {
		r.TB = t
		fn(r)
	})

	return r.msg
}

// TestBrowser signs in, keeps the session, visits pages and reads their
// props, and sees a bad sign-in go back to the form with its errors.
func TestBrowser(t *testing.T) {
	c := webtest.New(t, shop(t))

	// Before signing in, the orders page sends the browser to the login.
	c.Get("/orders").Redirect("/login")

	// A wrong password goes back to the form, which shows the error.
	c.PostJSON("/login", map[string]string{"email": "ada@example.test", "password": "nope"}).Redirect("/login")
	var form struct {
		Errors map[string]string `json:"errors"`
		Old    map[string]string `json:"old"`
	}

	c.Visit("/login").Is("Auth/Login").Decode(&form)
	if form.Errors["email"] != "These credentials do not match our records." || form.Old["email"] != "ada@example.test" {
		t.Errorf("form props %+v", form)
	}

	// Signing in keeps the session cookie for the next visit.
	c.SignIn("/login", map[string]string{"email": "ada@example.test", "password": "secret"}).Redirect("/orders")
	p := c.Visit("/orders?page=2").Is("Orders/Index")
	if p.URL != "/orders?page=2" || p.Props["user"] != "ada@example.test" || p.Props["count"] != 2.0 {
		t.Errorf("page %+v", p)
	}
}

// TestAPI sends JSON with a bearer token and reads answers and problems.
func TestAPI(t *testing.T) {
	c := webtest.New(t, shop(t))
	api := c.Bearer(apiToken)

	// The token names the caller; without it the API answers 401.
	var me struct {
		ID string `json:"id"`
	}
	api.Get("/api/me").Status(http.StatusOK).HeaderIs("Content-Type", "application/json").JSON(&me)
	if me.ID != "api" {
		t.Errorf("me %+v", me)
	}

	if p := c.Get("/api/me").Problem(http.StatusUnauthorized); p.Class != "unauthenticated" || p.Detail != "Unauthorized" {
		t.Errorf("no token: %+v", p)
	}

	// A bad order answers 422 naming each field.
	p := api.PostJSON("/api/orders", map[string]any{"customer": "", "total": 0}).Problem(http.StatusUnprocessableEntity)
	if p.Detail != "Unprocessable Entity" || p.Class != "invalid" || p.Field("customer") != "This field is required." ||
		p.Field("#/total") != "Must be at least 1." || len(p.Fields) != 2 {
		t.Errorf("bad order: %+v", p)
	}

	// A good one is created; PUT, PATCH and DELETE reach their routes.
	api.PostJSON("/api/orders", map[string]any{"customer": "ada", "total": 4950}).Status(http.StatusCreated).HeaderIs("Location", "/api/orders/7")
	for _, send := range []func(string, any) *webtest.Response{api.PutJSON, api.PatchJSON} {
		var got map[string]string
		send("/api/orders/7", map[string]any{"customer": "ada", "total": 1}).JSON(&got)
		if got["customer"] != "ada" {
			t.Errorf("got %v", got)
		}
	}

	api.Delete("/api/orders/7").Status(http.StatusNoContent)
}

// TestOrigin checks that a write carries Sec-Fetch-Site: same-origin
// unless the test sets another, which the cross-origin check refuses.
func TestOrigin(t *testing.T) {
	c := webtest.New(t, shop(t))
	p := c.Header("Sec-Fetch-Site", "cross-site").PostJSON("/login", map[string]string{}).Problem(http.StatusForbidden)
	if p.Class != "cross origin" {
		t.Errorf("cross-site write: %+v", p)
	}

	// The header stays on the copy Header returned.
	c.PostJSON("/login", map[string]string{"email": "a", "password": "b"}).Redirect("/login")
}

// TestDo sends a request built by hand, relative or with its own host, and
// keeps the headers it sets.
func TestDo(t *testing.T) {
	var got *http.Request
	c := webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		http.SetCookie(w, &http.Cookie{Name: "seen", Value: "1", Path: "/"})
	})).Header("X-Shop", "client")

	// A relative request goes to https://example.test with a body and an
	// address; a POST says it comes from the same origin.
	req, _ := http.NewRequest("POST", "/hook", nil)
	req.Header.Set("X-Shop", "request")
	c.Do(req).Status(http.StatusOK)
	if got.Host != "example.test" || got.TLS == nil || got.RemoteAddr == "" || got.Body == nil ||
		got.Header.Get("X-Shop") != "request" || got.Header.Get("Sec-Fetch-Site") != "same-origin" {
		t.Errorf("relative request: host %q, tls %v, addr %q, headers %v", got.Host, got.TLS != nil, got.RemoteAddr, got.Header)
	}

	// A request with its own host, scheme and Sec-Fetch-Site keeps them,
	// and gets no cookie set for example.test.
	req, _ = http.NewRequest("DELETE", "http://other.test/x", nil)
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.RemoteAddr = "198.51.100.7:9"
	c.Do(req)
	if got.Host != "other.test" || got.TLS != nil || got.Header.Get("Sec-Fetch-Site") != "same-site" || got.RemoteAddr != "198.51.100.7:9" || got.Header.Get("Cookie") != "" {
		t.Errorf("own host: host %q, tls %v, headers %v", got.Host, got.TLS != nil, got.Header)
	}

	// HEAD and OPTIONS are safe, and the cookie comes back.
	for _, m := range []string{"HEAD", "OPTIONS"} {
		req, _ = http.NewRequest(m, "/x", nil)
		c.Do(req)
		if got.Header.Get("Sec-Fetch-Site") != "" || got.Header.Get("Cookie") != "seen=1" {
			t.Errorf("%s: headers %v", m, got.Header)
		}
	}
}

// answer returns a handler that answers with status, the Content-Type ct
// and body.
func answer(status int, ct, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}

		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	})
}

// TestFailures checks the message of each check that fails.
func TestFailures(t *testing.T) {
	long := strings.Repeat("x", 400)
	html := func(body string) http.Handler { return answer(200, "text/html; charset=utf-8", body) }
	for _, tt := range []struct {
		name string
		h    http.Handler
		fn   func(c *webtest.Client)
		want string
	}{
		{"status", answer(404, "text/plain", "gone"), func(c *webtest.Client) { c.Get("/x").Status(200) }, "webtest: GET /x: got 404, want 200: gone"},
		{"long body", answer(500, "text/plain", long), func(c *webtest.Client) { c.Get("/x").Status(200) }, "webtest: GET /x: got 500, want 200: " + long[:300] + "..."},
		{"redirect code", answer(200, "", ""), func(c *webtest.Client) { c.Get("/x").Redirect("/elsewhere") }, `webtest: GET /x: got 200 to "/elsewhere", want a redirect to "/elsewhere"`},
		{"redirect target", answer(302, "", ""), func(c *webtest.Client) { c.Get("/x").Redirect("/home") }, `webtest: GET /x: got 302 to "/elsewhere", want a redirect to "/home"`},
		{"header", answer(200, "text/plain", ""), func(c *webtest.Client) { c.Get("/x").HeaderIs("Content-Type", "text/html") }, `webtest: GET /x: header Content-Type is "text/plain", want "text/html"`},
		{"json status", answer(400, "application/json", "{}"), func(c *webtest.Client) { c.Get("/x").JSON(&struct{}{}) }, "webtest: GET /x: got 400, want a 2xx JSON answer: {}"},
		{"json type", answer(200, "text/plain", "{}"), func(c *webtest.Client) { c.Get("/x").JSON(&struct{}{}) }, `webtest: GET /x: Content-Type is "text/plain", want application/json`},
		{"json body", answer(200, "application/json", "{"), func(c *webtest.Client) { c.Get("/x").JSON(&struct{}{}) }, "webtest: GET /x: read the JSON body: "},
		{"json encode", answer(200, "", ""), func(c *webtest.Client) { c.PostJSON("/x", make(chan int)) }, "webtest: POST /x: encode the body: "},
		{"sign in", answer(200, "text/plain", "hi"), func(c *webtest.Client) { c.SignIn("/login", nil) }, "webtest: sign in at /login: got 200, want 302 or 303: hi"},
		{"sign in 307", answer(307, "text/plain", ""), func(c *webtest.Client) { c.SignIn("/login", nil) }, "webtest: sign in at /login: got 307, want 302 or 303:"},
		{"problem status", answer(500, "application/problem+json", "{}"), func(c *webtest.Client) { c.Get("/x").Problem(422) }, "webtest: GET /x: got 500, want 422: {}"},
		{"problem type", answer(422, "application/json", "{}"), func(c *webtest.Client) { c.Get("/x").Problem(422) }, `webtest: GET /x: Content-Type is "application/json", want application/problem+json`},
		{"problem body", answer(422, "application/problem+json", "["), func(c *webtest.Client) { c.Get("/x").Problem(422) }, "webtest: GET /x: read the problem body: "},
		{"problem field", answer(422, "application/problem+json", `{"errors":[{"pointer":"#/name","detail":"Required."}]}`), func(c *webtest.Client) { c.Get("/x").Problem(422).Field("email") }, `webtest: GET /x: no field "email" in the errors, got map[name:Required.]`},
		{"visit status", answer(302, "", ""), func(c *webtest.Client) { c.Visit("/x") }, `webtest: visit /x: got 302 "" to "/elsewhere", want a 200 HTML page:`},
		{"visit type", answer(200, "application/json", "{}"), func(c *webtest.Client) { c.Visit("/x") }, `webtest: visit /x: got 200 "application/json" to "/elsewhere", want a 200 HTML page: {}`},
		{"visit no script", html("<p>hi</p>"), func(c *webtest.Client) { c.Visit("/x") }, "webtest: visit /x: the HTML has no data-page script"},
		{"visit open script", html(`<script data-page="app">{}`), func(c *webtest.Client) { c.Visit("/x") }, "webtest: visit /x: the HTML has no data-page script"},
		{"visit object", html(`<script data-page="app">{</script>`), func(c *webtest.Client) { c.Visit("/x") }, "webtest: visit /x: read the page object: "},
		{"visit props", html(`<script data-page="app">{"component":"A","props":[1]}</script>`), func(c *webtest.Client) { c.Visit("/x") }, "webtest: visit /x: read the props: "},
		{"page is", html(`<script data-page="app">{"component":"A","props":{}}</script>`), func(c *webtest.Client) { c.Visit("/x").Is("B") }, `webtest: GET /x: page is "A", want "B"`},
		{"page decode", html(`<script data-page="app">{"component":"A","props":{"n":"one"}}</script>`), func(c *webtest.Client) {
			c.Visit("/x").Decode(&struct {
				N int `json:"n"`
			}{})
		}, "webtest: GET /x: read the props: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := fails(t, func(tb testing.TB) { tt.fn(webtest.New(tb, tt.h)) })
			if !strings.HasPrefix(got, tt.want) {
				t.Errorf("got %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestProblemKeys checks that each pointer becomes the dotted key a
// problem.Field gives, undoing its escapes.
func TestProblemKeys(t *testing.T) {
	body := `{"errors":[{"pointer":"#","detail":"a"},{"pointer":"#/user/name","detail":"b"},{"pointer":"#/a~1b/c~0d","detail":"c"},{"pointer":"#/caf%C3%A9","detail":"d"},{"pointer":"#/100%","detail":"e"}]}`
	p := webtest.New(t, answer(422, "application/problem+json", body)).Get("/x").Problem(422)
	want := map[string]string{"": "a", "user.name": "b", "a/b.c~d": "c", "café": "d", "100%": "e"}
	for k, v := range want {
		if p.Field(k) != v {
			t.Errorf("Field(%q) = %q, want %q", k, p.Field(k), v)
		}
	}
}
