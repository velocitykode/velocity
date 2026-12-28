package auth_test

import (
	"encoding/binary"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCraftedRecords edits the record on disk under the router: a
// bad header ends the session quietly, and the top version cannot grow but
// still logs out and in.
func TestCraftedRecords(t *testing.T) {
	header := func(exp int64, version uint64) func([]byte) []byte {
		return func(b []byte) []byte {
			binary.BigEndian.PutUint64(b[0:8], uint64(exp))
			binary.BigEndian.PutUint64(b[8:16], version)

			return b
		}
	}

	future := time.Now().Add(time.Hour).Unix()
	bad := map[string]func([]byte) []byte{
		"version 0": header(future, 0),
		"expired":   header(time.Now().Add(-time.Second).Unix(), 1),
		"short":     func(b []byte) []byte { return b[:10] },
		"empty":     func([]byte) []byte { return nil },
		"no data":   func(b []byte) []byte { return b[:16] },
	}

	for name, edit := range bad {
		t.Run(name, func(t *testing.T) {
			s, dir, sink, _ := gatedSetup(t)
			c := s.do("POST", "/login").cookie(t)
			editRecord(t, dir, edit)

			// It loads as no session and its record goes.
			s.do("GET", "/who", "Cookie", c).want(t, name, http.StatusOK, "-")
			if n := records(t, dir); n != 0 {
				t.Fatalf("records = %d, want 0", n)
			}

			clean(t, sink.String(), c)
		})
	}

	t.Run("max version", func(t *testing.T) {
		s, dir, _, _ := gatedSetup(t)
		c := s.do("POST", "/login").cookie(t)
		editRecord(t, dir, header(future, math.MaxUint64))

		// It loads, but a change cannot save over it.
		s.do("GET", "/who", "Cookie", c).want(t, "read", http.StatusOK, "u1")
		refused(t, "put", s.do("POST", "/put", "Cookie", c))

		// Login renews away from it.
		r := s.do("POST", "/login", "Cookie", c)
		r.want(t, "login", http.StatusSeeOther, "")
		s.do("GET", "/who", "Cookie", r.cookie(t)).want(t, "new", http.StatusOK, "u1")
		s.do("GET", "/who", "Cookie", c).want(t, "old", http.StatusOK, "-")
	})

	t.Run("max version logout", func(t *testing.T) {
		s, dir, _, _ := gatedSetup(t)
		c := s.do("POST", "/login").cookie(t)
		editRecord(t, dir, header(future, math.MaxUint64))

		s.do("POST", "/logout", "Cookie", c).want(t, "logout", http.StatusSeeOther, "")
		s.do("GET", "/who", "Cookie", c).want(t, "after", http.StatusOK, "-")
		if n := records(t, dir); n != 0 {
			t.Fatalf("records = %d, want 0", n)
		}
	})

	t.Run("symlink out of the folder", func(t *testing.T) {
		s, dir, sink, _ := gatedSetup(t)
		c := s.do("POST", "/login").cookie(t)

		// Move the real record outside and leave a link in its place.
		p := recordPath(t, dir)
		outside := filepath.Join(t.TempDir(), "stolen")
		if err := os.Rename(p, outside); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(outside, p); err != nil {
			t.Fatal(err)
		}

		// It never loads the record outside, and the log names no path.
		r := s.do("GET", "/who", "Cookie", c)
		if r.body == "u1" {
			t.Fatalf("loaded a record outside the folder: %d %q", r.StatusCode, r.body)
		}

		clean(t, sink.String(), c)
		if strings.Contains(sink.String(), outside) || strings.Contains(sink.String(), dir) {
			t.Fatalf("log holds a path:\n%s", sink.String())
		}
	})
}

// TestCraftedMarkerAsCookieTarget points a cookie straight at
// crafted markers: each loads no session, a logout through it follows
// nothing, and no marker is deleted by a load except an expired one.
func TestCraftedMarkerAsCookieTarget(t *testing.T) {
	victim := fakeID('b')
	cases := []struct {
		name string
		data []byte
		exp  time.Time
		gone bool
	}{
		{"self loop", markerTo(fakeID('a')), later(), false},
		{"to a live record", markerTo(victim), later(), false},
		{"trailing bytes", append(markerTo(victim), 'x'), later(), false},
		{"upper-case target", markerTo(strings.ToUpper(victim)), later(), false},
		{"path target", markerTo("../" + victim[:61]), later(), false},
		{"empty target", markerTo(""), later(), false},
		{"expired", markerTo(victim), time.Now().Add(-time.Second), true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := diskSetup(t, sessionConfig("file", ""))

			// A real logged-in session, moved to the victim's ID.
			orig := a.do("POST", "/login").cookie(t)
			p := recordPath(t, a.dir)
			if err := os.Rename(p, filepath.Join(a.dir, victim)); err != nil {
				t.Fatal(err)
			}

			vc := a.cookieFor(t, victim)
			a.do("GET", "/who", "Cookie", vc).want(t, "victim", http.StatusOK, "u1")

			// Plant the marker and a cookie that names it.
			a.put(t, fakeID('a'), tc.exp, 7, tc.data)
			mc := a.cookieFor(t, fakeID('a'))

			// It loads as no session, and stays unless expired.
			a.do("GET", "/who", "Cookie", mc).want(t, "marker cookie", http.StatusOK, "-")
			a.do("GET", "/req", "Cookie", mc).want(t, "marker cookie on Required", http.StatusUnauthorized, "")
			if a.exists(t, fakeID('a')) == tc.gone {
				t.Fatalf("marker exists = %v after a load, want %v", !tc.gone, !tc.gone)
			}

			// A logout through it follows nothing.
			a.do("POST", "/logout", "Cookie", mc).want(t, "logout via marker", http.StatusSeeOther, "")
			a.do("GET", "/who", "Cookie", vc).want(t, "victim after logout via marker", http.StatusOK, "u1")

			// A login through it starts a new session; the victim stays.
			n := a.do("POST", "/login", "Cookie", mc).cookie(t)
			a.do("GET", "/who", "Cookie", n).want(t, "new login", http.StatusOK, "u1")
			a.do("GET", "/who", "Cookie", vc).want(t, "victim after login via marker", http.StatusOK, "u1")

			clean(t, a.sink.String(), orig, vc, mc, n)
		})
	}
}

// TestCraftedMarkersUnderLogout holds a logout after its session
// loaded, rewrites that record on disk into a crafted marker, then lets the
// logout go: it ends, deletes the loaded ID, follows only valid IDs at most
// four hops, and never leaves the folder.
func TestCraftedMarkersUnderLogout(t *testing.T) {
	type planted struct {
		id      string
		data    []byte
		version uint64
		// back makes it a marker to the loaded ID.
		back bool
	}

	// chain returns markers from start through ids, the last a record.
	chain := func(ids string) []planted {
		var out []planted
		for i := 0; i+1 < len(ids); i++ {
			out = append(out, planted{fakeID(ids[i]), markerTo(fakeID(ids[i+1])), 1, false})
		}

		return out
	}

	cases := []struct {
		name string
		// loaded is what replaces the loaded record; its target and
		// further records follow in rest.
		loaded func(loadedID string) []byte
		rest   []planted
		// gone and kept are IDs that must be missing and present after.
		gone, kept []string
	}{
		{
			name:   "self loop",
			loaded: func(id string) []byte { return markerTo(id) },
		},
		{
			name:   "two loop",
			loaded: func(string) []byte { return markerTo(fakeID('1')) },
			rest:   []planted{{fakeID('1'), nil, 1, true}},
			gone:   []string{fakeID('1')},
		},
		{
			name:   "chain of ten",
			loaded: func(string) []byte { return markerTo(fakeID('1')) },
			rest:   append(chain("1234567890"), planted{fakeID('0'), nil, 1, false}),
			gone:   []string{fakeID('1'), fakeID('2'), fakeID('3'), fakeID('4')},
			kept:   []string{fakeID('5'), fakeID('6'), fakeID('9'), fakeID('0')},
		},
		{
			name:   "malformed target",
			loaded: func(string) []byte { return markerTo("not-an-id") },
		},
		{
			name:   "path target",
			loaded: func(string) []byte { return markerTo("../" + fakeID('c')[:61]) },
		},
		{
			name:   "trailing bytes",
			loaded: func(string) []byte { return append(markerTo(fakeID('d')), 0) },
			rest:   []planted{{fakeID('d'), nil, 1, false}},
			kept:   []string{fakeID('d')},
		},
		{
			name:   "expired target",
			loaded: func(string) []byte { return markerTo(fakeID('e')) },
			rest:   []planted{{fakeID('e'), markerTo(fakeID('f')), 0, false}, {fakeID('f'), nil, 1, false}},
			kept:   []string{fakeID('f')},
		},
		{
			name:   "target at max version",
			loaded: func(string) []byte { return markerTo(fakeID('7')) },
			rest:   []planted{{fakeID('7'), nil, math.MaxUint64, false}},
			gone:   []string{fakeID('7')},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := diskSetup(t, sessionConfig("file", ""))
			c := a.do("POST", "/login").cookie(t)
			id := a.idOf(t)
			sessionData, err := os.ReadFile(filepath.Join(a.dir, id))
			if err != nil {
				t.Fatal(err)
			}

			// A file just outside the folder that a path target names.
			outside := filepath.Join(filepath.Dir(a.dir), fakeID('c')[:61])
			if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { os.Remove(outside) })

			// Hold the logout, then rewrite the record and plant the rest;
			// nil data is a copy of the real session, version 0 an expired
			// record.
			wait := a.spawn(call{"POST", "/logout", []string{"Cookie", c, "X-Gate", "l"}})
			a.g.arrived(t, "l", 1)
			a.put(t, id, later(), 5, tc.loaded(id))
			for _, p := range tc.rest {
				data, exp, version := p.data, later(), p.version
				switch {
				case p.back:
					data = markerTo(id)
				case data == nil:
					data = sessionData[fileHeader:]
				}

				if version == 0 {
					exp, version = time.Now().Add(-time.Second), 1
				}

				a.put(t, p.id, exp, version, data)
			}

			// Let it go: it ends without an error.
			a.g.open("l")
			wait()[0].want(t, "logout", http.StatusSeeOther, "")

			// The loaded ID went, and the walk stayed in its bounds.
			if a.exists(t, id) {
				t.Fatal("loaded ID left after logout")
			}

			for _, g := range tc.gone {
				if a.exists(t, g) {
					t.Errorf("%s... left, want it deleted", g[:4])
				}
			}

			for _, k := range tc.kept {
				if !a.exists(t, k) {
					t.Errorf("%s... deleted, want it kept", k[:4])
				}
			}

			if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
				t.Fatalf("file outside the folder: %q, %v", b, err)
			}

			clean(t, a.sink.String(), c)
		})
	}
}

// TestMarkerExpiry reads the expiry Renew writes into its marker:
// five minutes from now with the default timeouts, and never past the old
// record's own expiry with a shorter Idle.
func TestMarkerExpiry(t *testing.T) {
	cases := []struct {
		name string
		idle time.Duration
		want time.Duration
	}{
		{"default idle", 30 * time.Minute, 5 * time.Minute},
		{"short idle", 2 * time.Minute, 2 * time.Minute},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := sessionConfig("file", "")
			cfg.Idle = tc.idle
			a := diskSetup(t, cfg)
			c0 := a.do("POST", "/login").cookie(t)
			old := a.idOf(t)

			// Renew, and read the marker's header.
			start := time.Now()
			a.do("POST", "/renew", "Cookie", c0).want(t, "renew", http.StatusOK, "ok")
			b, err := os.ReadFile(filepath.Join(a.dir, old))
			if err != nil {
				t.Fatal(err)
			}

			if !isMarkerFile(b) {
				t.Fatalf("old ID holds %d bytes, not a marker", len(b))
			}

			exp := time.Unix(int64(binary.BigEndian.Uint64(b)), 0)
			if lo, hi := start.Add(tc.want-2*time.Second), time.Now().Add(tc.want); exp.Before(lo) || exp.After(hi) {
				t.Fatalf("marker expires %v from now, want about %v", time.Until(exp).Round(time.Second), tc.want)
			}

			// Once expired, a load drops it and the new session stays.
			a.put(t, old, time.Now().Add(-time.Second), binary.BigEndian.Uint64(b[8:]), b[fileHeader:])
			a.do("GET", "/who", "Cookie", c0).want(t, "expired marker cookie", http.StatusOK, "-")
			if a.exists(t, old) {
				t.Fatal("expired marker left after a load")
			}
		})
	}
}
