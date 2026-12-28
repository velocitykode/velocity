package session

import (
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/internal/userkey"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

func TestMarkerFormat(t *testing.T) {
	id := newID()
	b := marker(id, false)
	if len(b) != 1+2*idBytes || b[0] != markerGuest || b[0] == version {
		t.Fatalf("marker = %x", b)
	}

	if got, ok := isMarker(b); !ok || got != id {
		t.Errorf("isMarker = %q, %v", got, ok)
	}

	// A signed marker differs in its first byte only.
	if sb := marker(id, true); sb[0] != markerSigned || sb[0] == version || string(sb[1:]) != id {
		t.Errorf("signed marker = %x", sb)
	} else if got, ok := isMarker(sb); !ok || got != id {
		t.Errorf("isMarker(signed) = %q, %v", got, ok)
	}

	// A marker never decodes as session data.
	if _, err := decode(b); err == nil {
		t.Error("a marker decodes as session data")
	}

	// Session data is not a marker; a marker with a bad target is a marker
	// without one.
	for _, tc := range []struct {
		b      []byte
		target string
		ok     bool
	}{
		{encode(&data{}), "", false},
		{nil, "", false},
		{[]byte{markerGuest}, "", true},
		{append([]byte{markerGuest}, "../etc/passwd"...), "", true},
		{append([]byte{markerGuest}, strings.ToUpper(id)...), "", true},
		{append(marker(id, false), 'a'), "", true},
	} {
		if got, ok := isMarker(tc.b); got != tc.target || ok != tc.ok {
			t.Errorf("isMarker(%q) = %q, %v; want %q, %v", tc.b, got, ok, tc.target, tc.ok)
		}
	}
}

func TestMarkerLoadsNoSessionAndStays(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	old := login(t, m)
	oldID := records(t, dir)[0]
	cookieValue(t, send(h, "POST", "/renew", old))

	// The old cookie finds the marker: no session, no cookie, no user, and
	// the marker stays for a logout to follow.
	rec := send(h, "GET", "/get?k=user", old)
	if rec.Body.String() != "<none>" || len(setCookies(rec)) != 0 {
		t.Errorf("old cookie = %q, Set-Cookie %q", rec.Body, setCookies(rec))
	}

	if _, ok := markerAt(t, dir, oldID); !ok {
		t.Error("loading the old ID removed its marker")
	}

	// A write on the old cookie starts a new session under a new ID, and
	// leaves the marker alone.
	fresh := cookieValue(t, send(h, "PUT", "/put?k=theme&v=dark", old))
	if got := get(t, h, fresh, "user"); got != "<none>" {
		t.Errorf("new session from the old cookie has user %q", got)
	}

	if _, ok := markerAt(t, dir, oldID); !ok {
		t.Error("a write on the old cookie removed the marker")
	}
}

// signIn returns the cookie value of a session holding user=7 and the
// signed-in user's key, as auth.Login leaves it.
func signIn(t *testing.T, m *Manager, h http.Handler) string {
	t.Helper()
	v := login(t, m)

	return cookieValue(t, send(h, "PUT", "/put?k="+userkey.Key+"&v=7", v))
}

// renewedPair signs in, renews, and returns the old cookie, the renewed one
// and the old ID, which now holds a signed marker.
func renewedPair(t *testing.T, m *Manager, h http.Handler, dir string) (string, string, string) {
	t.Helper()
	old := signIn(t, m, h)
	oldID := records(t, dir)[0]
	renewed := cookieValue(t, send(h, "POST", "/renew", old))

	return old, renewed, oldID
}

// recordAt returns the bytes, version and expiry of the record id in dir.
func recordAt(t *testing.T, dir, id string) ([]byte, uint64, time.Time) {
	t.Helper()
	s := folder(t, dir)
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.m[id], s.v[id], s.exp[id]
}

func TestStaleCookieLogoutEndsRenewed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		logout func(r *web.Router)
		// left is how many records stay: the logout's own new session.
		left int
	}{
		{"destroy", func(r *web.Router) {
			r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
				return From(req).Destroy()
			})
		}, 0},
		{"destroy then put", func(r *web.Router) {
			r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
				s := From(req)
				err := s.Destroy()
				s.Put("status", "logged out")

				return err
			})
		}, 1},
		{"destroy after the first write", func(r *web.Router) {
			r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
				s := From(req)
				s.Put("theme", "dark")
				w.WriteHeader(http.StatusOK)
				if err := s.Destroy(); !errors.Is(err, ErrSent) {
					t.Errorf("late Destroy = %v; want ErrSent", err)
				}

				return nil
			})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, dir := fileManager(t)
			h := newRouter(t, m, func(r *web.Router) {
				kv(r)
				tc.logout(r)
			})
			old, renewed, oldID := renewedPair(t, m, h, dir)

			// A logout with the old cookie, after the Renew finished, ends
			// the renewed session and removes the marker.
			rec := send(h, "POST", "/logout", old)
			if rec.Code != http.StatusOK {
				t.Fatalf("logout = %d %s", rec.Code, rec.Body)
			}

			if got := get(t, h, renewed, "user"); got != "<none>" {
				t.Errorf("renewed session after logout = %q; want none", got)
			}

			if _, ok := markerAt(t, dir, oldID); ok {
				t.Error("marker left after logout")
			}

			// What is left is at most the logout's own new session, and the
			// cookie it got loads no user.
			if got := records(t, dir); len(got) != tc.left {
				t.Errorf("records %v; want %d", got, tc.left)
			}

			if got := setCookies(rec); len(got) != 1 {
				t.Fatalf("Set-Cookie = %q; want one", got)
			}

			if got := setCookies(rec)[0]; got != cookieExpired && get(t, h, cookieValue(t, rec), "user") != "<none>" {
				t.Errorf("logout's cookie %q loads a user", got)
			}
		})
	}
}

func TestGuestStaleCookieLogoutLeavesRenewed(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	old := login(t, m)
	oldID := records(t, dir)[0]
	renewed := cookieValue(t, send(h, "POST", "/renew", old))

	// The session Renew replaced was not signed in, so its marker is not
	// signed: a logout with the old cookie follows nothing. A cookie from
	// before login (a planted one, say) cannot end the session login made.
	if b, _, _ := recordAt(t, dir, oldID); len(b) == 0 || b[0] != markerGuest {
		t.Fatalf("guest marker = %x; want a plain marker", b)
	}

	send(h, "POST", "/destroy", old)
	if got := get(t, h, renewed, "user"); got != "7" {
		t.Errorf("renewed session after a stale logout = %q; want 7", got)
	}

	if _, ok := markerAt(t, dir, oldID); !ok {
		t.Error("a stale logout removed the guest marker")
	}
}

func TestStaleCookieReadGrantsNothing(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	m, dir := fileManager(t)
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("GET /flashed", func(w http.ResponseWriter, req *http.Request) error {
			v, ok := From(req).Flashed("status")
			if ok {
				_, err := io.WriteString(w, v)
				return err
			}

			_, err := io.WriteString(w, "<none>")

			return err
		})
	})
	old, renewed, oldID := renewedPair(t, m, h, dir)
	want, wantV, wantExp := recordAt(t, dir, oldID)
	before := records(t, dir)

	// Reads with the old cookie, one past the idle touch, get no data, no
	// user and no flash, set no cookie, and leave the marker and the store
	// as they were.
	for _, step := range []func() *httptest.ResponseRecorder{
		func() *httptest.ResponseRecorder { return send(h, "GET", "/get?k=user", old) },
		func() *httptest.ResponseRecorder { return send(h, "GET", "/flashed", old) },
		func() *httptest.ResponseRecorder {
			c.Add(touchEvery)
			return send(h, "GET", "/get?k=user", old)
		},
	} {
		rec := step()
		if rec.Body.String() != "<none>" || len(setCookies(rec)) != 0 {
			t.Errorf("old cookie = %q, Set-Cookie %q; want nothing", rec.Body, setCookies(rec))
		}

		got, v, exp := recordAt(t, dir, oldID)
		if !slices.Equal(got, want) || v != wantV || !exp.Equal(wantExp) {
			t.Errorf("marker = %x v%d until %v; want %x v%d until %v", got, v, exp, want, wantV, wantExp)
		}

		if got := records(t, dir); !slices.Equal(got, before) {
			t.Errorf("records = %v; want %v", got, before)
		}
	}

	// A Renew on the old cookie starts its own empty session and leaves the
	// marker and the renewed session alone.
	fresh := cookieValue(t, send(h, "POST", "/renew", old))
	if got := get(t, h, fresh, "user"); got != "<none>" {
		t.Errorf("session renewed from the old cookie has user %q", got)
	}

	if got, v, _ := recordAt(t, dir, oldID); !slices.Equal(got, want) || v != wantV {
		t.Errorf("marker after a Renew on the old cookie = %x v%d", got, v)
	}

	if got := get(t, h, renewed, "user"); got != "7" {
		t.Errorf("renewed session = %q; want 7", got)
	}
}

func TestRaceLogoutRenewHooks(t *testing.T) {
	for _, tc := range []struct {
		name string
		// arm sets a store hook on the logout's path that runs renew once.
		arm func(t *testing.T, s *memStore, renew func())
		// renewOK is whether the Renew wins and hands out its cookie.
		renewOK bool
	}{
		{"logout deletes before the marker", func(t *testing.T, s *memStore, renew func()) {
			// The Renew saved its new record; the logout runs whole before
			// the marker lands.
			var hook func(id string, b []byte)
			hook = func(id string, b []byte) {
				if _, ok := isMarker(b); !ok {
					s.beforeSave = hook
					return
				}

				renew()
			}

			s.beforeSave = hook
		}, false},
		{"marker lands between the logout's read and delete", func(t *testing.T, s *memStore, renew func()) {
			s.beforeDelete = func(string) { renew() }
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, dir := fileManager(t)
			h := newRouter(t, m, kv)
			s := folder(t, dir)
			old := signIn(t, m, h)

			// One request logs in (Renew), the other logs out, both with the
			// old cookie; the hook runs one inside the other's store call.
			var renewRec, logoutRec *httptest.ResponseRecorder
			if tc.renewOK {
				tc.arm(t, s, func() { renewRec = send(h, "POST", "/renew", old) })
				logoutRec = send(h, "POST", "/destroy", old)
			} else {
				tc.arm(t, s, func() { logoutRec = send(h, "POST", "/destroy", old) })
				renewRec = send(h, "POST", "/renew", old)
			}

			if renewRec == nil || logoutRec == nil {
				t.Fatal("the hook did not run")
			}

			// The logout always wins: nothing is left, and a renewed cookie,
			// if one went out, loads no user.
			if got := setCookies(logoutRec); logoutRec.Code != http.StatusOK || len(got) != 1 || got[0] != cookieExpired {
				t.Errorf("logout = %d, Set-Cookie %q", logoutRec.Code, got)
			}

			if got := records(t, dir); len(got) != 0 {
				t.Errorf("records = %v; want none", got)
			}

			switch {
			case tc.renewOK && renewRec.Code == http.StatusOK:
				if got := get(t, h, cookieValue(t, renewRec), "user"); got != "<none>" {
					t.Errorf("renewed session after logout = %q", got)
				}
			case !tc.renewOK && renewRec.Code == http.StatusInternalServerError && len(setCookies(renewRec)) == 0:
			default:
				t.Errorf("renew = %d, Set-Cookie %q", renewRec.Code, setCookies(renewRec))
			}
		})
	}
}

func TestMarkerExpiry(t *testing.T) {
	for _, tc := range []struct {
		name string
		idle time.Duration
		want time.Duration
	}{
		{"markerTTL", 30 * time.Minute, markerTTL},
		{"old record's end", 2 * time.Minute, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testkit.FakeClock(t, &now)
			s := newMemStore()
			cfg := testCfg
			cfg.Idle = tc.idle
			m, err := NewStore(cfg, testkit.Keyring(t), s)
			if err != nil {
				t.Fatal(err)
			}

			// The marker is the last save of a Renew.
			h := newRouter(t, m, kv)
			v := login(t, m)
			start := c.T
			send(h, "POST", "/renew", v)
			if want := start.Add(tc.want); !s.lastExpires.Equal(want) {
				t.Errorf("marker expires %v; want %v", s.lastExpires, want)
			}
		})
	}
}

func TestMarkerExpiresOnDisk(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	old := login(t, m)
	oldID := records(t, dir)[0]
	send(h, "POST", "/renew", old)

	// A second before markerTTL the marker is there; at it, it is gone.
	c.Add(markerTTL - time.Second)
	if _, _, err := m.store.Load(t.Context(), oldID); err != nil {
		t.Errorf("marker before its TTL: %v", err)
	}

	c.Add(time.Second)
	if _, _, err := m.store.Load(t.Context(), oldID); err != ErrNotFound {
		t.Errorf("marker at its TTL: %v", err)
	}
}

// putRecord creates the record id holding b.
func putRecord(t *testing.T, s Store, id string, b []byte) {
	t.Helper()
	if _, err := s.Save(t.Context(), id, b, 0, now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func TestDestroyCraftedMarkers(t *testing.T) {
	session := encode(&data{created: now(), seen: now()})
	ids := make([]string, 12)
	for i := range ids {
		ids[i] = testID("0123456789ab"[i])
	}

	tests := []struct {
		name  string
		setup func(t *testing.T, s Store)
		start string
		gone  []string
		kept  []string
	}{
		{"self loop", func(t *testing.T, s Store) { putRecord(t, s, ids[0], marker(ids[0], false)) }, ids[0], ids[:1], nil},
		{"two loop", func(t *testing.T, s Store) {
			putRecord(t, s, ids[0], marker(ids[1], false))
			putRecord(t, s, ids[1], marker(ids[0], false))
		}, ids[0], ids[:2], nil},
		{"chain of 10", func(t *testing.T, s Store) {
			for i := range 9 {
				putRecord(t, s, ids[i], marker(ids[i+1], false))
			}

			putRecord(t, s, ids[9], session)
		}, ids[0], ids[:maxHops+1], ids[maxHops+1 : 10]},
		{"malformed target", func(t *testing.T, s Store) {
			putRecord(t, s, ids[0], append([]byte{markerGuest}, "../outside"...))
			putRecord(t, s, ids[1], session)
		}, ids[0], ids[:1], ids[1:2]},
		{"target missing", func(t *testing.T, s Store) { putRecord(t, s, ids[0], marker(ids[1], false)) }, ids[0], ids[:2], nil},
		{"session record", func(t *testing.T, s Store) {
			putRecord(t, s, ids[0], session)
			putRecord(t, s, ids[1], session)
		}, ids[0], ids[:1], ids[1:2]},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, dir := fileManager(t)
			outside := filepath.Join(filepath.Dir(dir), "outside")
			if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}

			tt.setup(t, m.store)
			if err := m.destroy(t.Context(), tt.start); err != nil {
				t.Fatal(err)
			}

			left := records(t, dir)
			for _, id := range tt.gone {
				if slices.Contains(left, id) {
					t.Errorf("%.4s still there", id)
				}
			}

			for _, id := range tt.kept {
				if !slices.Contains(left, id) {
					t.Errorf("%.4s deleted past the path", id)
				}
			}

			if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
				t.Errorf("outside file = %q, %v", b, err)
			}
		})
	}
}

func TestDestroyStoreErrors(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name  string
		setup func(s *memStore)
	}{
		{"load", func(s *memStore) { s.loadErr = boom }},
		{"delete", func(s *memStore) { s.deleteErr = boom }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMemStore()
			m, err := NewStore(testCfg, testkit.Keyring(t), s)
			if err != nil {
				t.Fatal(err)
			}

			putRecord(t, s, testID('a'), marker(testID('b'), false))
			tc.setup(s)
			if err := m.destroy(t.Context(), testID('a')); !errors.Is(err, boom) {
				t.Errorf("destroy = %v; want boom", err)
			}
		})
	}
}

func TestRaceDestroyRenewFollowsMarker(t *testing.T) {
	m, dir := fileManager(t)
	h, loaded, release := slowRouter(t, m, func(s *Session) {
		s.Destroy()
		s.Renew()
		s.Put("user", "8")
	})
	v := login(t, m)

	// A loads, B renews and finishes, then A destroys, renews and saves:
	// A's delete follows B's marker, so B's session ends too.
	var renewed string
	rec := raceRun(t, h, loaded, release, v, func() { renewed = cookieValue(t, send(h, "POST", "/renew", v)) })
	if got := get(t, h, renewed, "user"); got != "<none>" {
		t.Errorf("renewed session = %q", got)
	}

	if got := get(t, h, cookieValue(t, rec), "user"); got != "8" || len(records(t, dir)) != 1 {
		t.Errorf("A's session = %q, records %v", got, records(t, dir))
	}
}

// flashRouter returns a router whose POST /signup flashes a field error and
// old input given as n bytes of bio plus a short name, and whose GET /signup
// answers the kept keys and error count.
func flashRouter(t *testing.T, m *Manager, errs int) http.Handler {
	t.Helper()

	return newRouter(t, m, func(r *web.Router) {
		r.Handle("POST /signup", func(w http.ResponseWriter, req *http.Request) error {
			n, _ := strconv.Atoi(req.URL.Query().Get("n"))
			d, _ := strconv.Atoi(req.URL.Query().Get("d"))
			var f problem.Fields
			for i := range errs {
				f.List = append(f.List, problem.Field{Path: []string{"f" + strconv.Itoa(i)}, Detail: strings.Repeat("e", d*(i+1))})
			}

			From(req).FlashErrors(&f, map[string]string{"bio": strings.Repeat("x", n), "name": "Ann"})
			http.Redirect(w, req, "/signup", http.StatusSeeOther)

			return nil
		})
		r.Handle("GET /signup", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			old, errs := s.Old(), s.Errors()
			keys := slices.Sorted(func(yield func(string) bool) {
				for k := range old {
					if !yield(k) {
						return
					}
				}
			})
			_, err := io.WriteString(w, strings.Join(keys, ",")+"|"+strconv.Itoa(len(errs))+"|"+strconv.Itoa(len(old["bio"])))

			return err
		})
	})
}

// flashCycle posts the form, follows to the form page and returns its body.
func flashCycle(t *testing.T, h http.Handler, query string) string {
	t.Helper()
	rec := send(h, "POST", "/signup?"+query, "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}

	return send(h, "GET", "/signup", cookieValue(t, rec)).Body.String()
}

func TestFlashErrorsTrimmedToFit(t *testing.T) {
	for _, tc := range []struct {
		driver string
		n      int
	}{{"cookie", 3000}, {"cookie", 70000}, {"file", 70000}} {
		t.Run(tc.driver+"/"+strconv.Itoa(tc.n), func(t *testing.T) {
			m := cookieManager(t)
			if tc.driver == "file" {
				m, _ = fileManager(t)
			}

			// The long bio goes; the short name and the error stay.
			if got := flashCycle(t, flashRouter(t, m, 1), "d=5&n="+strconv.Itoa(tc.n)); got != "name|1|0" {
				t.Errorf("form page = %q; want name|1|0", got)
			}
		})
	}
}

func TestFlashErrorsTrimsErrorsLast(t *testing.T) {
	// Five errors of 300 to 1500 bytes do not fit a cookie even with no old
	// input left: the longest go until the rest fit.
	m := cookieManager(t)
	got := flashCycle(t, flashRouter(t, m, 5), "d=300&n=100")
	parts := strings.Split(got, "|")
	if parts[0] != "" || parts[1] == "0" || parts[1] == "5" {
		t.Errorf("form page = %q; want no old input and some, not all, errors", got)
	}
}

func TestFlashErrorsBoundary(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			m := cookieManager(t)
			limit := MaxCookie
			if driver == "file" {
				m, _ = fileManager(t)
				limit = maxRecord
			}

			h := flashRouter(t, m, 1)
			kept := func(n int) bool {
				return strings.HasPrefix(flashCycle(t, h, "d=5&n="+strconv.Itoa(n)), "bio,name|1|")
			}

			// Find the longest bio that is kept whole.
			lo, hi := 0, limit
			for lo < hi {
				mid := (lo + hi + 1) / 2
				if kept(mid) {
					lo = mid
				} else {
					hi = mid - 1
				}
			}

			// At it both stay; one byte more drops the bio alone.
			if got := flashCycle(t, h, "d=5&n="+strconv.Itoa(lo)); got != "bio,name|1|"+strconv.Itoa(lo) {
				t.Errorf("at %d: %q", lo, got)
			}

			if got := flashCycle(t, h, "d=5&n="+strconv.Itoa(lo+1)); got != "name|1|0" {
				t.Errorf("at %d: %q", lo+1, got)
			}

			if lo < limit/2 {
				t.Errorf("longest kept bio is %d bytes for a cap of %d", lo, limit)
			}
		})
	}
}

func TestPutOversizeStillFails(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, func(r *web.Router) {
				r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
					s := From(req)
					s.Put("big", strings.Repeat("x", maxRecord+1))
					s.FlashErrors(&fieldsErr, map[string]string{"a": "1"})

					return nil
				})
			})

			if rec := send(h, "POST", "/x", ""); rec.Code != http.StatusInternalServerError || len(setCookies(rec)) != 0 {
				t.Errorf("got %d, Set-Cookie %q; want 500", rec.Code, setCookies(rec))
			}
		})
	}
}

func TestTrimTies(t *testing.T) {
	// Between equal lengths the greater key goes first, so the result does
	// not depend on map order.
	s := &Session{data: data{flash: map[fkey]string{{kindOld, "a"}: "xx", {kindOld, "b"}: "xx", {kindError, "e"}: "y"}}}
	for _, want := range []fkey{{kindOld, "b"}, {kindOld, "a"}, {kindError, "e"}} {
		if !s.trim(0) {
			t.Fatal("trim = false")
		}

		if _, ok := s.data.flash[want]; ok {
			t.Errorf("%v kept", want)
		}
	}

	if s.trim(0) {
		t.Error("trim of nothing = true")
	}
}

func TestSelfMarkerAsCookieTarget(t *testing.T) {
	m, dir := fileManager(t)
	id := testID('a')
	putRecord(t, m.store, id, marker(id, false))
	v, err := m.keys.Encrypt(purposeID, []byte(id))
	if err != nil {
		t.Fatal(err)
	}

	// A cookie that names a marker to itself loads no session, follows
	// nothing, and leaves the marker.
	if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
		t.Errorf("loaded %q", got)
	}

	if _, ok := markerAt(t, dir, id); !ok {
		t.Error("marker gone after a load")
	}
}

func TestRenewAtLastVersionDeletes(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	old := login(t, m)
	id := records(t, dir)[0]

	// A record at the last version cannot take a marker: Renew deletes it.
	b, _, err := m.store.Load(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	writeRecord(t, dir, id, c.T.Add(time.Hour), math.MaxUint64, b)
	renewed := cookieValue(t, send(h, "POST", "/renew", old))
	if got := records(t, dir); len(got) != 1 || get(t, h, renewed, "user") != "7" {
		t.Errorf("records %v after renew", got)
	}
}

func TestDestroyRaceRenewBetweenLoadAndDelete(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	// A live session at a; a Renew lands between Destroy's read of a and
	// its delete: it creates b and moves a's record to a marker.
	a, b := testID('a'), testID('b')
	putRecord(t, s, a, encode(&data{created: now(), seen: now()}))
	s.beforeDelete = func(id string) {
		putRecord(t, s, b, encode(&data{created: now(), seen: now(), values: map[string]string{"user": "7"}}))
		if _, err := s.Save(t.Context(), a, marker(b, false), 1, now().Add(time.Minute)); err != nil {
			t.Error(err)
		}
	}

	// Destroy still ends the renewed session.
	if err := m.destroy(t.Context(), a); err != nil {
		t.Fatal(err)
	}

	if len(s.m) != 0 {
		t.Errorf("records left: %d; want none", len(s.m))
	}
}

func TestFlashErrorsManyFields(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			// 10,000 old input fields and errors: FlashErrors keeps
			// problem.MaxFields of each, the smallest old entries by key and
			// value length.
			old := map[string]string{}
			var f problem.Fields
			for i := range 10000 {
				k := "f" + strconv.Itoa(i)
				old[k] = strings.Repeat("x", 1+i%500)
				f.List = append(f.List, problem.Field{Path: []string{k}, Detail: strings.Repeat("e", 1+i%300)})
			}

			sizes := make([]int, 0, len(old))
			for k, v := range old {
				sizes = append(sizes, len(k)+len(v))
			}

			slices.Sort(sizes)
			limit := sizes[problem.MaxFields-1]

			s := &Session{m: m, ctx: t.Context(), isNew: true, id: testID('a')}
			s.FlashErrors(&f, old)
			var nOld, nErr int
			for k, v := range s.data.flash {
				switch {
				case k.kind == kindOld && len(k.key)+len(v) > limit:
					t.Fatalf("kept an old entry of %d bytes; the %d smallest are at most %d", len(k.key)+len(v), problem.MaxFields, limit)
				case k.kind == kindOld:
					nOld++
				default:
					nErr++
				}
			}

			if nOld != problem.MaxFields || nErr != problem.MaxFields {
				t.Fatalf("kept %d old and %d errors; want %d each", nOld, nErr, problem.MaxFields)
			}

			// Saving seals at most twice: once over the cap, once after one
			// trim pass, and fits.
			seals := 0
			count := func(id string, b []byte) (string, error) {
				seals++
				return m.seal(id, b)
			}

			b, line, err := s.encodeFit(count)
			if err != nil || line == "" || seals > 2 || len(b) > m.maxData() {
				t.Errorf("encodeFit: %d bytes, err %v, %d seals", len(b), err, seals)
			}
		})
	}
}

func TestEncodeFitGuardRetry(t *testing.T) {
	m := cookieManager(t)
	s := &Session{m: m, ctx: t.Context(), isNew: true}
	s.FlashErrors(&fieldsErr, map[string]string{"a": strings.Repeat("x", 5000), "b": "1", "c": "2"})

	// A seal that refuses the first trimmed result forces the guard: one
	// more entry goes, and the third seal is the last.
	seals := 0
	tooLarge := func(id string, b []byte) (string, error) {
		seals++
		if seals <= 2 {
			return "", ErrTooLarge
		}

		return m.seal(id, b)
	}

	if _, _, err := s.encodeFit(tooLarge); err != nil || seals != 3 {
		t.Errorf("err %v after %d seals; want nil after 3", err, seals)
	}

	// A seal that always refuses ends after the guard with ErrTooLarge.
	s.FlashErrors(&fieldsErr, map[string]string{"a": strings.Repeat("x", 5000), "b": "1", "c": "2"})
	seals = 0
	never := func(string, []byte) (string, error) {
		seals++
		return "", ErrTooLarge
	}

	if _, _, err := s.encodeFit(never); !errors.Is(err, ErrTooLarge) || seals != 3 {
		t.Errorf("err %v after %d seals; want ErrTooLarge after 3", err, seals)
	}
}

func TestDestroyRecordKeepsMoving(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	// a is a marker to the session b, and every delete of a loses to a save
	// that moved it on. Destroy still removes a and its target: a writer
	// cannot keep a session alive by racing the logout.
	a, b := testID('a'), testID('b')
	putRecord(t, s, a, marker(b, false))
	putRecord(t, s, b, encode(&data{created: now(), seen: now(), values: map[string]string{"user": "7"}}))
	moves := 0
	var bump func(string)
	bump = func(id string) {
		if id == a {
			s.mu.Lock()
			s.v[a]++
			s.mu.Unlock()
			moves++
		}

		s.beforeDelete = bump
	}

	s.beforeDelete = bump
	if err := m.destroy(t.Context(), a); err != nil {
		t.Fatalf("destroy = %v", err)
	}

	if len(s.m) != 0 || moves < maxRetries {
		t.Errorf("%d records left after %d moves; want none", len(s.m), moves)
	}
}

func TestDestroyLastReadEnds(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		last func(s *memStore, a string)
		want error
	}{
		{"record gone", func(s *memStore, a string) { delete(s.m, a); delete(s.v, a) }, nil},
		{"read fails", func(s *memStore, a string) { s.v[a]++; s.loadErr = boom }, boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMemStore()
			m, err := NewStore(testCfg, testkit.Keyring(t), s)
			if err != nil {
				t.Fatal(err)
			}

			// Every delete loses; before the last read the record goes, or
			// the store fails.
			a := testID('a')
			putRecord(t, s, a, encode(&data{created: now(), seen: now()}))
			moves := 0
			var bump func(string)
			bump = func(string) {
				s.mu.Lock()
				defer s.mu.Unlock()

				moves++
				if moves == maxRetries {
					tc.last(s, a)
					return
				}

				s.v[a]++
				s.beforeDelete = bump
			}

			s.beforeDelete = bump
			if err := m.destroy(t.Context(), a); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Errorf("destroy = %v; want %v", err, tc.want)
			}
		})
	}
}

func TestTrimByEntrySize(t *testing.T) {
	// A 2950-byte field name with an empty value is the largest entry: it
	// goes first, and the short real values stay.
	m := cookieManager(t)
	s := &Session{m: m, ctx: t.Context(), isNew: true}
	long := strings.Repeat("k", 2950)
	s.FlashErrors(&fieldsErr, map[string]string{long: "", "name": "Ann", "bio": strings.Repeat("b", 40)})
	if _, _, err := s.encodeFit(m.seal); err != nil {
		t.Fatal(err)
	}

	old := s.Old()
	if _, ok := old[long]; ok || old["name"] != "Ann" || len(old["bio"]) != 40 {
		t.Errorf("kept %d old entries, name %q, bio %d bytes; want the long key gone", len(old), old["name"], len(old["bio"]))
	}
}

func TestShortestByEntrySize(t *testing.T) {
	// Past problem.MaxFields the largest entries go, by key and value
	// together: a long key with an empty value is large.
	old := map[string]string{strings.Repeat("k", 500): ""}
	for i := range problem.MaxFields {
		old["f"+strconv.Itoa(i)] = "v"
	}

	keys := shortest(old, problem.MaxFields)
	if len(keys) != problem.MaxFields || slices.Contains(keys, strings.Repeat("k", 500)) {
		t.Errorf("kept %d keys, long key kept %v", len(keys), slices.Contains(keys, strings.Repeat("k", 500)))
	}
}
