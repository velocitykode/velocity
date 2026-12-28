package jwt_test

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/jwt"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/log"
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
	id, _ := auth.User(r)

	return web.JSON(w, map[string]string{"id": id})
}

// A JWT-protected API: tokens come in "Authorization: Bearer".
func ExampleNew() {
	// The key is the base64 of a 32-byte Ed25519 seed, from the app's config.
	cfg := jwt.DefaultConfig()
	cfg.Key = config.NewSecret(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	cfg.Issuer, cfg.Audience = "https://shop.example", "shop-api"

	tokens, err := jwt.New(cfg)
	if err != nil {
		fmt.Println(err)
		return
	}

	app := router()
	api := app.Group("/api", auth.Middleware(tokens), auth.Required)
	api.Handle("GET /me", apiMe)

	// Without a token the API answers 401.
	w := httptest.NewRecorder()
	app.ServeHTTP(w, httptest.NewRequest("GET", "/api/me", nil))
	fmt.Println(w.Code, w.Header().Get("WWW-Authenticate"))

	// With one it answers the token's user.
	tok, _ := tokens.Issue("user-42")
	req := httptest.NewRequest("GET", "/api/me", nil)
	req.Header.Set("Authorization", "Bearer "+tok)

	w = httptest.NewRecorder()
	app.ServeHTTP(w, req)
	fmt.Print(w.Code, " ", w.Body)

	// Output:
	// 401 Bearer
	// 200 {"id":"user-42"}
}
