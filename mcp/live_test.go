package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/jwt"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	_ "go.vel.build/velocity/session/cookie"
	_ "go.vel.build/velocity/session/file"
	"go.vel.build/velocity/web"
)

// liveState is what the test Live check answers: 0 yes, 1 no, 2 an error,
// 3 a panic.
type liveState struct{ v atomic.Int32 }

func (l *liveState) check(context.Context, string) (bool, error) {
	switch l.v.Load() {
	case 1:
		return false, nil
	case 2:
		return false, errors.New("key store down")
	case 3:
		panic("check fell over")
	}

	return true, nil
}

// listenFor runs a listen as X-Who v on router and returns how long it ran
// and its last event.
func listenFor(t *testing.T, router http.Handler, v string, during func()) (time.Duration, string) {
	t.Helper()
	w := newSink()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		router.ServeHTTP(w, who(listenReq(`{"toolsListChanged":true}`), v))
	}()
	synctest.Wait()
	during()
	<-done
	ev := w.events(t)

	return time.Since(start), ev[len(ev)-1]
}

func TestListenLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l liveState
		s, _ := newServer(t, map[string]any{"WebTrustedOrigins": []string{trustedOrigin}}, Live("apikey", l.check))
		router := ownerRouter(t, s)

		// Revoked mid-listen: it ends at the next check, within a minute.
		took, last := listenFor(t, router, "user:u1:apikey:k1", func() {
			time.Sleep(90 * time.Second)
			l.v.Store(1)
		})
		if took != 2*time.Minute || !strings.Contains(last, `"reason":"the credential is no longer live"`) {
			t.Fatalf("revoked: %v %s", took, last)
		}

		// A check that errs, or panics, ends it too.
		for _, state := range []int32{2, 3} {
			l.v.Store(state)
			if took, last := listenFor(t, router, "user:u1:apikey:k1", func() {}); took != time.Minute || !strings.Contains(last, "no longer live") {
				t.Fatalf("state %d: %v %s", state, took, last)
			}
		}

		// A credential with no id, such as another issuer's token, has no
		// check: ListenAge ends it.
		if took, last := listenFor(t, router, "agent:bot:oauth", func() {}); took != 15*time.Minute || !strings.Contains(last, "age limit") {
			t.Fatalf("no check: %v %s", took, last)
		}

		// A session the app checks itself uses its check; one with no
		// session behind it has none.
		s2, _ := newServer(t, map[string]any{"WebTrustedOrigins": []string{trustedOrigin}, "MCPListenAge": 5 * time.Minute}, Live("session", l.check))
		l.v.Store(1)
		if took, _ := listenFor(t, ownerRouter(t, s2), "user:u1:session", func() {}); took != time.Minute {
			t.Fatalf("app session check: %v", took)
		}

		s3, _ := newServer(t, map[string]any{"WebTrustedOrigins": []string{trustedOrigin}, "MCPListenAge": 5 * time.Minute})
		if took, _ := listenFor(t, ownerRouter(t, s3), "user:u1:session", func() {}); took != 5*time.Minute {
			t.Fatalf("no session: %v", took)
		}
	})
}

// sessionApp is a server on an app with sessions of driver, a router that
// signs in at POST /login, out at POST /logout, and serves MCP at POST /mcp
// for the session's user.
func sessionApp(t *testing.T, driver string) (*Server, *web.Router) {
	t.Helper()
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})
	app := apptest.New(t, lg, map[string]any{"MCPRate": 0, "AppKey": config.NewSecret(crypt.NewKey()), "SessionDriver": driver, "SessionDir": t.TempDir()})
	s, err := Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	router := app.Web
	signed := []web.Middleware{app.Sessions.Middleware, auth.Middleware(authsession.Driver)}
	router.Handle("POST /login", func(w http.ResponseWriter, r *http.Request) error { return auth.Login(w, r, "u1") }, signed...)
	router.Handle("POST /logout", func(w http.ResponseWriter, r *http.Request) error { return auth.Logout(w, r) }, signed...)
	router.Handle("POST /mcp", s.Handler(), append(signed, auth.Required)...)

	return s, router
}

// withCookie returns r carrying the cookies of w.
func withCookie(r *http.Request, w *sink) *http.Request {
	for _, c := range (&http.Response{Header: w.h}).Cookies() {
		r.AddCookie(c)
	}

	return r
}

func TestListenSession(t *testing.T) {
	for _, c := range []struct {
		driver string
		want   time.Duration
	}{{"file", 2 * time.Minute}, {"cookie", 15 * time.Minute}} {
		t.Run(c.driver, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, router := sessionApp(t, c.driver)
				login := do(router, httptestPost("/login"))
				if login.code() >= 300 {
					t.Fatalf("login = %d", login.code())
				}

				// Logout mid-listen ends a stored session's listen within a
				// minute; a cookie session, which the server cannot see
				// end, keeps ListenAge.
				w := newSink()
				done := make(chan struct{})
				start := time.Now()
				go func() {
					defer close(done)
					router.ServeHTTP(w, withCookie(listenReq(`{"toolsListChanged":true}`), login))
				}()
				synctest.Wait()
				time.Sleep(90 * time.Second)
				do(router, withCookie(httptestPost("/logout"), login))
				<-done
				if took := time.Since(start); took != c.want {
					t.Fatalf("listen ran %v, want %v: %s", took, c.want, w.text())
				}
			})
		})
	}
}

// httptestPost is a bare POST to path.
func httptestPost(path string) *http.Request {
	r, _ := http.NewRequest(http.MethodPost, "http://example.com"+path, nil)

	return r
}

func TestRateOwner(t *testing.T) {
	s, _ := newServer(t, map[string]any{"WebTrustedOrigins": []string{trustedOrigin}, "MCPRate": 1, "RateLimitDriver": "memory"})
	if err := s.Tools(Func("echo", "", echo)); err != nil {
		t.Fatal(err)
	}

	// Two keys of one user share one bucket.
	router := ownerRouter(t, s)
	if w := do(router, who(mcpReq("tools/call", `"name":"echo"`, "echo"), "user:u1:apikey:k1")); w.code() != 200 {
		t.Fatalf("first = %d", w.code())
	}

	if w := do(router, who(mcpReq("tools/call", `"name":"echo"`, "echo"), "user:u1:apikey:k2")); w.code() != http.StatusTooManyRequests {
		t.Fatalf("second key = %d %s", w.code(), w.text())
	}
}

func TestListenJWTExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A JWT with 3 minutes left listens 3 minutes, not ListenAge.
		d, err := jwt.New(jwt.Config{Key: config.NewSecret(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))), Issuer: "i", Audience: "a", TTL: 3 * time.Minute})
		if err != nil {
			t.Fatal(err)
		}

		tok, err := d.Issue("u1")
		if err != nil {
			t.Fatal(err)
		}

		s, _ := newServer(t, nil)
		router := web.Handler(func(w http.ResponseWriter, r *http.Request) error { return auth.Middleware(d)(s.Handler())(w, r) })
		r := listenReq(`{"toolsListChanged":true}`)
		r.Header.Set("Authorization", "Bearer "+tok)
		start := time.Now()
		w := newSink()
		if err := router(w, r); err != nil {
			t.Fatal(err)
		}

		if took := time.Since(start); took != 3*time.Minute {
			t.Fatalf("listen ran %v: %s", took, w.text())
		}
	})
}

func TestListenLiveHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A check that never answers, even past its ctx, ends the listen
		// liveWait after it starts.
		block := make(chan struct{})
		var calls atomic.Int32
		hang := func(context.Context, string) (bool, error) {
			if calls.Add(1) > 1 {
				<-block
			}

			return true, nil
		}

		s, _ := newServer(t, map[string]any{"WebTrustedOrigins": []string{trustedOrigin}}, Live("apikey", hang))
		took, last := listenFor(t, ownerRouter(t, s), "user:u1:apikey:k1", func() {})
		close(block)
		if took != 2*liveEvery+liveWait || !strings.Contains(last, "no longer live") {
			t.Fatalf("hung check: %v %s", took, last)
		}
	})
}

func TestAnonOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newServer(t, map[string]any{"MCPMaxInFlight": 1})
		release := make(chan struct{})
		hold := Tool{Name: "hold", Run: func(context.Context, ai.ToolCall) (any, error) { <-release; return "ok", nil }}
		if err := s.Tools(hold); err != nil {
			t.Fatal(err)
		}

		from := func(r *http.Request, addr string) *http.Request {
			r.RemoteAddr = addr

			return r
		}

		// One anonymous client holding its slot leaves another's free.
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = s.Handler()(w, r) })
		go do(h, from(mcpReq("tools/call", `"name":"hold"`, "hold"), "192.0.2.1:1000"))
		synctest.Wait()
		if w := do(h, from(mcpReq("tools/list", "", ""), "192.0.2.1:2000")); w.code() != http.StatusTooManyRequests {
			t.Fatalf("same client = %d", w.code())
		}

		if w := do(h, from(mcpReq("tools/list", "", ""), "192.0.2.2:1000")); w.code() != http.StatusOK {
			t.Fatalf("other client = %d %s", w.code(), w.text())
		}

		close(release)
		synctest.Wait()
	})
}

func TestStdioSpanMethod(t *testing.T) {
	// An unknown method's control bytes never reach the span name.
	s, _ := newServer(t, nil)
	tr, spans := testkit.Tracer(t)
	s.src = probe.SourceOf(tr)
	runStdio(t, s, stdioLine("1", `\u001b]0;x\u0007\r\nfake`, ""))
	for _, sp := range spans.Wait(t, tr) {
		if strings.ContainsAny(sp.Name, "\x1b\x07\r\n") {
			t.Fatalf("span name %q", sp.Name)
		}
	}
}
