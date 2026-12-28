package page_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"go.vel.build/velocity/page"
)

// pages returns an engine with a small root page.
func pages() *page.Engine {
	pg, err := page.New(page.Config{
		Root:    `<html><head>{{.Assets}}</head><body>{{.Page}}</body></html>`,
		Version: "v1",
		Shared:  page.Props{"app": "Velocity"},
	})
	if err != nil {
		panic(err)
	}

	return pg
}

func Example() {
	pages := pages()

	// A first visit gets the root HTML page with the page object in it.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/users/7", nil)
	if err := pages.Render(w, r, "Users/Show", page.Props{"name": "Ada"}); err != nil {
		panic(err)
	}

	fmt.Println(w.Body.String())

	// An Inertia visit gets the page object as JSON.
	w = httptest.NewRecorder()
	r.Header.Set("X-Inertia", "true")
	r.Header.Set("X-Inertia-Version", "v1")
	if err := pages.Render(w, r, "Users/Show", page.Props{"name": "Ada"}); err != nil {
		panic(err)
	}

	fmt.Print(w.Body.String())
	// Output:
	// <html><head></head><body><script data-page="app" type="application/json">{"component":"Users/Show","props":{"app":"Velocity","name":"Ada"},"url":"/users/7","version":"v1"}</script><div id="app"></div></body></html>
	// {"component":"Users/Show","props":{"app":"Velocity","name":"Ada"},"url":"/users/7","version":"v1"}
}

func ExampleEngine_RenderStatus() {
	pages := pages()

	// A page can answer with an error status, such as 403 for a user who may
	// not edit another's profile.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/users/7/edit", nil)
	r.Header.Set("X-Inertia", "true")
	r.Header.Set("X-Inertia-Version", "v1")
	if err := pages.RenderStatus(w, r, http.StatusForbidden, "Errors/Forbidden", page.Props{"back": "/users/7"}); err != nil {
		panic(err)
	}

	fmt.Println(w.Code)
	fmt.Print(w.Body.String())
	// Output:
	// 403
	// {"component":"Errors/Forbidden","props":{"app":"Velocity","back":"/users/7"},"url":"/users/7/edit","version":"v1"}
}

func ExampleEngine_Render_struct() {
	pages := pages()

	// A struct's json names are the prop names.
	type props struct {
		Name  string    `json:"name"`
		Posts page.Prop `json:"posts"`
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/users/7", nil)
	r.Header.Set("X-Inertia", "true")
	r.Header.Set("X-Inertia-Version", "v1")

	err := pages.Render(w, r, "Users/Show", props{
		Name: "Ada",
		Posts: page.Lazy(func(ctx context.Context) (any, error) {
			return []string{"Notes on the engine"}, nil
		}),
	})
	if err != nil {
		panic(err)
	}

	fmt.Print(w.Body.String())
	// Output:
	// {"component":"Users/Show","props":{"app":"Velocity","name":"Ada","posts":["Notes on the engine"]},"url":"/users/7","version":"v1"}
}

func ExampleOptional() {
	pages := pages()

	props := func() page.Props {
		return page.Props{
			"name":  "Ada",
			"stats": page.Optional(func(ctx context.Context) (any, error) { return 42, nil }),
			"flash": page.Always("Saved"),
		}
	}

	// A visit leaves the optional prop out.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/users/7", nil)
	r.Header.Set("X-Inertia", "true")
	r.Header.Set("X-Inertia-Version", "v1")
	if err := pages.Render(w, r, "Users/Show", props()); err != nil {
		panic(err)
	}

	fmt.Print(w.Body.String())

	// A partial reload that asks for it gets it, and the always prop.
	w = httptest.NewRecorder()
	r.Header.Set("X-Inertia-Partial-Component", "Users/Show")
	r.Header.Set("X-Inertia-Partial-Data", "stats")
	if err := pages.Render(w, r, "Users/Show", props()); err != nil {
		panic(err)
	}

	fmt.Print(w.Body.String())
	// Output:
	// {"component":"Users/Show","props":{"app":"Velocity","flash":"Saved","name":"Ada"},"url":"/users/7","version":"v1"}
	// {"component":"Users/Show","props":{"flash":"Saved","stats":42},"url":"/users/7","version":"v1"}
}

func ExampleEngine_Redirect() {
	pages := pages()

	// After a PUT, the redirect is 303 so the client follows with GET.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPut, "/users/7", nil)
	if err := pages.Redirect(w, r, "/users/7"); err != nil {
		panic(err)
	}

	fmt.Println(w.Code, w.Header().Get("Location"))

	// A target off the site is refused.
	err := pages.Redirect(httptest.NewRecorder(), r, "//evil.example")
	fmt.Println(err)
	// Output:
	// 303 /users/7
	// page: redirect target is not a local path
}

func ExampleEngine_Location() {
	pages, err := page.New(page.Config{
		Root:         `{{.Assets}}{{.Page}}`,
		AllowedHosts: []string{"pay.example.com"},
	})
	if err != nil {
		panic(err)
	}

	// An Inertia visit gets 409 and the client loads the page in full.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/checkout", nil)
	r.Header.Set("X-Inertia", "true")
	if err := pages.Location(w, r, "https://pay.example.com/session/1"); err != nil {
		panic(err)
	}

	fmt.Println(w.Code, w.Header().Get("X-Inertia-Location"))
	// Output:
	// 409 https://pay.example.com/session/1
}

func ExampleEngine_Middleware() {
	pages := pages()

	h := pages.Middleware(func(w http.ResponseWriter, r *http.Request) error {
		return pages.Render(w, r, "Home", nil)
	})

	// A client with old assets is sent to a full page load.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Inertia", "true")
	r.Header.Set("X-Inertia-Version", "v0")
	if err := h(w, r); err != nil {
		panic(err)
	}

	fmt.Println(w.Code, w.Header().Get("X-Inertia-Location"), w.Header().Get("X-Inertia-Version"))
	// Output:
	// 409 / v1
}
