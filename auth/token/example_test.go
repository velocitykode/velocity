package token_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/web"
)

// An API guarded by one shared token, such as the app's APIToken.
func ExampleNew() {
	// Build a router that logs nowhere.
	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		fmt.Println(err)
		return
	}

	// Every /api route needs the token; its caller is the user "api".
	api := r.Group("/api", auth.Middleware(token.New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "api")), auth.Required)
	api.Handle("GET /me", func(w http.ResponseWriter, req *http.Request) error {
		id, _ := auth.User(req)

		return web.JSON(w, map[string]string{"id": id})
	})

	// Without the token the API answers 401 with the Bearer challenge.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/me", nil))
	fmt.Println(w.Code, w.Header().Get("WWW-Authenticate"))

	// With it the API answers.
	req := httptest.NewRequest("GET", "/api/me", nil)
	req.Header.Set("Authorization", "Bearer s3cret-0123456789abcdef0123456789abcdef")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	fmt.Print(w.Code, " ", w.Body)

	// Output:
	// 401 Bearer
	// 200 {"id":"api"}
}
