package session_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/page"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	_ "go.vel.build/velocity/session/file"
	"go.vel.build/velocity/validate"
	"go.vel.build/velocity/web"
)

// app returns a router with the cookie driver's middleware and the page
// engine, as an app wires them.
func app() (*web.Router, *page.Engine) {
	// ex:wire
	// Make the keyring from the app key.
	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		panic(err)
	}

	// Make the manager on the cookie driver.
	cfg := session.DefaultConfig()
	cfg.Driver = "cookie"
	sessions, err := session.New(cfg, keys)
	if err != nil {
		panic(err)
	}

	// Load and save the session around every request.
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		panic(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		panic(err)
	}

	r.Use(sessions.Middleware)

	// The page engine renders Inertia pages and redirects.
	pages, err := page.New(page.Config{Root: `<html><head>{{.Assets}}</head><body>{{.Page}}</body></html>`, Version: "v1"})
	if err != nil {
		panic(err)
	}

	r.Use(pages.Middleware)

	return r, pages
}

// browser sends requests to h and keeps the session cookie between them, as
// a browser does.
type browser struct {
	h      http.Handler
	cookie string
}

// do sends one Inertia request and returns the response.
func (b *browser) do(method, target string) *httptest.ResponseRecorder {
	// Build the request with the kept cookie.
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("X-Inertia", "true")
	req.Header.Set("X-Inertia-Version", "v1")
	if b.cookie != "" {
		req.Header.Set("Cookie", b.cookie)
	}

	// Serve it.
	rec := httptest.NewRecorder()
	b.h.ServeHTTP(rec, req)

	// Keep the new cookie, or drop it when it expired.
	for _, c := range rec.Result().Cookies() {
		b.cookie = ""
		if c.MaxAge >= 0 {
			b.cookie = c.Name + "=" + c.Value
		}
	}

	return rec
}

// The config defaults: 30 minutes idle and 8 hours absolute, and no driver:
// the app names one.
func ExampleDefaultConfig() {
	// The defaults.
	cfg := session.DefaultConfig()
	fmt.Printf("%q %s %s\n", cfg.Driver, cfg.Idle, cfg.Absolute)

	// The file driver in its own folder.
	cfg.Driver, cfg.Dir = "file", "/var/lib/app/sessions"
	fmt.Println(cfg.Driver, cfg.Dir)

	// A driver nobody imported is an error that lists the imported ones.
	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		panic(err)
	}

	cfg.Driver = "redis"
	_, err = session.New(cfg, keys)
	fmt.Println(errors.Is(err, session.ErrNoDriver))
	// Output:
	// "" 30m0s 8h0m0s
	// file /var/lib/app/sessions
	// true
}

// Put and read a value.
func ExampleSession_Put() {
	r, _ := app()
	r.Handle("PUT /theme", func(w http.ResponseWriter, req *http.Request) error {
		// Keep the theme in the session.
		s := session.From(req)
		s.Put("theme", "dark")

		return nil
	})
	r.Handle("GET /theme", func(w http.ResponseWriter, req *http.Request) error {
		// Read it back.
		theme, ok := session.From(req).Get("theme")
		_, err := fmt.Fprintln(w, theme, ok)

		return err
	})

	// Set it, then read it on the next request.
	b := &browser{h: r}
	b.do("PUT", "/theme")
	fmt.Print(b.do("GET", "/theme").Body)
	// Output:
	// dark true
}

// The cookie is set only once the session holds something.
func ExampleManager_Middleware() {
	r, _ := app()
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error { return nil })
	r.Handle("PUT /theme", func(w http.ResponseWriter, req *http.Request) error {
		session.From(req).Put("theme", "dark")
		return nil
	})

	// A visit that keeps nothing gets no cookie.
	b := &browser{h: r}
	fmt.Printf("%q\n", b.do("GET", "/").Header().Get("Set-Cookie"))

	// A visit that keeps something gets it, with its attributes.
	line := b.do("PUT", "/theme").Header().Get("Set-Cookie")
	name, rest, _ := strings.Cut(line, "=")
	_, attrs, _ := strings.Cut(rest, ";")
	fmt.Println(name, attrs)
	// Output:
	// ""
	// __Host-session  Path=/; HttpOnly; Secure; SameSite=Lax
}

// Flash a message, and read it once on the next request.
func ExampleSession_Flash() {
	r, pages := app()
	r.Handle("PUT /settings", func(w http.ResponseWriter, req *http.Request) error {
		// ex:flash
		// Keep the message for the next request, then redirect.
		session.From(req).Flash("status", "Saved.")

		return pages.Redirect(w, req, "/settings")
	})
	r.Handle("GET /settings", func(w http.ResponseWriter, req *http.Request) error {
		// ex:readflash
		// Read the message once, and show it.
		status, _ := session.From(req).Flashed("status") // gone after this read

		return pages.Render(w, req, "Settings", page.Props{"status": status})
	})

	// Save, then read the message twice.
	b := &browser{h: r}
	fmt.Println(b.do("PUT", "/settings").Code)
	fmt.Print(b.do("GET", "/settings").Body)
	fmt.Print(b.do("GET", "/settings").Body)
	// Output:
	// 303
	// {"component":"Settings","props":{"status":"Saved."},"url":"/settings","version":"v1"}
	// {"component":"Settings","props":{"status":""},"url":"/settings","version":"v1"}
}

// Form errors, the Inertia way: they and the old input survive one redirect
// back, and the form page reads them once as the errors prop.
func ExampleSession_FlashErrors() {
	r, pages := app()
	r.Handle("POST /signup", func(w http.ResponseWriter, req *http.Request) error {
		in := struct{ Email, Name string }{Email: "not-an-email"}

		// ex:errors
		// Check the input; on errors keep them and the input, and go back.
		var v validate.Errors
		v.Check("email", validate.Required(in.Email), validate.Email(in.Email))
		v.Check("name", validate.Required(in.Name))
		if err := v.Err(); err != nil {
			session.From(req).FlashErrors(err, map[string]string{"email": in.Email, "name": in.Name})
			return pages.Back(w, req, "/signup")
		}

		return nil
	})
	r.Handle("GET /signup", func(w http.ResponseWriter, req *http.Request) error {
		// ex:errorsprop
		// Render the form with the kept errors and input.
		s := session.From(req)

		return pages.Render(w, req, "Signup", page.Props{"errors": s.Errors(), "old": s.Old()})
	})

	// Send the bad form, then load the form page twice.
	b := &browser{h: r}
	fmt.Println(b.do("POST", "/signup").Code)
	fmt.Print(b.do("GET", "/signup").Body)
	fmt.Print(b.do("GET", "/signup").Body)
	// Output:
	// 302
	// {"component":"Signup","props":{"errors":{"email":"Enter an email address such as name@example.com.","name":"This field is required."},"old":{"email":"not-an-email","name":""}},"url":"/signup","version":"v1"}
	// {"component":"Signup","props":{"errors":{},"old":{}},"url":"/signup","version":"v1"}
}

// Renew at login, Destroy at logout.
func ExampleSession_Renew() {
	r, pages := app()
	r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
		userID := "7"

		// ex:renew
		// Give the session a new ID: it stops session fixation.
		s := session.From(req)
		if err := s.Renew(); err != nil {
			return err
		}

		// Keep the user.
		s.Put("user_id", userID)

		return pages.Redirect(w, req, "/")
	})
	r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
		// ex:destroy
		// End the session, then redirect.
		if err := session.From(req).Destroy(); err != nil {
			return err
		}

		return pages.Redirect(w, req, "/")
	})
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		// Show who is logged in.
		id, ok := session.From(req).Get("user_id")
		_, err := fmt.Fprintln(w, id, ok)

		return err
	})

	// Log in and look.
	b := &browser{h: r}
	b.do("POST", "/login")
	fmt.Print(b.do("GET", "/").Body)

	// Log out and look again.
	fmt.Println(b.do("POST", "/logout").Header().Get("Set-Cookie"))
	fmt.Print(b.do("GET", "/").Body)
	// Output:
	// 7 true
	// __Host-session=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax
	//  false
}
