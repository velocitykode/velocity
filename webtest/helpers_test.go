package webtest_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/page"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	"go.vel.build/velocity/validate"
	"go.vel.build/velocity/web"
)

// apiToken is the bearer token the shop's API takes.
const apiToken = "s3cret-0123456789abcdef0123456789abcdef"

// root is the shop's root HTML page.
const root = `<!doctype html><html><head>{{.Assets}}</head><body>{{.Page}}</body></html>`

// login is the body of a sign-in.
type login struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// Validate checks that both fields are set.
func (in login) Validate() error {
	var errs validate.Errors
	errs.Check("email", validate.Required(in.Email))
	errs.Check("password", validate.Required(in.Password))

	return errs.Err()
}

// order is the body of a new order.
type order struct {
	Customer string `json:"customer"`
	Total    int    `json:"total"`
}

// Validate checks the customer and the total.
func (in order) Validate() error {
	var errs validate.Errors
	errs.Check("customer", validate.Required(in.Customer))
	errs.Check("total", validate.Min(in.Total, 1))

	return errs.Err()
}

// shop returns the test app: the real router, cookie sessions, the page
// engine, a browser group on session auth and an API group on a token.
func shop(t *testing.T) http.Handler {
	t.Helper()

	// Build the core parts, logging nowhere.
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		t.Fatal(err)
	}

	sessions, err := session.New(session.Config{Driver: "cookie", Idle: time.Hour, Absolute: time.Hour}, keys)
	if err != nil {
		t.Fatal(err)
	}

	pages, err := page.New(page.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}

	r.Use(sessions.Middleware, pages.Middleware)

	// The browser pages, on the session.
	browser := r.Group("", auth.Middleware(authsession.Driver))
	browser.Handle("GET /login", func(w http.ResponseWriter, req *http.Request) error {
		s := session.From(req)
		return pages.Render(w, req, "Auth/Login", page.Props{"errors": s.Errors(), "old": s.Old()})
	})
	browser.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
		var in login
		err := validate.JSON(w, req, &in)
		if err == nil && in.Password != "secret" {
			err = &problem.Fields{List: []problem.Field{{Path: []string{"email"}, Detail: "These credentials do not match our records."}}}
		}

		// A bad sign-in goes back to the form with its errors.
		if err != nil {
			session.From(req).FlashErrors(err, map[string]string{"email": in.Email})
			return pages.Redirect(w, req, "/login")
		}

		if err := auth.Login(w, req, in.Email); err != nil {
			return err
		}

		return pages.Redirect(w, req, "/orders")
	})
	browser.Handle("GET /orders", func(w http.ResponseWriter, req *http.Request) error {
		user, _ := auth.User(req)
		return pages.Render(w, req, "Orders/Index", page.Props{"user": user, "count": 2})
	}, auth.RequireLogin("/login"))

	// The API, on the token.
	api := r.Group("/api", auth.Middleware(token.New(config.NewSecret(apiToken), "api")), auth.Required)
	api.Handle("GET /me", func(w http.ResponseWriter, req *http.Request) error {
		user, _ := auth.User(req)
		return web.JSON(w, map[string]string{"id": user})
	})
	api.Handle("POST /orders", func(w http.ResponseWriter, req *http.Request) error {
		var in order
		if err := validate.JSON(w, req, &in); err != nil {
			return err
		}

		w.Header().Set("Location", "/api/orders/7")
		w.WriteHeader(http.StatusCreated)

		return nil
	})
	for _, method := range []string{"PUT", "PATCH"} {
		api.Handle(method+" /orders/{id}", func(w http.ResponseWriter, req *http.Request) error {
			var in order
			if err := validate.JSON(w, req, &in); err != nil {
				return err
			}

			return web.JSON(w, map[string]string{"method": req.Method, "customer": in.Customer})
		})
	}
	api.Handle("DELETE /orders/{id}", func(w http.ResponseWriter, req *http.Request) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	return r
}
