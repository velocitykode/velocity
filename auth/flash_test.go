package auth_test

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.vel.build/velocity/auth"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/session"
)

// flashForm is a parsed form page: the kept old input and errors, by key, with
// their value lengths.
type flashForm struct {
	old, errs map[string]int
}

// flashApp serves a login, a protected page, a form that flashes the
// errors and old input build makes from the request, and the form page that
// reads them back.
func flashApp(t *testing.T, driver string, sink io.Writer, build func(r *http.Request) (error, map[string]string)) *appServer {
	t.Helper()

	// The session and auth middleware, then the routes.
	r := appRouter(t, sink)
	r.Use(appManager(t, driver, t.TempDir()).Middleware)
	b := r.Group("", auth.Middleware(authsession.Driver))
	b.Handle("POST /login", loginHandler)
	b.Handle("GET /dash/{p...}", whoHandler, auth.RequireLogin("/login"))

	// The form flashes and goes back.
	b.Handle("POST /submit", func(w http.ResponseWriter, req *http.Request) error {
		err, old := build(req)
		session.From(req).FlashErrors(err, old)
		w.Header().Set("Location", "/form")
		w.WriteHeader(http.StatusSeeOther)

		return nil
	})

	// The form page lists what it got, one "kind key length" per line.
	b.Handle("GET /form", func(w http.ResponseWriter, req *http.Request) error {
		s := session.From(req)
		var lines []string
		for k, v := range s.Errors() {
			lines = append(lines, fmt.Sprintf("e %q %d", k, len(v)))
		}

		for k, v := range s.Old() {
			lines = append(lines, fmt.Sprintf("o %q %d", k, len(v)))
		}

		slices.Sort(lines)
		_, err := io.WriteString(w, strings.Join(lines, "\n"))

		return err
	})

	return startServer(t, r)
}

// submit logs in (keeping an intended URL of length intended first), posts
// the form with query, checks the 303 and its cookie line, then reads the
// form page. It returns the parsed page and the cookie line's length.
func submit(t *testing.T, s *appServer, intended int, query string) (flashForm, int) {
	t.Helper()

	// An intended URL, then the login.
	pre := s.do("GET", "/dash/"+strings.Repeat("p", intended))
	c := s.do("POST", "/login", "Cookie", pre.intended(t)).cookie(t)

	// Post the form: always a redirect back, never a 500.
	r := s.do("POST", "/submit?"+query, "Cookie", c)
	r.want(t, "submit "+query[:min(len(query), 40)], http.StatusSeeOther, "")
	line := r.sessionCookie()
	if len(line) > session.MaxCookie {
		t.Fatalf("cookie line %d bytes, over %d", len(line), session.MaxCookie)
	}

	// Read the form page with the new cookie.
	page := s.do("GET", "/form", "Cookie", r.cookie(t))
	page.want(t, "form page", http.StatusOK, "")
	f := flashForm{old: map[string]int{}, errs: map[string]int{}}
	for l := range strings.SplitSeq(page.body, "\n") {
		if l == "" {
			continue
		}

		var kind, key string
		var n int
		if _, err := fmt.Sscanf(l, "%s %q %d", &kind, &key, &n); err != nil {
			t.Fatalf("form line %q: %v", l, err)
		}

		if kind == "e" {
			f.errs[key] = n
		} else {
			f.old[key] = n
		}
	}

	return f, len(line)
}

// bioErrors builds a "bio" error and old input of a bio of n copies of the
// query's unit u, plus a short name; m more fields of length l, and e more
// errors with paths of length k and details of length d, come from the
// query too.
func bioErrors(r *http.Request) (error, map[string]string) {
	q := r.URL.Query()
	num := func(k string) int { n, _ := strconv.Atoi(q.Get(k)); return n }
	unit := q.Get("u")
	if unit == "" {
		unit = "x"
	}

	// The fields and the errors.
	old := map[string]string{"bio": strings.Repeat(unit, num("n")), "name": "Ann"}
	errs := &problem.Fields{List: []problem.Field{{Path: []string{"bio"}, Detail: "Too long."}}}
	for i := range num("m") {
		old["f"+strconv.Itoa(i)] = strings.Repeat("v", num("l"))
	}

	for i := range num("e") {
		p := strconv.Itoa(i) + strings.Repeat("p", max(num("k")-len(strconv.Itoa(i)), 0))
		errs.List = append(errs.List, problem.Field{Path: []string{p}, Detail: strings.Repeat("d", num("d"))})
	}

	// A long field name with an empty value.
	if k := num("key"); k > 0 {
		old[strings.Repeat("K", k)] = ""
	}

	return errs, old
}

// TestFlashErrorsCookieBoundary finds the largest bio the cookie
// driver keeps, in single bytes and in two-byte UTF-8: the save never 500s,
// the bio error always survives, and the kept size sits within one base64
// block of the cap, so the arithmetic neither overshoots nor trims early.
func TestFlashErrorsCookieBoundary(t *testing.T) {
	for _, unit := range []string{"x", "é"} {
		t.Run(unit, func(t *testing.T) {
			sink := &logSink{}
			s := flashApp(t, "cookie", sink, bioErrors)

			// kept posts a bio of n units and reports whether it survived.
			kept := func(n int) (bool, int) {
				f, line := submit(t, s, 40, "u="+unit+"&n="+strconv.Itoa(n))
				if f.errs["bio"] != len("Too long.") || f.old["name"] != 3 {
					t.Fatalf("n=%d: errors %v, old %v", n, f.errs, f.old)
				}

				return f.old["bio"] == n*len(unit), line
			}

			// Search for the largest kept bio.
			lo, hi := 0, 4096/len(unit)
			if ok, _ := kept(hi); ok {
				t.Fatalf("a %d-unit bio fits the cookie", hi)
			}

			for hi-lo > 1 {
				mid := (lo + hi) / 2
				if ok, _ := kept(mid); ok {
					lo = mid
				} else {
					hi = mid
				}
			}

			// At the boundary the line is full to within one base64 block
			// and one unit.
			_, line := kept(lo)
			if line < session.MaxCookie-4-(4*len(unit)+2)/3 {
				t.Fatalf("largest kept bio %d units makes a %d-byte line; trimming starts early", lo, line)
			}

			t.Logf("largest kept bio: %d units, %d-byte line", lo, line)
			clean(t, sink.String())
		})
	}
}

// TestFlashErrorsShapes posts forms around both caps on both
// drivers: many fields, long values, long keys and long error paths always
// redirect back with the cookie under its cap and the field errors kept
// first; an oversize the app put itself still fails.
func TestFlashErrorsShapes(t *testing.T) {
	long := strconv.Itoa(problem.MaxPath)
	cases := []struct {
		name, query string
		// check looks at the form page.
		check func(t *testing.T, driver string, f flashForm)
	}{
		{"3 KB bio", "n=3000", func(t *testing.T, driver string, f flashForm) {
			wantOld(t, f, "bio", driver == "file")
			wantOld(t, f, "name", true)
		}},
		{"70 KB bio", "n=70000", func(t *testing.T, _ string, f flashForm) {
			wantOld(t, f, "bio", false)
			wantOld(t, f, "name", true)
		}},
		{"10,000 fields", "m=10000&l=1&n=10", func(t *testing.T, _ string, f flashForm) {
			// The shortest problem.MaxFields values stay: every one byte.
			if len(f.old) != problem.MaxFields {
				t.Fatalf("kept %d old fields, want %d", len(f.old), problem.MaxFields)
			}

			for k, n := range f.old {
				if n != 1 {
					t.Fatalf("kept %q of %d bytes over one-byte values", k, n)
				}
			}
		}},
		{"100 long fields", "m=100&l=700", func(t *testing.T, _ string, f flashForm) {
			wantOld(t, f, "name", true)
		}},
		{"long error paths", "e=99&k=" + long + "&d=200", func(t *testing.T, _ string, f flashForm) {
			if len(f.old) != 0 {
				t.Fatalf("kept old input %v while errors were dropped", f.old)
			}

			if len(f.errs) == 0 || len(f.errs) == 100 {
				t.Fatalf("kept %d field errors, want some dropped and some kept", len(f.errs))
			}
		}},
		{"long field name", "key=3000&n=500", func(t *testing.T, _ string, f flashForm) {
			if f.errs["bio"] == 0 {
				t.Fatal("bio error dropped")
			}
		}},
	}

	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			sink := &logSink{}
			s := flashApp(t, driver, sink, bioErrors)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					f, _ := submit(t, s, 200, tc.query)
					if f.errs["bio"] == 0 && tc.name != "long error paths" {
						t.Fatalf("bio error dropped: %v", f.errs)
					}

					tc.check(t, driver, f)
				})
			}

			clean(t, sink.String())
		})
	}
}

// wantOld fails unless the form kept old input key exactly when want.
func wantOld(t *testing.T, f flashForm, key string, want bool) {
	t.Helper()

	if _, ok := f.old[key]; ok != want {
		t.Fatalf("old %q kept = %v, want %v; old %v", key, ok, want, f.old)
	}
}

// TestFlashErrorsCollidingKeys flashes old input whose keys match
// the error keys and auth's own session keys: each stays in its own kind,
// and the login survives.
func TestFlashErrorsCollidingKeys(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			s := flashApp(t, driver, io.Discard, func(*http.Request) (error, map[string]string) {
				errs := &problem.Fields{List: []problem.Field{
					{Path: []string{"email"}, Detail: "Bad."},
					{Path: []string{"auth.user"}, Detail: "No."},
				}}

				return errs, map[string]string{"email": "a@b", "auth.user": "admin", "auth.intended": "//evil"}
			})

			f, _ := submit(t, s, 1, "")
			if f.errs["email"] != 4 || f.errs["auth.user"] != 3 || f.old["email"] != 3 || f.old["auth.user"] != 5 {
				t.Fatalf("errors %v, old %v", f.errs, f.old)
			}
		})
	}
}

// TestFlashAppOversizeStillFails puts a value over the cap beside
// FlashErrors: trimming the flashed entries cannot make it fit, so the save
// fails with web's 500 and no cookie, as before.
func TestFlashAppOversizeStillFails(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			size := map[string]int{"cookie": 5000, "file": 70000}[driver]
			sink := &logSink{}
			r := appRouter(t, sink)
			r.Use(appManager(t, driver, t.TempDir()).Middleware)
			r.Handle("POST /big", func(w http.ResponseWriter, req *http.Request) error {
				s := session.From(req)
				s.FlashErrors(&problem.Fields{List: []problem.Field{{Path: []string{"a"}, Detail: "x"}}}, map[string]string{"a": "1"})
				s.Put("big", strings.Repeat("z", size))
				w.Header().Set("Location", "/")
				w.WriteHeader(http.StatusSeeOther)

				return nil
			})

			refused(t, "oversize put", startServer(t, r).do("POST", "/big"))
			if !strings.Contains(sink.String(), "too large") {
				t.Fatalf("log misses ErrTooLarge:\n%s", sink.String())
			}

			clean(t, sink.String())
		})
	}
}
