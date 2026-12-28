package webtest_test

import (
	"net/http"
	"testing"

	"go.vel.build/velocity/webtest"
)

// A browser test signs in, then visits a page that needs the session.
func ExampleClient_Visit() {
	var t *testing.T     // the test's t
	var app http.Handler // the app's router, such as app.Web

	c := webtest.New(t, app)
	c.SignIn("/login", map[string]string{"email": "ada@example.test", "password": "secret"}).Redirect("/orders")

	var props struct {
		Count int `json:"count"`
	}

	c.Visit("/orders").Is("Orders/Index").Decode(&props)
}

// An API test sends JSON with a bearer token and reads the field errors.
func ExampleResponse_Problem() {
	var t *testing.T     // the test's t
	var app http.Handler // the app's router, such as app.Web

	api := webtest.New(t, app).Bearer("s3cret")
	p := api.PostJSON("/api/orders", map[string]any{"total": 0}).Problem(http.StatusUnprocessableEntity)
	if p.Field("total") != "Must be at least 1." {
		t.Errorf("total: %q", p.Field("total"))
	}
}
