package session

import (
	"net/http"
	"slices"
	"testing"

	"go.vel.build/velocity/web"
)

func TestCacheControlOnEverySetCookie(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			// Each route sets its own caching first; session must replace it.
			h := newRouter(t, m, func(r *web.Router) {
				for _, p := range []string{"PUT /put", "POST /renew", "POST /destroy"} {
					r.Handle(p, func(w http.ResponseWriter, req *http.Request) error {
						w.Header().Set("Cache-Control", "public, max-age=3600")
						s := From(req)
						switch p {
						case "PUT /put":
							s.Put("user", "7")
						case "POST /renew":
							s.Renew()
						default:
							s.Destroy()
						}

						w.WriteHeader(http.StatusNoContent)

						return nil
					})
				}
			})

			v := ""
			for _, step := range []struct{ method, path string }{{"PUT", "/put"}, {"POST", "/renew"}, {"POST", "/destroy"}} {
				rec := send(h, step.method, step.path, v)
				if len(setCookies(rec)) != 1 {
					t.Fatalf("%s: Set-Cookie = %q", step.path, setCookies(rec))
				}

				if got := rec.Result().Header.Values("Cache-Control"); !slices.Equal(got, []string{"no-store"}) {
					t.Errorf("%s: Cache-Control = %q; want [no-store]", step.path, got)
				}

				if step.path != "/destroy" {
					v = cookieValue(t, rec)
				}
			}
		})
	}
}

func TestNoCacheControlWithoutSetCookie(t *testing.T) {
	m := cookieManager(t)
	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

	// A read that saves nothing leaves the handler's caching alone.
	for _, c := range []string{"", v} {
		rec := send(h, "GET", "/get?k=user", c)
		if len(setCookies(rec)) != 0 || rec.Result().Header.Get("Cache-Control") != "" {
			t.Errorf("cookie %v: Set-Cookie %q, Cache-Control %q", c != "", setCookies(rec), rec.Result().Header.Get("Cache-Control"))
		}
	}
}

func TestVaryCookie(t *testing.T) {
	m := cookieManager(t)
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("GET /vary", func(w http.ResponseWriter, req *http.Request) error {
			for _, v := range req.URL.Query()["v"] {
				w.Header().Add("Vary", v)
			}

			return nil
		})
	})
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

	tests := []struct {
		name   string
		cookie string
		target string
		want   []string
	}{
		{"no session", "", "/vary", nil},
		{"bad cookie", "junk", "/vary", nil},
		{"loaded", v, "/vary", []string{"Cookie"}},
		{"other vary", v, "/vary?v=Accept-Encoding", []string{"Accept-Encoding", "Cookie"}},
		{"already there", v, "/vary?v=Accept,%20cookie", []string{"Accept, cookie"}},
		{"star", v, "/vary?v=*", []string{"*"}},
		{"star in a list", v, "/vary?v=Accept,%20*", []string{"Accept, *"}},
		{"after a tab", v, "/vary?v=Accept,%09cookie", []string{"Accept,\tcookie"}},
		{"after a no-break space", v, "/vary?v=Accept,%C2%A0Cookie", []string{"Accept,\u00a0Cookie", "Cookie"}},
		{"later value", v, "/vary?v=Accept&v=Cookie", []string{"Accept", "Cookie"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := send(h, "GET", tt.target, tt.cookie)
			if got := rec.Result().Header.Values("Vary"); !slices.Equal(got, tt.want) {
				t.Errorf("Vary = %q; want %q", got, tt.want)
			}
		})
	}
}

func TestVaryCookieOnDestroy(t *testing.T) {
	m := cookieManager(t)
	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	rec := send(h, "POST", "/destroy", v)
	if got := rec.Result().Header.Values("Vary"); !slices.Equal(got, []string{"Cookie"}) {
		t.Errorf("Vary = %q", got)
	}
}
