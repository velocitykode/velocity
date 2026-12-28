package session

import (
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"testing"

	"go.vel.build/velocity/web"
)

// TestEarlyHintsKeepSession checks that a 103 Early Hints does not save the
// session, so a change after it reaches the client with the final status.
func TestEarlyHintsKeepSession(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, func(r *web.Router) {
				kv(r)
				r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
					w.Header().Set("Link", "</app.css>; rel=preload; as=style")
					w.WriteHeader(http.StatusEarlyHints)
					From(req).Put("user", "7")
					return nil
				})
			})

			srv := httptest.NewServer(h)
			defer srv.Close()

			// Count the 103s the client sees.
			hints := 0
			trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
				if code == http.StatusEarlyHints {
					hints++
				}

				return nil
			}}

			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), "POST", srv.URL+"/login", nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}

			resp.Body.Close()

			// The final response carries the session with the user.
			var cookie string
			for _, c := range resp.Cookies() {
				if c.Name == cookieName {
					cookie = c.Value
				}
			}

			if resp.StatusCode != http.StatusOK || hints != 1 || cookie == "" {
				t.Fatalf("status %d, hints %d, cookie %q; want 200, 1 and a cookie", resp.StatusCode, hints, cookie)
			}

			if got := get(t, h, cookie, "user"); got != "7" {
				t.Errorf("user = %q, want 7", got)
			}
		})
	}
}

// TestSwitchingProtocolsSaves checks that a 101 saves the session like a
// final status.
func TestSwitchingProtocolsSaves(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("GET /ws", func(w http.ResponseWriter, req *http.Request) error {
			From(req).Put("user", "7")
			w.WriteHeader(http.StatusSwitchingProtocols)
			return nil
		})
	})

	rec := send(h, "GET", "/ws", "")
	if rec.Code != http.StatusSwitchingProtocols || len(setCookies(rec)) != 1 {
		t.Errorf("status %d, Set-Cookie %q; want 101 and one cookie", rec.Code, setCookies(rec))
	}
}
