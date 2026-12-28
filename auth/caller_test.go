package auth_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"go.vel.build/velocity/auth"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// identifier is an Identifier that answers a fixed identity, or err.
type identifier struct {
	id        auth.Identity
	err       error
	challenge string
}

// Challenge returns the fake's challenge.
func (f identifier) Challenge() string { return f.challenge }

// Authenticate returns the fake's user.
func (f identifier) Authenticate(*http.Request) (string, error) { return f.id.User, f.err }

// Identify returns the fake's identity.
func (f identifier) Identify(*http.Request) (auth.Identity, error) { return f.id, f.err }

// plain is a Driver that is no Identifier.
type plain struct {
	user, challenge string
	err             error
}

// Challenge returns the plain driver's challenge.
func (p plain) Challenge() string { return p.challenge }

// Authenticate returns the plain driver's user.
func (p plain) Authenticate(*http.Request) (string, error) { return p.user, p.err }

// seen is what the caller handler saw.
type seen struct {
	User   string
	Caller auth.Caller
	Detail any
}

// callerApp returns a router with d on GET /who, which logs a line and
// answers the user, caller and detail, and the log lines.
func callerApp(t *testing.T, d auth.Driver) (*web.Router, *bytes.Buffer) {
	t.Helper()

	var buf bytes.Buffer
	r, logger := testkit.LoggedRouter(t, &buf)
	r.Handle("GET /who", func(w http.ResponseWriter, req *http.Request) error {
		logger.Info(req.Context(), "hit")
		user, _ := auth.User(req)

		return web.JSON(w, seen{User: user, Caller: auth.CallerOf(req), Detail: auth.Detail(req)})
	}, auth.Middleware(d))

	return r, &buf
}

// hitLine returns the pairs of the "hit" log line in buf.
func hitLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()

	for line := range strings.SplitSeq(buf.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "hit" {
			return m
		}
	}

	t.Fatalf("no hit line in %s", buf)

	return nil
}

// TestCallerPlain checks a plain driver's user is a user caller, via its
// challenge, on the request and on each log line.
func TestCallerPlain(t *testing.T) {
	r, buf := callerApp(t, token.New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "api"))

	var got seen
	webtest.New(t, r).Bearer("s3cret-0123456789abcdef0123456789abcdef").Get("/who").Status(http.StatusOK).JSON(&got)
	if want := (auth.Caller{Kind: auth.KindUser, ID: "api", Via: "bearer"}); got.User != "api" || got.Caller != want || got.Detail != nil {
		t.Fatalf("seen %+v", got)
	}

	line := hitLine(t, buf)
	if line["caller"] != "user:api" || line["via"] != "bearer" || line["for"] != nil {
		t.Fatalf("log line %v", line)
	}
}

// TestCallerIdentifier checks an Identifier's caller and detail reach the
// request and the log line, with for.
func TestCallerIdentifier(t *testing.T) {
	c := auth.Caller{Kind: auth.KindAgent, ID: "triage-bot", For: "u1", Via: "test:1"}
	r, buf := callerApp(t, identifier{id: auth.Identity{User: "u1", Caller: c, Detail: "d"}})

	var got seen
	webtest.New(t, r).Get("/who").Status(http.StatusOK).JSON(&got)
	if got.User != "u1" || got.Caller != c || got.Detail != "d" {
		t.Fatalf("seen %+v", got)
	}

	line := hitLine(t, buf)
	if line["caller"] != "agent:triage-bot" || line["for"] != "u1" || line["via"] != "test:1" {
		t.Fatalf("log line %v", line)
	}
}

// TestCallerNone checks a request with no user has no caller, no detail and
// no caller pair, and that a plain driver with no challenge writes no via.
func TestCallerNone(t *testing.T) {
	r, buf := callerApp(t, plain{err: auth.ErrNoUser})

	var got seen
	webtest.New(t, r).Get("/who").Status(http.StatusOK).JSON(&got)
	if got != (seen{}) {
		t.Fatalf("seen %+v", got)
	}

	if line := hitLine(t, buf); line["caller"] != nil {
		t.Fatalf("log line %v", line)
	}

	r, buf = callerApp(t, plain{user: "u2"})
	webtest.New(t, r).Get("/who").Status(http.StatusOK)
	if line := hitLine(t, buf); line["caller"] != "user:u2" || line["via"] != nil {
		t.Fatalf("log line %v", line)
	}

	// Outside Middleware there is no caller either.
	req, _ := http.NewRequest("GET", "/", nil)
	if auth.CallerOf(req) != (auth.Caller{}) || auth.Detail(req) != nil {
		t.Fatal("caller outside Middleware")
	}
}

// TestCallerLogin checks Login makes the user a session caller and Logout
// clears the caller and detail.
func TestCallerLogin(t *testing.T) {
	m := appManager(t, "cookie", t.TempDir())
	r := appRouter(t, new(bytes.Buffer))
	r.Handle("POST /in-out", func(w http.ResponseWriter, req *http.Request) error {
		if err := auth.Login(w, req, "u1"); err != nil {
			return err
		}

		in := auth.CallerOf(req)
		if err := auth.Logout(w, req); err != nil {
			return err
		}

		return web.JSON(w, []auth.Caller{in, auth.CallerOf(req)})
	}, m.Middleware, auth.Middleware(authsession.Driver))

	var got []auth.Caller
	webtest.New(t, r).PostJSON("/in-out", nil).Status(http.StatusOK).JSON(&got)
	if len(got) != 2 || got[0] != (auth.Caller{Kind: auth.KindUser, ID: "u1", Via: "session"}) || got[1] != (auth.Caller{}) {
		t.Fatalf("callers %+v", got)
	}
}

// TestFirst checks First takes the first driver that finds a user, stops on
// a failure that is not "no user", and names the first driver's challenge.
func TestFirst(t *testing.T) {
	boom := errors.New("boom")
	agent := auth.Identity{User: "u1", Caller: auth.Caller{Kind: auth.KindAgent, ID: "bot", For: "u1"}, Detail: 7}
	none := plain{err: auth.ErrNoUser, challenge: "Bearer"}

	for _, tc := range []struct {
		name    string
		drivers []auth.Driver
		want    auth.Identity
		err     error
	}{
		{"first", []auth.Driver{plain{user: "a", challenge: "Bearer"}, plain{user: "b"}}, auth.Identity{User: "a", Caller: auth.Caller{Kind: auth.KindUser, ID: "a", Via: "bearer"}}, nil},
		{"second", []auth.Driver{none, identifier{id: agent}}, agent, nil},
		{"stop", []auth.Driver{plain{err: boom}, plain{user: "b"}}, auth.Identity{}, boom},
		{"none", []auth.Driver{none, identifier{err: auth.ErrNoUser}}, auth.Identity{}, auth.ErrNoUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := auth.First(tc.drivers...)
			if f.Challenge() != tc.drivers[0].Challenge() {
				t.Fatalf("challenge %q", f.Challenge())
			}

			req, _ := http.NewRequest("GET", "/", nil)
			id, err := f.(auth.Identifier).Identify(req)
			if !errors.Is(err, tc.err) || id.User != tc.want.User || id.Caller != tc.want.Caller || id.Detail != tc.want.Detail {
				t.Fatalf("Identify = %+v, %v", id, err)
			}

			if user, err := f.Authenticate(req); user != tc.want.User || !errors.Is(err, tc.err) {
				t.Fatalf("Authenticate = %q, %v", user, err)
			}
		})
	}
}

// TestFirstMiddleware checks First behind Middleware: a refused Bearer token
// is one TokenRejected and a 401 with the first driver's challenge, and a
// failure fails the request.
func TestFirstMiddleware(t *testing.T) {
	var rejected testkit.Got[auth.TokenRejected]
	stop := testkit.Events(t, rejected.Listener())

	r, _ := callerApp(t, auth.First(token.New(config.NewSecret("one-0123456789abcdef0123456789abcdef"), "a"), token.New(config.NewSecret("two-0123456789abcdef0123456789abcdef"), "b")))
	r.Handle("GET /need", whoHandler, auth.Middleware(auth.First(token.New(config.NewSecret("one-0123456789abcdef0123456789abcdef"), "a"), token.New(config.NewSecret("two-0123456789abcdef0123456789abcdef"), "b"))), auth.Required)
	r.Handle("GET /fail", whoHandler, auth.Middleware(auth.First(plain{err: errors.New("down")})))

	var got seen
	webtest.New(t, r).Bearer("two-0123456789abcdef0123456789abcdef").Get("/who").Status(http.StatusOK).JSON(&got)
	if got.User != "b" {
		t.Fatalf("seen %+v", got)
	}

	webtest.New(t, r).Bearer("three").Get("/need").Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", `Bearer error="invalid_token"`)
	webtest.New(t, r).Get("/fail").Status(http.StatusInternalServerError)
	stop()

	if got := rejected.List(); len(got) != 1 {
		t.Fatalf("rejected %+v", got)
	}
}

// TestFirstPanics checks First refuses no drivers and a nil one.
func TestFirstPanics(t *testing.T) {
	for _, drivers := range [][]auth.Driver{nil, {plain{}, nil}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("First(%v) did not panic", drivers)
				}
			}()

			auth.First(drivers...)
		}()
	}
}

// TestCallerContext checks the context hook packages below auth read the
// caller through answers what CallerOf does.
func TestCallerContext(t *testing.T) {
	r := testkit.Router(t)
	r.Handle("GET /ctx", func(w http.ResponseWriter, req *http.Request) error {
		if got := authctx.Caller(req.Context()); got != auth.CallerOf(req) || got.(auth.Caller).ID != "api" {
			t.Errorf("authctx.Caller = %+v", got)
		}

		return nil
	}, auth.Middleware(token.New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "api")))

	webtest.New(t, r).Bearer("s3cret-0123456789abcdef0123456789abcdef").Get("/ctx").Status(http.StatusOK)
}

// TestCallerNested checks two Middlewares that find the same caller write
// it once on a log line, and one that finds another writes both.
func TestCallerNested(t *testing.T) {
	var buf bytes.Buffer
	r, logger := testkit.LoggedRouter(t, &buf)
	hit := func(_ http.ResponseWriter, req *http.Request) error {
		logger.Info(req.Context(), "hit")

		return nil
	}

	same := auth.Middleware(token.New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "api"))
	r.Handle("GET /same", hit, same, same)
	r.Handle("GET /other", hit, same, auth.Middleware(plain{user: "u9"}))

	webtest.New(t, r).Bearer("s3cret-0123456789abcdef0123456789abcdef").Get("/same").Status(http.StatusOK)
	if n := strings.Count(buf.String(), `"caller"`); n != 1 {
		t.Fatalf("caller written %d times: %s", n, buf.String())
	}

	buf.Reset()
	webtest.New(t, r).Bearer("s3cret-0123456789abcdef0123456789abcdef").Get("/other").Status(http.StatusOK)
	if n := strings.Count(buf.String(), `"caller"`); n != 2 {
		t.Fatalf("caller written %d times: %s", n, buf.String())
	}
}
