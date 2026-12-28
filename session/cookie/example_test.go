package cookie_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	"go.vel.build/velocity/web"
)

// Config.Driver cookie picks the cookie driver: the whole session lives in
// the encrypted cookie, so the server keeps nothing.
func Example() {
	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		panic(err)
	}

	cfg := session.DefaultConfig()
	cfg.Driver = "cookie"
	sessions, err := session.New(cfg, keys)
	if err != nil {
		panic(err)
	}

	// Keep a value; the response carries it in the cookie.
	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	r, _ := web.New(web.DefaultConfig(), logger)
	r.Use(sessions.Middleware)
	r.Handle("PUT /theme", func(w http.ResponseWriter, req *http.Request) error {
		session.From(req).Put("theme", "dark")
		return nil
	})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("PUT", "/theme", nil))
	fmt.Println(rec.Code, rec.Result().Cookies()[0].Name)
	// Output:
	// 200 __Host-session
}
