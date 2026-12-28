package auth_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"go.vel.build/velocity/auth"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	"go.vel.build/velocity/web"
)

// router returns a router that logs nowhere.
func router() *web.Router {
	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		panic(err)
	}

	return r
}

// apiMe answers the caller's user ID as JSON.
func apiMe(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.User(r) // same call as the browser route

	return web.JSON(w, map[string]string{"id": id})
}

// Post is an app model.
type Post struct {
	ID     string
	Author string
}

// canEdit lets authors edit their own posts.
func canEdit(userID string, p Post) bool { return p.Author == userID }

// A policy check: the same for both drivers.
func ExampleAllow() {
	editPost := func(w http.ResponseWriter, r *http.Request) error {
		p := Post{ID: r.PathValue("id"), Author: "user-42"}

		if err := auth.Allow(r, canEdit, p); err != nil {
			return err // 403
		}

		_, err := io.WriteString(w, "editing "+p.ID)

		return err
	}

	// A stand-in driver: the user named in X-User.
	app := router()
	app.Use(auth.Middleware(header{}))
	app.Handle("POST /posts/{id}", editPost)

	for _, user := range []string{"user-42", "user-7", ""} {
		req := httptest.NewRequest("POST", "/posts/p1", nil)
		req.Header.Set("X-User", user)

		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		fmt.Println(w.Code)
	}

	// Output:
	// 200
	// 403
	// 401
}

// header is a demo driver: the user is the X-User header.
type header struct{}

// Authenticate returns X-User, or auth.ErrNoUser.
func (header) Authenticate(r *http.Request) (string, error) {
	if id := r.Header.Get("X-User"); id != "" {
		return id, nil
	}

	return "", auth.ErrNoUser
}

// Protected routes, log in and log out, on the session driver.
func ExampleLogin() {
	keys, _ := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	sessions, _ := session.New(session.Config{Driver: "cookie", Idle: 30 * time.Minute, Absolute: 8 * time.Hour}, keys)

	login := func(w http.ResponseWriter, r *http.Request) error {
		id := r.FormValue("user") // the app's own users.Verify goes here

		if err := auth.Login(w, r, id); err != nil {
			return err
		}

		http.Redirect(w, r, auth.Intended(r, "/dashboard"), http.StatusSeeOther)

		return nil
	}

	logout := func(w http.ResponseWriter, r *http.Request) error {
		if err := auth.Logout(w, r); err != nil {
			return err
		}

		http.Redirect(w, r, "/", http.StatusSeeOther)

		return nil
	}

	dashboard := func(w http.ResponseWriter, r *http.Request) error {
		id, _ := auth.User(r)
		_, err := io.WriteString(w, "hello "+id)

		return err
	}

	app := router()
	app.Use(sessions.Middleware, auth.Middleware(authsession.Driver))
	app.Handle("POST /login", login)
	app.Handle("POST /logout", logout, auth.Required)
	app.Handle("GET /dashboard", dashboard, auth.RequireLogin("/login"))

	// A browser that keeps the session cookie between requests.
	var cookie *http.Cookie
	send := func(method, target, form string) {
		req := httptest.NewRequest(method, target, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			req.AddCookie(cookie)
		}

		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		for _, c := range w.Result().Cookies() {
			cookie = c
		}

		if loc := w.Header().Get("Location"); loc != "" {
			fmt.Println(method, target, w.Code, "to", loc)
			return
		}

		fmt.Println(method, target, w.Code, w.Body)
	}

	send("GET", "/dashboard?tab=orders", "")
	send("POST", "/login", "user=user-42")
	send("GET", "/dashboard", "")
	send("POST", "/logout", "")
	send("GET", "/dashboard", "")

	// Output:
	// GET /dashboard?tab=orders 303 to /login
	// POST /login 303 to /dashboard?tab=orders
	// GET /dashboard 200 hello user-42
	// POST /logout 303 to /
	// GET /dashboard 303 to /login
}

// Challenge names no scheme.
func (header) Challenge() string { return "" }
