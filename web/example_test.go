package web_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// newLogger returns a logger that drops its lines, so the examples print only
// responses.
func newLogger() *log.Logger {
	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	return logger
}

// show sends a request to h and prints the response.
func show(h http.Handler, method, target string) {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(web.RequestIDHeader, "r1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	fmt.Print(w.Code, " ", w.Body)
}

// A router answers each route, and a handler's error picks the status.
func ExampleNew() {
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	r.Handle("GET /users/{id}", func(w http.ResponseWriter, req *http.Request) error {
		if req.PathValue("id") != "1" {
			return problem.New(problem.NotFound, "no such user")
		}

		return web.JSON(w, map[string]string{"name": "Ada"})
	})

	show(r, "GET", "/users/1")
	show(r, "GET", "/users/2")
	// Output:
	// 200 {"name":"Ada"}
	// 404 {"type":"about:blank","title":"Not Found","status":404,"class":"not found","request_id":"r1"}
}

// A write another origin's page sends is refused; one from the app's own pages
// or from a client that is not a browser passes.
func ExampleNew_crossOrigin() {
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	r.Handle("POST /orders", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusCreated)
		return nil
	})

	// post sends a write with the Sec-Fetch-Site a browser sets, if any.
	post := func(site string) {
		req := httptest.NewRequest("POST", "/orders", nil)
		req.Header.Set(web.RequestIDHeader, "r1")
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		fmt.Println(strings.TrimSpace(fmt.Sprint(w.Code, " ", w.Body)))
	}

	post("cross-site")
	post("same-origin")
	post("")
	// Output:
	// 403 {"type":"about:blank","title":"Forbidden","status":403,"class":"cross origin","request_id":"r1"}
	// 201
	// 201
}

// Origins trusts a frontend on its own domain: its writes pass, and the
// router answers its preflights and lets it read the answers.
func ExampleRouter_Origins() {
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	r.Handle("PUT /orders/{id}", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "saved") })
	r.Origins(web.Origins{Trusted: []string{"https://app.example.com"}, Methods: []string{"PUT"}, Headers: []string{"Content-Type"}})

	// send prints the status and the CORS headers of a request from the
	// frontend.
	send := func(method string, header ...string) {
		req := httptest.NewRequest(method, "/orders/7", nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		h := w.Header()
		fmt.Println(w.Code, h.Get("Access-Control-Allow-Origin"), h.Get("Access-Control-Allow-Methods"), h.Get("Access-Control-Allow-Headers"))
	}

	send("OPTIONS", "Access-Control-Request-Method", "PUT", "Access-Control-Request-Headers", "content-type")
	send("PUT", "Content-Type", "application/json")
	// Output:
	// 204 https://app.example.com PUT Content-Type
	// 200 https://app.example.com
}

// A pattern is a ServeMux pattern; middleware for one route comes last.
func ExampleRouter_Handle() {
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	admin := func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			if req.Header.Get("Authorization") == "" {
				return problem.Unauthenticated
			}

			return next(w, req)
		}
	}
	r.Handle("DELETE /users/{id}", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}, admin)

	show(r, "DELETE", "/users/1")
	show(r, "GET", "/users/1")
	// Output:
	// 401 {"type":"about:blank","title":"Unauthorized","status":401,"class":"unauthenticated","request_id":"r1"}
	// 405 {"type":"about:blank","title":"Method Not Allowed","status":405,"class":"method not allowed","request_id":"r1"}
}

// A group puts its prefix in front of its routes' paths.
func ExampleRouter_Group() {
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	api := r.Group("/api")
	v1 := api.Group("/v1")
	v1.Handle("GET /status", func(w http.ResponseWriter, req *http.Request) error {
		_, err := io.WriteString(w, req.Pattern+"\n")
		return err
	})

	show(r, "GET", "/api/v1/status")
	// Output:
	// 200 GET /api/v1/status
}

// Global middleware runs for every request, and sees each error.
func ExampleRouter_Use() {
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	r.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, req *http.Request) error {
			err := next(w, req)
			fmt.Printf("%s %s: %v\n", req.Method, req.URL.Path, err)

			return err
		}
	})
	r.Handle("GET /ok", func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "ok\n")
		return err
	})

	show(r, "GET", "/ok")
	show(r, "GET", "/missing")
	// Output:
	// GET /ok: <nil>
	// 200 ok
	// GET /missing: web: no route
	// 404 {"type":"about:blank","title":"Not Found","status":404,"class":"not found","request_id":"r1"}
}

// JSON writes a value as the response body.
func ExampleJSON() {
	w := httptest.NewRecorder()
	if err := web.JSON(w, struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}{1, "Ada"}); err != nil {
		fmt.Println(err)
		return
	}

	fmt.Print(w.Code, " ", w.Header().Get("Content-Type"), " ", w.Body)
	// Output:
	// 200 application/json {"id":1,"name":"Ada"}
}

// JSONStatus writes a value with a status other than 200.
func ExampleJSONStatus() {
	w := httptest.NewRecorder()
	if err := web.JSONStatus(w, http.StatusCreated, struct {
		ID int `json:"id"`
	}{7}); err != nil {
		fmt.Println(err)
		return
	}

	fmt.Print(w.Code, " ", w.Header().Get("Content-Type"), " ", w.Body)
	// Output:
	// 201 application/json {"id":7}
}

// Serve answers until its context is done, then shuts down.
func ExampleServe() {
	// Listen on a free port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println(err)
		return
	}

	// Serve a router until ctx is canceled.
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	r.Handle("GET /", func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "hello\n")
		return err
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- web.Serve(ctx, ln, r, web.Config{ReadHeaderTimeout: time.Second, Shutdown: time.Second})
	}()

	// Ask it once, then stop it.
	if resp, err := http.Get("http://" + ln.Addr().String() + "/"); err != nil {
		fmt.Println(err)
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		fmt.Print(string(b))
	}

	cancel()
	fmt.Println(<-done)
	// Output:
	// hello
	// <nil>
}

// SetHeaders changes the security headers; a handler can read the request's
// nonce for its inline scripts.
func ExampleRouter_SetHeaders() {
	r, err := web.New(web.DefaultConfig(), newLogger())
	if err != nil {
		panic(err)
	}

	// Allow framing by the same origin and keep the other defaults.
	h := web.DefaultHeaders()
	h.FrameOptions = "SAMEORIGIN"
	h.ContentSecurityPolicy = "script-src 'nonce-{nonce}'; frame-ancestors 'self'"
	r.SetHeaders(h)

	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		fmt.Println("nonce length:", len(web.Nonce(req.Context())))
		w.WriteHeader(http.StatusNoContent)

		return nil
	})

	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	fmt.Println(w.Header().Get("X-Frame-Options"))
	fmt.Println(w.Header().Get("X-Content-Type-Options"))
	// Output:
	// nonce length: 24
	// SAMEORIGIN
	// nosniff
}
