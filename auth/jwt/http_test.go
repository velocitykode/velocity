package jwt

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/testkit"
)

// serve sends req to h and returns the response.
func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	return w
}

// whoami answers the request's user, or "-".
func whoami(w http.ResponseWriter, r *http.Request) error {
	id, ok := auth.User(r)
	if !ok {
		id = "-"
	}

	_, err := io.WriteString(w, id)

	return err
}

func TestJWTOverHTTP(t *testing.T) {
	j := newTestJWT(t)
	tok, _ := j.Issue("u1")
	expired := sign(j.priv, goodHeader, fmt.Sprintf(`{"iss":"https://shop.test","sub":"u1","aud":"shop-api","exp":%d}`, testNow.Unix()-3600))

	r := testkit.Router(t)
	api := r.Group("/api", auth.Middleware(j), auth.Required)
	api.Handle("GET /me", whoami)

	// A real server on 127.0.0.1, stopped when the test ends.
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	cases := []struct {
		name, auth string
		status     int
		challenge  string
	}{
		// RFC 6750, section 3: a request without credentials gets the bare
		// challenge, and no error code (section 3.1).
		{"no token", "", 401, "Bearer"},
		// RFC 6750, section 3.1: a refused token is invalid_token.
		{"garbage", "Bearer x.y.z", 401, `Bearer error="invalid_token"`},
		{"expired", "Bearer " + expired, 401, `Bearer error="invalid_token"`},
		{"lowercase bearer", "bearer x.y.z", 401, `Bearer error="invalid_token"`},
		// RFC 6750, section 3.1: another scheme is not a bearer token, so
		// it gets the bare challenge, with no error code.
		{"basic", "Basic dTpw", 401, "Bearer"},
		{"other scheme", "Token abc", 401, "Bearer"},
		{"no space", "Bearerx.y.z", 401, "Bearer"},
		{"good", "Bearer " + tok, 200, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", srv.URL+"/api/me", nil)
			if c.auth != "" {
				req.Header.Set("Authorization", c.auth)
			}

			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != c.status {
				t.Fatalf("status = %d, body %s", resp.StatusCode, body)
			}

			if got := resp.Header.Get("WWW-Authenticate"); got != c.challenge {
				t.Fatalf("WWW-Authenticate = %q, want %q", got, c.challenge)
			}

			if c.status == 200 && string(body) != "u1" {
				t.Fatalf("body = %q", body)
			}
		})
	}
}

func TestJWTIgnoresCookies(t *testing.T) {
	j := newTestJWT(t)
	r := testkit.Router(t)
	r.Handle("GET /me", whoami, auth.Middleware(j), auth.Required)

	// A cookie never stands in for the bearer token.
	req := httptest.NewRequest("GET", "/me", nil)
	req.AddCookie(&http.Cookie{Name: "__Host-session", Value: "anything"})
	testkit.WantProblem(t, serve(r, req), 401, "unauthenticated")
}
