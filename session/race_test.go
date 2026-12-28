package session

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/web"
)

// raceRun loads the session in a slow request A, runs step as request B
// while A waits, then lets A finish, which runs change (nil for a read
// only). It returns A's response.
func raceRun(t *testing.T, h http.Handler, loaded, release chan struct{}, v string, step func()) *httptest.ResponseRecorder {
	t.Helper()

	// Start A and wait until it loaded the session.
	var rec *httptest.ResponseRecorder
	var wg sync.WaitGroup
	wg.Go(func() { rec = send(h, "PUT", "/slow", v) })
	<-loaded

	// Run B, then let A save.
	step()
	close(release)
	wg.Wait()

	return rec
}

// slowRouter returns a router with the kv routes and PUT /slow, which waits
// for release after loading, then runs change when it is not nil.
func slowRouter(t *testing.T, m *Manager, change func(s *Session)) (http.Handler, chan struct{}, chan struct{}) {
	t.Helper()
	loaded, release := make(chan struct{}), make(chan struct{})
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("PUT /slow", func(w http.ResponseWriter, req *http.Request) error {
			close(loaded)
			<-release
			if change != nil {
				change(From(req))
			}

			return nil
		})
	})

	return h, loaded, release
}

func TestRaceDestroyThenStaleChange(t *testing.T) {
	m, dir := fileManager(t)
	h, loaded, release := slowRouter(t, m, func(s *Session) { s.Put("n", "1") })
	v := login(t, m)

	// A loads, B destroys, A saves a change.
	rec := raceRun(t, h, loaded, release, v, func() { send(h, "POST", "/destroy", v) })

	// The old record never comes back, and A's change is not dropped
	// silently: A answers 500 without a cookie.
	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records after the race = %v; want none", got)
	}

	if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
		t.Errorf("old cookie after the race loads %q", got)
	}

	if rec.Code != http.StatusInternalServerError || len(setCookies(rec)) != 0 {
		t.Errorf("A = %d, Set-Cookie %q; want 500 and no cookie", rec.Code, setCookies(rec))
	}
}

func TestRaceRenewThenStaleChange(t *testing.T) {
	m, dir := fileManager(t)
	h, loaded, release := slowRouter(t, m, func(s *Session) { s.Put("n", "1") })
	v := login(t, m)

	// A loads, B renews, A saves a change.
	var renewed string
	rec := raceRun(t, h, loaded, release, v, func() { renewed = cookieValue(t, send(h, "POST", "/renew", v)) })

	// Only B's new session exists; the old ID holds B's marker.
	if got := sessionRecords(t, dir); len(got) != 1 {
		t.Errorf("sessions after the race = %v; want only the renewed one", got)
	}

	if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
		t.Errorf("old cookie after the race loads %q", got)
	}

	if got := get(t, h, renewed, "user"); got != "7" {
		t.Errorf("renewed session = %q; want 7", got)
	}

	if rec.Code != http.StatusInternalServerError || len(setCookies(rec)) != 0 {
		t.Errorf("A = %d, Set-Cookie %q; want 500 and no cookie", rec.Code, setCookies(rec))
	}
}

func TestRaceDestroyThenStaleTouch(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	m, dir := fileManager(t)
	h, loaded, release := slowRouter(t, m, nil)
	v := login(t, m)

	// The idle clock is old enough that A's read saves again.
	c.Add(touchEvery)

	// A loads, B destroys, A only touches.
	rec := raceRun(t, h, loaded, release, v, func() { send(h, "POST", "/destroy", v) })

	// The touch drops silently: nothing was lost, so A answers 200 without
	// a cookie, and the record stays gone.
	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records after the race = %v; want none", got)
	}

	if rec.Code != http.StatusOK || len(setCookies(rec)) != 0 {
		t.Errorf("A = %d, Set-Cookie %q; want 200 and no cookie", rec.Code, setCookies(rec))
	}
}

func TestRaceDestroyThenStaleRenew(t *testing.T) {
	m, dir := fileManager(t)
	h, loaded, release := slowRouter(t, m, func(s *Session) {
		s.Renew()
		s.Put("user", "8")
	})
	v := login(t, m)

	// A loads, B destroys, A renews and saves.
	rec := raceRun(t, h, loaded, release, v, func() { send(h, "POST", "/destroy", v) })

	// The destroyed session does not come back under a new ID: A answers
	// 500 without a cookie, and no record exists.
	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records after the race = %v; want none", got)
	}

	if rec.Code != http.StatusInternalServerError || len(setCookies(rec)) != 0 {
		t.Errorf("A = %d, Set-Cookie %q; want 500 and no cookie", rec.Code, setCookies(rec))
	}
}

func TestRaceTwoRenews(t *testing.T) {
	m, dir := fileManager(t)
	loaded, release := make(chan struct{}, 2), make(chan struct{})
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
			loaded <- struct{}{}
			<-release

			return From(req).Renew()
		})
	})
	v := login(t, m)

	// Both requests load the same session, then both renew.
	recs := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := range recs {
		wg.Go(func() { recs[i] = send(h, "POST", "/login", v) })
	}

	<-loaded
	<-loaded
	close(release)
	wg.Wait()

	// Exactly one wins with a cookie; the other answers 500 without one.
	wins := 0
	for _, rec := range recs {
		switch {
		case rec.Code == http.StatusOK && len(setCookies(rec)) == 1:
			wins++
		case rec.Code == http.StatusInternalServerError && len(setCookies(rec)) == 0:
		default:
			t.Errorf("renew = %d, Set-Cookie %q", rec.Code, setCookies(rec))
		}
	}

	if wins != 1 {
		t.Errorf("%d renews won; want 1", wins)
	}

	// One live session: the winner's. The old ID holds its marker.
	if got := sessionRecords(t, dir); len(got) != 1 {
		t.Errorf("sessions = %v; want one", got)
	}

	if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
		t.Errorf("old cookie loads %q", got)
	}
}

func TestRaceDestroyRenewOneRequest(t *testing.T) {
	m, dir := fileManager(t)
	h, loaded, release := slowRouter(t, m, func(s *Session) {
		// Log out, then start a fresh session in the same request.
		s.Destroy()
		s.Renew()
		s.Put("status", "logged out")
	})
	v := login(t, m)

	// A loads, B saves a change to the same session, then A destroys,
	// renews and saves.
	rec := raceRun(t, h, loaded, release, v, func() { send(h, "PUT", "/put?k=n&v=1", v) })

	// The session A destroyed is gone whatever B saved: A answers 200 with
	// its new cookie, the old cookie loads empty, and one record exists.
	if rec.Code != http.StatusOK || len(setCookies(rec)) != 1 {
		t.Errorf("A = %d, Set-Cookie %q; want 200 and a new cookie", rec.Code, setCookies(rec))
	}

	if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
		t.Errorf("destroyed session still loads %q", got)
	}

	if got := records(t, dir); len(got) != 1 {
		t.Errorf("records = %v; want only the new one", got)
	}
}

func TestRaceRenewThenStaleDestroy(t *testing.T) {
	m, dir := fileManager(t)
	h, loaded, release := slowRouter(t, m, func(s *Session) { s.Destroy() })
	v := login(t, m)

	// A (the logout) loads, B renews and finishes, then A destroys.
	var renewed string
	rec := raceRun(t, h, loaded, release, v, func() { renewed = cookieValue(t, send(h, "POST", "/renew", v)) })

	// The logout ends the session under its new ID too.
	if got := setCookies(rec); len(got) != 1 || got[0] != cookieExpired {
		t.Errorf("A Set-Cookie = %q; want the expired cookie", got)
	}

	if got, ok := loadRaw(t, m, cookieName+"="+renewed); ok {
		t.Errorf("renewed session lives on after logout: %q", got)
	}

	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records = %v; want none", got)
	}
}
