package session

import (
	"encoding/binary"
	"encoding/hex"
	"io"
	"math/bits"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/web"
)

// loadRaw loads the session for a request whose Cookie header is exactly
// header, and returns its user value and whether it was found.
func loadRaw(t *testing.T, m *Manager, header string) (string, bool) {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	if header != "" {
		req.Header.Set("Cookie", header)
	}

	s, err := m.load(req)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if s.isNew != (len(s.data.values) == 0) {
		t.Fatalf("isNew %v with values %v", s.isNew, s.data.values)
	}

	return s.Get("user")
}

func TestCookieBitFlipRefused(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			v := login(t, m)
			if got, ok := loadRaw(t, m, cookieName+"="+v); !ok || got != "7" {
				t.Fatalf("good cookie = %q, %v", got, ok)
			}

			// Every bit of every byte of the value, flipped alone, loads an
			// empty session.
			for i := range len(v) {
				for bit := range 8 {
					b := []byte(v)
					b[i] ^= 1 << bit
					if got, ok := loadRaw(t, m, cookieName+"="+string(b)); ok {
						t.Fatalf("byte %d bit %d: loaded %q", i, bit, got)
					}
				}
			}
		})
	}
}

func TestCookieTruncationRefused(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			v := login(t, m)
			for n := range len(v) {
				if got, ok := loadRaw(t, m, cookieName+"="+v[:n]); ok {
					t.Fatalf("first %d bytes loaded %q", n, got)
				}

				if got, ok := loadRaw(t, m, cookieName+"="+v[n+1:]); ok {
					t.Fatalf("value from byte %d loaded %q", n+1, got)
				}
			}
		})
	}
}

func TestCookieAppendedBytesRefused(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			v := login(t, m)
			for _, tail := range []string{"A", "AA", "AAAA", "=", "==", "%3D", v} {
				if got, ok := loadRaw(t, m, cookieName+"="+v+tail); ok {
					t.Errorf("value + %q loaded %q", tail, got)
				}
			}
		})
	}
}

func TestCookieReplayAfterDestroyRefused(t *testing.T) {
	m, _ := fileManager(t)
	h := newRouter(t, m, kv)
	v := login(t, m)
	send(h, "POST", "/destroy", v)
	if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
		t.Errorf("replayed file cookie loaded %q", got)
	}
}

// The cookie driver cannot revoke a copied cookie: this is the documented
// limit, asserted so a change to it is noticed.
func TestLimitCookieReplayAfterDestroy(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	m := cookieManager(t)
	h := newRouter(t, m, kv)
	v := login(t, m)
	send(h, "POST", "/destroy", v)

	if got, ok := loadRaw(t, m, cookieName+"="+v); !ok || got != "7" {
		t.Errorf("copied cookie after destroy = %q, %v; the documented limit says it still loads", got, ok)
	}

	// Idle still ends it.
	c.Add(m.idle)
	if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
		t.Errorf("copied cookie at idle = %q", got)
	}
}

func TestCookieFixationRefused(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, func(r *web.Router) {
				kv(r)
				r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
					s := From(req)
					s.Renew()
					s.Put("user", "victim")

					return nil
				})
			})

			// The attacker gets an anonymous session and plants its cookie.
			planted := cookieValue(t, send(h, "PUT", "/put?k=theme&v=dark", ""))

			// The victim logs in with it.
			after := cookieValue(t, send(h, "POST", "/login", planted))
			if after == planted {
				t.Fatal("login kept the planted cookie")
			}

			if got := get(t, h, after, "user"); got != "victim" {
				t.Fatalf("victim's session = %q", got)
			}

			// The planted cookie never carries the login.
			if got := get(t, h, planted, "user"); got != "<none>" {
				t.Errorf("planted cookie after login = %q", got)
			}

			// With a store the planted ID is gone altogether.
			if name == "file" {
				if got := get(t, h, planted, "theme"); got != "<none>" {
					t.Errorf("planted file session still has theme %q", got)
				}
			}
		})
	}
}

func TestCookieWrongPurposeOrKeyRefused(t *testing.T) {
	keys := testkit.Keyring(t)
	cm, err := New(testCfg, keys)
	if err != nil {
		t.Fatal(err)
	}

	cfg := testCfg
	cfg.Driver, cfg.Dir = "test-file", filepath.Join(t.TempDir(), "s")
	fm, err := New(cfg, keys)
	if err != nil {
		t.Fatal(err)
	}

	// The same key, the other purpose, both ways; plus purposes of other
	// features.
	data := encode(&data{created: now(), seen: now(), values: map[string]string{"user": "7"}})
	id := newID()
	testkit.ErrOf(fm.store.Save(t.Context(), id, data, 0, now().Add(time.Hour)))

	cases := map[string]struct {
		m       *Manager
		purpose string
		plain   []byte
	}{
		"data as id":        {fm, purposeData, []byte(id)},
		"id as data":        {cm, purposeID, data},
		"reset link":        {cm, "link:reset", data},
		"reset link for id": {fm, "link:reset", []byte(id)},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			v, err := keys.Encrypt(tc.purpose, tc.plain)
			if err != nil {
				t.Fatal(err)
			}

			if got, ok := loadRaw(t, tc.m, cookieName+"="+v); ok {
				t.Errorf("loaded %q", got)
			}
		})
	}

	// The right purpose loads, so the cases above fail for the purpose alone.
	v, _ := keys.Encrypt(purposeID, []byte(id))
	if got, ok := loadRaw(t, fm, cookieName+"="+v); !ok || got != "7" {
		t.Errorf("right purpose = %q, %v", got, ok)
	}

	v, _ = keys.Encrypt(purposeData, data)
	if got, ok := loadRaw(t, cm, cookieName+"="+v); !ok || got != "7" {
		t.Errorf("right purpose = %q, %v", got, ok)
	}
}

func TestCookieOtherAppKeyRefused(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "s")
			cfg := testCfg
			cfg.Driver, cfg.Dir = "test-"+driver, dir
			a, err := New(cfg, testkit.Keyring(t))
			if err != nil {
				t.Fatal(err)
			}

			// A second app sharing the folder but not the key.
			b, err := New(cfg, testkit.Keyring(t))
			if err != nil {
				t.Fatal(err)
			}

			v := login(t, a)
			if got, ok := loadRaw(t, b, cookieName+"="+v); ok {
				t.Errorf("other app loaded %q", got)
			}
		})
	}
}

func TestNewKeyEndsSessions(t *testing.T) {
	before, _ := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	after, _ := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	m1, _ := New(testCfg, before)
	m2, _ := New(testCfg, after)

	v := login(t, m1)
	if got, ok := loadRaw(t, m2, cookieName+"="+v); ok {
		t.Errorf("session sealed with the replaced key loaded %q", got)
	}
}

func TestCookieFlagsOnEveryPath(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			c := testkit.FakeClock(t, &now)
			h := newRouter(t, m, func(r *web.Router) {
				kv(r)
				r.Handle("POST /relogin", func(w http.ResponseWriter, req *http.Request) error {
					s := From(req)
					s.Destroy()
					s.Put("user", "8")

					return nil
				})
			})

			check := func(step string, rec *httptest.ResponseRecorder, expired bool) string {
				t.Helper()
				cs := rec.Result().Cookies()
				if len(cs) != 1 {
					t.Fatalf("%s: %d cookies", step, len(cs))
				}

				ck := cs[0]
				if ck.Name != "__Host-session" || ck.Path != "/" || ck.Domain != "" || !ck.Secure || !ck.HttpOnly ||
					ck.SameSite != http.SameSiteLaxMode || (ck.MaxAge < 0) != expired || (ck.MaxAge > 0) || !ck.Expires.IsZero() {
					t.Errorf("%s: cookie %+v", step, ck)
				}

				if rec.Result().Header.Get("Cache-Control") != "no-store" {
					t.Errorf("%s: Cache-Control %q", step, rec.Result().Header.Get("Cache-Control"))
				}

				return ck.Value
			}

			v := check("live", send(h, "PUT", "/put?k=user&v=7", ""), false)
			v = check("renewed", send(h, "POST", "/renew", v), false)
			c.Add(touchEvery)
			v = check("touched", send(h, "GET", "/get?k=user", v), false)
			v = check("destroyed then put", send(h, "POST", "/relogin", v), false)
			check("expired", send(h, "POST", "/destroy", v), true)
		})
	}
}

func TestStoreIDTraversalRefused(t *testing.T) {
	m, dir := fileManager(t)

	ids := []string{
		"../outside", "..%2Foutside", "%2e%2e%2foutside", "..\\outside", "/etc/passwd",
		"outside\x00" + testID('a')[8:], testID('a')[:63] + "\x00", strings.Repeat("a", 65),
		strings.Repeat("a", 4096), strings.Repeat("é", 32), "ａ" + testID('a')[3:], testID('A'),
		"./" + testID('a')[2:], testID('a')[:62] + "/.", "",
	}

	for _, id := range ids {
		// A cookie that decrypts to it never reaches the store.
		v, err := m.keys.Encrypt(purposeID, []byte(id))
		if err != nil {
			t.Fatal(err)
		}

		if got, ok := loadRaw(t, m, cookieName+"="+v); ok {
			t.Errorf("cookie with id %q loaded %q", id, got)
		}
	}

	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records = %v", got)
	}
}

func TestIDGuessingRefused(t *testing.T) {
	// 32 bytes, all different, and the bits balanced as random bits are.
	const n = 20000
	seen := make(map[string]bool, n)
	ones := 0
	for range n {
		id := newID()
		b, err := hex.DecodeString(id)
		if err != nil || len(b) != idBytes || id != strings.ToLower(id) {
			t.Fatalf("id %q: %v, %d bytes", id, err, len(b))
		}

		if seen[id] {
			t.Fatalf("repeated id %q", id)
		}

		seen[id] = true
		for i := 0; i < idBytes; i += 8 {
			ones += bits.OnesCount64(binary.BigEndian.Uint64(b[i:]))
		}
	}

	// n*256 bits; the share of ones is within 0.5% of half (over 30
	// standard deviations of slack for a fair source).
	total := n * idBytes * 8
	if share := float64(ones) / float64(total); share < 0.495 || share > 0.505 {
		t.Errorf("share of one bits = %.4f", share)
	}
}

func TestIDFromCryptoRand(t *testing.T) {
	// newID must read crypto/rand; check the source, since the output alone
	// cannot prove it.
	src, err := os.ReadFile("id.go")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(src), "\t\"crypto/rand\"\n") || strings.Contains(string(src), "math/rand") {
		t.Error("id.go must import crypto/rand and not math/rand")
	}
}

func TestCookieManySameNameFirstWins(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			v := login(t, m)
			other := login(t, m)

			// The first cookie of the name is the session; a later one is
			// never read, valid or not.
			cases := []struct {
				header string
				want   bool
			}{
				{cookieName + "=" + v + "; " + cookieName + "=junk", true},
				{cookieName + "=junk; " + cookieName + "=" + v, false},
				{cookieName + "=; " + cookieName + "=" + v, false},
				{cookieName + "=" + v + "; " + cookieName + "=" + other, true},
				{"session=" + v + "; __host-session=" + v, false},
				{"__Secure-session=" + v, false},
			}

			for i, tc := range cases {
				if _, ok := loadRaw(t, m, tc.header); ok != tc.want {
					t.Errorf("case %d: loaded %v; want %v", i, ok, tc.want)
				}
			}
		})
	}
}

func TestCookieBigHeader(t *testing.T) {
	m := cookieManager(t)
	v := login(t, m)

	// The session cookie over MaxCookie is not read at all.
	if _, ok := loadRaw(t, m, cookieName+"="+strings.Repeat("A", MaxCookie+1)); ok {
		t.Error("oversized value loaded")
	}

	// Nor is a sealed value longer than a save could write, though its
	// value is under MaxCookie; the longest a save writes is read.
	at := time.Now()
	for _, size := range []int{maxValue, maxValue + 1} {
		var v string
		for pad := 0; len(v) < size; pad++ {
			d := data{created: at, seen: at, values: map[string]string{"user": "7", "p": strings.Repeat("p", pad)}}
			var err error
			if v, err = m.keys.Encrypt(purposeData, encode(&d)); err != nil {
				t.Fatal(err)
			}
		}

		if len(v) > maxValue+3 || len(v) >= MaxCookie {
			t.Fatalf("sealed value of %d bytes, want about %d", len(v), size)
		}

		if _, ok := loadRaw(t, m, cookieName+"="+v); ok != (len(v) <= maxValue) {
			t.Errorf("value of %d bytes (most a save writes %d) read %v", len(v), maxValue, ok)
		}
	}

	// Other cookies making the header large do not hide a good session.
	big := "a=" + strings.Repeat("b", 2*MaxCookie) + "; " + cookieName + "=" + v
	if got, ok := loadRaw(t, m, big); !ok || got != "7" {
		t.Errorf("session beside a big cookie = %q, %v", got, ok)
	}
}

func TestCookieDecoderAllocations(t *testing.T) {
	// A count or length near 2^62 in a tiny input allocates nothing sized
	// by it.
	inputs := [][]byte{
		raw(1 << 62),
		raw(1, binary.AppendUvarint([]byte{kindValue}, 1<<62)),
		raw(1, entry(kindValue, "a", ""), binary.AppendUvarint([]byte{kindValue}, 1<<40)),
	}

	for i, b := range inputs {
		allocs := testing.AllocsPerRun(100, func() { decode(b) })
		if allocs > 4 {
			t.Errorf("input %d: %v allocations", i, allocs)
		}
	}

	// The largest count a 4 KiB input can claim is bounded by its size.
	b := raw(4096 / minEntry)
	if _, err := decode(b); err != errFormat {
		t.Errorf("big count in a short input: %v", err)
	}
}

func TestCookieConcurrentRequests(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, func(r *web.Router) {
				kv(r)
				r.Handle("POST /flash", func(w http.ResponseWriter, req *http.Request) error {
					From(req).Flash("f", "x")
					return nil
				})
			})
			v := login(t, m)

			// Many writers and readers on one cookie: each answer is whole
			// and every cookie handed out loads the user. With a store, a
			// write that lost the race to another answers 500 without a
			// cookie, never a silent drop.
			var mu sync.Mutex
			var cookies []string
			var wg sync.WaitGroup
			for i := range 40 {
				wg.Go(func() {
					var rec *httptest.ResponseRecorder
					switch i % 4 {
					case 0:
						rec = send(h, "PUT", "/put?k=n&v=x", v)
					case 1:
						rec = send(h, "POST", "/flash", v)
					default:
						if got := send(h, "GET", "/get?k=user", v).Body.String(); got != "7" {
							t.Errorf("read = %q", got)
						}

						return
					}

					if name == "file" && rec.Code == http.StatusInternalServerError && len(setCookies(rec)) == 0 {
						return
					}

					if rec.Code != http.StatusOK {
						t.Errorf("status %d, Set-Cookie %q", rec.Code, setCookies(rec))
						return
					}

					mu.Lock()
					cookies = append(cookies, cookieValue(t, rec))
					mu.Unlock()
				})
			}

			wg.Wait()
			if len(cookies) == 0 {
				t.Error("no write won")
			}

			for _, c := range cookies {
				if got := get(t, h, c, "user"); got != "7" {
					t.Errorf("cookie from a concurrent write = %q", got)
				}
			}
		})
	}
}

func TestCookieOverTheWire(t *testing.T) {
	for name, m := range managers(t) {
		t.Run(name, func(t *testing.T) {
			// A real router behind a TLS server on 127.0.0.1, stopped at the
			// end; requests carry raw Cookie headers as an attacker would.
			srv := httptest.NewTLSServer(newRouter(t, m, func(r *web.Router) {
				kv(r)
				r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
					s := From(req)
					s.Renew()
					s.Put("user", "7")

					return nil
				})
			}))
			defer srv.Close()

			if !strings.HasPrefix(srv.Listener.Addr().String(), "127.0.0.1:") {
				t.Fatalf("server on %s", srv.Listener.Addr())
			}

			client := srv.Client()
			do := func(method, path, cookie string) *http.Response {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}

				if cookie != "" {
					req.Header.Set("Cookie", cookie)
				}

				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}

				io.Copy(io.Discard, res.Body)
				res.Body.Close()

				return res
			}
			body := func(cookie string) string {
				t.Helper()
				req, _ := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/get?k=user", nil)
				if cookie != "" {
					req.Header.Set("Cookie", cookie)
				}

				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}

				defer res.Body.Close()
				b, _ := io.ReadAll(res.Body)

				return string(b)
			}
			value := func(res *http.Response) string {
				t.Helper()
				cs := res.Cookies()
				if len(cs) != 1 || cs[0].Name != cookieName || !cs[0].Secure || !cs[0].HttpOnly {
					t.Fatalf("cookies = %v", cs)
				}

				return cookieName + "=" + cs[0].Value
			}

			// Anonymous: no cookie.
			if res := do("GET", "/get?k=user", ""); len(res.Cookies()) != 0 {
				t.Errorf("anonymous got %v", res.Cookies())
			}

			// Fixation: a planted anonymous cookie, then login.
			planted := value(do("PUT", "/put?k=theme&v=dark", ""))
			session := value(do("POST", "/login", planted))
			if body(session) != "7" || body(planted) != "<none>" {
				t.Errorf("login: session %q, planted %q", body(session), body(planted))
			}

			// Tampering, truncation, garbage, oversize, a second cookie.
			for _, c := range []string{
				session[:len(session)-1] + "B", session[:len(session)-5], cookieName + "=%00%2e%2e",
				cookieName + "=" + strings.Repeat("A", MaxCookie+1), cookieName + "=junk; " + session,
			} {
				if got := body(c); got != "<none>" {
					t.Errorf("cookie %.40q loaded %q", c, got)
				}
			}

			// Logout, then replay.
			res := do("POST", "/destroy", session)
			if cs := res.Cookies(); len(cs) != 1 || cs[0].MaxAge >= 0 {
				t.Errorf("logout cookies = %v", cs)
			}

			replay := body(session)
			if name == "file" && replay != "<none>" {
				t.Errorf("replay after logout = %q", replay)
			}

			if name == "cookie" && replay != "7" {
				t.Errorf("replay after logout = %q; the documented limit says it loads", replay)
			}
		})
	}
}
