package auth_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLogoutBeforeHeldRequests holds reads, touches, writes, a flash, a
// login and a renew on one cookie after their session loaded, logs out,
// then lets them go: none brings the session back, under any ID.
func TestLogoutBeforeHeldRequests(t *testing.T) {
	s, dir, sink, g := gatedSetup(t)
	c := s.do("POST", "/login").cookie(t)

	// Push the idle clock back, so every racer that only reads also saves.
	ageSeen(t, dir, 2*time.Minute)

	// Start the racers; each holds after its session loaded.
	h := []string{"Cookie", c, "X-Gate", "r"}
	wait := s.spawn(
		call{"GET", "/who", h},
		call{"GET", "/who", h},
		call{"POST", "/put", h},
		call{"POST", "/flash", h},
		call{"POST", "/login", h},
		call{"POST", "/renew", h},
	)
	g.arrived(t, "r", 6)

	// Log out while they wait.
	out := s.do("POST", "/logout", "Cookie", c)
	out.want(t, "logout", http.StatusSeeOther, "")
	if line := out.sessionCookie(); !strings.Contains(line, "Max-Age=0") {
		t.Fatalf("logout Set-Cookie %q, want the expired cookie", line)
	}

	// Let them go.
	g.open("r")
	resps := wait()

	// The reads answer from what they loaded and set nothing: their touch
	// meets a deleted record and is dropped.
	for _, r := range resps[:2] {
		r.want(t, "read racer", http.StatusOK, "u1")
		if v := r.Header.Values("Set-Cookie"); len(v) != 0 {
			t.Fatalf("read racer set %q", v)
		}
	}

	// Every change fails loudly: never a silent drop, never a cookie.
	for i, r := range resps[2:] {
		refused(t, []string{"put", "flash", "login", "renew"}[i], r)
	}

	// Nothing is left on disk, and the old cookie is anonymous.
	if n := records(t, dir); n != 0 {
		t.Fatalf("records = %d after logout, want 0", n)
	}

	s.do("GET", "/who", "Cookie", c).want(t, "old cookie", http.StatusOK, "-")
	if n := records(t, dir); n != 0 {
		t.Fatalf("records = %d after replay, want 0", n)
	}

	clean(t, sink.String(), c)
	if !strings.Contains(sink.String(), "record changed or deleted") {
		t.Fatalf("log misses the conflict:\n%s", sink.String())
	}
}

// TestLogoutAfterHeldRequests holds a logout after its session loaded
// while reads, touches, writes and a flash save over it, then lets it go:
// its delete still removes the record they wrote.
func TestLogoutAfterHeldRequests(t *testing.T) {
	s, dir, _, g := gatedSetup(t)
	c := s.do("POST", "/login").cookie(t)
	ageSeen(t, dir, 2*time.Minute)

	// Hold the logout.
	wait := s.spawn(call{"POST", "/logout", []string{"Cookie", c, "X-Gate", "l"}})
	g.arrived(t, "l", 1)

	// Save over its version several times, keeping every cookie sent.
	var sent []string
	for _, p := range []string{"GET /who", "POST /put", "POST /flash", "GET /who"} {
		method, path, _ := strings.Cut(p, " ")
		r := s.do(method, path, "Cookie", c)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", p, r.StatusCode)
		}

		if line := r.sessionCookie(); line != "" {
			pair, _, _ := strings.Cut(line, ";")
			sent = append(sent, pair)
		}
	}

	if len(sent) == 0 {
		t.Fatal("no racer saved; the test proves nothing")
	}

	// Let the logout go.
	g.open("l")
	wait()[0].want(t, "logout", http.StatusSeeOther, "")

	// No cookie any racer got loads the user.
	if n := records(t, dir); n != 0 {
		t.Fatalf("records = %d, want 0", n)
	}

	for _, ck := range append(sent, c) {
		s.do("GET", "/who", "Cookie", ck).want(t, "cookie after logout", http.StatusOK, "-")
	}
}

// TestReloginAfterHeldRequest holds a logout-then-login request after
// its session loaded while another request saves over it: Destroy's intent
// survives the Renew, so the old ID is gone afterwards.
func TestReloginAfterHeldRequest(t *testing.T) {
	s, dir, _, g := gatedSetup(t)
	c := s.do("POST", "/login").cookie(t)

	// Hold the relogin, then save over its version.
	wait := s.spawn(call{"POST", "/relogin", []string{"Cookie", c, "X-Gate", "x"}})
	g.arrived(t, "x", 1)
	s.do("POST", "/put", "Cookie", c).want(t, "racer", http.StatusOK, "ok")

	// Let it go: it lands a new ID for u2 and the old one is gone.
	g.open("x")
	r := wait()[0]
	r.want(t, "relogin", http.StatusSeeOther, "")
	s.do("GET", "/who", "Cookie", r.cookie(t)).want(t, "new cookie", http.StatusOK, "u2")
	s.do("GET", "/who", "Cookie", c).want(t, "old cookie", http.StatusOK, "-")
	if n := records(t, dir); n != 1 {
		t.Fatalf("records = %d, want 1", n)
	}
}

// TestLogoutFollowsRenew lets a Renew finish while a logout that
// loaded the old ID is held: the logout follows the marker Renew left, so the
// session does not live on under the new ID.
func TestLogoutFollowsRenew(t *testing.T) {
	s, dir, _, g := gatedSetup(t)
	c := s.do("POST", "/login").cookie(t)

	// Hold a logout after its session loaded, then renew on the same cookie.
	wait := s.spawn(call{"POST", "/logout", []string{"Cookie", c, "X-Gate", "l"}})
	g.arrived(t, "l", 1)
	ren := s.do("POST", "/renew", "Cookie", c)
	ren.want(t, "renew", http.StatusOK, "ok")

	// The old ID is now a marker to the renewed one.
	renewed := wantMovedTo(t, dir)

	// Let the logout finish.
	g.open("l")
	wait()[0].want(t, "logout", http.StatusSeeOther, "")

	// The renewed cookie carries no user: the logout deleted the old ID and
	// the marker's target, and left nothing behind.
	s.do("GET", "/who", "Cookie", ren.cookie(t)).want(t, "renewed cookie after logout", http.StatusOK, "-")
	if live, moved := scan(t, dir); len(live) != 0 || len(moved) != 0 {
		t.Fatalf("after logout: records %v, markers %v (renewed %s)", live, moved, renewed)
	}
}

// TestLogoutFollowsRenewChain holds a logout that loaded the first
// cookie while the session is renewed four times, each from the last
// cookie, then lets it go: it follows every marker, so no cookie of the
// chain keeps the user and no record or marker is left.
func TestLogoutFollowsRenewChain(t *testing.T) {
	a := diskSetup(t, sessionConfig("file", ""))
	c0 := a.do("POST", "/login").cookie(t)

	// Hold the logout after its session loaded.
	wait := a.spawn(call{"POST", "/logout", []string{"Cookie", c0, "X-Gate", "l"}})
	a.g.arrived(t, "l", 1)

	// Renew four times, the last by a login, each from the cookie before.
	chain := []string{c0}
	for _, p := range []string{"/renew", "/renew", "/renew", "/login"} {
		r := a.do("POST", p, "Cookie", chain[len(chain)-1])
		if r.StatusCode >= 400 {
			t.Fatalf("%s: %d %q", p, r.StatusCode, r.body)
		}

		chain = append(chain, r.cookie(t))
	}

	if live, moved := scan(t, a.dir); len(live) != 1 || len(moved) != 4 {
		t.Fatalf("before logout: records %v, markers %v; want 1 and 4", live, moved)
	}

	// Let the logout go.
	a.g.open("l")
	wait()[0].want(t, "logout", http.StatusSeeOther, "")

	// Nothing of the chain is left, and no cookie of it logs in.
	if names := a.files(t); len(names) != 0 {
		t.Fatalf("files left after logout: %v", names)
	}

	for i, c := range chain {
		a.do("GET", "/who", "Cookie", c).want(t, "chain cookie "+strconv.Itoa(i), http.StatusOK, "-")
	}

	clean(t, a.sink.String(), chain...)
}

// TestStaleCookieLogsOutRenewed sends a login, writes and a renew on the
// cookie a Renew of a signed-in session moved away from: each loads no
// session and leaves the renewed one alone. A logout on it then ends the
// renewed session, as a logout that loaded the old ID would: whoever holds
// that cookie already held the signed-in session. Two logouts on the live
// cookie then find nothing left to do.
func TestStaleCookieLogsOutRenewed(t *testing.T) {
	a := diskSetup(t, sessionConfig("file", ""))
	c0 := a.do("POST", "/login").cookie(t)
	ren := a.do("POST", "/renew", "Cookie", c0)
	ren.want(t, "renew", http.StatusOK, "ok")
	c1 := ren.cookie(t)
	live := wantMovedTo(t, a.dir)

	// Each change on the stale cookie but a logout starts a session of its
	// own; /relogin logs out first, so it is left out.
	for _, p := range []string{"/login", "/put", "/flash", "/renew"} {
		if r := a.do("POST", p, "Cookie", c0); r.StatusCode >= 500 {
			t.Fatalf("stale %s: %d %q", p, r.StatusCode, r.body)
		}
	}

	// The renewed session is untouched and still holds the user.
	a.do("GET", "/who", "Cookie", c1).want(t, "renewed after stale requests", http.StatusOK, "u1")
	if !a.exists(t, live) {
		t.Fatal("a stale cookie removed the renewed record")
	}

	// A logout on the stale cookie follows the marker and ends it.
	out := a.do("POST", "/logout", "Cookie", c0)
	out.want(t, "stale logout", http.StatusSeeOther, "")
	if line := out.sessionCookie(); !strings.Contains(line, "Max-Age=0") {
		t.Fatalf("stale logout Set-Cookie %q, want the expired cookie", line)
	}

	if a.exists(t, live) {
		t.Fatal("renewed record left after the stale logout")
	}

	a.do("GET", "/who", "Cookie", c1).want(t, "renewed after stale logout", http.StatusOK, "-")

	// Two logouts on the live cookie: both answer 303, nothing is left.
	for i := range 2 {
		a.do("POST", "/logout", "Cookie", c1).want(t, "logout "+strconv.Itoa(i), http.StatusSeeOther, "")
	}

	clean(t, a.sink.String(), c0, c1)
}

// TestPreLoginCookieCannotLogOut logs in on a guest cookie, as a browser
// with a planted cookie would, then sends a logout on that guest cookie: the
// session Renew replaced was not signed in, so the logout follows nothing
// and the login stands.
func TestPreLoginCookieCannotLogOut(t *testing.T) {
	a := diskSetup(t, sessionConfig("file", ""))
	g := a.do("POST", "/put").cookie(t)
	c1 := a.do("POST", "/login", "Cookie", g).cookie(t)
	live := wantMovedTo(t, a.dir)

	// The planted cookie's logout clears only its own browser's cookie.
	out := a.do("POST", "/logout", "Cookie", g)
	out.want(t, "pre-login logout", http.StatusSeeOther, "")
	a.do("GET", "/who", "Cookie", c1).want(t, "login after pre-login logout", http.StatusOK, "u1")
	if !a.exists(t, live) {
		t.Fatal("a pre-login cookie removed the logged-in record")
	}

	clean(t, a.sink.String(), g, c1)
}

// TestTwoLogoutsAcrossRenew holds two logouts that loaded the same
// cookie, renews it, then lets them go one after the other: both answer
// 303, and nothing is left under any ID.
func TestTwoLogoutsAcrossRenew(t *testing.T) {
	a := diskSetup(t, sessionConfig("file", ""))
	c0 := a.do("POST", "/login").cookie(t)

	// Hold two logouts, then renew from the same cookie.
	wait1 := a.spawn(call{"POST", "/logout", []string{"Cookie", c0, "X-Gate", "a"}})
	wait2 := a.spawn(call{"POST", "/logout", []string{"Cookie", c0, "X-Gate", "b"}})
	a.g.arrived(t, "a", 1)
	a.g.arrived(t, "b", 1)
	c1 := a.do("POST", "/login", "Cookie", c0).cookie(t)

	// Let them go in turn.
	a.g.open("a")
	wait1()[0].want(t, "first logout", http.StatusSeeOther, "")
	a.g.open("b")
	wait2()[0].want(t, "second logout", http.StatusSeeOther, "")

	// Nothing is left.
	if names := a.files(t); len(names) != 0 {
		t.Fatalf("files left: %v", names)
	}

	a.do("GET", "/who", "Cookie", c1).want(t, "renewed cookie", http.StatusOK, "-")
}

// TestLogoutSparesStaleCookieLogin holds a logout on the live
// cookie, then a login on a stale cookie of the same browser history: the
// stale login starts its own session, which the held logout must not end.
func TestLogoutSparesStaleCookieLogin(t *testing.T) {
	a := diskSetup(t, sessionConfig("file", ""))
	c0 := a.do("POST", "/login").cookie(t)
	c1 := a.do("POST", "/login", "Cookie", c0).cookie(t)

	// Hold a logout on the live cookie.
	wait := a.spawn(call{"POST", "/logout", []string{"Cookie", c1, "X-Gate", "l"}})
	a.g.arrived(t, "l", 1)

	// Log in on the stale cookie: a new, unrelated session.
	c2 := a.do("POST", "/login", "Cookie", c0).cookie(t)

	// Let the logout go: it ends c1 only.
	a.g.open("l")
	wait()[0].want(t, "logout", http.StatusSeeOther, "")
	a.do("GET", "/who", "Cookie", c1).want(t, "logged out cookie", http.StatusOK, "-")
	a.do("GET", "/who", "Cookie", c2).want(t, "unrelated login", http.StatusOK, "u1")
}
